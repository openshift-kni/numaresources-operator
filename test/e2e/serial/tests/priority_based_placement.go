/*
 * Copyright Red Hat, Inc.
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
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	resourcehelper "k8s.io/component-helpers/resource"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/client"

	nrtv1alpha2 "github.com/k8stopologyawareschedwg/noderesourcetopology-api/pkg/apis/topology/v1alpha2"
	"github.com/k8stopologyawareschedwg/noderesourcetopology-api/pkg/apis/topology/v1alpha2/helper/attribute"
	"github.com/k8stopologyawareschedwg/numaplacement"

	nropv1 "github.com/openshift-kni/numaresources-operator/api/v1"
	intbaseload "github.com/openshift-kni/numaresources-operator/internal/baseload"
	"github.com/openshift-kni/numaresources-operator/internal/nodegroups"
	intnrt "github.com/openshift-kni/numaresources-operator/internal/noderesourcetopology"
	"github.com/openshift-kni/numaresources-operator/internal/podlist"
	e2ereslist "github.com/openshift-kni/numaresources-operator/internal/resourcelist"
	"github.com/openshift-kni/numaresources-operator/internal/wait"
	"github.com/openshift-kni/numaresources-operator/pkg/status"
	numacellapi "github.com/openshift-kni/numaresources-operator/test/deviceplugin/pkg/numacell/api"
	"github.com/openshift-kni/numaresources-operator/test/e2e/label"
	serialconfig "github.com/openshift-kni/numaresources-operator/test/e2e/serial/config"
	e2efixture "github.com/openshift-kni/numaresources-operator/test/internal/fixture"
	"github.com/openshift-kni/numaresources-operator/test/internal/images"
	e2enrt "github.com/openshift-kni/numaresources-operator/test/internal/noderesourcetopologies"
	"github.com/openshift-kni/numaresources-operator/test/internal/objects"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	systemNodeCriticalPriorityClassName = "system-node-critical"
	customLowPriorityClassName          = "e2e-preemption-low"
	customMediumPriorityClassName       = "e2e-preemption-medium"
	customHighPriorityClassName         = "e2e-preemption-high"
	customNeverPriorityClassName        = "e2e-preemption-never"

	// TODO: This is a temporary workaround to avoid flakiness because NRT-cache resources availability updates does not trigger the rescheduling for
	// pending pods like node-level events, see https://redhat.atlassian.net/browse/OCPBUGS-123706. Once the bug is addressed, a 5 minutes timeout should be enough.
	pendingTimeout = 10 * time.Minute
)

var _ = Describe("[serial][disruptive][preemption] priority-based workload placement functionality", Serial, Label("disruptive", "scheduler"), Label("feature:preemption"), func() {
	var fxt *e2efixture.Fixture
	var nrtList nrtv1alpha2.NodeResourceTopologyList

	BeforeEach(func(ctx context.Context) {
		Expect(serialconfig.Config).ToNot(BeNil())
		Expect(serialconfig.Config.Ready()).To(BeTrue(), "NUMA fixture initialization failed")

		var err error
		fxt, err = e2efixture.Setup("e2e-test-preemption", serialconfig.Config.NRTList)
		Expect(err).ToNot(HaveOccurred(), "unable to setup test fixture")

		Expect(fxt.Client.List(ctx, &nrtList)).ToNot(HaveOccurred())

		By("creating custom priority classes")
		Expect(fxt.Client.Create(ctx, &schedulingv1.PriorityClass{
			ObjectMeta: metav1.ObjectMeta{Name: customLowPriorityClassName},
			Value:      100,
		})).To(Succeed(), "cannot create low priority class %q", customLowPriorityClassName)

		Expect(fxt.Client.Create(ctx, &schedulingv1.PriorityClass{
			ObjectMeta: metav1.ObjectMeta{Name: customMediumPriorityClassName},
			Value:      200,
		})).To(Succeed(), "cannot create medium priority class %q", customMediumPriorityClassName)

		Expect(fxt.Client.Create(ctx, &schedulingv1.PriorityClass{
			ObjectMeta: metav1.ObjectMeta{Name: customHighPriorityClassName},
			Value:      300,
		})).To(Succeed(), "cannot create high priority class %q", customHighPriorityClassName)

		Expect(fxt.Client.Create(ctx, &schedulingv1.PriorityClass{
			ObjectMeta:       metav1.ObjectMeta{Name: customNeverPriorityClassName},
			Value:            300,
			PreemptionPolicy: ptr.To(corev1.PreemptNever),
		})).To(Succeed(), "cannot create never-preempt priority class %q", customNeverPriorityClassName)
	})

	AfterEach(func(ctx context.Context) {
		By("deleting custom priority classes")
		for _, pcName := range []string{customLowPriorityClassName, customMediumPriorityClassName, customHighPriorityClassName, customNeverPriorityClassName} {
			if pcName == "" {
				continue
			}
			pc := &schedulingv1.PriorityClass{}
			err := fxt.Client.Get(ctx, client.ObjectKey{Name: pcName}, pc)
			if apierrors.IsNotFound(err) {
				continue
			}
			Expect(err).ToNot(HaveOccurred(), "cannot get priority class %q", pcName)
			Expect(fxt.Client.Delete(ctx, pc)).To(Succeed(), "cannot delete priority class %q", pcName)
		}

		Expect(e2efixture.Teardown(fxt)).ToNot(HaveOccurred())
	})

	When("preemptionMode is set to Enabled", func() {
		BeforeEach(func(ctx context.Context) {
			initialNroSchedObj := &nropv1.NUMAResourcesScheduler{}
			nroSchedKey := objects.NROSchedObjectKey()
			Expect(fxt.Client.Get(ctx, nroSchedKey, initialNroSchedObj)).To(Succeed(), "cannot get %q in the cluster", nroSchedKey.String())

			if initialNroSchedObj.Spec.PreemptionMode == nil || *initialNroSchedObj.Spec.PreemptionMode != nropv1.PreemptionEnabled {
				By("setting preemption mode to Enabled")
				DeferCleanup(func(ctxA context.Context) {
					By("reverting preemption mode")
					setPreemptionMode(ctxA, fxt, nroSchedKey, initialNroSchedObj.Spec.PreemptionMode)
				})
				setPreemptionMode(ctx, fxt, nroSchedKey, ptr.To(nropv1.PreemptionEnabled))
			}
		})

		When("one node is schedulable and the others are unschedulable", func() {
			var (
				targetNodeName    string
				nrtCandidates     []nrtv1alpha2.NodeResourceTopology
				nrtInfo           *nrtv1alpha2.NodeResourceTopology
				baseload          intbaseload.Load
				cordonedNodeNames []string
			)
			type testCase struct {
				fillerPodPriorityClassName string
				newPodPriorityClassName    string
				evictionExpected           bool
			}

			BeforeEach(func(ctx context.Context) {
				targetNodeName = ""
				nrtCandidates = e2enrt.FilterZoneCountEqual(nrtList.Items, 2)
				if len(nrtCandidates) < 1 {
					e2efixture.Skipf(fxt, "not enough nodes with 2 NUMA zones: found %d", len(nrtCandidates))
				}

				nrtCandidates = e2enrt.FilterByTopologyManagerPolicy(nrtCandidates, intnrt.SingleNUMANode)
				if len(nrtCandidates) < 1 {
					e2efixture.Skipf(fxt, "not enough nodes with SingleNUMANode policy - found %d", len(nrtCandidates))
				}

				nrtNames := e2enrt.AccumulateNames(nrtCandidates)
				for nname := range nrtNames {
					node := &corev1.Node{}
					Expect(fxt.Client.Get(ctx, client.ObjectKey{Name: nname}, node)).To(Succeed())
					if !node.Spec.Unschedulable {
						// pick the first schedulable node as a target node for simplicity
						targetNodeName = nname
						break
					}
				}
				Expect(targetNodeName).ToNot(BeEmpty(), "no schedulable node found")
				klog.InfoS("target node for preemption test", "nodeName", targetNodeName)

				By("cordoning all nodes except the target node")
				cordonedNodeNames = nil
				nodeList := &corev1.NodeList{}
				Expect(fxt.Client.List(ctx, nodeList)).To(Succeed(), "cannot list cluster nodes")
				cordonPatch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"unschedulable":true}}`))
				uncordonPatch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"unschedulable":false}}`))

				DeferCleanup(func(ctxA context.Context) {
					By("uncordoning all nodes cordoned during test setup")
					for _, nodeName := range cordonedNodeNames {
						nodeObj := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
						Expect(fxt.Client.Patch(ctxA, nodeObj, uncordonPatch)).To(Succeed(), "cannot uncordon node %q", nodeName)
						klog.InfoS("uncordoned node", "nodeName", nodeName)
					}
				})

				for i := range nodeList.Items {
					node := &nodeList.Items[i]
					if node.Name == targetNodeName || node.Spec.Unschedulable {
						continue
					}
					Expect(fxt.Client.Patch(ctx, &nodeList.Items[i], cordonPatch)).To(Succeed(), "cannot cordon node %q", node.Name)
					cordonedNodeNames = append(cordonedNodeNames, node.Name)
					klog.InfoS("cordoned node", "nodeName", node.Name)
				}

				var err error
				nrtInfo, err = e2enrt.FindFromList(nrtList.Items, targetNodeName)
				Expect(err).ToNot(HaveOccurred())
				baseload, err = intbaseload.ForNode(fxt.Client, ctx, targetNodeName)
				Expect(err).ToNot(HaveOccurred())
			})

			DescribeTable(
				"priority-based workload placement should work as expected", Label(label.Tier2), func(ctx context.Context, tc testCase) {
					e2efixture.By("filler priority class: %q, new pod priority class: %q, eviction expected: %v",
						tc.fillerPodPriorityClassName, tc.newPodPriorityClassName, tc.evictionExpected)

					nrtInfo, err := e2enrt.FindFromList(nrtList.Items, targetNodeName)
					Expect(err).ToNot(HaveOccurred(), "no NRT data for target node %q", targetNodeName)

					baseload, err := intbaseload.ForNode(fxt.Client, ctx, targetNodeName)
					Expect(err).ToNot(HaveOccurred(), "cannot get base load for %q", targetNodeName)
					klog.InfoS("node base load", "nodeName", targetNodeName, "resources", baseload.Resources)

					By("creating filler pods to fully saturate the target node resources")
					var fillerPods []*corev1.Pod
					for _, zone := range nrtInfo.Zones {
						padPod, err := makePaddingPod(fxt, fxt.Namespace.Name, targetNodeName, zone, baseload.Resources)
						Expect(err).ToNot(HaveOccurred(), "cannot create padding pod spec for node %q zone %q", targetNodeName, zone.Name)

						if tc.fillerPodPriorityClassName != "" {
							padPod.Spec.PriorityClassName = tc.fillerPodPriorityClassName
						}
						padPod.Spec.SchedulerName = serialconfig.Config.SchedulerName

						pinnedPod, err := pinPodTo(padPod, targetNodeName, zone.Name)
						Expect(err).ToNot(HaveOccurred(), "cannot pin filler pod to node %q zone %q", targetNodeName, zone.Name)

						Expect(fxt.Client.Create(ctx, pinnedPod)).To(Succeed(), "cannot create filler pod for zone %q", zone.Name)
						fillerPods = append(fillerPods, pinnedPod)
					}

					By("waiting for filler pods to be running")
					failedPodIds := e2efixture.WaitForPaddingPodsRunning(ctx, fxt, fillerPods)
					Expect(failedPodIds).To(BeEmpty(), "some padding pods have failed to run")

					By("waiting for the NRT data to settle")
					e2efixture.MustSettleNRT(fxt)

					fillersNameToUID := getNamesToUIDs(ctx, fxt.Client, fillerPods)

					By("creating the new workload pod")
					testPod := objects.NewTestPodPause(fxt.Namespace.Name, "test-workload")
					testPod.Spec.SchedulerName = serialconfig.Config.SchedulerName
					if tc.newPodPriorityClassName != "" {
						testPod.Spec.PriorityClassName = tc.newPodPriorityClassName
					}
					// this will trigger the preemption logic
					testPodRes := fillerPods[0].Spec.Containers[0].Resources.Limits
					testPod.Spec.Containers[0].Resources = corev1.ResourceRequirements{
						Limits:   testPodRes,
						Requests: testPodRes,
					}

					Expect(fxt.Client.Create(ctx, testPod)).To(Succeed(), "cannot create test workload pod")

					if tc.evictionExpected {
						By("verifying one filler pod is preempted and evicted")
						evicted := sets.New[string]()
						Eventually(func(g Gomega) {
							for _, fp := range fillerPods {
								pod := &corev1.Pod{}
								err := fxt.Client.Get(ctx, client.ObjectKeyFromObject(fp), pod)
								if apierrors.IsNotFound(err) {
									evicted.Insert(fp.Name)
								}
							}
							g.Expect(evicted.Len()).To(Equal(1), "expected one filler pod to be evicted, got %d", evicted.Len())
						}).WithTimeout(pendingTimeout).WithPolling(10*time.Second).Should(Succeed(), "failed to have the pod running")
						By("verifying test pod becomes running after preemption")
						updatedPod, err := wait.With(fxt.Client).Timeout(pendingTimeout).ForPodPhase(ctx, testPod.Namespace, testPod.Name, corev1.PodRunning)
						if err != nil {
							_ = objects.LogEventsForPod(fxt.K8sClient, updatedPod.Namespace, updatedPod.Name)
						}
						Expect(err).ToNot(HaveOccurred(), "test pod did not become Running after preemption")

						By("verifying the rest of the filler pods continue to run")
						Consistently(func(g Gomega) {
							for _, fp := range fillerPods {
								if evicted.Has(fp.Name) {
									continue
								}
								pod := &corev1.Pod{}
								g.Expect(fxt.Client.Get(ctx, client.ObjectKeyFromObject(fp), pod)).To(Succeed())
								g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning), "pod %s/%s is not running", pod.Namespace, pod.Name)
								g.Expect(pod.DeletionTimestamp).To(BeNil(), "filler pod %q should not have been evicted", fp.Name)
							}
						}).WithTimeout(2*time.Minute).WithPolling(10*time.Second).Should(Succeed(), "more than one filler pod was evicted")
					} else {
						evictionNotExpected(ctx, fxt.Client, testPod, fillerPods, fillersNameToUID)
					}
				},
				Entry("default-priority fillers vs default-priority new workload",
					testCase{fillerPodPriorityClassName: "", newPodPriorityClassName: "", evictionExpected: false}),

				Entry("default-priority fillers vs system-node-critical new workload",
					testCase{fillerPodPriorityClassName: "", newPodPriorityClassName: systemNodeCriticalPriorityClassName, evictionExpected: true}),

				Entry("system-node-critical fillers vs default-priority new workload",
					testCase{fillerPodPriorityClassName: systemNodeCriticalPriorityClassName, newPodPriorityClassName: "", evictionExpected: false}),

				Entry("system-node-critical fillers vs system-node-critical new workload",
					testCase{fillerPodPriorityClassName: systemNodeCriticalPriorityClassName, newPodPriorityClassName: systemNodeCriticalPriorityClassName, evictionExpected: false}),

				Entry("custom low-priority fillers vs custom medium-priority new workload",
					testCase{fillerPodPriorityClassName: customLowPriorityClassName, newPodPriorityClassName: customMediumPriorityClassName, evictionExpected: true}),

				Entry("custom medium-priority fillers vs custom low-priority new workload",
					testCase{fillerPodPriorityClassName: customMediumPriorityClassName, newPodPriorityClassName: customLowPriorityClassName, evictionExpected: false}),
			)

			When("filler pods have mixed priorities", func() {
				var targetNRT *nrtv1alpha2.NodeResourceTopology
				BeforeEach(func(ctx context.Context) {
					var err error
					targetNRT, err = e2enrt.FindFromList(nrtList.Items, targetNodeName)
					// error should never happen by now
					Expect(err).ToNot(HaveOccurred(), "no NRT data for target node %q", targetNodeName)
				})

				It("should remain pending when the new pod is not priority enough despite the node-level sufficient space", func(ctx context.Context) {
					By("setting up the cluster for running the test resources")
					// Scheduling all pods including the fillers should be all done by the NUMA-aware scheduler as this is
					// part of testing the preemption functionality.
					// test description:
					// **The most important key for this test is that it will depend on the baseload to calculate the resources requests for filler pods and the
					// preemptor pods.**
					// At this point we know for sure that the node has exactly 2 NUMA zones so we distribute the filler pods with mixed
					// priorities between the two zones:
					// - One default-priority filler pod with two containers, pinned to the first zone; each container with resources requests= baseload
					// - One default-priority filler pod with two containers, pinned to the second zone; each container with resources requests= baseload
					// - One medium-priority filler pod in the first zone; resources requests= all but the baseload; minimum resources requests= 4x baseload
					// - One medium-priority filler pod in the second zone; resources requests= all but the baseload; minimum resources requests= 4x baseload
					// Given the above distribution, we skip the test if any of the zones have less than 2 + 4 + 1 = 7x baseload.
					//
					// The test pod (preemptor), in both test phases, will request 4x the baseload, why? because using this design we know exactly what to
					// expect in terms of correct evictions:
					// - phase-1: low-priority test pod (is higher than the default priority): the pod is qualified to evict the default priority filler pods,
					// and the most free resources state on the node would be:
					// free resources on node level= 6x baseload
					// free resources in zone 1= 3x baseload
					// free resources in zone 2= 3x baseload
					// so the preemptor pod will remain pending because evicting only default-priority pods is not sufficient, and given it is low-priority,
					// it is not qualified to evict the medium-priority filler pods.
					//
					// - phase-2: high-priority test pod: the pod is qualified to evict all of the fillers, but we want to ensure that it evicts the least
					// amount of pods that are sufficient to make the pod fit, and not falsely evict pods even if they have lower priority. Thus one medium-
					// priority filler pod will be evicted and the rest will stay running.
					baseload, err := intbaseload.ForNode(fxt.Client, ctx, targetNodeName)
					Expect(err).ToNot(HaveOccurred(), "cannot get base load for %q", targetNodeName)
					klog.InfoS("node base load", "nodeName", targetNodeName, "resources", baseload.Resources)

					leastEnoughResourcesPerZone := corev1.ResourceList{}
					for resName, resQty := range baseload.Resources {
						// 1 baseload + 2 for default-priority fillers + 4 for test pod
						resQty.Mul(7)
						leastEnoughResourcesPerZone[resName] = resQty
					}
					for idx, zone := range targetNRT.Zones {
						for _, ri := range zone.Resources {
							zoneAvailable := ri.Available
							leastQty := leastEnoughResourcesPerZone[corev1.ResourceName(ri.Name)]
							if zoneAvailable.Cmp(leastQty) < 0 {
								e2efixture.Skipf(fxt, "not enough availableresources in zone %d to fit the test pod: least required resources per zone are %s, found %s", idx, leastQty.String(), zoneAvailable.String())
							}
						}
					}

					// first pod with two containers, pinned to the first zone
					defaultPriorityPodResZone0 := baseload.Resources.DeepCopy()
					defaultPriorityPodResZone0[numacellapi.MakeResourceName(0)] = resource.MustParse("1")
					defaultPriorityPod1 := objects.NewTestPodPause(fxt.Namespace.Name, "default-priority-filler-1")
					defaultPriorityPod1.Spec.SchedulerName = serialconfig.Config.SchedulerName
					defaultPriorityPod1.Spec.Containers[0].Resources = corev1.ResourceRequirements{
						Limits:   defaultPriorityPodResZone0,
						Requests: defaultPriorityPodResZone0,
					}
					containers := []corev1.Container{defaultPriorityPod1.Spec.Containers[0], *defaultPriorityPod1.Spec.Containers[0].DeepCopy()}
					containers[1].Name = "cnt-2"
					defaultPriorityPod1.Spec.Containers = containers

					// second pod with two containers, pinned to the second zone
					defaultPriorityPodResZone1 := baseload.Resources.DeepCopy()
					defaultPriorityPodResZone1[numacellapi.MakeResourceName(1)] = resource.MustParse("1")
					cntResourcesZone1 := corev1.ResourceRequirements{
						Limits:   defaultPriorityPodResZone1,
						Requests: defaultPriorityPodResZone1,
					}
					defaultPriorityPod2 := defaultPriorityPod1.DeepCopy()
					defaultPriorityPod2.Name = "default-priority-filler-2"
					defaultPriorityPod2.Spec.Containers[0].Resources = cntResourcesZone1
					defaultPriorityPod2.Spec.Containers[1].Resources = cntResourcesZone1

					fillerPods := []*corev1.Pod{defaultPriorityPod1, defaultPriorityPod2}

					klog.Info("creating default-priority filler pods")
					Expect(fxt.Client.Create(ctx, defaultPriorityPod1)).To(Succeed(), "cannot create victim pod 1")
					Expect(fxt.Client.Create(ctx, defaultPriorityPod2)).To(Succeed(), "cannot create victim pod 2")
					failedPodIds := e2efixture.WaitForPaddingPodsRunning(ctx, fxt, []*corev1.Pod{defaultPriorityPod1, defaultPriorityPod2})
					Expect(failedPodIds).To(BeEmpty(), "some padding pods have failed to run")

					klog.Info("waiting for the NRT data to settle")
					e2efixture.MustSettleNRT(fxt)
					updatedNRT, err := e2enrt.GetUpdatedForNode(fxt.Client, ctx, *targetNRT, 1*time.Minute)
					Expect(err).ToNot(HaveOccurred())

					klog.Info("creating medium-priority filler pods")
					mediumPriorityPods := []*corev1.Pod{}
					for idx, zone := range updatedNRT.Zones {
						paddingPod, err := makePaddingPod(fxt, fxt.Namespace.Name, targetNodeName, zone, baseload.Resources)
						Expect(err).ToNot(HaveOccurred(), "cannot create padding pod spec for node %q zone %q", targetNodeName, zone.Name)
						paddingPod.Name = fmt.Sprintf("medium-priority-filler-%d", idx+1)
						paddingPod.Spec.PriorityClassName = customMediumPriorityClassName
						paddingPod.Spec.SchedulerName = serialconfig.Config.SchedulerName

						pinnedPod, err := pinPodTo(paddingPod, targetNodeName, zone.Name)
						Expect(err).ToNot(HaveOccurred(), "cannot pin filler pod to node %q zone %q", targetNodeName, zone.Name)

						Expect(fxt.Client.Create(ctx, pinnedPod)).To(Succeed(), "cannot create filler pod for zone %q", zone.Name)
						mediumPriorityPods = append(mediumPriorityPods, pinnedPod)
						fillerPods = append(fillerPods, pinnedPod)
					}

					klog.Info("waiting for medium-priority filler pods to be running")
					failedPodIds = e2efixture.WaitForPaddingPodsRunning(ctx, fxt, mediumPriorityPods)
					Expect(failedPodIds).To(BeEmpty(), "some padding pods have failed to run")

					klog.Info("waiting for the NRT data to settle")
					e2efixture.MustSettleNRT(fxt)

					fillersNameToUID := getNamesToUIDs(ctx, fxt.Client, fillerPods)

					By("phase-1: low-priority test pod should remain pending because evicting only default-priority pods is not sufficient")
					testPodTemplate := objects.NewTestPodPause(fxt.Namespace.Name, "test-workload")
					testPodTemplate.Spec.SchedulerName = serialconfig.Config.SchedulerName
					testPodTemplate.Spec.PriorityClassName = customLowPriorityClassName
					testPodRes := corev1.ResourceList{}
					for resName, resQty := range baseload.Resources {
						resQty.Mul(4)
						testPodRes[resName] = resQty
					}
					testPodTemplate.Spec.Containers[0].Resources = corev1.ResourceRequirements{
						Limits:   testPodRes,
						Requests: testPodRes,
					}

					testPodPhase1 := testPodTemplate.DeepCopy()
					testPodPhase1.Name = "preemptor-phase-1"
					Expect(fxt.Client.Create(ctx, testPodPhase1)).To(Succeed(), "cannot create test workload pod")

					evictionNotExpected(ctx, fxt.Client, testPodPhase1, fillerPods, fillersNameToUID)

					klog.Info("deleting phase-1 test pod")
					Expect(fxt.Client.Delete(ctx, testPodPhase1)).To(Succeed())
					Expect(wait.With(fxt.Client).Timeout(pendingTimeout).ForPodDeleted(ctx, testPodPhase1.Namespace, testPodPhase1.Name)).
						To(Succeed(), "failed to delete test pod")

					By("phase-2: high-priority test pod should become running after evicting only the least amount of filler pods so that the new pod may fit")
					testPodPhase2 := testPodTemplate.DeepCopy()
					testPodPhase2.Name = "preemptor-phase-2"
					testPodPhase2.Spec.PriorityClassName = customHighPriorityClassName
					Expect(fxt.Client.Create(ctx, testPodPhase2)).To(Succeed(), "cannot create preemptor pod phase 2")

					klog.Info("verifying test pod phase 2 becomes running")
					updatedPod, err := wait.With(fxt.Client).Timeout(pendingTimeout).ForPodPhase(ctx, testPodPhase2.Namespace, testPodPhase2.Name, corev1.PodRunning)
					if err != nil {
						_ = objects.LogEventsForPod(fxt.K8sClient, updatedPod.Namespace, updatedPod.Name)
					}
					Expect(err).ToNot(HaveOccurred(), "test pod phase 2 did not become Running after preemption")

					// from earlier steps we already guaranteed that the eviction will happen to one of the medium-priority filler pods because it is the
					// only sufficient option. which also means we need to ensure that the rest of the filler pods are not evicted.
					klog.Info("verifying one of the medium-priority filler pod is evicted and the rest are still running")
					evictedPod := &corev1.Pod{}
					for _, medPod := range mediumPriorityPods {
						pod := &corev1.Pod{}
						err := fxt.Client.Get(ctx, client.ObjectKeyFromObject(medPod), pod)
						if apierrors.IsNotFound(err) {
							evictedPod = medPod
							break
						}
					}
					Expect(evictedPod.Name).ToNot(BeEmpty(), "no medium-priority filler pod was evicted")
					klog.InfoS("evicted pod", "podName", evictedPod.Name)

					keptRunningPods := []*corev1.Pod{}
					for _, pod := range fillerPods {
						if pod.Name == evictedPod.Name {
							continue
						}
						keptRunningPods = append(keptRunningPods, pod)
					}
					klog.Info("verifying the rest of the filler pods continue to run")
					// known bug here: https://redhat.atlassian.net/browse/OCPBUGS-123679. Effect: more than one medium priority filler pod may be evicted.
					Expect(ensurePodsNotEvicted(ctx, fxt.Client, keptRunningPods, fillersNameToUID, 1*time.Minute, 10*time.Second)).
						To(Succeed(), "failed to have the filler pods running")
				})
			})

			When("pods are created in bursts", func() {
				It("should not falsely evict pods because the cache in not yet updated", func(ctx context.Context) {
					// Create a burst of pods with low priority that all requesting the same amount of resources
					// derived from the base load's CPUs. Then additional couple of pods that request the same
					// resources but with higher priority. The goal of this test is to ensure that even when the
					// NRT cache is not updated, the preemption logic also fails and would not evict pods on dirty state.

					baseload, err := intbaseload.ForNode(fxt.Client, ctx, targetNodeName)
					Expect(err).ToNot(HaveOccurred(), "cannot get base load for %q", targetNodeName)
					klog.InfoS("node base load", "nodeName", targetNodeName, "resources", baseload.Resources)

					// the less resources the more challenging it is for the preemption logic on dirty state
					perPodCPURequest := baseload.CPU().DeepCopy()

					targetNRT, err := e2enrt.FindFromList(nrtList.Items, targetNodeName)
					Expect(err).ToNot(HaveOccurred(), "no NRT data for target node %q", targetNodeName)

					totalCPUCount := 0
					for _, zone := range targetNRT.Zones {
						minCount := 0
						for _, ri := range zone.Resources {
							if ri.Name != "cpu" {
								continue
							}

							total := perPodCPURequest.DeepCopy()
							count := 0
							for {
								totalWithBaseload := total.DeepCopy()
								totalWithBaseload.Add(baseload.CPU())
								if ri.Available.Cmp(totalWithBaseload) < 0 {
									// high enough number of pods to trigger a chance of a race and challenge the preemption logic
									if count < 4 {
										e2efixture.Skipf(fxt, "not enough available resources in zone %s to fit the test pods: %s", zone.Name, ri.Available.String())
									}
									break
								}
								count++
								klog.InfoS("current count calculation", "zone", zone.Name, "resourceName", ri.Name, "currentCount", count)
								total.Add(perPodCPURequest.DeepCopy())
							}
							klog.InfoS("pod count per resource", "zone", zone.Name, "resourceName", ri.Name, "currentCount", count, "currenMinCount", minCount)
							if minCount == 0 || count < minCount {
								minCount = count
								klog.InfoS("new min count", "zone", zone.Name, "resourceName", ri.Name, "newMinCount", minCount)
							}
						}
						totalCPUCount += minCount
					}

					podtemplate := objects.NewTestPodPause(fxt.Namespace.Name, "test-workload")
					podtemplate.Spec.SchedulerName = serialconfig.Config.SchedulerName
					podtemplate.Spec.PriorityClassName = customLowPriorityClassName
					singlePodResources := corev1.ResourceList{
						corev1.ResourceName("cpu"):    perPodCPURequest,
						corev1.ResourceName("memory"): resource.MustParse("32Mi"), // arbitrary small memory request
					}

					podtemplate.Spec.Containers[0].Resources = corev1.ResourceRequirements{
						Limits:   singlePodResources,
						Requests: singlePodResources,
					}

					pods := []*corev1.Pod{}
					for i := 0; i < totalCPUCount; i++ {
						pod := podtemplate.DeepCopy()
						pod.Name = fmt.Sprintf("pod-%d", i)

						// last 2 pods make them with high priority
						if i > totalCPUCount-3 {
							pod.Spec.PriorityClassName = customHighPriorityClassName
						}
						Expect(fxt.Client.Create(ctx, pod)).To(Succeed(), "cannot create test workload pod")
						pods = append(pods, pod)
					}

					klog.Info("waiting for the pods to be running")
					failedPodIds := e2efixture.WaitForPaddingPodsRunning(ctx, fxt, pods)
					Expect(failedPodIds).To(BeEmpty(), "some padding pods have failed to run")

					klog.Info("waiting for the NRT data to settle")
					e2efixture.MustSettleNRT(fxt)

					klog.Info("ensure all pods are kept running")
					for _, pod := range pods {
						Expect(fxt.Client.Get(ctx, client.ObjectKeyFromObject(pod), pod)).To(Succeed(), "cannot get pod %q", pod.Name)
						Expect(pod.Status.Phase).To(Equal(corev1.PodRunning), "pod %s/%s is not running", pod.Namespace, pod.Name)
					}
				})
			})
			It("[test_id:90166] should stay pending when preemptionPolicy is Never", Label(label.Tier2), func(ctx context.Context) {
				fillers := saturateTargetNodeZones(ctx, fxt, nrtList.Items, targetNodeName, customLowPriorityClassName)
				zone := nrtInfo.Zones[0]
				fillerCPU := fillers[0].Spec.Containers[0].Resources.Limits[corev1.ResourceCPU]
				waitZoneCPUConsumed(ctx, fxt, targetNodeName, zone, fillerCPU, 1)
				preemptorCPU := cpuForPreemption(ctx, fxt, targetNodeName, zone.Name, fillerCPU, 1)
				preemptor := createPinnedPreemptor(ctx, fxt, "never-preemptor",
					customNeverPriorityClassName, targetNodeName, zone.Name, preemptorCPU)
				expectNoPreemption(ctx, fxt.Client, preemptor, fillers, "preemptionPolicy=Never")
			})

			DescribeTable("preemption under CPU pressure", Label(label.Tier2), func(ctx context.Context, mixedPriority bool) {
				zone := nrtInfo.Zones[0]
				available := zoneResource(zone, string(corev1.ResourceCPU))
				// Whole CPUs preserve Guaranteed QoS; retain at least one free CPU.
				perCPU := *resource.NewQuantity((available.MilliValue()/1000-1)/4, resource.DecimalSI)
				var lows, keepers []*corev1.Pod
				for i := range 4 {
					priority := customLowPriorityClassName
					if mixedPriority && i == 3 {
						priority = customHighPriorityClassName
					}
					res := corev1.ResourceList{corev1.ResourceCPU: perCPU, corev1.ResourceMemory: resource.MustParse("32Mi")}
					pod := newPinnedPreemptionPod(fxt, fmt.Sprintf("filler-%d", i), priority, targetNodeName, zone.Name, res)
					Expect(fxt.Client.Create(ctx, pod)).To(Succeed())
					if priority == customLowPriorityClassName {
						lows = append(lows, pod)
					} else {
						keepers = append(keepers, pod)
					}
				}
				Expect(e2efixture.WaitForPaddingPodsRunning(ctx, fxt, append(lows, keepers...))).To(BeEmpty())
				e2efixture.MustSettleNRT(fxt)
				waitZoneCPUConsumed(ctx, fxt, targetNodeName, zone, perCPU, 4)
				highCPU := cpuForPreemption(ctx, fxt, targetNodeName, zone.Name, perCPU, 2)
				pad := createAndRunPinnedPaddingPod(ctx, fxt, targetNodeName, nrtInfo.Zones[1], baseload.Resources, "medium-filler", customMediumPriorityClassName)
				keepers = append(keepers, pad)
				filledNRT := &nrtv1alpha2.NodeResourceTopology{}
				Expect(fxt.Client.Get(ctx, client.ObjectKey{Name: targetNodeName}, filledNRT)).To(Succeed())
				filledZone, found := zoneByName(filledNRT.Zones, zone.Name)
				Expect(found).To(BeTrue())
				filledCPU := zoneResource(filledZone, string(corev1.ResourceCPU))
				high := createPinnedPreemptor(ctx, fxt, "high-preemptor", customHighPriorityClassName, targetNodeName, zone.Name, highCPU)
				waitPreemptorRunning(ctx, fxt, high)
				if mixedPriority {
					By("verifying the scheduler deployment is healthy")
					scheduler := &nropv1.NUMAResourcesScheduler{}
					Expect(fxt.Client.Get(ctx, objects.NROSchedObjectKey(), scheduler)).To(Succeed())
					deployment, err := podlist.With(fxt.Client).DeploymentByOwnerReference(ctx, scheduler.GetUID())
					Expect(err).ToNot(HaveOccurred())
					_, err = wait.With(fxt.Client).Interval(10*time.Second).Timeout(time.Minute).ForDeploymentComplete(ctx, deployment)
					Expect(err).ToNot(HaveOccurred(), "scheduler deployment did not become ready")
				}
				evicted := 0
				var survivors []*corev1.Pod
				for _, low := range lows {
					pod := &corev1.Pod{}
					err := fxt.Client.Get(ctx, client.ObjectKeyFromObject(low), pod)
					if apierrors.IsNotFound(err) {
						evicted++
						continue
					}
					Expect(err).ToNot(HaveOccurred())
					if pod.DeletionTimestamp != nil {
						evicted++
						continue
					}
					survivors = append(survivors, low)
				}
				Expect(evicted).To(BeNumerically(">=", 2), "high-priority pod must evict multiple low-priority fillers")
				for _, survivor := range survivors {
					pod := &corev1.Pod{}
					Expect(fxt.Client.Get(ctx, client.ObjectKeyFromObject(survivor), pod)).To(Succeed())
					Expect(pod.UID).To(Equal(survivor.UID))
					Expect(pod.DeletionTimestamp).To(BeNil())
					Expect(pod.Status.Phase).To(Equal(corev1.PodRunning))
				}
				Consistently(ctx, func(g Gomega) {
					for _, keeper := range keepers {
						pod := &corev1.Pod{}
						g.Expect(fxt.Client.Get(ctx, client.ObjectKeyFromObject(keeper), pod)).To(Succeed())
						g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning), "filler %s must remain running", keeper.Name)
						g.Expect(pod.DeletionTimestamp).To(BeNil(), "filler %s must not be evicted", keeper.Name)
					}
				}).WithTimeout(time.Minute).WithPolling(10 * time.Second).Should(Succeed())
				expectedCPU := filledCPU.DeepCopy()
				releasedCPU := perCPU.DeepCopy()
				releasedCPU.Mul(int64(evicted))
				expectedCPU.Add(releasedCPU)
				expectedCPU.Sub(highCPU)
				Eventually(ctx, func(g Gomega) {
					nrt := &nrtv1alpha2.NodeResourceTopology{}
					g.Expect(fxt.Client.Get(ctx, client.ObjectKey{Name: targetNodeName}, nrt)).To(Succeed())
					liveZone, found := zoneByName(nrt.Zones, zone.Name)
					g.Expect(found).To(BeTrue())
					liveCPU := zoneResource(liveZone, string(corev1.ResourceCPU))
					g.Expect(liveCPU.Cmp(expectedCPU)).To(Equal(0), "NRT must reflect CPU released by the evicted fillers and used by the preemptor")
				}).WithTimeout(pendingTimeout).WithPolling(5 * time.Second).Should(Succeed())
			},
				Entry("[test_id:90168] should preempt multiple low-priority fillers for one high-priority pod", false),
				Entry("[test_id:90171] should preempt correctly under mixed-priority node pressure", true),
			)

			It("[test_id:90172] deployment low-priority fillers vs high-priority preemptor lifecycle", Label(label.Tier2), func(ctx context.Context) {
				e2efixture.By("deployment lifecycle preemption on target node %q", targetNodeName)
				packed, other := nrtInfo.Zones[0], nrtInfo.Zones[1]
				packedCPU := zoneResource(packed, string(corev1.ResourceCPU))
				otherZoneCPU := zoneResource(other, string(corev1.ResourceCPU))
				if otherZoneCPU.MilliValue()/1000 < packedCPU.MilliValue()/1000 {
					packed, other = other, packed
					packedCPU = otherZoneCPU
				}
				packedCores := packedCPU.MilliValue() / 1000
				// 3 replicas of R fill 3/4 of the smaller zone. High is half that zone:
				// it does not fit beside the 3 replicas, and it does fit after one is removed.
				replicaCores := packedCores / 4
				highCores := packedCores - 2*replicaCores
				if replicaCores < 1 || highCores <= packedCores-3*replicaCores {
					e2efixture.Skipf(fxt, "zone %s has %d cores, too small to pack 3 deployment replicas and still require preemption", packed.Name, packedCores)
				}
				mem := nonConstrainingMemory(nrtInfo.Zones)
				zoneID, err := e2enrt.GetZoneIDFromName(packed.Name)
				Expect(err).ToNot(HaveOccurred())
				replicaRes := corev1.ResourceList{
					corev1.ResourceCPU:                   *resource.NewQuantity(replicaCores, resource.DecimalSI),
					corev1.ResourceMemory:                mem,
					numacellapi.MakeResourceName(zoneID): resource.MustParse("1"),
				}
				podSpec := newPreemptionPod(fxt, "pause", customLowPriorityClassName, targetNodeName, replicaRes).Spec
				labels := map[string]string{"test": "deployment-fillers"}
				dp := objects.NewTestDeploymentWithPodSpec(1, labels, map[string]string{corev1.LabelHostname: targetNodeName}, fxt.Namespace.Name, "low-fillers-deploy", podSpec)
				e2efixture.By("low-priority deployment replica pod resources: %s", e2ereslist.ToString(replicaRes))
				Expect(fxt.Client.Create(ctx, dp)).To(Succeed())
				By("waiting for the first deployment replica")
				_, err = wait.With(fxt.Client).Interval(10*time.Second).Timeout(pendingTimeout).ForDeploymentComplete(ctx, dp)
				Expect(err).ToNot(HaveOccurred(), "first deployment replica did not become available")
				e2efixture.MustSettleNRT(fxt)

				// Scale one replica at a time so NRT can settle between scheduling decisions.
				for _, n := range []int32{2, 3} {
					e2efixture.By("scaling deployment to %d replicas on node %q", n, targetNodeName)
					Eventually(func() error {
						if err := fxt.Client.Get(ctx, client.ObjectKeyFromObject(dp), dp); err != nil {
							return err
						}
						dp.Spec.Replicas = ptr.To(n)
						return fxt.Client.Update(ctx, dp)
					}).WithPolling(time.Second).WithTimeout(time.Minute).Should(Succeed(), "cannot scale deployment to %d replicas", n)
					_, err := wait.With(fxt.Client).Interval(10*time.Second).Timeout(pendingTimeout).ForDeploymentComplete(ctx, dp)
					Expect(err).ToNot(HaveOccurred(), "deployment replicas=%d did not become available", n)
					e2efixture.MustSettleNRT(fxt)
				}

				var updatedNRT nrtv1alpha2.NodeResourceTopologyList
				Expect(fxt.Client.List(ctx, &updatedNRT)).To(Succeed())
				live, err := e2enrt.FindFromList(updatedNRT.Items, targetNodeName)
				Expect(err).ToNot(HaveOccurred())
				otherLive, ok := zoneByName(live.Zones, other.Name)
				if !ok {
					e2efixture.Skipf(fxt, "zone %s missing after deployment settled", other.Name)
				}
				// Keep the other zone's free CPU below the high pod. Replicas are numacell-pinned
				// to the packed zone, so the replacement waits there until the high pod is deleted.
				otherMem := zoneResource(otherLive, string(corev1.ResourceMemory))
				leaveMem := otherMem.DeepCopy()
				leaveMem.Sub(mem)
				otherCPU := zoneResource(otherLive, string(corev1.ResourceCPU))
				if otherCPU.MilliValue()/1000 <= replicaCores || leaveMem.Sign() <= 0 {
					e2efixture.Skipf(fxt, "zone %s has cpu=%s memory=%s, cannot park a filler and still leave a replica-sized hole", other.Name, otherCPU.String(), otherMem.String())
				}
				leave := corev1.ResourceList{
					corev1.ResourceCPU:    *resource.NewQuantity(replicaCores, resource.DecimalSI),
					corev1.ResourceMemory: leaveMem,
				}
				By("filling the other zone so the high pod cannot escape the packed zone")
				filler := createAndRunPinnedPaddingPod(ctx, fxt, targetNodeName, otherLive, leave, "zone-keeper", customHighPriorityClassName)

				victimPods, err := podlist.With(fxt.Client).ByDeployment(ctx, *dp)
				Expect(err).ToNot(HaveOccurred())
				Expect(victimPods).To(HaveLen(3))
				victims := podlist.ToPods(victimPods)

				highRes := corev1.ResourceList{
					corev1.ResourceCPU:                   *resource.NewQuantity(highCores, resource.DecimalSI),
					corev1.ResourceMemory:                mem.DeepCopy(),
					numacellapi.MakeResourceName(zoneID): resource.MustParse("1"),
				}
				e2efixture.By("high-priority preemptor requesting %s on zone %s (replica=%d cores)", e2ereslist.ToString(highRes), packed.Name, replicaCores)
				By("creating high-priority preemptor (expect deployment pod preemption)")
				high := newPreemptionPod(fxt, "high-preemptor", customHighPriorityClassName, targetNodeName, highRes)
				Expect(fxt.Client.Create(ctx, high)).To(Succeed())
				By("waiting for at least one deployment pod to be preempted")
				Eventually(ctx, func(g Gomega) {
					evicted := 0
					for _, victim := range victims {
						pod := &corev1.Pod{}
						err := fxt.Client.Get(ctx, client.ObjectKeyFromObject(victim), pod)
						if apierrors.IsNotFound(err) {
							evicted++
							continue
						}
						g.Expect(err).ToNot(HaveOccurred())
						if pod.DeletionTimestamp != nil {
							evicted++
						}
					}
					g.Expect(evicted).To(BeNumerically(">=", 1), "no deployment pod was preempted")
				}).WithTimeout(pendingTimeout).WithPolling(10 * time.Second).Should(Succeed())
				waitPreemptorRunning(ctx, fxt, high)

				By("replacement stays pending while the high pod holds the packed zone")
				originalUIDs := sets.New[types.UID]()
				for _, victim := range victims {
					originalUIDs.Insert(victim.UID)
				}
				var replacement *corev1.Pod
				Eventually(ctx, func(g Gomega) {
					replacement = nil
					pods, err := podlist.With(fxt.Client).ByDeployment(ctx, *dp)
					g.Expect(err).ToNot(HaveOccurred())
					for _, pod := range pods {
						if !originalUIDs.Has(pod.UID) && pod.DeletionTimestamp == nil && pod.Status.Phase == corev1.PodPending && pod.Spec.NodeName == "" {
							replacement = pod.DeepCopy()
							break
						}
					}
					g.Expect(replacement).ToNot(BeNil(), "deployment must create an unschedulable replacement")
				}).WithTimeout(pendingTimeout).WithPolling(5 * time.Second).Should(Succeed())
				Consistently(ctx, func(g Gomega) {
					got := &corev1.Pod{}
					g.Expect(fxt.Client.Get(ctx, client.ObjectKeyFromObject(replacement), got)).To(Succeed())
					g.Expect(got.UID).To(Equal(replacement.UID))
					g.Expect(got.Status.Phase).To(Equal(corev1.PodPending))
					g.Expect(got.Spec.NodeName).To(BeEmpty())
					failedPods, _ := wait.With(fxt.Client).Timeout(time.Second).ForPodsAllRunning(ctx, []*corev1.Pod{high})
					g.Expect(failedPods).To(BeEmpty(), "high-priority pod must remain running")
				}).WithTimeout(30 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
				failedPods, _ := wait.With(fxt.Client).Timeout(time.Second).ForPodsAllRunning(ctx, []*corev1.Pod{filler})
				Expect(failedPods).To(BeEmpty(), "high-priority keeper on the other zone must remain running")

				By("deleting the high-priority pod after lifecycle preemption")
				Expect(fxt.Client.Delete(ctx, high)).To(Succeed())
				Expect(wait.With(fxt.Client).Timeout(pendingTimeout).ForPodDeleted(ctx, high.Namespace, high.Name)).To(Succeed())
				_, err = wait.With(fxt.Client).Interval(10*time.Second).Timeout(pendingTimeout).ForDeploymentComplete(ctx, dp)
				Expect(err).ToNot(HaveOccurred(), "deployment replicas did not recover after preemptor deletion")
				got := &corev1.Pod{}
				Expect(fxt.Client.Get(ctx, client.ObjectKeyFromObject(replacement), got)).To(Succeed())
				Expect(got.UID).To(Equal(replacement.UID), "the pending replacement must be the pod that recovers")
				Expect(got.Status.Phase).To(Equal(corev1.PodRunning))
			})

			It("[test_id:90173] mixed-priority fillers vs medium-priority new workload", Label(label.Tier2), func(ctx context.Context) {
				low := createAndRunPinnedPaddingPod(ctx, fxt, targetNodeName, nrtInfo.Zones[0], baseload.Resources, "low-filler", customLowPriorityClassName)
				highFiller := createAndRunPinnedPaddingPod(ctx, fxt, targetNodeName, nrtInfo.Zones[1], baseload.Resources, "high-filler", customHighPriorityClassName)
				medCPU := cpuForPreemption(ctx, fxt, targetNodeName, nrtInfo.Zones[0].Name, low.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU], 1)
				med := createPinnedPreemptor(ctx, fxt, "medium-preemptor", customMediumPriorityClassName, targetNodeName, nrtInfo.Zones[0].Name, medCPU)
				evictAndRunPreemptor(ctx, fxt, []*corev1.Pod{low}, 1, med)
				failedPods, _ := wait.With(fxt.Client).Timeout(time.Second).ForPodsAllRunning(ctx, []*corev1.Pod{highFiller})
				Expect(failedPods).To(BeEmpty(), "high-priority filler must remain running")
			})

			It("[test_id:90174] should preempt mixed-QoS fillers for multi-container pod", Label(label.Tier2, "tmscope:cnt"), func(ctx context.Context) {
				scope, _ := attribute.Get(nrtInfo.Attributes, intnrt.TopologyManagerScopeAttribute)
				if scope.Value != "container" {
					e2efixture.Skipf(fxt, "mixed-QoS multi-container preemption requires container scope, found %q", scope.Value)
				}

				zone0ID, err := e2enrt.GetZoneIDFromName(nrtInfo.Zones[0].Name)
				Expect(err).ToNot(HaveOccurred())
				zone0Device := numacellapi.MakeResourceName(zone0ID)
				zone0Devices := zoneResource(nrtInfo.Zones[0], string(zone0Device))

				// Leave room for a filler that should survive the two required evictions.
				survivorRes := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("64Mi")}
				leave := baseload.Resources.DeepCopy()
				e2ereslist.AddInPlace(leave, survivorRes)
				gu := createPinnedPaddingPod(ctx, fxt, targetNodeName, nrtInfo.Zones[0], leave, "gu-filler", customLowPriorityClassName)
				survivor := newPinnedPreemptionPod(fxt, "low-survivor", customLowPriorityClassName, targetNodeName, nrtInfo.Zones[0].Name, survivorRes)
				Expect(fxt.Client.Create(ctx, survivor)).To(Succeed())

				zoneID, err := e2enrt.GetZoneIDFromName(nrtInfo.Zones[1].Name)
				Expect(err).ToNot(HaveOccurred())
				device := numacellapi.MakeResourceName(zoneID)
				deviceCount := zoneResource(nrtInfo.Zones[1], string(device))
				Expect(deviceCount.Sign()).To(BeNumerically(">", 0), "numacell devices must be available on the second zone")
				bu := objects.NewTestPodPauseMultiContainer(fxt.Namespace.Name, "bu-filler", int(deviceCount.Value()))
				bu.Spec.SchedulerName = serialconfig.Config.SchedulerName
				bu.Spec.PriorityClassName = customLowPriorityClassName
				bu.Spec.NodeSelector = map[string]string{corev1.LabelHostname: targetNodeName}
				// The numacell plugin allocates one device per container, so use one container per cell.
				for i := range bu.Spec.Containers {
					buRes := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("64Mi"), device: resource.MustParse("1")}
					bu.Spec.Containers[i].Resources = corev1.ResourceRequirements{Limits: buRes.DeepCopy(), Requests: buRes.DeepCopy()}
					delete(bu.Spec.Containers[i].Resources.Limits, corev1.ResourceMemory)
				}

				Expect(fxt.Client.Create(ctx, bu)).To(Succeed())
				Expect(e2efixture.WaitForPaddingPodsRunning(ctx, fxt, []*corev1.Pod{gu, bu, survivor})).To(BeEmpty())
				e2efixture.MustSettleNRT(fxt)
				Expect(fxt.Client.Get(ctx, client.ObjectKeyFromObject(gu), gu)).To(Succeed())
				Expect(gu.Status.QOSClass).To(Equal(corev1.PodQOSGuaranteed))
				Expect(fxt.Client.Get(ctx, client.ObjectKeyFromObject(bu), bu)).To(Succeed())
				Expect(bu.Status.QOSClass).To(Equal(corev1.PodQOSBurstable))

				guCPU := gu.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU]
				waitZoneCPUConsumed(ctx, fxt, targetNodeName, nrtInfo.Zones[0], guCPU, 1)
				preemptorCPU := cpuForPreemption(ctx, fxt, targetNodeName, nrtInfo.Zones[0].Name, guCPU, 1)

				cnt0 := gu.Spec.Containers[0].Resources.Limits.DeepCopy()
				cnt0[corev1.ResourceCPU] = preemptorCPU
				cnt1 := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("64Mi"), device: resource.MustParse("1")}
				preemptor := objects.NewTestPodPauseMultiContainer(fxt.Namespace.Name, "multi-preemptor", 2)
				preemptor.Spec.SchedulerName = serialconfig.Config.SchedulerName
				preemptor.Spec.PriorityClassName = customHighPriorityClassName
				preemptor.Spec.NodeSelector = map[string]string{corev1.LabelHostname: targetNodeName}
				preemptor.Spec.Containers[0].Resources = corev1.ResourceRequirements{Limits: cnt0, Requests: cnt0}
				preemptor.Spec.Containers[1].Resources = corev1.ResourceRequirements{Limits: cnt1, Requests: cnt1}
				Expect(fxt.Client.Create(ctx, preemptor)).To(Succeed())
				evictAndRunPreemptor(ctx, fxt, []*corev1.Pod{gu, bu}, 2, preemptor)
				Consistently(ctx, func(g Gomega) {
					pod := &corev1.Pod{}
					g.Expect(fxt.Client.Get(ctx, client.ObjectKeyFromObject(survivor), pod)).To(Succeed())
					g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning), "low-priority survivor must remain running")
					g.Expect(pod.DeletionTimestamp).To(BeNil(), "low-priority survivor must not be evicted")
				}).WithTimeout(time.Minute).WithPolling(10 * time.Second).Should(Succeed())

				// Running containers must have received their requested zone-specific devices.
				want0 := zone0Devices.DeepCopy()
				want0.Sub(resource.MustParse("2")) // survivor and preemptor container 0
				want1 := deviceCount.DeepCopy()
				want1.Sub(resource.MustParse("1")) // preemptor container 1
				Eventually(ctx, func(g Gomega) {
					nrt := &nrtv1alpha2.NodeResourceTopology{}
					g.Expect(fxt.Client.Get(ctx, client.ObjectKey{Name: targetNodeName}, nrt)).To(Succeed())
					zone0, found := zoneByName(nrt.Zones, nrtInfo.Zones[0].Name)
					g.Expect(found).To(BeTrue())
					zone1, found := zoneByName(nrt.Zones, nrtInfo.Zones[1].Name)
					g.Expect(found).To(BeTrue())
					got0 := zoneResource(zone0, string(zone0Device))
					got1 := zoneResource(zone1, string(device))
					g.Expect(got0.Cmp(want0)).To(Equal(0), "zone 0 numacell allocation")
					g.Expect(got1.Cmp(want1)).To(Equal(0), "zone 1 numacell allocation")
				}).WithTimeout(pendingTimeout).WithPolling(5 * time.Second).Should(Succeed())
			})

			It("[test_id:90546] with non-restartable init should not falsely evict victim", Label(label.Tier2), func(ctx context.Context) {
				e2efixture.By("non-restartable init-container preemption on node %q", targetNodeName)
				deviceName := e2efixture.GetDeviceType1Name()
				if deviceName == "" {
					e2efixture.Skipf(fxt, "E2E_NROP_DEVICE_TYPE_1 is not set")
				}
				e2efixture.By("using device resource %q", deviceName)
				devAvail := zoneResource(nrtInfo.Zones[0], deviceName)
				devAvail.Add(zoneResource(nrtInfo.Zones[1], deviceName))
				if devAvail.Cmp(resource.MustParse("2")) < 0 {
					e2efixture.Skipf(fxt, "need at least 2 %s on %s", deviceName, targetNodeName)
				}

				initRes := corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("1"),
					corev1.ResourceMemory:           resource.MustParse("32Mi"),
					corev1.ResourceName(deviceName): resource.MustParse("1"),
				}
				app0 := corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("5"),
					corev1.ResourceMemory: resource.MustParse("64Mi"),
				}
				app1 := corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("3"),
					corev1.ResourceMemory: resource.MustParse("64Mi"),
				}
				low := objects.NewTestPodPauseMultiContainer(fxt.Namespace.Name, "low-init-victim", 2)
				low.Spec.SchedulerName = serialconfig.Config.SchedulerName
				low.Spec.PriorityClassName = customLowPriorityClassName
				low.Spec.NodeSelector = map[string]string{corev1.LabelHostname: targetNodeName}
				low.Spec.Containers[0].Resources = corev1.ResourceRequirements{Limits: app0, Requests: app0}
				low.Spec.Containers[1].Resources = corev1.ResourceRequirements{Limits: app1, Requests: app1}
				low.Spec.InitContainers = []corev1.Container{{
					Name:      "init-device",
					Image:     images.GetPauseImage(),
					Resources: corev1.ResourceRequirements{Limits: initRes, Requests: initRes},
					Command:   []string{"/bin/sleep", "1"},
				}}
				By("creating low-priority victim with init container requesting a device")
				Expect(fxt.Client.Create(ctx, low)).To(Succeed())
				Expect(e2efixture.WaitForPaddingPodsRunning(ctx, fxt, []*corev1.Pod{low})).To(BeEmpty())

				By("verifying the init container completed successfully")
				Expect(fxt.Client.Get(ctx, client.ObjectKeyFromObject(low), low)).To(Succeed())
				Expect(low.Status.InitContainerStatuses).To(HaveLen(1))
				Expect(low.Status.InitContainerStatuses[0].State.Terminated).ToNot(BeNil())
				Expect(low.Status.InitContainerStatuses[0].State.Terminated.ExitCode).To(BeZero())

				By("holding the remaining devices without preempting the init-container victim")
				var holders []*corev1.Pod
				nrtList := e2efixture.MustSettleNRT(fxt)
				nrt, err := e2enrt.FindFromList(nrtList.Items, targetNodeName)
				Expect(err).ToNot(HaveOccurred())
				remaining := remainingNodeResource(ctx, fxt, targetNodeName, corev1.ResourceName(deviceName))
				zones := slices.Clone(nrt.Zones)
				slices.SortFunc(zones, func(a, b nrtv1alpha2.Zone) int {
					aDevices := zoneResource(a, deviceName)
					bDevices := zoneResource(b, deviceName)
					return bDevices.Cmp(aDevices)
				})
				Expect(zones).To(HaveLen(2))
				By("creating device holders one at a time and waiting for NRT to settle")
				for i, zone := range zones {
					count := remaining.DeepCopy()
					if i == 0 {
						count.Sub(zoneResource(zones[1], deviceName))
					}
					if count.Sign() <= 0 {
						continue
					}
					available := zoneResource(zone, deviceName)
					if count.Cmp(available) > 0 {
						count = available
					}
					res := corev1.ResourceList{
						corev1.ResourceCPU:              resource.MustParse("1"),
						corev1.ResourceMemory:           resource.MustParse("64Mi"),
						corev1.ResourceName(deviceName): count,
					}
					holder := newPreemptionPod(fxt, "device-holder-"+zone.Name, customNeverPriorityClassName, targetNodeName, res)
					Expect(fxt.Client.Create(ctx, holder)).To(Succeed())
					waitPreemptorRunning(ctx, fxt, holder)
					e2efixture.MustSettleNRT(fxt)
					holders = append(holders, holder)
					remaining.Sub(count)
				}
				Expect(remaining.IsZero()).To(BeTrue(), "device holders must exhaust node-level device requests")
				By("verifying a device is available in NRT despite the node-level reservation")
				Eventually(ctx, func(g Gomega) {
					current := &nrtv1alpha2.NodeResourceTopology{}
					g.Expect(fxt.Client.Get(ctx, client.ObjectKey{Name: targetNodeName}, current)).To(Succeed())
					available := resource.MustParse("0")
					for _, zone := range current.Zones {
						available.Add(zoneResource(zone, deviceName))
					}
					g.Expect(available.CmpInt64(1)).To(BeNumerically(">=", 0), "completed init container must leave a device available")
				}).WithTimeout(pendingTimeout).WithPolling(5 * time.Second).Should(Succeed())

				medRes := corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("3"),
					corev1.ResourceMemory:           resource.MustParse("64Mi"),
					corev1.ResourceName(deviceName): resource.MustParse("1"),
				}
				med := newPreemptionPod(fxt, "medium-preemptor", customMediumPriorityClassName, targetNodeName, medRes)
				e2efixture.By("medium preemptor requesting %s", e2ereslist.ToString(medRes))
				keep := append([]*corev1.Pod{low}, holders...)

				By("creating medium-priority preemptor")
				Expect(fxt.Client.Create(ctx, med)).To(Succeed())
				By("verifying medium preemptor stays Pending and victim is not falsely evicted")
				expectNoPreemption(ctx, fxt.Client, med, keep, "Preemption is not helpful for scheduling")
			})

			It("[test_id:90175] with restartable init should evict victim and schedule preemptor", Label(label.Tier2), func(ctx context.Context) {
				e2efixture.By("restartable init-container preemption on node %q", targetNodeName)
				deviceName := e2efixture.GetDeviceType1Name()
				if deviceName == "" {
					e2efixture.Skipf(fxt, "E2E_NROP_DEVICE_TYPE_1 is not set")
				}
				e2efixture.By("using device resource %q", deviceName)
				devAvail := zoneResource(nrtInfo.Zones[0], deviceName)
				devAvail.Add(zoneResource(nrtInfo.Zones[1], deviceName))
				if devAvail.Cmp(resource.MustParse("2")) < 0 {
					e2efixture.Skipf(fxt, "need at least 2 %s on %s", deviceName, targetNodeName)
				}

				initRes := corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("1"),
					corev1.ResourceMemory:           resource.MustParse("32Mi"),
					corev1.ResourceName(deviceName): resource.MustParse("1"),
				}
				app0 := corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("5"),
					corev1.ResourceMemory: resource.MustParse("64Mi"),
				}
				app1 := corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("3"),
					corev1.ResourceMemory: resource.MustParse("64Mi"),
				}
				low := objects.NewTestPodPauseMultiContainer(fxt.Namespace.Name, "low-init-victim", 2)
				low.Spec.SchedulerName = serialconfig.Config.SchedulerName
				low.Spec.PriorityClassName = customLowPriorityClassName
				low.Spec.Containers[0].Resources = corev1.ResourceRequirements{Limits: app0, Requests: app0}
				low.Spec.Containers[1].Resources = corev1.ResourceRequirements{Limits: app1, Requests: app1}
				var err error
				low, err = pinPodTo(low, targetNodeName, nrtInfo.Zones[0].Name)
				Expect(err).ToNot(HaveOccurred())
				low.Spec.InitContainers = []corev1.Container{{
					Name:          "init-device",
					Image:         images.GetPauseImage(),
					Resources:     corev1.ResourceRequirements{Limits: initRes, Requests: initRes},
					RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways),
					Command:       []string{images.PauseCommand},
				}}
				By("creating low-priority victim with init container holding device")
				Expect(fxt.Client.Create(ctx, low)).To(Succeed())
				Expect(e2efixture.WaitForPaddingPodsRunning(ctx, fxt, []*corev1.Pod{low})).To(BeEmpty())

				By("holding the remaining devices without preempting the init-container victim")
				holders := holdRemainingDevicesOnNode(ctx, fxt, targetNodeName, deviceName)

				medRes := corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("3"),
					corev1.ResourceMemory:           resource.MustParse("64Mi"),
					corev1.ResourceName(deviceName): resource.MustParse("1"),
				}
				med := newPreemptionPod(fxt, "medium-preemptor", customMediumPriorityClassName, targetNodeName, medRes)
				e2efixture.By("medium preemptor requesting %s", e2ereslist.ToString(medRes))

				By("creating medium-priority preemptor")
				Expect(fxt.Client.Create(ctx, med)).To(Succeed())
				evictAndRunPreemptor(ctx, fxt, []*corev1.Pod{low}, 1, med)
				Consistently(ctx, func(g Gomega) {
					failedPods, _ := wait.With(fxt.Client).Timeout(time.Second).ForPodsAllRunning(ctx, holders)
					g.Expect(failedPods).To(BeEmpty(), "all pods must remain running")
				}).WithTimeout(time.Minute).WithPolling(10 * time.Second).Should(Succeed())
			})

			It("[test_id:90176] should preempt correctly under default-scheduler pod churn", Label(label.Tier2), func(ctx context.Context) {
				newForeignPod := func(name string) *corev1.Pod {
					pod := newPinnedPreemptionPod(fxt, name, customNeverPriorityClassName, targetNodeName, nrtInfo.Zones[1].Name, corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("64Mi")})
					pod.Spec.SchedulerName = corev1.DefaultSchedulerName
					return pod
				}
				foreign := newForeignPod("foreign-initial")
				Expect(fxt.Client.Create(ctx, foreign)).To(Succeed())
				Expect(e2efixture.WaitForPaddingPodsRunning(ctx, fxt, []*corev1.Pod{foreign})).To(BeEmpty())
				e2efixture.MustSettleNRT(fxt)
				// Size fillers while the foreign pod is present, leaving room for its replacement.
				var updatedNRT nrtv1alpha2.NodeResourceTopologyList
				Expect(fxt.Client.List(ctx, &updatedNRT)).To(Succeed())
				fillers := saturateTargetNodeZones(ctx, fxt, updatedNRT.Items, targetNodeName, customLowPriorityClassName)
				initialNRT, err := e2enrt.FindFromList(updatedNRT.Items, targetNodeName)
				Expect(err).ToNot(HaveOccurred())
				for i, zone := range initialNRT.Zones {
					waitZoneCPUConsumed(ctx, fxt, targetNodeName, zone, fillers[i].Spec.Containers[0].Resources.Requests[corev1.ResourceCPU], 1)
				}
				lowCPU := fillers[0].Spec.Containers[0].Resources.Limits[corev1.ResourceCPU]
				highCPU := cpuForPreemption(ctx, fxt, targetNodeName, nrtInfo.Zones[0].Name, lowCPU, 1)

				By("changing exclusive resources through the default scheduler while preemption proceeds")
				high := createPinnedPreemptor(ctx, fxt, "high-preemptor", customHighPriorityClassName, targetNodeName, nrtInfo.Zones[0].Name, highCPU)
				preemptorWaiting := func() bool {
					pod := &corev1.Pod{}
					Expect(fxt.Client.Get(ctx, client.ObjectKeyFromObject(high), pod)).To(Succeed())
					if pod.Status.Phase != corev1.PodPending {
						return false
					}
					for _, condition := range pod.Status.Conditions {
						if condition.Type == corev1.PodScheduled && condition.Status == corev1.ConditionFalse && condition.Reason == "Unschedulable" {
							return true
						}
					}
					return false
				}
				Eventually(ctx, preemptorWaiting).
					WithTimeout(pendingTimeout).
					WithPolling(5*time.Second).
					Should(BeTrue(), "preemptor was not observed unschedulable before churn")
				Expect(fxt.Client.Delete(ctx, foreign)).To(Succeed())
				Expect(wait.With(fxt.Client).Timeout(pendingTimeout).ForPodDeleted(ctx, foreign.Namespace, foreign.Name)).To(Succeed())

				foreign = newForeignPod("foreign-replacement")
				Expect(fxt.Client.Create(ctx, foreign)).To(Succeed())
				waitPreemptorRunning(ctx, fxt, foreign)
				By("waiting for preemption after default-scheduler churn")
				evictAndRunPreemptor(ctx, fxt, fillers, 1, high)
				failedPods, _ := wait.With(fxt.Client).Timeout(time.Second).ForPodsAllRunning(ctx, []*corev1.Pod{foreign})
				Expect(failedPods).To(BeEmpty(), "foreign pod must remain running")
			})

			It("[test_id:90177] should handle cascading preemption across priority levels", Label(label.Tier2), func(ctx context.Context) {
				e2efixture.By("cascading preemption on target node %q", targetNodeName)

				zone0 := nrtInfo.Zones[0]
				createAndRunPinnedPaddingPod(ctx, fxt, targetNodeName, nrtInfo.Zones[1], baseload.Resources, "high-keeper", customHighPriorityClassName)
				low := createAndRunPinnedPaddingPod(ctx, fxt, targetNodeName, zone0, baseload.Resources, "low-filler", customLowPriorityClassName)
				lowCPU := low.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU]

				By("wave 1: medium preemptor takes the low filler's CPU on the same zone")
				medCPU := cpuForPreemption(ctx, fxt, targetNodeName, zone0.Name, lowCPU, 1)
				med := createPinnedPreemptor(ctx, fxt, "medium-preemptor", customMediumPriorityClassName, targetNodeName, zone0.Name, medCPU)
				evictAndRunPreemptor(ctx, fxt, []*corev1.Pod{low}, 1, med)
				e2efixture.MustSettleNRT(fxt)
				By("verifying NUMA placement metadata and zone CPU accounting")
				expectedCPU := zoneResource(zone0, string(corev1.ResourceCPU))
				expectedCPU.Sub(medCPU)
				Eventually(ctx, func(g Gomega) {
					nrt := &nrtv1alpha2.NodeResourceTopology{}
					g.Expect(fxt.Client.Get(ctx, client.ObjectKey{Name: targetNodeName}, nrt)).To(Succeed())
					metadata, found := attribute.Get(nrt.Attributes, numaplacement.AttributeMetadata)
					g.Expect(found).To(BeTrue(), "NRT must report NUMA placement")
					var placement numaplacement.Payload
					g.Expect(numaplacement.UnpackMetadataInto(&placement, metadata.Value)).To(Succeed())
					g.Expect(placement.Containers).To(BeNumerically(">=", 2), "NRT must report at least two containers")
					liveZone, found := zoneByName(nrt.Zones, zone0.Name)
					g.Expect(found).To(BeTrue())
					liveCPU := zoneResource(liveZone, string(corev1.ResourceCPU))
					g.Expect(liveCPU.Cmp(expectedCPU)).To(Equal(0), "NRT must account for the medium pod's CPU on %s", zone0.Name)
				}).WithTimeout(pendingTimeout).WithPolling(5 * time.Second).Should(Succeed())

				By("wave 2: high preemptor evicts the medium pod that now holds the zone")
				medCPU = med.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU]
				highCPU := cpuForPreemption(ctx, fxt, targetNodeName, zone0.Name, medCPU, 1)
				high := createPinnedPreemptor(ctx, fxt, "high-preemptor", customHighPriorityClassName, targetNodeName, zone0.Name, highCPU)
				evictAndRunPreemptor(ctx, fxt, []*corev1.Pod{med}, 1, high)
			})

			It("[test_id:90178] should preempt when memory is the constraining resource", Label(label.Tier2), func(ctx context.Context) {
				e2efixture.By("memory-constrained preemption on target node %q", targetNodeName)
				minMem := zoneResource(nrtInfo.Zones[0], string(corev1.ResourceMemory))
				maxMem := zoneResource(nrtInfo.Zones[1], string(corev1.ResourceMemory))
				if minMem.Cmp(maxMem) > 0 {
					minMem, maxMem = maxMem, minMem
				}
				cpu0 := zoneResource(nrtInfo.Zones[0], string(corev1.ResourceCPU))
				cpu1 := zoneResource(nrtInfo.Zones[1], string(corev1.ResourceCPU))
				minCores := min(cpu0.MilliValue(), cpu1.MilliValue()) / 1000
				// Each filler occupies most of a zone. The preemptor fits only after
				// removing one filler, while its single CPU leaves CPU capacity spare.
				oneGiB := resource.MustParse("1Gi")
				giBytes := oneGiB.Value()
				lowBytes := (minMem.Value() * 2 / 3) / giBytes * giBytes
				highBytes := (minMem.Value() / 2) / giBytes * giBytes
				if minCores < 4 || lowBytes <= highBytes || highBytes <= 0 ||
					maxMem.Value()-lowBytes >= highBytes {
					e2efixture.Skipf(fxt, "zones on %s cannot express a memory-only preemption (cpu stays spare, one victim is enough, leftover cannot fit the high pod)", targetNodeName)
				}
				availableMemory := remainingNodeResource(ctx, fxt, targetNodeName, corev1.ResourceMemory)
				if availableMemory.Value() < 2*lowBytes+highBytes {
					e2efixture.Skipf(fxt, "node %s lacks memory for both fillers and the preemptor without node-wide memory pressure", targetNodeName)
				}
				cpu := resource.MustParse("1")
				lowMem := *resource.NewQuantity(lowBytes, resource.BinarySI)
				highMem := *resource.NewQuantity(highBytes, resource.BinarySI)

				lowRes := corev1.ResourceList{
					corev1.ResourceCPU:    cpu,
					corev1.ResourceMemory: lowMem,
				}
				low1 := newPreemptionPod(fxt, "mem-low-1", customLowPriorityClassName, targetNodeName, lowRes)
				Expect(fxt.Client.Create(ctx, low1)).To(Succeed())
				low2 := newPreemptionPod(fxt, "mem-low-2", customLowPriorityClassName, targetNodeName, lowRes)
				Expect(fxt.Client.Create(ctx, low2)).To(Succeed())
				fillers := []*corev1.Pod{low1, low2}
				Expect(e2efixture.WaitForPaddingPodsRunning(ctx, fxt, fillers)).To(BeEmpty())
				e2efixture.MustSettleNRT(fxt)

				highRes := corev1.ResourceList{
					corev1.ResourceCPU:    cpu.DeepCopy(),
					corev1.ResourceMemory: highMem,
				}
				e2efixture.By("high preemptor memory %s needs one victim of %s; cpu %s stays spare", highMem.String(), lowMem.String(), cpu.String())
				high := newPreemptionPod(fxt, "high-preemptor", customHighPriorityClassName, targetNodeName, highRes)
				Expect(fxt.Client.Create(ctx, high)).To(Succeed())
				waitPreemptorRunning(ctx, fxt, high)
				By("verifying at least one memory filler was evicted")
				Eventually(ctx, func(g Gomega) {
					evicted := false
					for _, victim := range fillers {
						pod := &corev1.Pod{}
						err := fxt.Client.Get(ctx, client.ObjectKeyFromObject(victim), pod)
						if apierrors.IsNotFound(err) {
							evicted = true
							break
						}
						g.Expect(err).ToNot(HaveOccurred())
						if pod.DeletionTimestamp != nil {
							evicted = true
							break
						}
					}
					g.Expect(evicted).To(BeTrue(), "memory preemption must evict a filler")
				}).WithTimeout(pendingTimeout).WithPolling(10 * time.Second).Should(Succeed())
			})

			It("[test_id:90179] should not falsely evict when burstable preemptor exceeds node CPU", Label(label.Tier2), func(ctx context.Context) {
				deviceName := e2efixture.GetDeviceType1Name()
				if deviceName == "" {
					e2efixture.Skipf(fxt, "E2E_NROP_DEVICE_TYPE_1 is not set")
				}
				available := availableResourceType(*nrtInfo, corev1.ResourceName(deviceName))
				if available.IsZero() {
					e2efixture.Skipf(fxt, "target node %s has no %s", targetNodeName, deviceName)
				}

				res := corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("1"),
					corev1.ResourceMemory:           resource.MustParse("32Mi"),
					corev1.ResourceName(deviceName): resource.MustParse("1"),
				}
				low := newPreemptionPod(fxt, "low-device-holder", customLowPriorityClassName, targetNodeName, res)
				Expect(fxt.Client.Create(ctx, low)).To(Succeed())
				Expect(e2efixture.WaitForPaddingPodsRunning(ctx, fxt, []*corev1.Pod{low})).To(BeEmpty())
				holders := holdRemainingDevicesOnNode(ctx, fxt, targetNodeName, deviceName)
				keep := append([]*corev1.Pod{low}, holders...)

				node := &corev1.Node{}
				Expect(fxt.Client.Get(ctx, client.ObjectKey{Name: targetNodeName}, node)).To(Succeed())
				allocCPU := node.Status.Allocatable[corev1.ResourceCPU]
				burstReq := corev1.ResourceList{
					corev1.ResourceCPU:              allocCPU,
					corev1.ResourceMemory:           resource.MustParse("256Mi"),
					corev1.ResourceName(deviceName): resource.MustParse("1"),
				}
				burstLim := corev1.ResourceList{
					corev1.ResourceName(deviceName): resource.MustParse("1"),
				}
				burst := objects.NewTestPodPause(fxt.Namespace.Name, "burstable-preemptor")
				burst.Spec.SchedulerName = serialconfig.Config.SchedulerName
				burst.Spec.PriorityClassName = customHighPriorityClassName
				burst.Spec.NodeSelector = map[string]string{corev1.LabelHostname: targetNodeName}
				burst.Spec.Containers[0].Resources = corev1.ResourceRequirements{Requests: burstReq, Limits: burstLim}
				Expect(fxt.Client.Create(ctx, burst)).To(Succeed())
				expectNoPreemption(ctx, fxt.Client, burst, keep, "Insufficient cpu")
			})

			It("[test_id:90180] with ephemeral storage bottleneck should preempt large-storage fillers", Label(label.Tier2), func(ctx context.Context) {
				e2efixture.By("ephemeral-storage preemption on target node %q", targetNodeName)
				available := remainingNodeResource(ctx, fxt, targetNodeName, corev1.ResourceEphemeralStorage)
				oneGiB := resource.MustParse("1Gi")
				if available.Cmp(oneGiB) < 0 {
					e2efixture.Skipf(fxt, "need at least 1Gi unrequested ephemeral storage on %s, found %s", targetNodeName, available.String())
				}
				largeEphemeral := resource.MustParse("256Mi")
				smallEphemeral := resource.MustParse("64Mi")
				// High plus one large filler exceeds the budget; both small fillers still fit.
				highEphemeral := available.DeepCopy()
				highEphemeral.Sub(largeEphemeral)
				highEphemeral.Add(resource.MustParse("1Mi"))

				fillerSpecs := []struct {
					name          string
					ephemeral     resource.Quantity
					memoryRequest string
					zone          int
					large         bool
				}{
					{"large-ephemeral-gu", largeEphemeral, "64Mi", 0, true},
					{"large-ephemeral-bu", largeEphemeral, "32Mi", 1, true},
					{"small-ephemeral-gu", smallEphemeral, "64Mi", 0, false},
					{"small-ephemeral-bu", smallEphemeral, "32Mi", 1, false},
				}
				var largeFillers []*corev1.Pod
				var smallFillers []*corev1.Pod
				for _, spec := range fillerSpecs {
					res := corev1.ResourceList{
						corev1.ResourceCPU:              resource.MustParse("1"),
						corev1.ResourceMemory:           resource.MustParse("64Mi"),
						corev1.ResourceEphemeralStorage: spec.ephemeral,
					}
					pod := newPreemptionPod(fxt, spec.name, customLowPriorityClassName, targetNodeName, res)
					pod.Spec.Containers[0].Resources.Requests[corev1.ResourceMemory] = resource.MustParse(spec.memoryRequest)
					pinned, err := pinPodTo(pod, targetNodeName, nrtInfo.Zones[spec.zone].Name)
					Expect(err).ToNot(HaveOccurred())
					Expect(fxt.Client.Create(ctx, pinned)).To(Succeed())
					if spec.large {
						largeFillers = append(largeFillers, pinned)
					} else {
						smallFillers = append(smallFillers, pinned)
					}
				}
				By("running mixed-QoS fillers with large and small ephemeral requests")
				Expect(e2efixture.WaitForPaddingPodsRunning(ctx, fxt, slices.Concat(largeFillers, smallFillers))).To(BeEmpty())
				e2efixture.MustSettleNRT(fxt)

				highRes := corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("1"),
					corev1.ResourceMemory:           resource.MustParse("64Mi"),
					corev1.ResourceEphemeralStorage: highEphemeral,
				}
				e2efixture.By("high preemptor requesting %s (large ephemeral only after victim eviction)", e2ereslist.ToString(highRes))
				By("creating high-priority preemptor (expect large-ephemeral fillers evicted, small survive)")
				high := newPinnedPreemptionPod(fxt, "high-preemptor", customHighPriorityClassName, targetNodeName, nrtInfo.Zones[0].Name, highRes)
				Expect(fxt.Client.Create(ctx, high)).To(Succeed())
				By("waiting for large ephemeral fillers to be evicted and high preemptor to run")
				evictAndRunPreemptor(ctx, fxt, largeFillers, 2, high)
				By("verifying small ephemeral fillers remain running")
				Consistently(ctx, func(g Gomega) {
					for _, filler := range smallFillers {
						pod := &corev1.Pod{}
						g.Expect(fxt.Client.Get(ctx, client.ObjectKeyFromObject(filler), pod)).To(Succeed())
						g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning), "small ephemeral filler %s must remain running", filler.Name)
						g.Expect(pod.DeletionTimestamp).To(BeNil(), "small ephemeral filler %s must not be evicted", filler.Name)
					}
				}).WithTimeout(time.Minute).WithPolling(10 * time.Second).Should(Succeed())
			})

			It("[test_id:90547] with insufficient devices should stay pending without false eviction", Label(label.Tier2), func(ctx context.Context) {
				deviceName := e2efixture.GetDeviceType1Name()
				if deviceName == "" {
					e2efixture.Skipf(fxt, "E2E_NROP_DEVICE_TYPE_1 is not set")
				}
				deviceZone := ""
				for _, zone := range nrtInfo.Zones {
					available := zoneResource(zone, deviceName)
					if available.Cmp(resource.MustParse("3")) >= 0 {
						deviceZone = zone.Name
						break
					}
				}
				if deviceZone == "" {
					e2efixture.Skipf(fxt, "need a zone with at least 3 %s on %s", deviceName, targetNodeName)
				}
				preemptorCPU := baseload.CPU().DeepCopy()
				preemptorCPU.Add(resource.MustParse("2"))
				for _, zone := range nrtInfo.Zones {
					available := zoneResource(zone, string(corev1.ResourceCPU))
					if available.Cmp(preemptorCPU) <= 0 {
						e2efixture.Skipf(fxt, "zone %s needs more than %s CPUs for device holders, padding and baseload", zone.Name, preemptorCPU.String())
					}
				}

				lowRes := corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("1"),
					corev1.ResourceMemory:           nonConstrainingMemory(nrtInfo.Zones),
					corev1.ResourceName(deviceName): resource.MustParse("2"),
				}
				low := newPinnedPreemptionPod(fxt, "low-device-holder", customLowPriorityClassName, targetNodeName, deviceZone, lowRes)
				Expect(fxt.Client.Create(ctx, low)).To(Succeed())
				Expect(e2efixture.WaitForPaddingPodsRunning(ctx, fxt, []*corev1.Pod{low})).To(BeEmpty())
				e2efixture.MustSettleNRT(fxt)

				holders := holdRemainingDevicesOnNode(ctx, fxt, targetNodeName, deviceName)
				e2efixture.MustSettleNRT(fxt)
				updated := &nrtv1alpha2.NodeResourceTopology{}
				Expect(fxt.Client.Get(ctx, client.ObjectKey{Name: targetNodeName}, updated)).To(Succeed())
				var cpuPads []*corev1.Pod
				leave := baseload.Resources.DeepCopy()
				for _, zone := range updated.Zones {
					cpuPads = append(cpuPads, createPinnedPaddingPod(ctx, fxt, targetNodeName, zone, leave, "", customHighPriorityClassName))
				}
				Expect(e2efixture.WaitForPaddingPodsRunning(ctx, fxt, cpuPads)).To(BeEmpty())
				e2efixture.MustSettleNRT(fxt)
				for i, zone := range updated.Zones {
					waitZoneCPUConsumed(ctx, fxt, targetNodeName, zone, cpuPads[i].Spec.Containers[0].Resources.Requests[corev1.ResourceCPU], 1)
				}

				keep := append([]*corev1.Pod{low}, holders...)
				keep = append(keep, cpuPads...)

				// Three devices fit the zone, but evicting the low pod frees only two.
				// CPU padding leaves the baseload; the victim adds one CPU, but high needs two more.
				preemptorRes := corev1.ResourceList{
					corev1.ResourceCPU:              preemptorCPU,
					corev1.ResourceMemory:           nonConstrainingMemory(nrtInfo.Zones),
					corev1.ResourceName(deviceName): resource.MustParse("3"),
				}
				preemptor := newPreemptionPod(fxt, "high-preemptor", customHighPriorityClassName, targetNodeName, preemptorRes)
				Expect(fxt.Client.Create(ctx, preemptor)).To(Succeed())
				expectNoPreemption(ctx, fxt.Client, preemptor, keep, "Preemption is not helpful for scheduling")
			})

			DescribeTable("preemptionMode on a saturated node", Label(label.Tier2), func(ctx context.Context, mode nropv1.PreemptionMode, evictionExpected bool) {
				if mode == nropv1.PreemptionDisabled {
					nroSchedKey := objects.NROSchedObjectKey()
					cordonPatch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"unschedulable":true}}`))
					uncordonPatch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"unschedulable":false}}`))
					patchNodes := func(ctx context.Context, patch client.Patch) error {
						for _, nodeName := range cordonedNodeNames {
							node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
							if err := fxt.Client.Patch(ctx, node, patch); err != nil {
								return fmt.Errorf("cannot patch node %q: %w", nodeName, err)
							}
						}
						return nil
					}
					DeferCleanup(func(ctxA context.Context) {
						By("uncordoning nodes before restoring scheduler mode")
						err := patchNodes(ctxA, uncordonPatch)
						setPreemptionMode(ctxA, fxt, nroSchedKey, ptr.To(nropv1.PreemptionEnabled))
						Expect(err).ToNot(HaveOccurred())
					})
					By("uncordoning nodes before changing scheduler mode")
					Expect(patchNodes(ctx, uncordonPatch)).To(Succeed())
					setPreemptionMode(ctx, fxt, nroSchedKey, ptr.To(nropv1.PreemptionDisabled))
					By("cordoning nodes after changing scheduler mode")
					Expect(patchNodes(ctx, cordonPatch)).To(Succeed())
				}

				zone0 := nrtInfo.Zones[0]
				keeper := createAndRunPinnedPaddingPod(ctx, fxt, targetNodeName, nrtInfo.Zones[1], baseload.Resources, "high-keeper", customHighPriorityClassName)
				low := createAndRunPinnedPaddingPod(ctx, fxt, targetNodeName, zone0, baseload.Resources, "low-filler", customLowPriorityClassName)
				lowCPU := low.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU]
				preemptor := createPinnedPreemptor(ctx, fxt, "high-preemptor", customHighPriorityClassName, targetNodeName, zone0.Name, cpuForPreemption(ctx, fxt, targetNodeName, zone0.Name, lowCPU, 1))
				if evictionExpected {
					evictAndRunPreemptor(ctx, fxt, []*corev1.Pod{low}, 1, preemptor)
					failedPods, _ := wait.With(fxt.Client).Timeout(time.Second).ForPodsAllRunning(ctx, []*corev1.Pod{keeper})
					Expect(failedPods).To(BeEmpty(), "high-priority keeper must remain running")
					return
				}

				expectNoPreemption(ctx, fxt.Client, preemptor, []*corev1.Pod{low, keeper}, "Preemption is not helpful for scheduling")
			},
				Entry("[test_id:90549] with preemptionMode Disabled should stay pending without eviction", nropv1.PreemptionDisabled, false),
				Entry("[test_id:90548] with preemptionMode Enabled should evict victim and schedule preemptor", nropv1.PreemptionEnabled, true),
			)

			DescribeTable("preemption with NUMA placement reporting", Label(label.Tier2, "tmscope:cnt"), func(ctx context.Context, mode nropv1.NUMAPlacementMode) {
				scope, _ := attribute.Get(nrtInfo.Attributes, intnrt.TopologyManagerScopeAttribute)
				if scope.Value != "container" {
					e2efixture.Skipf(fxt, "NUMA placement reporting requires container topology scope; found %s", scope.Value)
				}

				nroKey := objects.NROObjectKey()
				initialNRO := &nropv1.NUMAResourcesOperator{}
				Expect(fxt.Client.Get(ctx, nroKey, initialNRO)).To(Succeed())
				initialSpec := initialNRO.Spec.DeepCopy()
				waitForNROAndRTE := func(ctx context.Context) {
					By("waiting for NRO and RTE to reconcile")
					Eventually(func(g Gomega) {
						obj := &nropv1.NUMAResourcesOperator{}
						g.Expect(fxt.Client.Get(ctx, nroKey, obj)).To(Succeed())
						g.Expect(isNROOperSyncedAt(&obj.Status, status.ConditionAvailable, obj.Generation)).To(Succeed())
						g.Expect(obj.Status.DaemonSets).ToNot(BeEmpty())
						for _, ref := range obj.Status.DaemonSets {
							ds := &appsv1.DaemonSet{}
							g.Expect(fxt.Client.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, ds)).To(Succeed())
							g.Expect(ds.Status.ObservedGeneration).To(BeNumerically(">=", ds.Generation))
							g.Expect(ds.Status.UpdatedNumberScheduled).To(Equal(ds.Status.DesiredNumberScheduled))
							g.Expect(wait.AreDaemonSetPodsReady(&ds.Status)).To(BeTrue())
						}
					}).WithTimeout(pendingTimeout).WithPolling(5*time.Second).Should(Succeed(), "NRO and RTE must reconcile the requested configuration")
				}

				DeferCleanup(func(ctxA context.Context) {
					By("restoring NUMAResourcesOperator spec")
					Eventually(func(g Gomega) {
						cur := &nropv1.NUMAResourcesOperator{}
						g.Expect(fxt.Client.Get(ctxA, nroKey, cur)).To(Succeed())
						cur.Spec = *initialSpec
						g.Expect(fxt.Client.Update(ctxA, cur)).To(Succeed())
					}).WithTimeout(5 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())
					waitForNROAndRTE(ctxA)
				})

				e2efixture.By("setting numaPlacement to %s for node %s", mode, targetNodeName)
				Eventually(func(g Gomega) {
					obj := &nropv1.NUMAResourcesOperator{}
					g.Expect(fxt.Client.Get(ctx, nroKey, obj)).To(Succeed())
					matched := false
					for i := range obj.Spec.NodeGroups {
						group := &obj.Spec.NodeGroups[i]
						nodes, err := nodegroups.GetNodesFrom(ctx, fxt.Client, []nropv1.NodeGroup{*group})
						g.Expect(err).ToNot(HaveOccurred())
						for _, node := range nodes {
							if node.Name != targetNodeName {
								continue
							}
							if group.Config == nil {
								group.Config = &nropv1.NodeGroupConfig{}
							}
							group.Config.NUMAPlacement = ptr.To(mode)
							matched = true
						}
					}
					g.Expect(matched).To(BeTrue(), "no configured node group manages %s", targetNodeName)
					g.Expect(fxt.Client.Update(ctx, obj)).To(Succeed())
				}).WithTimeout(pendingTimeout).WithPolling(10 * time.Second).Should(Succeed())
				waitForNROAndRTE(ctx)
				zone0 := nrtInfo.Zones[0]
				keeper := createAndRunPinnedPaddingPod(ctx, fxt, targetNodeName, nrtInfo.Zones[1], baseload.Resources, "high-keeper", customHighPriorityClassName)
				low := createAndRunPinnedPaddingPod(ctx, fxt, targetNodeName, zone0, baseload.Resources, "low-filler", customLowPriorityClassName)
				evictionExpected := mode == nropv1.NUMAPlacementContainer
				Eventually(ctx, func(g Gomega) {
					nrt := &nrtv1alpha2.NodeResourceTopology{}
					g.Expect(fxt.Client.Get(ctx, client.ObjectKey{Name: targetNodeName}, nrt)).To(Succeed())
					_, metadata := attribute.Get(nrt.Attributes, numaplacement.AttributeMetadata)
					g.Expect(metadata).To(Equal(evictionExpected), "numaplacement metadata")
					g.Expect(nrt.Zones).ToNot(BeEmpty())
					hasPlacementVector := false
					for _, zone := range nrt.Zones {
						_, vector := attribute.Get(zone.Attributes, numaplacement.AttributeVector)
						if vector {
							hasPlacementVector = true
							break
						}
					}
					g.Expect(hasPlacementVector).To(Equal(evictionExpected), "numaplacement vectors")
				}).WithTimeout(pendingTimeout).WithPolling(5 * time.Second).Should(Succeed())
				lowCPU := low.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU]
				preemptor := createPinnedPreemptor(ctx, fxt, "high-preemptor", customHighPriorityClassName, targetNodeName, zone0.Name, cpuForPreemption(ctx, fxt, targetNodeName, zone0.Name, lowCPU, 1))
				if evictionExpected {
					evictAndRunPreemptor(ctx, fxt, []*corev1.Pod{low}, 1, preemptor)
					failedPods, _ := wait.With(fxt.Client).Timeout(time.Second).ForPodsAllRunning(ctx, []*corev1.Pod{keeper})
					Expect(failedPods).To(BeEmpty(), "high-priority keeper must remain running")
				} else {
					expectNoPreemption(ctx, fxt.Client, preemptor, []*corev1.Pod{low, keeper}, "Preemption is not helpful for scheduling")
				}
			},
				Entry("[test_id:90550] with numaPlacement container should allow NUMA-aware preemption", nropv1.NUMAPlacementContainer),
				Entry("[test_id:90551] with numaPlacement none should stay pending without eviction", nropv1.NUMAPlacementNone),
			)

		})
	})
})

func setPreemptionMode(ctx context.Context, fxt *e2efixture.Fixture, key client.ObjectKey, newMode *nropv1.PreemptionMode) {
	GinkgoHelper()

	current := &nropv1.NUMAResourcesScheduler{}
	Expect(fxt.Client.Get(ctx, key, current)).To(Succeed())
	modeChanged := !ptr.Equal(current.Spec.PreemptionMode, newMode)

	schedDP, err := podlist.With(fxt.Client).DeploymentByOwnerReference(ctx, current.UID)
	Expect(err).ToNot(HaveOccurred(), "cannot find scheduler Deployment")
	genBefore := schedDP.Generation

	e2efixture.By("setting preemption mode to %v", newMode)
	Eventually(func(g Gomega) {
		obj := &nropv1.NUMAResourcesScheduler{}
		g.Expect(fxt.Client.Get(ctx, key, obj)).To(Succeed())
		obj.Spec.PreemptionMode = newMode
		g.Expect(fxt.Client.Update(ctx, obj)).To(Succeed())
	}).WithTimeout(5 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())

	e2efixture.By("verifying the scheduler object was updated properly with the new value %v", newMode)
	updatedSchedObj := &nropv1.NUMAResourcesScheduler{}
	Eventually(func(g Gomega) error {
		g.Expect(fxt.Client.Get(ctx, key, updatedSchedObj)).To(Succeed())
		return isNROSchedSyncedAt(&updatedSchedObj.Status, status.ConditionAvailable, updatedSchedObj.Generation)
	}).WithTimeout(time.Minute).WithPolling(time.Second*15).Should(Succeed(), "failed to update the schedulerName field")
	Expect(updatedSchedObj.Spec.PreemptionMode).To(Equal(newMode), "failed to update the schedulerName field,expected %v but found %v", newMode, updatedSchedObj.Spec.PreemptionMode)

	// The scheduler CR can become available before the Deployment finishes
	// rolling out the requested preemption mode.
	By("waiting for the scheduler Deployment to update")
	Eventually(ctx, func(g Gomega) {
		g.Expect(fxt.Client.Get(ctx, client.ObjectKeyFromObject(schedDP), schedDP)).To(Succeed())
		if modeChanged {
			g.Expect(schedDP.Generation).To(BeNumerically(">", genBefore))
		}
		g.Expect(schedDP.Spec.Replicas).ToNot(BeNil())
	}).WithTimeout(5 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

	By("waiting for the scheduler Deployment rollout")
	_, err = wait.With(fxt.Client).Interval(5*time.Second).Timeout(5*time.Minute).ForDeploymentComplete(ctx, schedDP)
	Expect(err).ToNot(HaveOccurred(), "scheduler Deployment did not finish rolling out")
}

func evictionNotExpected(ctx context.Context, cli client.Client, testPod *corev1.Pod, fillerPods []*corev1.Pod, fillersNameToUID map[string]types.UID) {
	GinkgoHelper()

	klog.InfoS("verifying test pod remains pending", "namespace", testPod.Namespace, "name", testPod.Name)
	Consistently(func(g Gomega) {
		g.Expect(cli.Get(ctx, client.ObjectKey{Namespace: testPod.Namespace, Name: testPod.Name}, testPod)).To(Succeed())
		g.Expect(testPod.Status.Phase).To(Equal(corev1.PodPending), "pod %s/%s is not pending", testPod.Namespace, testPod.Name)
	}).WithTimeout(2*time.Minute).WithPolling(10*time.Second).Should(Succeed(), "failed to have the pod pending")
	Expect(testPod.Status.Phase).To(Equal(corev1.PodPending), "pod %s/%s is not pending", testPod.Namespace, testPod.Name)
	Expect(testPod.Status.Conditions).To(HaveLen(1), "pod %s/%s should have only one condition", testPod.Namespace, testPod.Name)
	Expect(testPod.Status.Conditions[0].Type).To(Equal(corev1.PodScheduled))
	Expect(testPod.Status.Conditions[0].Status).To(Equal(corev1.ConditionFalse))
	Expect(testPod.Status.Conditions[0].Reason).To(Equal("Unschedulable"))
	Expect(testPod.Status.Conditions[0].Message).To(ContainSubstring("Preemption is not helpful for scheduling"))

	klog.Info("verifying all other filler pods continue to run")
	Expect(ensurePodsNotEvicted(ctx, cli, fillerPods, fillersNameToUID, 1*time.Minute, 10*time.Second)).
		To(Succeed(), "failed to have the filler pods running")
}

func ensurePodsNotEvicted(ctx context.Context, c client.Client, pods []*corev1.Pod, podNameToOriginalUID map[string]types.UID, timeout, pollInterval time.Duration) error {
	eg, egCtx := errgroup.WithContext(ctx)
	for _, fp := range pods {
		eg.Go(func() error {
			deadline := time.Now().Add(timeout)
			for {
				pod := &corev1.Pod{}
				if err := c.Get(egCtx, client.ObjectKeyFromObject(fp), pod); err != nil {
					return fmt.Errorf("cannot get filler pod %q: %w", fp.Name, err)
				}
				klog.InfoS("pod status", "namespace", pod.Namespace, "name", pod.Name,
					"originalUID", podNameToOriginalUID[fp.Name],
					"currentUID", pod.UID,
					"phase", pod.Status.Phase)

				if pod.DeletionTimestamp != nil {
					return fmt.Errorf("filler pod %q should not have been evicted", fp.Name)
				}
				if pod.UID != podNameToOriginalUID[fp.Name] {
					return fmt.Errorf("filler pod %q UID should not have changed (was %q, now %q)", fp.Name, podNameToOriginalUID[fp.Name], pod.UID)
				}
				if time.Now().After(deadline) {
					return nil
				}
				select {
				case <-egCtx.Done():
					return egCtx.Err()
				case <-time.After(pollInterval):
				}
			}
		})
	}
	return eg.Wait()
}

func getNamesToUIDs(ctx context.Context, cli client.Client, pods []*corev1.Pod) map[string]types.UID {
	uids := map[string]types.UID{}
	for _, pod := range pods {
		key := client.ObjectKeyFromObject(pod)
		podObj := &corev1.Pod{}
		Expect(cli.Get(ctx, key, podObj)).
			To(Succeed(), "cannot get filler pod %s", key)
		uids[key.Name] = podObj.UID
	}
	return uids
}

func expectNoPreemption(ctx context.Context, cli client.Client, testPod *corev1.Pod, fillerPods []*corev1.Pod, unschedMsg string) {
	GinkgoHelper()

	klog.InfoS("verifying test pod remains pending and fillers remain running", "namespace", testPod.Namespace, "name", testPod.Name)
	Consistently(ctx, func(g Gomega) {
		g.Expect(cli.Get(ctx, client.ObjectKey{Namespace: testPod.Namespace, Name: testPod.Name}, testPod)).To(Succeed())
		g.Expect(testPod.Status.Phase).To(Equal(corev1.PodPending), "pod %s/%s is not pending", testPod.Namespace, testPod.Name)
		for _, filler := range fillerPods {
			pod := &corev1.Pod{}
			g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(filler), pod)).To(Succeed())
			g.Expect(pod.UID).To(Equal(filler.UID), "filler pod %s must not be replaced", filler.Name)
			g.Expect(pod.DeletionTimestamp).To(BeNil(), "filler pod %s must not be deleted", filler.Name)
			g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning), "filler pod %s must remain running", filler.Name)
		}
	}).WithTimeout(2 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())
	var scheduled *corev1.PodCondition
	for i := range testPod.Status.Conditions {
		c := &testPod.Status.Conditions[i]
		if c.Type == corev1.PodScheduled {
			scheduled = c
			break
		}
	}
	Expect(scheduled).ToNot(BeNil(), "pod %s/%s missing PodScheduled condition: %+v", testPod.Namespace, testPod.Name, testPod.Status.Conditions)
	Expect(scheduled.Status).To(Equal(corev1.ConditionFalse))
	Expect(scheduled.Reason).To(Equal("Unschedulable"))
	if unschedMsg != "" {
		Expect(scheduled.Message).To(ContainSubstring(unschedMsg))
	}
}

func saturateTargetNodeZones(ctx context.Context, fxt *e2efixture.Fixture, nrtItems []nrtv1alpha2.NodeResourceTopology, targetNodeName, prioClass string) []*corev1.Pod {
	GinkgoHelper()
	nrtInfo, err := e2enrt.FindFromList(nrtItems, targetNodeName)
	Expect(err).ToNot(HaveOccurred(), "no NRT data for target node %q", targetNodeName)
	baseload, err := intbaseload.ForNode(fxt.Client, ctx, targetNodeName)
	Expect(err).ToNot(HaveOccurred(), "cannot get base load for %q", targetNodeName)

	var fillerPods []*corev1.Pod
	for _, zone := range nrtInfo.Zones {
		fillerPods = append(fillerPods, createPinnedPaddingPod(ctx, fxt, targetNodeName, zone, baseload.Resources, "", prioClass))
	}
	Expect(e2efixture.WaitForPaddingPodsRunning(ctx, fxt, fillerPods)).To(BeEmpty())
	e2efixture.MustSettleNRT(fxt)
	return fillerPods
}

func createPinnedPaddingPod(ctx context.Context, fxt *e2efixture.Fixture, nodeName string, zone nrtv1alpha2.Zone, leave corev1.ResourceList, name, prioClass string) *corev1.Pod {
	GinkgoHelper()
	// Baseload may include devices from foreign pods on another zone.
	// These fillers constrain CPU and memory; numacell supplies their zone affinity.
	coreLeave := corev1.ResourceList{
		corev1.ResourceCPU:    leave[corev1.ResourceCPU],
		corev1.ResourceMemory: leave[corev1.ResourceMemory],
	}
	pad, err := makePaddingPod(fxt, fxt.Namespace.Name, nodeName, zone, coreLeave)
	Expect(err).ToNot(HaveOccurred())
	if name != "" {
		pad.Name = name
	}
	pad.Spec.PriorityClassName = prioClass
	pad.Spec.SchedulerName = serialconfig.Config.SchedulerName
	pinned, err := pinPodTo(pad, nodeName, zone.Name)
	Expect(err).ToNot(HaveOccurred())
	Expect(fxt.Client.Create(ctx, pinned)).To(Succeed())
	return pinned
}

func newPreemptionPod(fxt *e2efixture.Fixture, name, priority, nodeName string, resources corev1.ResourceList) *corev1.Pod {
	pod := objects.NewTestPodPause(fxt.Namespace.Name, name)
	pod.Spec.SchedulerName = serialconfig.Config.SchedulerName
	pod.Spec.PriorityClassName = priority
	pod.Spec.NodeSelector = map[string]string{corev1.LabelHostname: nodeName}
	pod.Spec.Containers[0].Resources = corev1.ResourceRequirements{Limits: resources.DeepCopy(), Requests: resources.DeepCopy()}
	return pod
}

func createAndRunPinnedPaddingPod(ctx context.Context, fxt *e2efixture.Fixture, nodeName string, zone nrtv1alpha2.Zone, leave corev1.ResourceList, name, prioClass string) *corev1.Pod {
	GinkgoHelper()
	pad := createPinnedPaddingPod(ctx, fxt, nodeName, zone, leave, name, prioClass)
	Expect(e2efixture.WaitForPaddingPodsRunning(ctx, fxt, []*corev1.Pod{pad})).To(BeEmpty())
	e2efixture.MustSettleNRT(fxt)
	waitZoneCPUConsumed(ctx, fxt, nodeName, zone, pad.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU], 1)
	return pad
}

func createPinnedPreemptor(ctx context.Context, fxt *e2efixture.Fixture, name, prioClass, nodeName, zoneName string, cpu resource.Quantity) *corev1.Pod {
	GinkgoHelper()
	res := corev1.ResourceList{corev1.ResourceCPU: cpu.DeepCopy(), corev1.ResourceMemory: resource.MustParse("64Mi")}
	e2efixture.By("creating preemptor %q (%s) pinned to node %q zone %q: %s", name, prioClass, nodeName, zoneName, e2ereslist.ToString(res))
	preemptor := newPinnedPreemptionPod(fxt, name, prioClass, nodeName, zoneName, res)
	Expect(fxt.Client.Create(ctx, preemptor)).To(Succeed())
	return preemptor
}

func newPinnedPreemptionPod(fxt *e2efixture.Fixture, name, priority, nodeName, zoneName string, resources corev1.ResourceList) *corev1.Pod {
	GinkgoHelper()
	pod, err := pinPodTo(newPreemptionPod(fxt, name, priority, nodeName, resources), nodeName, zoneName)
	Expect(err).ToNot(HaveOccurred())
	return pod
}

func waitPreemptorRunning(ctx context.Context, fxt *e2efixture.Fixture, pod *corev1.Pod) {
	GinkgoHelper()
	Eventually(ctx, func(g Gomega) {
		updated := &corev1.Pod{}
		g.Expect(fxt.Client.Get(ctx, client.ObjectKeyFromObject(pod), updated)).To(Succeed())
		g.Expect(updated.Status.Phase).To(Equal(corev1.PodRunning))
		g.Expect(updated.DeletionTimestamp).To(BeNil())
		g.Expect(updated.Status.ContainerStatuses).To(HaveLen(len(updated.Spec.Containers)))
		for _, status := range updated.Status.ContainerStatuses {
			g.Expect(status.State.Running).ToNot(BeNil(), "container %s must be running", status.Name)
			g.Expect(status.Ready).To(BeTrue(), "container %s must be ready", status.Name)
		}
	}).WithTimeout(pendingTimeout).WithPolling(5*time.Second).Should(Succeed(), "pod %s/%s did not become Running and ready", pod.Namespace, pod.Name)
}

func zoneResource(zone nrtv1alpha2.Zone, name string) resource.Quantity {
	GinkgoHelper()
	quantity, found := e2enrt.FindResourceAvailableByName(zone.Resources, name)
	if name == string(corev1.ResourceCPU) || name == string(corev1.ResourceMemory) {
		Expect(found).To(BeTrue(), "resource %s missing from zone %s", name, zone.Name)
	}
	return quantity.DeepCopy()
}

func zoneByName(zones []nrtv1alpha2.Zone, name string) (nrtv1alpha2.Zone, bool) {
	for _, zone := range zones {
		if zone.Name == name {
			return zone, true
		}
	}
	return nrtv1alpha2.Zone{}, false
}

// Use 1% of the smallest zone, rounded down to MiB, to keep memory off the critical path.
func nonConstrainingMemory(zones []nrtv1alpha2.Zone) resource.Quantity {
	smallestMemory := zoneResource(zones[0], string(corev1.ResourceMemory))
	for _, zone := range zones[1:] {
		available := zoneResource(zone, string(corev1.ResourceMemory))
		if available.Cmp(smallestMemory) < 0 {
			smallestMemory = available
		}
	}
	oneMiB := resource.MustParse("1Mi")
	bytesPerMiB := oneMiB.Value()
	smallestMemoryBytes := smallestMemory.Value()
	memoryMiB := max(smallestMemoryBytes/100/bytesPerMiB, 1)
	return *resource.NewQuantity(memoryMiB*bytesPerMiB, resource.BinarySI)
}

func cpuForPreemption(ctx context.Context, fxt *e2efixture.Fixture, nodeName, zoneName string, perVictim resource.Quantity, victims int64) resource.Quantity {
	GinkgoHelper()
	nrt := &nrtv1alpha2.NodeResourceTopology{}
	Expect(fxt.Client.Get(ctx, client.ObjectKey{Name: nodeName}, nrt)).To(Succeed())
	zone, found := zoneByName(nrt.Zones, zoneName)
	Expect(found).To(BeTrue(), "zone %s missing from live NRT %s", zoneName, nodeName)
	perVictimCores := perVictim.MilliValue() / 1000
	Expect(perVictimCores).To(BeNumerically(">=", 1))
	// Require one whole CPU beyond what fewer than the requested victims can free.
	availableCPU := zoneResource(zone, string(corev1.ResourceCPU))
	cores := availableCPU.MilliValue()/1000 + (victims-1)*perVictimCores + 1
	return *resource.NewQuantity(cores, resource.DecimalSI)
}

func waitZoneCPUConsumed(ctx context.Context, fxt *e2efixture.Fixture, nodeName string, before nrtv1alpha2.Zone, per resource.Quantity, count int64) {
	GinkgoHelper()
	expected := zoneResource(before, string(corev1.ResourceCPU))
	used := per.DeepCopy()
	used.Mul(count)
	expected.Sub(used)
	Eventually(func(g Gomega) {
		nrt := &nrtv1alpha2.NodeResourceTopology{}
		g.Expect(fxt.Client.Get(ctx, client.ObjectKey{Name: nodeName}, nrt)).To(Succeed())
		zone, found := zoneByName(nrt.Zones, before.Name)
		g.Expect(found).To(BeTrue())
		available := zoneResource(zone, string(corev1.ResourceCPU))
		g.Expect(available.Cmp(expected)).To(BeNumerically("<=", 0), "NRT must account for the filler CPUs")
	}).WithTimeout(pendingTimeout).WithPolling(5 * time.Second).Should(Succeed())
}

func evictAndRunPreemptor(ctx context.Context, fxt *e2efixture.Fixture, victims []*corev1.Pod, want int, preemptor *corev1.Pod) []*corev1.Pod {
	GinkgoHelper()
	e2efixture.By("waiting for %d victims to be evicted for %s", want, preemptor.Name)
	evicted := sets.New[string]()
	Eventually(ctx, func(g Gomega) {
		evicted = sets.New[string]()
		for _, victim := range victims {
			pod := &corev1.Pod{}
			err := fxt.Client.Get(ctx, client.ObjectKeyFromObject(victim), pod)
			if apierrors.IsNotFound(err) {
				evicted.Insert(victim.Name)
				continue
			}
			g.Expect(err).ToNot(HaveOccurred())
			if pod.DeletionTimestamp != nil {
				evicted.Insert(victim.Name)
			}
		}
		currentPreemptor := &corev1.Pod{}
		err := fxt.Client.Get(ctx, client.ObjectKeyFromObject(preemptor), currentPreemptor)
		g.Expect(err).ToNot(HaveOccurred())
		var scheduled *corev1.PodCondition
		for i := range currentPreemptor.Status.Conditions {
			condition := &currentPreemptor.Status.Conditions[i]
			if condition.Type == corev1.PodScheduled {
				scheduled = condition
				break
			}
		}
		g.Expect(evicted.Len()).To(Equal(want), "unexpected victims: %v; preemptor phase=%s, scheduled condition=%+v", sets.List(evicted), currentPreemptor.Status.Phase, scheduled)
	}).WithTimeout(pendingTimeout).WithPolling(10 * time.Second).Should(Succeed())
	waitPreemptorRunning(ctx, fxt, preemptor)
	var survivors []*corev1.Pod
	for _, victim := range victims {
		if !evicted.Has(victim.Name) {
			survivors = append(survivors, victim)
		}
	}
	for _, survivor := range survivors {
		pod := &corev1.Pod{}
		Expect(fxt.Client.Get(ctx, client.ObjectKeyFromObject(survivor), pod)).To(Succeed())
		Expect(pod.UID).To(Equal(survivor.UID), "non-victim %s must not be replaced", survivor.Name)
		Expect(pod.DeletionTimestamp).To(BeNil(), "non-victim %s must not be deleted", survivor.Name)
		Expect(pod.Status.Phase).To(Equal(corev1.PodRunning), "non-victim %s must remain running", survivor.Name)
	}
	return survivors
}

func remainingNodeResource(ctx context.Context, fxt *e2efixture.Fixture, nodeName string, name corev1.ResourceName) resource.Quantity {
	GinkgoHelper()
	node := &corev1.Node{}
	Expect(fxt.Client.Get(ctx, client.ObjectKey{Name: nodeName}, node)).To(Succeed())
	remaining := node.Status.Allocatable[name].DeepCopy()
	pods, err := podlist.With(fxt.Client).OnNode(ctx, nodeName)
	Expect(err).ToNot(HaveOccurred())
	for i := range pods {
		if pods[i].Status.Phase == corev1.PodSucceeded || pods[i].Status.Phase == corev1.PodFailed {
			continue
		}
		requests := resourcehelper.PodRequests(&pods[i], resourcehelper.PodResourcesOptions{})
		remaining.Sub(requests[name])
	}
	return remaining
}

func holdRemainingDevicesOnNode(ctx context.Context, fxt *e2efixture.Fixture, nodeName, deviceName string) []*corev1.Pod {
	GinkgoHelper()
	nrtList := e2efixture.MustSettleNRT(fxt)
	nrt, err := e2enrt.FindFromList(nrtList.Items, nodeName)
	Expect(err).ToNot(HaveOccurred())
	remaining := remainingNodeResource(ctx, fxt, nodeName, corev1.ResourceName(deviceName))
	Expect(remaining.Sign()).To(BeNumerically(">=", 0))
	var holders []*corev1.Pod
	zones := slices.Clone(nrt.Zones)
	slices.SortFunc(zones, func(a, b nrtv1alpha2.Zone) int {
		aDevices := zoneResource(a, deviceName)
		bDevices := zoneResource(b, deviceName)
		return aDevices.Cmp(bDevices)
	})
	for _, zone := range zones {
		count := zoneResource(zone, deviceName)
		if count.Cmp(remaining) > 0 {
			count = remaining.DeepCopy()
		}
		if count.IsZero() {
			continue
		}
		res := corev1.ResourceList{
			corev1.ResourceCPU:              resource.MustParse("1"),
			corev1.ResourceMemory:           resource.MustParse("64Mi"),
			corev1.ResourceName(deviceName): count,
		}
		pod := newPinnedPreemptionPod(fxt, "device-holder-"+zone.Name, customNeverPriorityClassName, nodeName, zone.Name, res)
		Expect(fxt.Client.Create(ctx, pod)).To(Succeed())
		holders = append(holders, pod)
		remaining.Sub(count)
	}
	Expect(remaining.IsZero()).To(BeTrue(), "NRT devices cannot cover the remaining node-level device budget: %s", remaining.String())
	Expect(e2efixture.WaitForPaddingPodsRunning(ctx, fxt, holders)).To(BeEmpty())
	e2efixture.MustSettleNRT(fxt)
	remaining = remainingNodeResource(ctx, fxt, nodeName, corev1.ResourceName(deviceName))
	Expect(remaining.IsZero()).To(BeTrue(), "device holders must exhaust node-level device requests")
	return holders
}
