/*
 * Copyright 2025 Red Hat, Inc.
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

package tests

import (
	"context"
	"fmt"
	"net"
	"reflect"
	"time"

	corev1 "k8s.io/api/core/v1"
	metahelper "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	"sigs.k8s.io/controller-runtime/pkg/client"

	e2etestenv "github.com/k8stopologyawareschedwg/resource-topology-exporter/test/e2e/utils/testenv"

	nropv1 "github.com/openshift-kni/numaresources-operator/api/v1"
	"github.com/openshift-kni/numaresources-operator/internal/api/annotations"
	"github.com/openshift-kni/numaresources-operator/internal/remoteexec"
	rtemanifests "github.com/openshift-kni/numaresources-operator/pkg/numaresourcesoperator/manifests"
	"github.com/openshift-kni/numaresources-operator/pkg/status"
	"github.com/openshift-kni/numaresources-operator/test/e2e/label"
	e2eclient "github.com/openshift-kni/numaresources-operator/test/internal/clients"
	"github.com/openshift-kni/numaresources-operator/test/internal/deploy"
	e2efixture "github.com/openshift-kni/numaresources-operator/test/internal/fixture"
	"github.com/openshift-kni/numaresources-operator/test/internal/objects"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// This test suite verifies that the correct network policies are applied and enforced.
// Specifically, it checks the following:
// - All ingress and egress traffic is denied by default for the NUMAResources operator.
// - Egress traffic from the operator, RTE, and scheduler pods to the Kubernetes API server is allowed.
// - Ingress and egress traffic to/from other pods in the cluster is restricted.
// - Ingress traffic to the metrics endpoints is allowed.
//
// Full coverage for inter-pod communication is challenging, so we include basic tests to validate the expected behavior.

var _ = Describe("network policies are applied", Ordered, Label("feature:netpols"), func() {
	var namespace string
	var ctx context.Context
	var nropObj *nropv1.NUMAResourcesOperator
	var nroSchedObj *nropv1.NUMAResourcesScheduler
	var operatorPod, schedulerPod, rteWorkerPod, prometheusPod *corev1.Pod

	BeforeAll(func() {
		ctx = context.Background()
		nropObj = objects.TestNRO()
		Expect(e2eclient.Client.Get(ctx, client.ObjectKeyFromObject(nropObj), nropObj)).To(Succeed())

		nroSchedObj = objects.TestNROScheduler()
		Expect(e2eclient.Client.Get(ctx, client.ObjectKeyFromObject(nroSchedObj), nroSchedObj)).To(Succeed())

		Expect(nropObj.Status.NodeGroups).ToNot(BeEmpty())
		namespace = nropObj.Status.NodeGroups[0].DaemonSet.Namespace

		var err error
		operatorPod, err = deploy.FindNUMAResourcesOperatorPod(ctx, e2eclient.Client, nropObj)
		Expect(err).ToNot(HaveOccurred())

		schedulerPod, err = deploy.FindNUMAResourcesSchedulerPod(ctx, e2eclient.Client, nroSchedObj)
		Expect(err).ToNot(HaveOccurred())

		pods, err := e2eclient.K8sClient.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
			LabelSelector: fmt.Sprintf("name=%s", e2etestenv.RTELabelName),
		})
		Expect(err).ToNot(HaveOccurred())
		Expect(pods.Items).ToNot(BeEmpty())
		rteWorkerPod = &pods.Items[0]

		prometheusPods, err := e2eclient.K8sClient.CoreV1().Pods("openshift-monitoring").List(ctx, metav1.ListOptions{
			LabelSelector: labels.SelectorFromSet(map[string]string{
				"app.kubernetes.io/name": "prometheus",
			}).String(),
		})
		Expect(err).ToNot(HaveOccurred())
		Expect(prometheusPods.Items).ToNot(BeEmpty())
		prometheusPod = &prometheusPods.Items[0]
	})

	type trafficCase struct {
		FromPod     func() *corev1.Pod
		ToHost      func() string
		ToPort      string
		ShouldAllow bool
		Description string
		SkipBroken  bool
	}

	DescribeTable("traffic behavior",
		func(tc trafficCase) {
			if tc.SkipBroken {
				Skip("currently known broken: " + tc.Description)
			}
			Expect(tc.FromPod).ToNot(BeNil(), "source pod should not be nil")
			klog.InfoS("Running traffic test", "description", tc.Description)
			reachable := trafficTest(e2eclient.K8sClient, ctx, tc.FromPod(), tc.ToHost(), tc.ToPort)
			klog.InfoS("Traffic test result", "reachable", reachable)
			Expect(reachable).To(Equal(tc.ShouldAllow), tc.Description)
		},
		// Testing operator and operands egress traffic to API server
		Entry("[test_id:85771] operator -> API server", trafficCase{
			FromPod:     func() *corev1.Pod { return operatorPod },
			ToHost:      func() string { return "$KUBERNETES_SERVICE_HOST" },
			ToPort:      "$KUBERNETES_SERVICE_PORT",
			ShouldAllow: true,
			Description: "operator should access API server",
		}),
		Entry("[test_id:85772] scheduler -> API server", trafficCase{
			FromPod:     func() *corev1.Pod { return schedulerPod },
			ToHost:      func() string { return "$KUBERNETES_SERVICE_HOST" },
			ToPort:      "$KUBERNETES_SERVICE_PORT",
			ShouldAllow: true,
			Description: "scheduler should access API server",
		}),
		Entry("[test_id:85773] rte worker -> API server", trafficCase{
			FromPod:     func() *corev1.Pod { return rteWorkerPod },
			ToHost:      func() string { return "$KUBERNETES_SERVICE_HOST" },
			ToPort:      "$KUBERNETES_SERVICE_PORT",
			ShouldAllow: true,
			Description: "rte worker should access API server",
		}),
		// Testing operator and RTE metrics endpoints
		Entry("[test_id:85774] prometheus operator -> numaresouces operator metrics endpoint", trafficCase{
			FromPod:     func() *corev1.Pod { return prometheusPod },
			ToHost:      func() string { return operatorPod.Status.PodIP },
			ToPort:      "8080",
			ShouldAllow: true,
			Description: "prometheus operator pod should access numaresources operator metrics endpoint",
		}),
		Entry("[test_id:85775] prometheus operator -> numaresouces rte worker endpoint", trafficCase{
			FromPod:     func() *corev1.Pod { return prometheusPod },
			ToHost:      func() string { return rteWorkerPod.Status.PodIP },
			ToPort:      "2112",
			ShouldAllow: true,
			Description: "prometheus operator pod should access rte worker metrics endpoint",
		}),

		// Testing traffic restrictions between pods in the numaresources namespace
		Entry("[test_id:85776] scheduler -> operator", trafficCase{
			FromPod:     func() *corev1.Pod { return schedulerPod },
			ToHost:      func() string { return operatorPod.Status.PodIP },
			ToPort:      "8081",
			ShouldAllow: false,
			Description: "scheduler should NOT access operator",
			SkipBroken:  true,
		}),

		// Testing network traffic restrictions between pods cross namespaces (numaresouces and openshift-monitoring)
		Entry("[test_id:85777] numaresouces operator -> prometheus operator", trafficCase{
			FromPod:     func() *corev1.Pod { return operatorPod },
			ToHost:      func() string { return prometheusPod.Status.PodIP },
			ToPort:      "8081",
			ShouldAllow: false,
			Description: "numaresources operator should NOT access prometheus operator pod",
			SkipBroken:  true,
		}),

		Entry("[test_id:85778] prometheus operator -> numaresouces operator", trafficCase{
			FromPod:     func() *corev1.Pod { return prometheusPod },
			ToHost:      func() string { return operatorPod.Status.PodIP },
			ToPort:      "8081", // readinessProbe!
			ShouldAllow: false,
			Description: "prometheus operator pod should NOT access numaresources operator pod's readiness probe endpoint)",
			SkipBroken:  true,
		}),
	)
})

var _ = Describe("RTE metrics network policy reconciliation", Serial, Label("feature:netpols", label.Tier1, "disruptive"), func() {
	It("should restore the metrics ingress policy after it changes", func(ctx context.Context) {
		nroKey := objects.NROObjectKey()
		nro := &nropv1.NUMAResourcesOperator{}
		Eventually(func(g Gomega) {
			g.Expect(e2eclient.Client.Get(ctx, nroKey, nro)).To(Succeed())
			g.Expect(metahelper.IsStatusConditionTrue(nro.Status.Conditions, status.ConditionAvailable)).
				To(BeTrue(), "NRO is not available: %+v", nro.Status.Conditions)
			g.Expect(nro.Status.NodeGroups).ToNot(BeEmpty())
		}).WithContext(ctx).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

		Expect(annotations.IsPauseReconciliationEnabled(nro.Annotations)).To(BeFalse(), "NRO reconciliation is paused")
		namespace := nro.Status.NodeGroups[0].DaemonSet.Namespace
		Expect(namespace).ToNot(BeEmpty())

		expectedPolicy, err := rtemanifests.NetworkPolicy(rtemanifests.MetricsServerNetworkPolicy, namespace)
		Expect(err).ToNot(HaveOccurred())
		policies := e2eclient.K8sClient.NetworkingV1().NetworkPolicies(namespace)
		policy, err := policies.Get(ctx, expectedPolicy.Name, metav1.GetOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(metav1.IsControlledBy(policy, nro)).To(BeTrue(), "metrics policy is not owned by the NRO")
		Expect(policy.Spec).To(Equal(expectedPolicy.Spec),
			"metrics policy differs from the test image's expected spec; refusing to modify it")
		Expect(policy.Spec.Ingress).ToNot(BeEmpty(), "metrics ingress policy has no ingress rules")
		originalSpec := policy.Spec.DeepCopy()
		driftedSpec := policy.Spec.DeepCopy()
		// A duplicate rule changes the spec without changing which traffic is allowed.
		driftedSpec.Ingress = append(driftedSpec.Ingress, *driftedSpec.Ingress[0].DeepCopy())

		annotationKey := "e2e.numa-operator.openshift.io/netpolicy-" + string(uuid.NewUUID())
		updateAnnotation := func(updateCtx context.Context, add bool) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				current := &nropv1.NUMAResourcesOperator{}
				g.Expect(e2eclient.Client.Get(updateCtx, nroKey, current)).To(Succeed())
				g.Expect(current.UID).To(Equal(nro.UID), "NRO was replaced; refusing to change its annotations")
				original := current.DeepCopy()
				if !add {
					if _, exists := current.Annotations[annotationKey]; !exists {
						return
					}
					delete(current.Annotations, annotationKey)
				} else {
					if current.Annotations == nil {
						current.Annotations = make(map[string]string)
					}
					current.Annotations[annotationKey] = "true"
				}
				g.Expect(e2eclient.Client.Patch(updateCtx, current, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))).To(Succeed())
			}).WithContext(updateCtx).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
		}

		checkNROAvailability := func(ctx context.Context) {
			GinkgoHelper()
			Consistently(func(g Gomega) {
				current := &nropv1.NUMAResourcesOperator{}
				g.Expect(e2eclient.Client.Get(ctx, nroKey, current)).To(Succeed())
				g.Expect(metahelper.IsStatusConditionTrue(current.Status.Conditions, status.ConditionAvailable)).
					To(BeTrue(), "NRO is not available: %+v", current.Status.Conditions)
			}).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
		}

		DeferCleanup(func(cleanupCtx context.Context) {
			e2efixture.By("removing the temporary NRO reconciliation annotation")
			updateAnnotation(cleanupCtx, false)
			Eventually(func(g Gomega) {
				current := &nropv1.NUMAResourcesOperator{}
				g.Expect(e2eclient.Client.Get(cleanupCtx, nroKey, current)).To(Succeed())
				g.Expect(metahelper.IsStatusConditionTrue(current.Status.Conditions, status.ConditionAvailable)).
					To(BeTrue(), "NRO did not recover: %+v", current.Status.Conditions)
			}).WithContext(cleanupCtx).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
			checkNROAvailability(cleanupCtx)
		}, NodeTimeout(5*time.Minute))
		DeferCleanup(func(cleanupCtx context.Context) {
			e2efixture.By("restoring the original RTE metrics network policy if needed")
			Eventually(func(g Gomega) {
				current, err := policies.Get(cleanupCtx, expectedPolicy.Name, metav1.GetOptions{})
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(current.UID).To(Equal(policy.UID), "network policy was replaced; refusing to overwrite it")
				if reflect.DeepEqual(current.Spec, *originalSpec) {
					return
				}
				g.Expect(current.Spec).To(Equal(*driftedSpec),
					"network policy changed independently; refusing to overwrite it")
				current.Spec = *originalSpec.DeepCopy()
				_, err = policies.Update(cleanupCtx, current, metav1.UpdateOptions{})
				g.Expect(err).ToNot(HaveOccurred())
			}).WithContext(cleanupCtx).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
		}, NodeTimeout(3*time.Minute))

		e2efixture.By("adding a redundant ingress rule to the RTE metrics policy")
		policy.Spec = *driftedSpec.DeepCopy()
		updatedPolicy, err := policies.Update(ctx, policy, metav1.UpdateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(updatedPolicy.Spec).To(Equal(*driftedSpec), "network policy drift was not applied")

		e2efixture.By("triggering NRO reconciliation")
		updateAnnotation(ctx, true)

		e2efixture.By("waiting for the policy to be restored")
		Eventually(func(g Gomega) {
			currentPolicy, err := policies.Get(ctx, expectedPolicy.Name, metav1.GetOptions{})
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(currentPolicy.UID).To(Equal(policy.UID))

			currentNRO := &nropv1.NUMAResourcesOperator{}
			g.Expect(e2eclient.Client.Get(ctx, nroKey, currentNRO)).To(Succeed())
			g.Expect(currentPolicy.Spec).To(Equal(*originalSpec),
				"network policy was not restored; NRO conditions: %+v", currentNRO.Status.Conditions)
			g.Expect(metahelper.IsStatusConditionTrue(currentNRO.Status.Conditions, status.ConditionAvailable)).
				To(BeTrue(), "NRO is not available: %+v", currentNRO.Status.Conditions)
		}).WithContext(ctx).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
		checkNROAvailability(ctx)
	})
})

// trafficTest returns true if the sourcePod can connect to the given destination IP and port over HTTP.
// It is used to validate network connectivity (e.g., for testing networkPolicy behavior).
func trafficTest(cli *kubernetes.Clientset, ctx context.Context, sourcePod *corev1.Pod, destinationIP, destinationPort string) bool {
	GinkgoHelper()
	endpoint := net.JoinHostPort(destinationIP, destinationPort)

	key := client.ObjectKeyFromObject(sourcePod)
	e2efixture.By("verifying HTTP egress connectivity from pod %q to endpoint %s", key.String(), endpoint)

	cmd := []string{"sh", "-c", fmt.Sprintf("curl --connect-timeout 5 http://%s", endpoint)}

	stdout, stderr, err := remoteexec.CommandOnPod(ctx, cli, sourcePod, cmd...)

	if err != nil {
		GinkgoWriter.Printf("curl failed: stdout=%q, stderr=%q, err=%v\n", stdout, stderr, err)
	}
	return err == nil
}
