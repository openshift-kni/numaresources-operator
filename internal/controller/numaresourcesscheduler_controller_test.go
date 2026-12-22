/*
 * Copyright 2021 Red Hat, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package controller

import (
	"context"
	"crypto/tls"
	"fmt"
	"reflect"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/onsi/gomega/gcustom"
	"github.com/onsi/gomega/types"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	configv1 "github.com/openshift/api/config/v1"

	nropv1 "github.com/openshift-kni/numaresources-operator/api/v1"
	"github.com/openshift-kni/numaresources-operator/internal/api/annotations"
	schedulerapi "github.com/openshift-kni/numaresources-operator/internal/api/scheduler"
	testobjs "github.com/openshift-kni/numaresources-operator/internal/objects"
	"github.com/openshift-kni/numaresources-operator/internal/platforminfo"
	"github.com/openshift-kni/numaresources-operator/pkg/hash"
	depobjupdate "github.com/openshift-kni/numaresources-operator/pkg/numaresourcesoperator/objectupdate"
	"github.com/openshift-kni/numaresources-operator/pkg/numaresourcesoperator/platform"
	nrosched "github.com/openshift-kni/numaresources-operator/pkg/numaresourcesscheduler"
	schedconfig "github.com/openshift-kni/numaresources-operator/pkg/numaresourcesscheduler/manifests"
	schedmanifests "github.com/openshift-kni/numaresources-operator/pkg/numaresourcesscheduler/manifests/sched"
	"github.com/openshift-kni/numaresources-operator/pkg/numaresourcesscheduler/objectstate/sched"
	"github.com/openshift-kni/numaresources-operator/pkg/objectupdate/envvar"
	schedupdate "github.com/openshift-kni/numaresources-operator/pkg/objectupdate/sched"
	objtls "github.com/openshift-kni/numaresources-operator/pkg/objectupdate/tls"
	"github.com/openshift-kni/numaresources-operator/pkg/status"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const testSchedulerName = "testSchedulerName"

func getSchedulerTestImage() string {
	iv, _ := schedulerapi.GetImageValidationData()
	return "some/url@" + iv.Digests.UnsortedList()[0]
}

func NewFakeNUMAResourcesSchedulerReconciler(initObjects ...runtime.Object) (*NUMAResourcesSchedulerReconciler, error) {
	fakeClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithStatusSubresource(&nropv1.NUMAResourcesScheduler{}).WithRuntimeObjects(initObjects...).Build()
	schedMf, err := schedmanifests.GetManifests(testNamespace)
	if err != nil {
		return nil, err
	}

	iv, err := schedulerapi.GetImageValidationData()
	if err != nil {
		return nil, err
	}

	return &NUMAResourcesSchedulerReconciler{
		Client:             fakeClient,
		Scheme:             scheme.Scheme,
		SchedulerManifests: schedMf,
		Namespace:          testNamespace,
		TLSSettings: objtls.NewSettings(&tls.Config{
			MinVersion:   tls.VersionTLS13,
			CipherSuites: []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256},
		}),
		ImageValidation: iv,
	}, nil
}

var _ = Describe("Test NUMAResourcesScheduler Reconcile", func() {
	Context("with unexpected NRS CR name", func() {
		It("should reject creating the CR", func() {
			nrs := testobjs.NewNUMAResourcesScheduler("test", getSchedulerTestImage(), testSchedulerName, 9*time.Second)
			err := k8sClient.Create(context.TODO(), nrs)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("the object name must be 'numaresourcesscheduler'."))
		})
	})

	Context("with status conditions updates", func() {
		It("should fix degraded condition on progressing scheduler", func() {
			nrs := testobjs.NewNUMAResourcesScheduler("numaresourcesscheduler", getSchedulerTestImage(), testSchedulerName, 9*time.Second)
			reconciler, err := NewFakeNUMAResourcesSchedulerReconciler(nrs)
			Expect(err).ToNot(HaveOccurred())

			key := client.ObjectKeyFromObject(nrs)
			_, err = reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).To(HaveOccurred())

			Expect(reconciler.Client.Get(context.TODO(), key, nrs)).To(Succeed())
			degradedCondition := getConditionByType(nrs.Status.Conditions, status.ConditionDegraded)
			Expect(degradedCondition.Status).To(Equal(metav1.ConditionTrue))
			Expect(degradedCondition.Reason).To(Equal(status.ReasonInternalError))
			Expect(degradedCondition.Message).To(ContainSubstring("failed to compute scheduler replicas"))

			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "master-node-0",
					Labels: map[string]string{
						"node-role.kubernetes.io/control-plane": "",
					},
				},
			}
			Expect(reconciler.Client.Create(context.TODO(), node)).To(Succeed())
			_, err = reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			Expect(reconciler.Client.Get(context.TODO(), key, nrs)).To(Succeed())

			progressingCondition := getConditionByType(nrs.Status.Conditions, status.ConditionProgressing)
			Expect(progressingCondition.Status).To(Equal(metav1.ConditionTrue), "scheduler not reported Progressing: %v", nrs.Status.Conditions)
			degradedCondition = getConditionByType(nrs.Status.Conditions, status.ConditionDegraded)
			Expect(degradedCondition.Status).To(Equal(metav1.ConditionFalse), "scheduler reported as Degraded: %v", degradedCondition)
			Expect(degradedCondition.Reason).To(Equal(status.ConditionDegraded))
			Expect(degradedCondition.Message).To(BeEmpty())
		})

		When("scheduler image validation is enabled - default case", func() {
			It("should degrade status when image is not pinned by SHA256 digest", func(ctx context.Context) {
				image := "some/url:v4.22.0"
				nrs := testobjs.NewNUMAResourcesScheduler("numaresourcesscheduler", image, testSchedulerName, 9*time.Second)
				initObjects := []runtime.Object{nrs}
				initObjects = append(initObjects, fakeNodes(3, 3)...)
				reconciler, err := NewFakeNUMAResourcesSchedulerReconciler(initObjects...)
				Expect(err).ToNot(HaveOccurred())
				reconciler.ImageValidation.Preferred = getSchedulerTestImage()
				key := client.ObjectKeyFromObject(nrs)
				_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).ToNot(HaveOccurred())

				Expect(reconciler.Client.Get(ctx, key, nrs)).To(Succeed())
				Expect(nrs.Spec.SchedulerImage).To(Equal(image))
				Expect(nrs.Status.PreferredSchedulerImage).To(Equal(reconciler.ImageValidation.Preferred))
				deployments := &appsv1.DeploymentList{}
				Expect(reconciler.Client.List(ctx, deployments)).To(Succeed())
				Expect(deployments.Items).To(BeEmpty())
				degradedCondition := getConditionByType(nrs.Status.Conditions, status.ConditionDegraded)
				Expect(degradedCondition.Status).To(Equal(metav1.ConditionTrue))
				Expect(degradedCondition.Reason).To(Equal(status.ReasonInvalidSchedulerImage))
				Expect(degradedCondition.Message).To(ContainSubstring("image %q must be referenced by digest, not by tag", image))
			})

			It("should degrade status when image is pinned by untrusted SHA256 digest", func(ctx context.Context) {
				image := "some/url@sha256:0000000000000000000000000000000000000000000000000000000000000000"
				nrs := testobjs.NewNUMAResourcesScheduler("numaresourcesscheduler", image, testSchedulerName, 9*time.Second)
				initObjects := []runtime.Object{nrs}
				initObjects = append(initObjects, fakeNodes(3, 3)...)
				reconciler, err := NewFakeNUMAResourcesSchedulerReconciler(initObjects...)
				Expect(err).ToNot(HaveOccurred())
				reconciler.ImageValidation.Preferred = getSchedulerTestImage()
				key := client.ObjectKeyFromObject(nrs)
				_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).ToNot(HaveOccurred())

				Expect(reconciler.Client.Get(ctx, key, nrs)).To(Succeed())
				Expect(nrs.Spec.SchedulerImage).To(Equal(image))
				Expect(nrs.Status.PreferredSchedulerImage).To(Equal(reconciler.ImageValidation.Preferred))
				deployments := &appsv1.DeploymentList{}
				Expect(reconciler.Client.List(ctx, deployments)).To(Succeed())
				Expect(deployments.Items).To(BeEmpty())
				degradedCondition := getConditionByType(nrs.Status.Conditions, status.ConditionDegraded)
				Expect(degradedCondition.Status).To(Equal(metav1.ConditionTrue))
				Expect(degradedCondition.Reason).To(Equal(status.ReasonInvalidSchedulerImage))
				Expect(degradedCondition.Message).To(ContainSubstring("is not in the trusted list"))
			})
		})

		When("scheduler image validation is OFF", func() {
			It("should NOT degrade status when image digest is not found among trusted digests", func(ctx context.Context) {
				testSHA := "sha256:0000000000000000000000000000000000000000000000000000000000000000"
				nrs := testobjs.NewNUMAResourcesScheduler("numaresourcesscheduler", "some/url@"+testSHA, testSchedulerName, 9*time.Second)
				initObjects := []runtime.Object{nrs}
				initObjects = append(initObjects, fakeNodes(3, 3)...)
				reconciler, err := NewFakeNUMAResourcesSchedulerReconciler(initObjects...)
				Expect(err).ToNot(HaveOccurred())

				reconciler.ImageValidation.Enabled = false

				key := client.ObjectKeyFromObject(nrs)
				_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).ToNot(HaveOccurred())

				Expect(reconciler.Client.Get(ctx, key, nrs)).To(Succeed())
				degradedCondition := getConditionByType(nrs.Status.Conditions, status.ConditionDegraded)
				Expect(degradedCondition.Status).To(Equal(metav1.ConditionFalse))
			})
		})
	})

	DescribeTable("should leave an empty image unchanged when no related image is available", func(ctx context.Context, validationEnabled bool) {
		nrs := testobjs.NewNUMAResourcesScheduler("numaresourcesscheduler", "", testSchedulerName, 9*time.Second)
		initObjects := append([]runtime.Object{nrs}, fakeNodes(3, 3)...)
		reconciler, err := NewFakeNUMAResourcesSchedulerReconciler(initObjects...)
		Expect(err).ToNot(HaveOccurred())
		reconciler.ImageValidation.Enabled = validationEnabled
		reconciler.ImageValidation.Preferred = ""

		key := client.ObjectKeyFromObject(nrs)
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).ToNot(HaveOccurred())
		Expect(reconciler.Client.Get(ctx, key, nrs)).To(Succeed())
		Expect(nrs.Spec.SchedulerImage).To(BeEmpty())
		Expect(nrs.Status.PreferredSchedulerImage).To(BeEmpty())
		degradedCondition := getConditionByType(nrs.Status.Conditions, status.ConditionDegraded)
		if validationEnabled {
			Expect(degradedCondition.Status).To(Equal(metav1.ConditionTrue))
			Expect(degradedCondition.Reason).To(Equal(status.ReasonInvalidSchedulerImage))
			Expect(degradedCondition.Message).To(ContainSubstring("must be referenced by digest, not by tag"))
		} else {
			Expect(degradedCondition.Status).To(Equal(metav1.ConditionFalse))
		}
	},
		Entry("with validation enabled", true),
		Entry("with validation disabled", false),
	)

	DescribeTable("should report the operator preference even when that image is invalid", func(ctx context.Context, preferred string, explicitImage bool) {
		image := ""
		if explicitImage {
			image = getSchedulerTestImage()
		}
		nrs := testobjs.NewNUMAResourcesScheduler("numaresourcesscheduler", image, testSchedulerName, 9*time.Second)
		initObjects := append([]runtime.Object{nrs}, fakeNodes(3, 3)...)
		reconciler, err := NewFakeNUMAResourcesSchedulerReconciler(initObjects...)
		Expect(err).ToNot(HaveOccurred())
		reconciler.ImageValidation.Preferred = preferred
		reconciler.ImageValidation.Enabled = true

		key := client.ObjectKeyFromObject(nrs)
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).ToNot(HaveOccurred())
		Expect(reconciler.Client.Get(ctx, key, nrs)).To(Succeed())
		Expect(nrs.Status.PreferredSchedulerImage).To(Equal(preferred))
		Expect(nrs.Spec.SchedulerImage).To(Equal(image))
		degraded := getConditionByType(nrs.Status.Conditions, status.ConditionDegraded)
		if explicitImage {
			Expect(degraded.Status).To(Equal(metav1.ConditionFalse))
		} else {
			Expect(degraded.Status).To(Equal(metav1.ConditionTrue))
			Expect(degraded.Reason).To(Equal(status.ReasonInvalidSchedulerImage))
		}
	},
		Entry("tagged default", "registry.example.com/scheduler:latest", false),
		Entry("untrusted default", "registry.example.com/scheduler@sha256:0000000000000000000000000000000000000000000000000000000000000000", false),
		Entry("tagged preference with explicit image", "registry.example.com/scheduler:latest", true),
		Entry("untrusted preference with explicit image", "registry.example.com/scheduler@sha256:0000000000000000000000000000000000000000000000000000000000000000", true),
	)

	DescribeTable("should always report the preferred image while honoring an explicit image", func(ctx context.Context, validationEnabled bool) {
		const preferredDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		nrs := testobjs.NewNUMAResourcesScheduler("numaresourcesscheduler", "", testSchedulerName, 9*time.Second)
		initObjects := []runtime.Object{nrs}
		initObjects = append(initObjects, fakeNodes(3, 3)...)
		reconciler, err := NewFakeNUMAResourcesSchedulerReconciler(initObjects...)
		Expect(err).ToNot(HaveOccurred())
		reconciler.ImageValidation.Preferred = "registry.example.com/scheduler@" + preferredDigest
		reconciler.ImageValidation.Digests.Insert(preferredDigest)
		reconciler.ImageValidation.Enabled = validationEnabled

		key := client.ObjectKeyFromObject(nrs)
		deploymentKey := client.ObjectKey{Namespace: testNamespace, Name: "secondary-scheduler"}
		deployment := &appsv1.Deployment{}
		preferredImage := reconciler.ImageValidation.Preferred
		for i := 0; i < 2; i++ {
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())
			Expect(reconciler.Client.Get(ctx, key, nrs)).To(Succeed())
			Expect(nrs.Spec.SchedulerImage).To(BeEmpty())
			Expect(nrs.Status.PreferredSchedulerImage).To(Equal(preferredImage))
			Expect(reconciler.Client.Get(ctx, deploymentKey, deployment)).To(Succeed())
			container := depobjupdate.FindContainerByName(deployment.Spec.Template.Spec.Containers, schedupdate.MainContainerName)
			Expect(container).ToNot(BeNil())
			Expect(container.Image).To(Equal(preferredImage))
		}

		explicitImage := getSchedulerTestImage()
		nrs.Spec.SchedulerImage = explicitImage
		Expect(reconciler.Client.Update(ctx, nrs)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).ToNot(HaveOccurred())
		Expect(reconciler.Client.Get(ctx, key, nrs)).To(Succeed())
		Expect(nrs.Status.PreferredSchedulerImage).To(Equal(preferredImage))
		Expect(nrs.Spec.SchedulerImage).To(Equal(explicitImage))
		Expect(reconciler.Client.Get(ctx, deploymentKey, deployment)).To(Succeed())
		container := depobjupdate.FindContainerByName(deployment.Spec.Template.Spec.Containers, schedupdate.MainContainerName)
		Expect(container).ToNot(BeNil())
		Expect(container.Image).To(Equal(explicitImage))
	},
		Entry("with validation enabled", true),
		Entry("with validation disabled", false),
	)

	Context("with correct NRS CR", func() {
		var nrs *nropv1.NUMAResourcesScheduler
		var reconciler *NUMAResourcesSchedulerReconciler
		numOfMasters := 3

		BeforeEach(func() {
			var err error
			nrs = testobjs.NewNUMAResourcesScheduler("numaresourcesscheduler", getSchedulerTestImage(), testSchedulerName, 11*time.Second)
			initObjects := []runtime.Object{nrs}
			initObjects = append(initObjects, fakeNodes(numOfMasters, 3)...)
			reconciler, err = NewFakeNUMAResourcesSchedulerReconciler(initObjects...)
			Expect(err).ToNot(HaveOccurred())
		})

		It("should create all components", func() {
			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			key = client.ObjectKey{
				Name:      "secondary-scheduler",
				Namespace: testNamespace,
			}

			sa := &corev1.ServiceAccount{}
			Expect(reconciler.Client.Get(context.TODO(), key, sa)).ToNot(HaveOccurred())

			key.Name = "topo-aware-scheduler-config"
			cm := &corev1.ConfigMap{}
			Expect(reconciler.Client.Get(context.TODO(), key, cm)).ToNot(HaveOccurred())

			key.Namespace = ""
			key.Name = "topology-aware-scheduler"
			cr := &rbacv1.ClusterRole{}
			Expect(reconciler.Client.Get(context.TODO(), key, cr)).ToNot(HaveOccurred())

			crb := &rbacv1.ClusterRoleBinding{}
			Expect(reconciler.Client.Get(context.TODO(), key, crb)).ToNot(HaveOccurred())

			key.Namespace = testNamespace
			key.Name = "secondary-scheduler"
			dp := &appsv1.Deployment{}
			Expect(reconciler.Client.Get(context.TODO(), key, dp)).ToNot(HaveOccurred())
		})

		It("should have the correct schedulerName", func() {
			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			key = client.ObjectKey{
				Namespace: testNamespace,
				Name:      "topo-aware-scheduler-config",
			}

			cm := &corev1.ConfigMap{}
			Expect(reconciler.Client.Get(context.TODO(), key, cm)).ToNot(HaveOccurred())

			name, found := sched.SchedulerNameFromObject(cm)
			Expect(found).To(BeTrue())
			Expect(name).To(BeEquivalentTo(testSchedulerName), "found scheduler %q expected %q", name, testSchedulerName)
		})

		It("should expose the resync period in status", func() {
			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			Expect(reconciler.Client.Get(context.TODO(), key, nrs)).ToNot(HaveOccurred())
			Expect(nrs.Status.CacheResyncPeriod).ToNot(BeNil())
			Expect(*nrs.Status.CacheResyncPeriod).To(Equal(*nrs.Spec.CacheResyncPeriod))
		})

		It("should expose relatedObjects in status", func() {
			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			Expect(reconciler.Client.Get(context.TODO(), key, nrs)).ToNot(HaveOccurred())

			expected := []configv1.ObjectReference{
				{
					Resource: "namespaces",
					Name:     reconciler.Namespace,
				},
				{
					Group:     "apps",
					Resource:  "deployments",
					Namespace: nrs.Status.Deployment.Namespace,
					Name:      nrs.Status.Deployment.Name,
				},
			}

			Expect(nrs.Status.RelatedObjects).ToNot(BeEmpty())
			Expect(nrs.Status.RelatedObjects).To(HaveLen(len(expected)))
			Expect(nrs.Status.RelatedObjects).To(ContainElements(expected))
		})

		It("should update the resync period in status", func() {
			resyncPeriod := 7 * time.Second
			nrs := nrs.DeepCopy()
			nrs.Spec.CacheResyncPeriod = &metav1.Duration{
				Duration: resyncPeriod,
			}

			Eventually(func() bool {
				if err := reconciler.Client.Update(context.TODO(), nrs); err != nil {
					klog.Warningf("failed to update the scheduler object; err: %v", err)
					return false
				}
				return true
			}, 30*time.Second, 5*time.Second).Should(BeTrue())

			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			Expect(reconciler.Client.Get(context.TODO(), key, nrs)).ToNot(HaveOccurred())
			Expect(nrs.Status.CacheResyncPeriod).ToNot(BeNil())
			Expect(nrs.Status.CacheResyncPeriod.Seconds()).To(Equal(resyncPeriod.Seconds()))
		})

		Context("should reflect DedicatedInformerActive in status conditions", func() {
			It("with default values", func() {
				key := client.ObjectKeyFromObject(nrs)
				_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
				Expect(err).ToNot(HaveOccurred())

				Expect(reconciler.Client.Get(context.TODO(), key, nrs)).To(Succeed())

				c := getConditionByType(nrs.Status.Conditions, status.ConditionDedicatedInformerActive)

				Expect(c).ToNot(BeNil())
				Expect(c.Status).To(Equal(metav1.ConditionTrue))
			})

			It("with updated values - explicitly configured to Dedicated", func() {
				nrs := nrs.DeepCopy()
				nrs.Spec.SchedulerInformer = ptr.To(nropv1.SchedulerInformerDedicated)

				Eventually(func() bool {
					if err := reconciler.Client.Update(context.TODO(), nrs); err != nil {
						klog.Warningf("failed to update the scheduler object; err: %v", err)
						return false
					}
					return true
				}, 30*time.Second, 5*time.Second).Should(BeTrue())

				key := client.ObjectKeyFromObject(nrs)
				_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
				Expect(err).ToNot(HaveOccurred())
				Expect(reconciler.Client.Get(context.TODO(), key, nrs)).To(Succeed())

				c := getConditionByType(nrs.Status.Conditions, status.ConditionDedicatedInformerActive)

				Expect(c).ToNot(BeNil())
				Expect(c.Status).To(Equal(metav1.ConditionTrue))
			})

			It("with updated values - explicitly configured to Shared", func() {
				nrs := nrs.DeepCopy()
				nrs.Spec.SchedulerInformer = ptr.To(nropv1.SchedulerInformerShared)

				Eventually(func() bool {
					if err := reconciler.Client.Update(context.TODO(), nrs); err != nil {
						klog.Warningf("failed to update the scheduler object; err: %v", err)
						return false
					}
					return true
				}, 30*time.Second, 5*time.Second).Should(BeTrue())

				key := client.ObjectKeyFromObject(nrs)
				_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
				Expect(err).ToNot(HaveOccurred())
				Expect(reconciler.Client.Get(context.TODO(), key, nrs)).To(Succeed())

				c := getConditionByType(nrs.Status.Conditions, status.ConditionDedicatedInformerActive)

				Expect(c).ToNot(BeNil())
				Expect(c.Status).To(Equal(metav1.ConditionFalse))
			})
		})

		It("should have the correct priority class", func() {
			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			key = client.ObjectKey{
				Name:      "secondary-scheduler",
				Namespace: testNamespace,
			}

			dp := &appsv1.Deployment{}
			Expect(reconciler.Client.Get(context.TODO(), key, dp)).ToNot(HaveOccurred())

			Expect(dp.Spec.Template.Spec.PriorityClassName).To(BeEquivalentTo(nrosched.SchedulerPriorityClassName))
		})

		It("should have a config hash annotation under deployment", func() {
			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			key = client.ObjectKey{
				Namespace: testNamespace,
				Name:      "secondary-scheduler",
			}
			dp := &appsv1.Deployment{}
			Expect(reconciler.Client.Get(context.TODO(), key, dp)).ToNot(HaveOccurred())
			Expect(err).ToNot(HaveOccurred())

			val, ok := dp.Spec.Template.Annotations[hash.ConfigMapAnnotation]
			Expect(ok).To(BeTrue())
			Expect(val).ToNot(BeEmpty())
		})

		It("should set the TopologySpreadConstraints in the deployment by default", func(ctx context.Context) {
			nrsKey := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nrsKey})
			Expect(err).ToNot(HaveOccurred())

			Expect(reconciler.Client.Get(ctx, nrsKey, nrs)).To(Succeed())
			dpKey := client.ObjectKey{Namespace: nrs.Status.Deployment.Namespace, Name: nrs.Status.Deployment.Name}
			dp := &appsv1.Deployment{}
			Expect(reconciler.Client.Get(ctx, dpKey, dp)).To(Succeed())
			Expect(dp.Spec.Template.Spec.TopologySpreadConstraints).To(HaveLen(1))

			expectedConstraint := corev1.TopologySpreadConstraint{
				MaxSkew:           1,
				TopologyKey:       "kubernetes.io/hostname",
				WhenUnsatisfiable: corev1.DoNotSchedule,
				MatchLabelKeys:    []string{"pod-template-hash"},
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: dp.Spec.Template.Labels,
				},
			}
			Expect(dp.Spec.Template.Spec.TopologySpreadConstraints[0]).To(Equal(expectedConstraint))
		})

		It("should react to owned objects changes", func() {
			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			key = client.ObjectKey{
				Name:      "topo-aware-scheduler-config",
				Namespace: testNamespace,
			}

			cm := &corev1.ConfigMap{}
			Expect(reconciler.Client.Get(context.TODO(), key, cm)).ToNot(HaveOccurred())

			key.Name = "secondary-scheduler"
			dp := &appsv1.Deployment{}
			Expect(reconciler.Client.Get(context.TODO(), key, dp)).ToNot(HaveOccurred())

			initialCM := cm.DeepCopy()
			cm.Data["somekey"] = "somevalue"

			initialDP := dp.DeepCopy()
			dp.Spec.Template.Spec.Hostname = "newname"
			c := corev1.Container{Name: "newcontainer"}
			dp.Spec.Template.Spec.Containers = append(dp.Spec.Template.Spec.Containers, c)

			Eventually(func() bool {
				if err = reconciler.Client.Update(context.TODO(), cm); err != nil {
					klog.Warningf("failed to update MachineConfig %s; err: %v", cm.Name, err)
					return false
				}
				return true
			}, 30*time.Second, 5*time.Second).Should(BeTrue())

			Eventually(func() bool {
				if err = reconciler.Client.Update(context.TODO(), dp); err != nil {
					klog.Warningf("failed to update DaemonSet %s/%s; err: %v", dp.Namespace, dp.Name, err)
					return false
				}
				return true
			}, 30*time.Second, 5*time.Second).Should(BeTrue())

			key = client.ObjectKeyFromObject(nrs)
			_, err = reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			key = client.ObjectKeyFromObject(cm)
			err = reconciler.Client.Get(context.TODO(), key, cm)
			Expect(err).ToNot(HaveOccurred())

			conf := pop(cm.Data, sched.SchedulerConfigFileName)
			initialConf := pop(initialCM.Data, sched.SchedulerConfigFileName)
			Expect(cm.Data).To(Equal(initialCM.Data))

			delta, err := diffYAML(initialConf, conf)
			Expect(err).ToNot(HaveOccurred())
			Expect(delta).To(BeEmpty())

			key = client.ObjectKeyFromObject(dp)
			err = reconciler.Client.Get(context.TODO(), key, dp)
			Expect(err).ToNot(HaveOccurred())
			Expect(dp.Spec.Template.Spec).To(Equal(initialDP.Spec.Template.Spec))
		})

		It("should allow to disable the resync period in the configmap", func() {
			resyncPeriod := 0 * time.Second
			nrs := nrs.DeepCopy()
			nrs.Spec.CacheResyncPeriod = &metav1.Duration{
				Duration: resyncPeriod,
			}

			Eventually(func() bool {
				if err := reconciler.Client.Update(context.TODO(), nrs); err != nil {
					klog.Warningf("failed to update the scheduler object; err: %v", err)
					return false
				}
				return true
			}, 30*time.Second, 5*time.Second).Should(BeTrue())

			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			key = client.ObjectKey{
				Name:      "topo-aware-scheduler-config",
				Namespace: testNamespace,
			}

			cm := &corev1.ConfigMap{}
			Expect(reconciler.Client.Get(context.TODO(), key, cm)).ToNot(HaveOccurred())
			conf := pop(cm.Data, sched.SchedulerConfigFileName)

			Expect(conf).ToNot(ContainSubstring("cacheResyncPeriodSeconds"))
		})

		It("should expose the KNI customization environment variables in the deployment", func() {
			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			key = client.ObjectKey{
				Name:      "secondary-scheduler",
				Namespace: testNamespace,
			}

			dp := &appsv1.Deployment{}
			Expect(reconciler.Client.Get(context.TODO(), key, dp)).ToNot(HaveOccurred())

			cnt := depobjupdate.FindContainerByName(dp.Spec.Template.Spec.Containers, schedupdate.MainContainerName)
			Expect(cnt).ToNot(BeNil(), "cannot find container %q in deployment", schedupdate.MainContainerName)

			// ordering doesn't matter
			for _, ev := range []corev1.EnvVar{
				{
					Name:  envvar.PFPStatusDump,
					Value: envvar.PFPStatusDirDefault,
				},
			} {
				gotEv := envvar.FindByName(cnt.Env, ev.Name)
				Expect(gotEv).ToNot(BeNil(), "missing environment variable %q in %q", ev.Name, cnt.Name)
				Expect(gotEv.Value).To(Equal(ev.Value), "unexpected value %q (wants %q) for variable %q in %q", gotEv.Value, ev.Value, ev.Name, cnt.Name)
			}
		})

		It("should allow to disable the KNI customization environment variables in the deployment", func() {
			debugDisabled := nropv1.CacheResyncDebugDisabled
			informerShared := nropv1.SchedulerInformerShared
			nrs := nrs.DeepCopy()
			nrs.Spec.CacheResyncDebug = &debugDisabled
			nrs.Spec.SchedulerInformer = &informerShared

			Eventually(func() bool {
				if err := reconciler.Client.Update(context.TODO(), nrs); err != nil {
					klog.Warningf("failed to update the scheduler object; err: %v", err)
					return false
				}
				return true
			}, 30*time.Second, 5*time.Second).Should(BeTrue())

			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			key = client.ObjectKey{
				Name:      "secondary-scheduler",
				Namespace: testNamespace,
			}

			dp := &appsv1.Deployment{}
			Expect(reconciler.Client.Get(context.TODO(), key, dp)).ToNot(HaveOccurred())

			cnt := depobjupdate.FindContainerByName(dp.Spec.Template.Spec.Containers, schedupdate.MainContainerName)
			Expect(cnt).ToNot(BeNil(), "cannot find container %q in deployment", schedupdate.MainContainerName)

			// ordering doesn't matter
			for _, ev := range []corev1.EnvVar{
				{
					Name: envvar.PFPStatusDump,
				},
			} {
				gotEv := envvar.FindByName(cnt.Env, ev.Name)
				Expect(gotEv).To(BeNil(), "unexpected environment variable %q in %q", ev.Name, cnt.Name)
			}
		})

		It("should have scheduler CacheResyncDebug by default as DumpJSONFile", func() {
			expectedEnvVar := corev1.EnvVar{
				Name:  envvar.PFPStatusDump,
				Value: envvar.PFPStatusDirDefault,
			}
			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			dp := &appsv1.Deployment{}
			Expect(reconciler.Client.Get(context.TODO(), client.ObjectKey{Namespace: testNamespace, Name: "secondary-scheduler"}, dp)).To(Succeed())

			gotEv := envvar.FindByName(dp.Spec.Template.Spec.Containers[0].Env, expectedEnvVar.Name)
			Expect(gotEv).To(HaveValue(Equal(expectedEnvVar)))
		})

		It("should be able to modify scheduler CacheResyncDebug explicitly to DumpJSONFile after Disabled value", func() {
			nrs := nrs.DeepCopy()

			debugDisabled := nropv1.CacheResyncDebugDisabled
			nrs.Spec.CacheResyncDebug = &debugDisabled
			Eventually(reconciler.Client.Update).WithArguments(context.TODO(), nrs).WithPolling(30 * time.Second).WithTimeout(5 * time.Minute).Should(Succeed())

			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			// no need to double verify Disabled is configured
			Expect(reconciler.Client.Get(context.TODO(), key, nrs)).To(Succeed())

			dumpJSONFile := nropv1.CacheResyncDebugDumpJSONFile
			expectedEnvVar := corev1.EnvVar{
				Name:  envvar.PFPStatusDump,
				Value: envvar.PFPStatusDirDefault,
			}

			nrs.Spec.CacheResyncDebug = &dumpJSONFile
			Eventually(reconciler.Client.Update).WithArguments(context.TODO(), nrs).WithPolling(30 * time.Second).WithTimeout(5 * time.Minute).Should(Succeed())

			key = client.ObjectKeyFromObject(nrs)
			_, err = reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			Expect(reconciler.Client.Get(context.TODO(), key, nrs)).To(Succeed())

			dp := &appsv1.Deployment{}
			Expect(reconciler.Client.Get(context.TODO(), client.ObjectKey{Namespace: testNamespace, Name: "secondary-scheduler"}, dp)).To(Succeed())

			Expect(*nrs.Spec.CacheResyncDebug).To(Equal(dumpJSONFile))

			gotEv := envvar.FindByName(dp.Spec.Template.Spec.Containers[0].Env, expectedEnvVar.Name)
			Expect(gotEv).To(HaveValue(Equal(expectedEnvVar)))
		})

		It("should configure by default the relaxed resync detection mode in configmap", func() {
			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			expectCacheParams(reconciler.Client, schedconfig.CacheResyncAutodetect, schedconfig.ForeignPodsDetectOnlyExclusiveResources, schedconfig.CacheInformerDedicated)
		})

		It("should allow to set aggressive resync detection mode in configmap", func() {
			key := client.ObjectKeyFromObject(nrs)
			nrsUpdated := &nropv1.NUMAResourcesScheduler{}
			Expect(reconciler.Client.Get(context.TODO(), key, nrsUpdated)).To(Succeed())

			resyncDetect := nropv1.CacheResyncDetectionAggressive
			nrsUpdated.Spec.CacheResyncDetection = &resyncDetect
			Expect(reconciler.Client.Update(context.TODO(), nrsUpdated)).To(Succeed())

			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			expectCacheParams(reconciler.Client, schedconfig.CacheResyncAutodetect, schedconfig.ForeignPodsDetectAll, schedconfig.CacheInformerDedicated)
		})

		It("should configure by default the informerMode to be Dedicated", func() {
			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())
			expectCacheParams(reconciler.Client, schedconfig.CacheResyncAutodetect, schedconfig.CacheResyncOnlyExclusiveResources, schedconfig.CacheInformerDedicated)
		})

		It("should allow to change the informerMode to Shared", func() {
			nrs := nrs.DeepCopy()
			informerMode := nropv1.SchedulerInformerShared
			nrs.Spec.SchedulerInformer = &informerMode
			Eventually(func() bool {
				if err := reconciler.Client.Update(context.TODO(), nrs); err != nil {
					klog.Warningf("failed to update the scheduler object; err: %v", err)
					return false
				}
				return true
			}, 30*time.Second, 5*time.Second).Should(BeTrue())

			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			expectCacheParams(reconciler.Client, schedconfig.CacheResyncAutodetect, schedconfig.CacheResyncOnlyExclusiveResources, schedconfig.CacheInformerShared)
		})

		It("should allow to change the informerMode to Dedicated", func() {
			nrs := nrs.DeepCopy()
			informerMode := nropv1.SchedulerInformerDedicated
			nrs.Spec.SchedulerInformer = &informerMode
			Eventually(func() bool {
				if err := reconciler.Client.Update(context.TODO(), nrs); err != nil {
					klog.Warningf("failed to update the scheduler object; err: %v", err)
					return false
				}
				return true
			}, 30*time.Second, 5*time.Second).Should(BeTrue())

			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			expectCacheParams(reconciler.Client, schedconfig.CacheResyncAutodetect, schedconfig.CacheResyncOnlyExclusiveResources, schedconfig.CacheInformerDedicated)
		})

		It("should configure by default the ScoringStrategy to be LeastAllocated", func() {
			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())
			var resources []schedconfig.ResourceSpecParams
			expectScoringStrategyParams(reconciler.Client, schedconfig.ScoringStrategyLeastAllocated, resources)

		})

		It("should not configure preemptionMode when unset", func(ctx context.Context) {
			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			cm := schedulerConfigMap(ctx, reconciler.Client)
			Expect(cm).To(HaveSchedulerPreemptionMode(""))
		})

		It("should allow to change preemptionMode from Enabled to Disabled explicitly", func(ctx context.Context) {
			key := client.ObjectKeyFromObject(nrs)
			nrs := nrs.DeepCopy()
			nrs.Spec.PreemptionMode = ptr.To(nropv1.PreemptionEnabled)
			Eventually(func(g Gomega) {
				g.Expect(reconciler.Client.Update(ctx, nrs)).To(Succeed())
			}).WithTimeout(30 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())
			Expect(schedulerConfigMap(ctx, reconciler.Client)).To(HaveSchedulerPreemptionMode(string(nropv1.PreemptionEnabled)))

			Expect(reconciler.Client.Get(ctx, key, nrs)).To(Succeed())
			nrs.Spec.PreemptionMode = ptr.To(nropv1.PreemptionDisabled)
			Eventually(func(g Gomega) {
				g.Expect(reconciler.Client.Update(ctx, nrs)).To(Succeed())
			}).WithTimeout(30 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())
			Expect(schedulerConfigMap(ctx, reconciler.Client)).To(HaveSchedulerPreemptionMode(""))
		})

		It("should allow to change preemptionMode from Disabled to Enabled explicitly", func(ctx context.Context) {
			key := client.ObjectKeyFromObject(nrs)

			nrs := nrs.DeepCopy()
			nrs.Spec.PreemptionMode = ptr.To(nropv1.PreemptionDisabled)
			Eventually(func(g Gomega) {
				g.Expect(reconciler.Client.Update(ctx, nrs)).To(Succeed())
			}).WithTimeout(30 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())
			Expect(schedulerConfigMap(ctx, reconciler.Client)).To(HaveSchedulerPreemptionMode(""))

			Expect(reconciler.Client.Get(ctx, key, nrs)).To(Succeed())

			nrs.Spec.PreemptionMode = ptr.To(nropv1.PreemptionEnabled)
			Eventually(func(g Gomega) {
				g.Expect(reconciler.Client.Update(ctx, nrs)).To(Succeed())
			}).WithTimeout(30 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())
			Expect(schedulerConfigMap(ctx, reconciler.Client)).To(HaveSchedulerPreemptionMode(string(nropv1.PreemptionEnabled)))
		})

		It("should allow to change preemptionMode from Enabled to unset (clear the value)", func(ctx context.Context) {
			key := client.ObjectKeyFromObject(nrs)

			nrs := nrs.DeepCopy()
			nrs.Spec.PreemptionMode = ptr.To(nropv1.PreemptionEnabled)
			Eventually(func(g Gomega) {
				g.Expect(reconciler.Client.Update(ctx, nrs)).To(Succeed())
			}).WithTimeout(30 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())
			Expect(schedulerConfigMap(ctx, reconciler.Client)).To(HaveSchedulerPreemptionMode(string(nropv1.PreemptionEnabled)))

			Expect(reconciler.Client.Get(ctx, key, nrs)).To(Succeed())
			nrs.Spec.PreemptionMode = nil
			Eventually(func(g Gomega) {
				g.Expect(reconciler.Client.Update(ctx, nrs)).To(Succeed())
			}).WithTimeout(30 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())
			Expect(schedulerConfigMap(ctx, reconciler.Client)).To(HaveSchedulerPreemptionMode(""))
		})

		It("should allow to change the ScoringStrategy resources", func() {
			nrs := nrs.DeepCopy()
			nrs.Spec.ScoringStrategy = &nropv1.ScoringStrategyParams{}
			ResourceSpecParams := []nropv1.ResourceSpecParams{{Name: "cpu", Weight: 10}, {Name: "memory", Weight: 5}}
			nrs.Spec.ScoringStrategy.Resources = ResourceSpecParams
			Eventually(func() bool {
				if err := reconciler.Client.Update(context.TODO(), nrs); err != nil {
					klog.Warningf("failed to update the scheduler object; err: %v", err)
					return false
				}
				return true
			}, 30*time.Second, 5*time.Second).Should(BeTrue())

			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())
			resources := []schedconfig.ResourceSpecParams{{Name: "cpu", Weight: 10}, {Name: "memory", Weight: 5}}
			expectScoringStrategyParams(reconciler.Client, schedconfig.ScoringStrategyLeastAllocated, resources)
		})

		It("should allow to change the ScoringStrategy to BalancedAllocation", func() {
			nrs := nrs.DeepCopy()
			nrs.Spec.ScoringStrategy = &nropv1.ScoringStrategyParams{}
			nrs.Spec.ScoringStrategy.Type = nropv1.BalancedAllocation
			Eventually(func() bool {
				if err := reconciler.Client.Update(context.TODO(), nrs); err != nil {
					klog.Warningf("failed to update the scheduler object; err: %v", err)
					return false
				}
				return true
			}, 30*time.Second, 5*time.Second).Should(BeTrue())

			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())
			var resources []schedconfig.ResourceSpecParams
			expectScoringStrategyParams(reconciler.Client, schedconfig.ScoringStrategyBalancedAllocation, resources)
		})

		It("should allow to change the ScoringStrategy to MostAllocated", func() {
			nrs := nrs.DeepCopy()
			nrs.Spec.ScoringStrategy = &nropv1.ScoringStrategyParams{}
			nrs.Spec.ScoringStrategy.Type = nropv1.MostAllocated
			Eventually(func() bool {
				if err := reconciler.Client.Update(context.TODO(), nrs); err != nil {
					klog.Warningf("failed to update the scheduler object; err: %v", err)
					return false
				}
				return true
			}, 30*time.Second, 5*time.Second).Should(BeTrue())

			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())
			var resources []schedconfig.ResourceSpecParams
			expectScoringStrategyParams(reconciler.Client, schedconfig.ScoringStrategyMostAllocated, resources)
		})

		It("should allow to change the ScoringStrategy to BalancedAllocation with resources", func() {
			nrs := nrs.DeepCopy()
			nrs.Spec.ScoringStrategy = &nropv1.ScoringStrategyParams{}
			nrs.Spec.ScoringStrategy.Type = nropv1.BalancedAllocation
			ResourceSpecParams := []nropv1.ResourceSpecParams{{Name: "cpu", Weight: 10}, {Name: "memory", Weight: 5}}
			nrs.Spec.ScoringStrategy.Resources = ResourceSpecParams
			Eventually(func() bool {
				if err := reconciler.Client.Update(context.TODO(), nrs); err != nil {
					klog.Warningf("failed to update the scheduler object; err: %v", err)
					return false
				}
				return true
			}, 30*time.Second, 5*time.Second).Should(BeTrue())

			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())
			resources := []schedconfig.ResourceSpecParams{{Name: "cpu", Weight: 10}, {Name: "memory", Weight: 5}}
			expectScoringStrategyParams(reconciler.Client, schedconfig.ScoringStrategyBalancedAllocation, resources)
		})

		It("should allow to change the ScoringStrategy to MostAllocated with resources", func() {
			nrs := nrs.DeepCopy()
			nrs.Spec.ScoringStrategy = &nropv1.ScoringStrategyParams{}
			nrs.Spec.ScoringStrategy.Type = nropv1.MostAllocated
			ResourceSpecParams := []nropv1.ResourceSpecParams{{Name: "cpu", Weight: 10}, {Name: "memory", Weight: 5}}
			nrs.Spec.ScoringStrategy.Resources = ResourceSpecParams
			Eventually(func() bool {
				if err := reconciler.Client.Update(context.TODO(), nrs); err != nil {
					klog.Warningf("failed to update the scheduler object; err: %v", err)
					return false
				}
				return true
			}, 30*time.Second, 5*time.Second).Should(BeTrue())

			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())
			resources := []schedconfig.ResourceSpecParams{{Name: "cpu", Weight: 10}, {Name: "memory", Weight: 5}}
			expectScoringStrategyParams(reconciler.Client, schedconfig.ScoringStrategyMostAllocated, resources)
		})

		It("should set the leader election resource parameters by default", func() {
			nrs := nrs.DeepCopy()
			nrs.Spec.Replicas = ptr.To(int32(1))
			Eventually(reconciler.Client.Update).WithArguments(context.TODO(), nrs).WithPolling(30 * time.Second).WithTimeout(5 * time.Minute).Should(Succeed())

			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(nrs)})
			Expect(err).ToNot(HaveOccurred())
			expectLeaderElectParams(reconciler.Client, false, testNamespace, nrosched.LeaderElectionResourceName)
		})

		It("should set the leader election resource parameters to true default", func() {
			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())
			expectLeaderElectParams(reconciler.Client, true, testNamespace, nrosched.LeaderElectionResourceName)
		})

		DescribeTable("should set the leader election resource parameters depending on replica count", func(replicas int32, expectedEnabled bool) {
			nrs := nrs.DeepCopy()
			nrs.Spec.Replicas = &replicas
			Eventually(reconciler.Client.Update).WithArguments(context.TODO(), nrs).WithPolling(30 * time.Second).WithTimeout(5 * time.Minute).Should(Succeed())

			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())
			expectLeaderElectParams(reconciler.Client, expectedEnabled, testNamespace, nrosched.LeaderElectionResourceName)
		},
			Entry("replicas=0", int32(0), false),
			Entry("replicas=1", int32(1), false),
			Entry("replicas=3", int32(3), true),
		)

		It("should detect replicas number by default when spec.Replicas is unset", func() {
			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			dp := &appsv1.Deployment{}
			Expect(reconciler.Client.Get(context.TODO(), client.ObjectKey{Namespace: testNamespace, Name: "secondary-scheduler"}, dp)).To(Succeed())
			Expect(*dp.Spec.Replicas).To(Equal(int32(numOfMasters)), "number of replicas is different than number of control-planes nodes; want=%d got=%d", numOfMasters, *dp.Spec.Replicas)
		})
	})

	When("setting the scheduler pod resource requests", func() {
		var nrs *nropv1.NUMAResourcesScheduler
		var reconciler *NUMAResourcesSchedulerReconciler
		numOfMasters := 3

		BeforeEach(func() {
			var err error
			nrs = testobjs.NewNUMAResourcesScheduler("numaresourcesscheduler", getSchedulerTestImage(), testSchedulerName, 11*time.Second)
			initObjects := []runtime.Object{nrs}
			initObjects = append(initObjects, fakeNodes(numOfMasters, 3)...)
			reconciler, err = NewFakeNUMAResourcesSchedulerReconciler(initObjects...)
			Expect(err).ToNot(HaveOccurred())
		})

		It("should set QOS burstable values by default", func(ctx context.Context) {
			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			expectedRR := corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    mustParseResource("150m"),
					corev1.ResourceMemory: mustParseResource("500Mi"),
				},
			}

			dp := &appsv1.Deployment{}
			Expect(reconciler.Client.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "secondary-scheduler"}, dp)).To(Succeed())
			Expect(dp).To(HaveTheSameResourceRequirements(expectedRR))
		})

		It("should set the burstable QOS explicitly", func(ctx context.Context) {
			nrs := nrs.DeepCopy()
			nrs.Annotations = map[string]string{
				annotations.SchedulerQOSRequestAnnotation: "burstable",
			}
			Eventually(reconciler.Client.Update).WithArguments(ctx, nrs).WithPolling(30 * time.Second).WithTimeout(5 * time.Minute).Should(Succeed())

			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			expectedRR := corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    mustParseResource("150m"),
					corev1.ResourceMemory: mustParseResource("500Mi"),
				},
			}

			dp := &appsv1.Deployment{}
			Expect(reconciler.Client.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "secondary-scheduler"}, dp)).To(Succeed())
			Expect(dp).To(HaveTheSameResourceRequirements(expectedRR))
		})

		It("should setting the legacy guaranteed QOS values only if requested", func(ctx context.Context) {
			nrs := nrs.DeepCopy()
			nrs.Annotations = map[string]string{
				annotations.SchedulerQOSRequestAnnotation: annotations.SchedulerQOSRequestGuaranteed,
			}
			Eventually(reconciler.Client.Update).WithArguments(ctx, nrs).WithPolling(30 * time.Second).WithTimeout(5 * time.Minute).Should(Succeed())

			key := client.ObjectKeyFromObject(nrs)
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			expectedRR := corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    mustParseResource("600m"),
					corev1.ResourceMemory: mustParseResource("1200Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    mustParseResource("600m"),
					corev1.ResourceMemory: mustParseResource("1200Mi"),
				},
			}

			dp := &appsv1.Deployment{}
			Expect(reconciler.Client.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "secondary-scheduler"}, dp)).To(Succeed())
			Expect(dp).To(HaveTheSameResourceRequirements(expectedRR))
		})
	})

	Context("with kubelet PodResourcesAPI listing active pods by default", func() {
		var nrs *nropv1.NUMAResourcesScheduler
		var reconciler *NUMAResourcesSchedulerReconciler
		numOfMasters := 3

		When("kubelet fix is enabled", func() {
			fixedVersion, _ := platform.ParseVersion("5.1.0")
			unfixedVersion, _ := platform.ParseVersion("4.19.0")           // can't (and we must not even if we can) rewrite history
			futureFixedVersionZstream, _ := platform.ParseVersion("5.1.1") // we must never regress
			futureFixedVersion, _ := platform.ParseVersion("5.2.0")        // we must never regress

			DescribeTable("should configure by default the informerMode to the expected when field is not set", func(reconcilerPlatInfo platforminfo.PlatformInfo, expectedInformer string) {
				var err error
				nrs = testobjs.NewNUMAResourcesScheduler("numaresourcesscheduler", getSchedulerTestImage(), testSchedulerName, 11*time.Second)
				initObjects := []runtime.Object{nrs}
				initObjects = append(initObjects, fakeNodes(numOfMasters, 3)...)
				reconciler, err = NewFakeNUMAResourcesSchedulerReconciler(initObjects...)
				Expect(err).ToNot(HaveOccurred())

				reconciler.PlatformInfo = reconcilerPlatInfo

				key := client.ObjectKeyFromObject(nrs)
				_, err = reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
				Expect(err).ToNot(HaveOccurred())

				expectCacheParams(reconciler.Client, schedconfig.CacheResyncAutodetect, schedconfig.CacheResyncOnlyExclusiveResources, expectedInformer)

				expectedDedicatedActiveStatus := metav1.ConditionTrue
				if expectedInformer == schedconfig.CacheInformerShared {
					expectedDedicatedActiveStatus = metav1.ConditionFalse
				}

				Expect(reconciler.Client.Get(context.TODO(), key, nrs)).To(Succeed())
				c := getConditionByType(nrs.Status.Conditions, status.ConditionDedicatedInformerActive)

				Expect(c).ToNot(BeNil())
				Expect(c.Status).To(Equal(expectedDedicatedActiveStatus))
			},
				Entry("with fixed Openshift the default informer is Shared", platforminfo.New(platform.OpenShift, fixedVersion), schedconfig.CacheInformerShared),
				Entry("with fixed Hypershift the default informer is Shared", platforminfo.New(platform.HyperShift, fixedVersion), schedconfig.CacheInformerShared),
				Entry("with unfixed platform the default informer is Dedicated (unchanged)", platforminfo.New(platform.OpenShift, unfixedVersion), schedconfig.CacheInformerDedicated),
				Entry("with unfixed platform the default informer is Dedicated (unchanged)", platforminfo.New(platform.HyperShift, unfixedVersion), schedconfig.CacheInformerDedicated),
				Entry("with fixed Openshift the default informer is Shared", platforminfo.New(platform.OpenShift, futureFixedVersion), schedconfig.CacheInformerShared),
				Entry("with fixed Hypershift the default informer is Shared", platforminfo.New(platform.HyperShift, futureFixedVersion), schedconfig.CacheInformerShared),
				Entry("with fixed Openshift the default informer is Shared", platforminfo.New(platform.OpenShift, futureFixedVersionZstream), schedconfig.CacheInformerShared),
				Entry("with fixed Hypershift the default informer is Shared", platforminfo.New(platform.HyperShift, futureFixedVersionZstream), schedconfig.CacheInformerShared),
				Entry("with unknown platform the default informer is Dedicated (unchanged)", platforminfo.PlatformInfo{}, schedconfig.CacheInformerDedicated),
			)

			DescribeTable("should preserve informerMode value if set", func(reconcilerPlatInfo platforminfo.PlatformInfo) {
				var err error
				nrs = testobjs.NewNUMAResourcesScheduler("numaresourcesscheduler", getSchedulerTestImage(), testSchedulerName, 11*time.Second)
				infMode := nropv1.SchedulerInformerDedicated
				nrs.Spec.SchedulerInformer = &infMode
				initObjects := []runtime.Object{nrs}
				initObjects = append(initObjects, fakeNodes(numOfMasters, 3)...)
				reconciler, err = NewFakeNUMAResourcesSchedulerReconciler(initObjects...)
				Expect(err).ToNot(HaveOccurred())

				reconciler.PlatformInfo = reconcilerPlatInfo

				key := client.ObjectKeyFromObject(nrs)
				_, err = reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
				Expect(err).ToNot(HaveOccurred())
				expectCacheParams(reconciler.Client, schedconfig.CacheResyncAutodetect, schedconfig.CacheResyncOnlyExclusiveResources, string(infMode))
			},
				Entry("with Openshift", platforminfo.PlatformInfo{
					Platform: platform.OpenShift,
					Version:  fixedVersion,
				}),
				Entry("with Hypershift", platforminfo.PlatformInfo{
					Platform: platform.HyperShift,
					Version:  fixedVersion,
				}),
				Entry("with unknown platform", platforminfo.PlatformInfo{}))

			DescribeTable("should allow to update the informerMode to be Dedicated after an overridden default", func(reconcilerPlatInfo platforminfo.PlatformInfo) {
				var err error
				nrs = testobjs.NewNUMAResourcesScheduler("numaresourcesscheduler", getSchedulerTestImage(), testSchedulerName, 11*time.Second)
				initObjects := []runtime.Object{nrs}
				initObjects = append(initObjects, fakeNodes(numOfMasters, 3)...)
				reconciler, err = NewFakeNUMAResourcesSchedulerReconciler(initObjects...)
				Expect(err).ToNot(HaveOccurred())

				reconciler.PlatformInfo = reconcilerPlatInfo

				key := client.ObjectKeyFromObject(nrs)
				_, err = reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
				Expect(err).ToNot(HaveOccurred())

				// intentionally skip checking default value

				// should query the object after reconcile because the defaults are overridden
				Expect(reconciler.Client.Get(context.TODO(), key, nrs)).ToNot(HaveOccurred())

				nrsUpdated := nrs.DeepCopy()
				informerMode := nropv1.SchedulerInformerDedicated
				nrsUpdated.Spec.SchedulerInformer = &informerMode
				Eventually(func() bool {
					if err := reconciler.Client.Update(context.TODO(), nrsUpdated); err != nil {
						klog.Warningf("failed to update the scheduler object; err: %v", err)
						return false
					}
					return true
				}, 30*time.Second, 5*time.Second).Should(BeTrue())

				_, err = reconciler.Reconcile(context.TODO(), reconcile.Request{NamespacedName: key})
				Expect(err).ToNot(HaveOccurred())

				expectCacheParams(reconciler.Client, schedconfig.CacheResyncAutodetect, schedconfig.CacheResyncOnlyExclusiveResources, string(informerMode))
			},
				Entry("with Openshift", platforminfo.PlatformInfo{
					Platform: platform.OpenShift,
					Version:  fixedVersion,
				}),
				Entry("with Hypershift", platforminfo.PlatformInfo{
					Platform: platform.HyperShift,
					Version:  fixedVersion,
				}))
		})
	})

	Context("with TLS settings in deployment", func() {
		var nrs *nropv1.NUMAResourcesScheduler
		var nrsKey client.ObjectKey
		var reconciler *NUMAResourcesSchedulerReconciler

		BeforeEach(func() {
			nrs = testobjs.NewNUMAResourcesScheduler("numaresourcesscheduler", getSchedulerTestImage(), testSchedulerName, 5*time.Second)
			nrsKey = client.ObjectKeyFromObject(nrs)
			initObjects := []runtime.Object{nrs}
			initObjects = append(initObjects, fakeNodes(3, 3)...)
			var err error
			reconciler, err = NewFakeNUMAResourcesSchedulerReconciler(initObjects...)
			Expect(err).ToNot(HaveOccurred())

		})

		It("should set the TLS arguments in the deployment by default and reflect updates", func(ctx context.Context) {
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nrsKey})
			Expect(err).ToNot(HaveOccurred())

			dp := &appsv1.Deployment{}
			Expect(reconciler.Client.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "secondary-scheduler"}, dp)).To(Succeed())
			Expect(dp.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--tls-min-version=" + reconciler.TLSSettings.MinVersion))
			Expect(dp.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--tls-cipher-suites=" + reconciler.TLSSettings.CipherSuites))
			Expect(dp.Spec.Template.Spec.Containers[0].Args).ToNot(ContainElement("--tls-curve-preferences="))

			updatedSettings := objtls.NewSettings(&tls.Config{
				MinVersion:       tls.VersionTLS13,
				CipherSuites:     []uint16{tls.TLS_AES_128_GCM_SHA256, tls.TLS_AES_256_GCM_SHA384},
				CurvePreferences: []tls.CurveID{tls.CurveP384},
			})
			reconciler.TLSSettings = updatedSettings
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nrsKey})
			Expect(err).ToNot(HaveOccurred())

			Expect(reconciler.Client.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "secondary-scheduler"}, dp)).To(Succeed())
			Expect(dp.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--tls-min-version=" + updatedSettings.MinVersion))
			Expect(dp.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--tls-cipher-suites=" + updatedSettings.CipherSuites))
			Expect(dp.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--tls-curve-preferences=" + updatedSettings.CurvePreferences))
		})
	})
})

var _ = Describe("Test computeSchedulerReplicas", func() {
	var reconciler *NUMAResourcesSchedulerReconciler

	BeforeEach(func() {
		var err error
		reconciler, err = NewFakeNUMAResourcesSchedulerReconciler()
		Expect(err).ToNot(HaveOccurred())
	})

	DescribeTable("should compute replicas correctly for different platforms and node counts",
		func(platform platform.Platform, numControlPlane, numWorker int, expectedReplicas *int32, expectError bool) {
			// setup reconciler with platform info
			reconciler.PlatformInfo = platforminfo.PlatformInfo{
				Platform: platform,
				Version:  "v4.14.0",
			}

			// create nodes based on test scenario
			var nodes []runtime.Object
			if numControlPlane > 0 {
				nodes = append(nodes, fakeNodes(numControlPlane, 0)...)
			}
			if numWorker > 0 {
				nodes = append(nodes, fakeNodes(0, numWorker)...)
			}

			// recreate reconciler with nodes
			reconciler, err := NewFakeNUMAResourcesSchedulerReconciler(nodes...)
			Expect(err).ToNot(HaveOccurred())
			reconciler.PlatformInfo = platforminfo.PlatformInfo{
				Platform: platform,
				Version:  "v4.14.0",
			}

			// create test scheduler spec with no replicas set (auto-detect)
			schedSpec := nropv1.NUMAResourcesSchedulerSpec{
				Replicas: nil, // force auto-detection
			}

			// call the function under test
			result, err := reconciler.computeSchedulerReplicas(context.TODO(), schedSpec)

			if expectError {
				Expect(err).To(HaveOccurred())
				Expect(result).To(BeNil())
			} else {
				Expect(err).ToNot(HaveOccurred())
				Expect(result).ToNot(BeNil())
				Expect(*result).To(Equal(*expectedReplicas))
			}
		},
		// OpenShift platform tests (uses control-plane nodes)
		Entry("OpenShift: no control-plane nodes should return error", platform.OpenShift, 0, 5, nil, true),
		Entry("OpenShift: 1 control-plane node should return 1 replica", platform.OpenShift, 1, 0, ptr.To(int32(1)), false),
		Entry("OpenShift: 2 control-plane nodes should return 1 replica", platform.OpenShift, 2, 0, ptr.To(int32(1)), false),
		Entry("OpenShift: 3 control-plane nodes should return 3 replicas", platform.OpenShift, 3, 0, ptr.To(int32(3)), false),
		Entry("OpenShift: 4 control-plane nodes should be capped at 3 replicas", platform.OpenShift, 4, 0, ptr.To(int32(3)), false),
		Entry("OpenShift: 5 control-plane nodes should be capped at 3 replicas", platform.OpenShift, 5, 0, ptr.To(int32(3)), false),

		// HyperShift platform tests (uses worker nodes)
		Entry("HyperShift: no worker nodes should return error", platform.HyperShift, 3, 0, nil, true),
		Entry("HyperShift: 1 worker node should return 1 replica", platform.HyperShift, 0, 1, ptr.To(int32(1)), false),
		Entry("HyperShift: 2 worker nodes should return 1 replica", platform.HyperShift, 0, 2, ptr.To(int32(1)), false),
		Entry("HyperShift: 3 worker nodes should return 3 replicas", platform.HyperShift, 0, 3, ptr.To(int32(3)), false),
		Entry("HyperShift: 4 worker nodes should be capped at 3 replicas", platform.HyperShift, 0, 4, ptr.To(int32(3)), false),
		Entry("HyperShift: 10 worker nodes should be capped at 3 replicas", platform.HyperShift, 0, 10, ptr.To(int32(3)), false),

		// mixed scenarios to ensure platform-specific node selection works
		Entry("OpenShift: 3 control-plane + 5 worker should return 3 replicas (uses control-plane)", platform.OpenShift, 3, 5, ptr.To(int32(3)), false),
		Entry("HyperShift: 3 control-plane + 5 worker should return 3 replicas (uses worker)", platform.HyperShift, 3, 5, ptr.To(int32(3)), false),
	)

	When("replicas count is explicitly set", func() {
		type testCase struct {
			platform         platform.Platform
			numControlPlane  int
			numWorker        int
			explicitReplicas *int32
			expectedReplicas *int32
			expectError      string
		}
		DescribeTable(
			"should not allow more replicas than the number of nodes", func(ctx context.Context, tc testCase) {
				nrs := testobjs.NewNUMAResourcesScheduler("numaresourcesscheduler", getSchedulerTestImage(), testSchedulerName, 11*time.Second)
				nrs.Spec.Replicas = tc.explicitReplicas
				initObjects := []runtime.Object{nrs}
				initObjects = append(initObjects, fakeNodes(tc.numControlPlane, tc.numWorker)...)
				reconciler, err := NewFakeNUMAResourcesSchedulerReconciler(initObjects...)
				Expect(err).ToNot(HaveOccurred())
				reconciler.PlatformInfo = platforminfo.PlatformInfo{
					Platform: tc.platform,
					Version:  "v4.14.0",
				}

				key := client.ObjectKeyFromObject(nrs)
				_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				if tc.expectError == "" {
					Expect(err).ToNot(HaveOccurred())
				} else {
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring(tc.expectError))
				}

				Expect(reconciler.Client.Get(ctx, key, nrs)).To(Succeed())

				if tc.expectError != "" {
					degradedCondition := getConditionByType(nrs.Status.Conditions, status.ConditionDegraded)
					Expect(degradedCondition.Status).To(Equal(metav1.ConditionTrue))
					Expect(degradedCondition.Reason).To(Equal(status.ReasonInternalError))
					Expect(degradedCondition.Message).To(ContainSubstring(tc.expectError))
					return
				}

				dp := &appsv1.Deployment{}
				dpKey := client.ObjectKey{Namespace: nrs.Status.Deployment.Namespace, Name: nrs.Status.Deployment.Name}
				Expect(reconciler.Client.Get(ctx, dpKey, dp)).To(Succeed())
				Expect(*dp.Spec.Replicas).To(Equal(*tc.expectedReplicas))
			},
			// openshift scenarios
			Entry("OpenShift: 3 control-plane with explicit replicas count equal to the number of nodes",
				testCase{
					platform:         platform.OpenShift,
					numControlPlane:  3,
					numWorker:        5,
					explicitReplicas: ptr.To(int32(3)),
					expectedReplicas: ptr.To(int32(3)),
				}),
			Entry("OpenShift: 3 control-plane with explicit replicas count less than the number of nodes",
				testCase{
					platform:         platform.OpenShift,
					numControlPlane:  3,
					numWorker:        0,
					explicitReplicas: ptr.To(int32(2)),
					expectedReplicas: ptr.To(int32(2)),
				}),
			Entry("OpenShift: 3 control-plane with explicit replicas count greater than the number of nodes",
				testCase{
					platform:         platform.OpenShift,
					numControlPlane:  3,
					numWorker:        5,
					explicitReplicas: ptr.To(int32(5)),
					expectError:      "explicitly set replicas count should not be greater than the number of the nodes with role",
				}),

			// hypershift scenarios
			Entry("HyperShift: 3 control-plane with explicit replicas count equal to the number of nodes",
				testCase{
					platform:         platform.HyperShift,
					numControlPlane:  0,
					numWorker:        3,
					explicitReplicas: ptr.To(int32(3)),
					expectedReplicas: ptr.To(int32(3)),
				}),
			Entry("HyperShift: 3 control-plane with explicit replicas count less than the number of nodes",
				testCase{
					platform:         platform.HyperShift,
					numControlPlane:  0,
					numWorker:        3,
					explicitReplicas: ptr.To(int32(2)),
					expectedReplicas: ptr.To(int32(2)),
				}),
			Entry("HyperShift: 3 control-plane with explicit replicas count greater than the number of nodes",
				testCase{
					platform:         platform.HyperShift,
					numControlPlane:  0,
					numWorker:        5,
					explicitReplicas: ptr.To(int32(6)),
					expectError:      "explicitly set replicas count should not be greater than the number of the nodes with role",
				}),
		)

		It("should degrade when nodes are scaled down with higher number of explicit replicas", func(ctx context.Context) {
			nrs := testobjs.NewNUMAResourcesScheduler("numaresourcesscheduler", getSchedulerTestImage(), testSchedulerName, 11*time.Second)
			initialReplicas := int32(3)
			nrs.Spec.Replicas = ptr.To(initialReplicas)
			initObjects := []runtime.Object{nrs}
			initialNodes := fakeNodes(4, 4)
			initObjects = append(initObjects, initialNodes...)
			reconciler, err := NewFakeNUMAResourcesSchedulerReconciler(initObjects...)
			Expect(err).ToNot(HaveOccurred())
			reconciler.PlatformInfo = platforminfo.PlatformInfo{
				Platform: platform.OpenShift,
				Version:  "v4.14.0",
			}

			key := client.ObjectKeyFromObject(nrs)
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			Expect(reconciler.Client.Get(ctx, key, nrs)).To(Succeed())
			dp := &appsv1.Deployment{}
			dpKey := client.ObjectKey{Namespace: nrs.Status.Deployment.Namespace, Name: nrs.Status.Deployment.Name}
			Expect(reconciler.Client.Get(ctx, dpKey, dp)).To(Succeed())
			Expect(*dp.Spec.Replicas).To(Equal(initialReplicas))

			// scale down the nodes by one but keep it same as the explicit replicas count
			Eventually(func(g Gomega) {
				g.Expect(reconciler.Client.Delete(ctx, initialNodes[0].(*corev1.Node))).To(Succeed())
			}).WithPolling(5 * time.Second).WithTimeout(30 * time.Second).Should(Succeed())

			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).ToNot(HaveOccurred())

			Expect(reconciler.Client.Get(ctx, key, nrs)).To(Succeed())
			Expect(reconciler.Client.Get(ctx, dpKey, dp)).To(Succeed())
			Expect(*dp.Spec.Replicas).To(Equal(initialReplicas))

			// scale down the nodes by one but keep it same as the explicit replicas count
			Eventually(func(g Gomega) {
				g.Expect(reconciler.Client.Delete(ctx, initialNodes[1].(*corev1.Node))).To(Succeed())
			}).WithPolling(5 * time.Second).WithTimeout(30 * time.Second).Should(Succeed())

			errMessage := "explicitly set replicas count should not be greater than the number of the nodes with role"
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(errMessage))

			Expect(reconciler.Client.Get(ctx, key, nrs)).To(Succeed())

			degradedCondition := getConditionByType(nrs.Status.Conditions, status.ConditionDegraded)
			Expect(degradedCondition.Status).To(Equal(metav1.ConditionTrue))
			Expect(degradedCondition.Reason).To(Equal(status.ReasonInternalError))
			Expect(degradedCondition.Message).To(ContainSubstring(errMessage))
		})
	})
})

func HaveTheSameResourceRequirements(expectedRR corev1.ResourceRequirements) types.GomegaMatcher {
	return gcustom.MakeMatcher(func(actual *appsv1.Deployment) (bool, error) {
		cntName := schedupdate.MainContainerName // shortcut
		cnt := depobjupdate.FindContainerByName(actual.Spec.Template.Spec.Containers, cntName)
		if cnt == nil {
			return false, fmt.Errorf("cannot find container %q", cntName)
		}
		return reflect.DeepEqual(cnt.Resources, expectedRR), nil
	}).WithTemplate("Deployment {{.Actual.Namespace}}/{{.Actual.Name}} resources request mismatch")
}

func HaveSchedulerPreemptionMode(want string) types.GomegaMatcher {
	expected := want
	if want == "" {
		expected = "unset"
	}

	return gcustom.MakeMatcher(func(cm *corev1.ConfigMap) (bool, error) {
		if cm == nil {
			return false, fmt.Errorf("config map is nil")
		}

		confRaw := cm.Data[sched.SchedulerConfigFileName]
		cfgs, err := schedconfig.DecodeSchedulerProfilesFromData([]byte(confRaw))
		if err != nil {
			return false, err
		}
		if len(cfgs) != 1 {
			return false, fmt.Errorf("unexpected config params count: %d", len(cfgs))
		}
		cfg := cfgs[0]

		if want == "" {
			return cfg.PreemptionMode == nil, nil
		}
		if cfg.PreemptionMode == nil {
			return false, nil
		}
		return *cfg.PreemptionMode == want, nil
	}).WithTemplate("scheduler config preemptionMode should be {{.Data}}").WithTemplateData(expected)
}

func schedulerConfigMap(ctx context.Context, cli client.Client) *corev1.ConfigMap {
	GinkgoHelper()

	cm := &corev1.ConfigMap{}
	Expect(cli.Get(ctx, client.ObjectKey{
		Name:      "topo-aware-scheduler-config",
		Namespace: testNamespace,
	}, cm)).To(Succeed())
	return cm
}

func pop(m map[string]string, k string) string {
	v := m[k]
	delete(m, k)
	return v
}

func diffYAML(want, got string) (string, error) {
	cfgWant, err := schedconfig.DecodeSchedulerProfilesFromData([]byte(want))
	if err != nil {
		return "", err
	}
	cfgGot, err := schedconfig.DecodeSchedulerProfilesFromData([]byte(got))
	if err != nil {
		return "", err
	}
	return cmp.Diff(cfgWant, cfgGot), nil
}

func expectCacheParams(cli client.Client, resyncMethod, foreignPodsDetect string, informerMode string) {
	GinkgoHelper()

	key := client.ObjectKey{
		Name:      "topo-aware-scheduler-config",
		Namespace: testNamespace,
	}

	cm := corev1.ConfigMap{}
	Expect(cli.Get(context.TODO(), key, &cm)).To(Succeed())

	confRaw := cm.Data[sched.SchedulerConfigFileName]
	cfgs, err := schedconfig.DecodeSchedulerProfilesFromData([]byte(confRaw))
	Expect(err).ToNot(HaveOccurred())
	Expect(cfgs).To(HaveLen(1), "unexpected config params count: %d", len(cfgs))
	cfg := cfgs[0]

	klog.InfoS("config", dumpConfigCacheParams(cfg.Cache)...)

	Expect(cfg.Cache.ResyncMethod).ToNot(BeNil())
	Expect(*cfg.Cache.ResyncMethod).To(Equal(resyncMethod))
	Expect(cfg.Cache.ForeignPodsDetectMode).ToNot(BeNil())
	Expect(*cfg.Cache.ForeignPodsDetectMode).To(Equal(foreignPodsDetect))
	Expect(cfg.Cache.InformerMode).ToNot(BeNil())
	Expect(*cfg.Cache.InformerMode).To(Equal(informerMode))
}

func expectScoringStrategyParams(cli client.Client, scoringStrategyType string, resources []schedconfig.ResourceSpecParams) {
	GinkgoHelper()

	key := client.ObjectKey{
		Name:      "topo-aware-scheduler-config",
		Namespace: testNamespace,
	}

	cm := corev1.ConfigMap{}
	Expect(cli.Get(context.TODO(), key, &cm)).To(Succeed())

	confRaw := cm.Data[sched.SchedulerConfigFileName]
	cfgs, err := schedconfig.DecodeSchedulerProfilesFromData([]byte(confRaw))
	Expect(err).ToNot(HaveOccurred())
	Expect(cfgs).To(HaveLen(1), "unexpected config params count: %d", len(cfgs))
	cfg := cfgs[0]

	Expect(cfg.ScoringStrategy.Type).To(Equal(scoringStrategyType))
	Expect(cfg.ScoringStrategy.Resources).To(Equal(resources))
}

func expectLeaderElectParams(cli client.Client, enabled bool, resourceNamespace, resourceName string) {
	GinkgoHelper()

	key := client.ObjectKey{
		Name:      "topo-aware-scheduler-config",
		Namespace: testNamespace,
	}

	cm := corev1.ConfigMap{}
	Expect(cli.Get(context.TODO(), key, &cm)).To(Succeed())

	confRaw := cm.Data[sched.SchedulerConfigFileName]
	cfgs, err := schedconfig.DecodeSchedulerProfilesFromData([]byte(confRaw))
	Expect(err).ToNot(HaveOccurred())
	Expect(cfgs).To(HaveLen(1), "unexpected config params count: %d", len(cfgs))
	cfg := cfgs[0]

	Expect(cfg.LeaderElection.LeaderElect).To(Equal(enabled))
	Expect(cfg.LeaderElection.ResourceNamespace).To(Equal(resourceNamespace))
	Expect(cfg.LeaderElection.ResourceName).To(Equal(resourceName))
}

func fakeNodes(numOfMasters, numOfWorkers int) []runtime.Object {
	var nodes []runtime.Object
	for i := range numOfMasters {
		nodes = append(nodes, &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("master-node-%d", i+1),
				Labels: map[string]string{
					"node-role.kubernetes.io/control-plane": "",
				},
			},
		})
	}
	for i := range numOfWorkers {
		nodes = append(nodes, &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("worker-node-%d", i+1),
				Labels: map[string]string{
					"node-role.kubernetes.io/worker": "",
				},
			},
		})
	}
	return nodes
}

func mustParseResource(v string) resource.Quantity {
	GinkgoHelper()
	qty, err := resource.ParseQuantity(v)
	if err != nil {
		Fail(fmt.Sprintf("cannot parse %q: %v", v, err))
	}
	return qty
}
