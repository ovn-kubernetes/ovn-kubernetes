// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package kubevirt

import (
	"context"
	"fmt"
	"time"

	cnitypes "github.com/containernetworking/cni/pkg/types"
	kubevirtv1 "kubevirt.io/api/core/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/uuid"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	ovncnitypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/cni/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	ovntypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const vmName = "test-vm"

var _ = Describe("Kubevirt Pod", func() {
	const (
		t0 = time.Duration(0)
		t1 = time.Duration(1)
		t2 = time.Duration(2)
		t3 = time.Duration(3)
		t4 = time.Duration(4)
	)
	runningKvSourcePod := runningKubevirtPod(t0)
	successfullyMigratedKvSourcePod := completedKubevirtPod(t1)

	failedMigrationKvTargetPod := failedKubevirtPod(t2)
	successfulMigrationKvTargetPod := runningKubevirtPod(t3)
	anotherFailedMigrationKvTargetPod := failedKubevirtPod(t4)
	duringMigrationKvTargetPod := runningKubevirtPod(t4)
	yetAnotherDuringMigrationKvTargetPod := runningKubevirtPod(t4)
	readyMigrationKvTargetPod := domainReadyKubevirtPod(t4)

	// Pods for hostname mismatch scenario (vm.kubevirt.io/name label != kubevirt.io/domain annotation)
	hostnameVMName := "real-vm-name"
	hostname := "shared-hostname"
	runningKvSourcePodWithHostname := newKubevirtPodWithHostname(corev1.PodRunning, t0, hostnameVMName, hostname)
	duringMigrationKvTargetPodWithHostname := newKubevirtPodWithHostname(corev1.PodRunning, t4, hostnameVMName, hostname)

	// Pods for long VM name scenario (label truncated to 63 chars)
	longVMName := "this-is-a-very-long-virtual-machine-name-that-exceeds-sixty-three-characters"
	runningKvSourcePodWithLongName := newKubevirtPodWithLongName(corev1.PodRunning, t0, longVMName)
	duringMigrationKvTargetPodWithLongName := newKubevirtPodWithLongName(corev1.PodRunning, t4, longVMName)

	// Pods for colliding long VM names scenario (different VMs share the same truncated 63-char label)
	collidingLongVMName := "this-is-a-very-long-virtual-machine-name-that-exceeds-sixty-three-characters-collider"
	collidingVMPod := newKubevirtPodWithLongName(corev1.PodRunning, t2, collidingLongVMName)

	initWatchFactory := func(pods []corev1.Pod) (*factory.WatchFactory, func()) {
		Expect(config.PrepareTestConfig()).To(Succeed())
		config.OVNKubernetesFeature.EnableNetworkSegmentation = true
		config.OVNKubernetesFeature.EnableMultiNetwork = true

		fakeClient := util.GetOVNClientset().GetOVNKubeControllerClientset()
		wf, err := factory.NewOVNKubeControllerWatchFactory(fakeClient, "test-node")
		Expect(err).ToNot(HaveOccurred())

		for _, pod := range pods {
			_, err := fakeClient.KubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), &pod, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
		}

		Expect(wf.Start()).To(Succeed())
		return wf, wf.Shutdown
	}

	initPodLister := func(pods []corev1.Pod) corelisters.PodLister {
		indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		for _, pod := range pods {
			Expect(indexer.Add(&pod)).To(Succeed())
		}
		return corelisters.NewPodLister(indexer)
	}

	type testParams struct {
		pods                    []corev1.Pod
		liveMigrationDisabled   bool
		expectedError           error
		expectedMigrationStatus *LiveMigrationStatus
	}
	DescribeTable("DiscoverLiveMigrationStatus", func(params testParams) {
		wf, shutdown := initWatchFactory(params.pods)
		defer shutdown()
		config.OVNKubernetesFeature.DisableKubevirtLiveMigration = params.liveMigrationDisabled
		DeferCleanup(func() { config.OVNKubernetesFeature.DisableKubevirtLiveMigration = false })

		currentPod := params.pods[0]
		migrationStatus, err := DiscoverLiveMigrationStatus(wf.PodCoreInformer().Lister(), &currentPod)
		if params.expectedError == nil {
			Expect(err).ToNot(HaveOccurred())
		} else {
			Expect(err).To(MatchError(ContainSubstring(params.expectedError.Error())))
		}

		if params.expectedMigrationStatus == nil {
			Expect(migrationStatus).To(BeNil())
		} else {
			Expect(migrationStatus.State).To(Equal(params.expectedMigrationStatus.State))
			Expect(migrationStatus.TargetPod.Name).To(Equal(params.expectedMigrationStatus.TargetPod.Name))
			if params.expectedMigrationStatus.SourcePod == nil {
				Expect(migrationStatus.SourcePod).To(BeNil())
			} else {
				Expect(migrationStatus.SourcePod.Name).To(Equal(params.expectedMigrationStatus.SourcePod.Name))
			}
		}
	},
		Entry("returns nil when pod is not kubevirt related",
			testParams{
				pods: []corev1.Pod{nonKubevirtPod()},
			},
		),
		Entry("returns nil when migration was not performed",
			testParams{
				pods: []corev1.Pod{runningKvSourcePod},
			},
		),
		Entry("returns nil when there is no active migration",
			testParams{
				pods: []corev1.Pod{successfullyMigratedKvSourcePod, successfulMigrationKvTargetPod},
			},
		),
		Entry("returns nil when there is no active migration (multiple migrations)",
			testParams{
				pods: []corev1.Pod{successfullyMigratedKvSourcePod, failedMigrationKvTargetPod, successfulMigrationKvTargetPod},
			},
		),
		Entry("returns nil when there is all the pods are completed (not running vm after migration)",
			testParams{
				pods: []corev1.Pod{completedKubevirtPod(t0), completedKubevirtPod(t1), completedKubevirtPod(t3)},
			},
		),
		Entry("returns Migration in progress status when 2 pods are running, target pod is not yet ready",
			testParams{
				pods: []corev1.Pod{runningKvSourcePod, duringMigrationKvTargetPod},
				expectedMigrationStatus: &LiveMigrationStatus{
					SourcePod: &runningKvSourcePod,
					TargetPod: &duringMigrationKvTargetPod,
					State:     LiveMigrationInProgress,
				},
			},
		),
		Entry("returns Migration Failed status when latest target pod failed",
			testParams{
				pods: []corev1.Pod{runningKvSourcePod, failedMigrationKvTargetPod},
				expectedMigrationStatus: &LiveMigrationStatus{
					SourcePod: &runningKvSourcePod,
					TargetPod: &failedMigrationKvTargetPod,
					State:     LiveMigrationFailed,
				},
			},
		),
		Entry("returns Migration Failed status when latest target pod failed (multiple migrations)",
			testParams{
				pods: []corev1.Pod{runningKvSourcePod, failedMigrationKvTargetPod, anotherFailedMigrationKvTargetPod},
				expectedMigrationStatus: &LiveMigrationStatus{
					SourcePod: &runningKvSourcePod,
					TargetPod: &anotherFailedMigrationKvTargetPod,
					State:     LiveMigrationFailed,
				},
			},
		),
		Entry("returns Migration Ready status when latest target pod is ready",
			testParams{
				pods: []corev1.Pod{runningKvSourcePod, readyMigrationKvTargetPod},
				expectedMigrationStatus: &LiveMigrationStatus{
					SourcePod: &runningKvSourcePod,
					TargetPod: &readyMigrationKvTargetPod,
					State:     LiveMigrationTargetDomainReady,
				},
			},
		),
		Entry("returns nil when latest target pod is ready and live migration is disabled",
			testParams{
				pods:                  []corev1.Pod{runningKvSourcePod, readyMigrationKvTargetPod},
				liveMigrationDisabled: true,
			},
		),
		Entry("returns Migration Ready status when latest target pod is ready (multiple migrations)",
			testParams{
				pods: []corev1.Pod{runningKvSourcePod, failedMigrationKvTargetPod, readyMigrationKvTargetPod},
				expectedMigrationStatus: &LiveMigrationStatus{
					SourcePod: &runningKvSourcePod,
					TargetPod: &readyMigrationKvTargetPod,
					State:     LiveMigrationTargetDomainReady,
				},
			},
		),
		Entry("returns Migration Ready status when source pod is gone and target has ready annotation",
			testParams{
				pods: []corev1.Pod{readyMigrationKvTargetPod},
				expectedMigrationStatus: &LiveMigrationStatus{
					TargetPod: &readyMigrationKvTargetPod,
					State:     LiveMigrationTargetDomainReady,
				},
			},
		),
		Entry("returns Migration Ready status when source pod is completed and target has ready annotation",
			testParams{
				pods: []corev1.Pod{readyMigrationKvTargetPod, successfullyMigratedKvSourcePod},
				expectedMigrationStatus: &LiveMigrationStatus{
					TargetPod: &readyMigrationKvTargetPod,
					State:     LiveMigrationTargetDomainReady,
				},
			},
		),
		Entry("returns nil when source pod is gone and target has no ready annotation",
			testParams{
				pods: []corev1.Pod{duringMigrationKvTargetPod},
			},
		),
		Entry("returns err when kubevirt VM has several living pods",
			testParams{
				pods:          []corev1.Pod{runningKvSourcePod, duringMigrationKvTargetPod, yetAnotherDuringMigrationKvTargetPod},
				expectedError: fmt.Errorf("unexpected live migration state at pods"),
			},
		),
		Entry("discovers migration when VM has hostname configured (vmName label != domain annotation)",
			testParams{
				pods: []corev1.Pod{runningKvSourcePodWithHostname, duringMigrationKvTargetPodWithHostname},
				expectedMigrationStatus: &LiveMigrationStatus{
					SourcePod: &runningKvSourcePodWithHostname,
					TargetPod: &duringMigrationKvTargetPodWithHostname,
					State:     LiveMigrationInProgress,
				},
			},
		),
		Entry("discovers migration when VM name exceeds 63 chars (vmName label truncated)",
			testParams{
				pods: []corev1.Pod{runningKvSourcePodWithLongName, duringMigrationKvTargetPodWithLongName},
				expectedMigrationStatus: &LiveMigrationStatus{
					SourcePod: &runningKvSourcePodWithLongName,
					TargetPod: &duringMigrationKvTargetPodWithLongName,
					State:     LiveMigrationInProgress,
				},
			},
		),
		Entry("discovers migration when another VM has colliding truncated vmName label",
			testParams{
				pods: []corev1.Pod{runningKvSourcePodWithLongName, duringMigrationKvTargetPodWithLongName, collidingVMPod},
				expectedMigrationStatus: &LiveMigrationStatus{
					SourcePod: &runningKvSourcePodWithLongName,
					TargetPod: &duringMigrationKvTargetPodWithLongName,
					State:     LiveMigrationInProgress,
				},
			},
		),
	)

	DescribeTable("live migration eligibility", func(liveMigrationDisabled, expected bool) {
		Expect(config.PrepareTestConfig()).To(Succeed())
		config.OVNKubernetesFeature.DisableKubevirtLiveMigration = liveMigrationDisabled
		DeferCleanup(func() { config.OVNKubernetesFeature.DisableKubevirtLiveMigration = false })

		pod := runningKubevirtPod(t0)
		pod.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
		Expect(IsPodLiveMigratable(&pod)).To(Equal(expected), "pod with the live migration annotation")

		for _, topology := range []string{ovntypes.Layer2Topology, ovntypes.LocalnetTopology} {
			netInfo, err := util.NewNetInfo(&ovncnitypes.NetConf{
				NetConf:  cnitypes.NetConf{Name: "tenant"},
				Topology: topology,
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(IsPodAllowedForMigration(&pod, netInfo)).To(Equal(expected), "VM pod on a %s network", topology)
		}
	},
		Entry("VM pods are eligible by default", false, true),
		Entry("no pod is eligible when live migration is disabled", true, false),
	)

	Describe("AllVMPodsAreCompleted", func() {
		DescribeTable("does not treat a non-launcher as a VM", func(phase corev1.PodPhase) {
			pod := runningKubevirtPod(t0)
			pod.Status.Phase = phase
			pod.Labels = nil
			pod.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
			completed, err := AllVMPodsAreCompleted(initPodLister(nil), &pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(completed).To(BeFalse())
		},
			Entry("a deleted running pod", corev1.PodRunning),
			Entry("a completed pod", corev1.PodSucceeded),
		)

		It("treats a missing current pod as completed", func() {
			deletedPod := runningKubevirtPod(t0)

			completed, err := AllVMPodsAreCompleted(initPodLister(nil), &deletedPod)

			Expect(err).NotTo(HaveOccurred())
			Expect(completed).To(BeTrue())
		})

		It("does not treat a missing current pod as completed while another VM pod is running", func() {
			deletedPod := runningKubevirtPod(t0)
			targetPod := runningKubevirtPod(t1)

			completed, err := AllVMPodsAreCompleted(initPodLister([]corev1.Pod{targetPod}), &deletedPod)

			Expect(err).NotTo(HaveOccurred())
			Expect(completed).To(BeFalse())
		})
	})

	Describe("GetFailedLiveMigrationTargetCleanup", func() {
		It("uses the supplied terminal target after it leaves the informer", func() {
			sourcePod := runningKubevirtPod(t0)
			targetPod := failedKubevirtPod(t1)
			for _, pod := range []*corev1.Pod{&sourcePod, &targetPod} {
				pod.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = "true"
			}

			failedTarget, sharedIPs, err := GetFailedLiveMigrationTargetCleanup(initPodLister([]corev1.Pod{sourcePod}), &targetPod)

			Expect(err).NotTo(HaveOccurred())
			Expect(failedTarget).To(BeTrue())
			Expect(sharedIPs).To(BeEmpty())
		})

		It("cleans up a deleted target last observed as running", func() {
			sourcePod := runningKubevirtPod(t0)
			targetPod := runningKubevirtPod(t1)
			for _, pod := range []*corev1.Pod{&sourcePod, &targetPod} {
				pod.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = "true"
			}

			failedTarget, sharedIPs, err := GetFailedLiveMigrationTargetCleanup(initPodLister([]corev1.Pod{sourcePod}), &targetPod)

			Expect(err).NotTo(HaveOccurred())
			Expect(failedTarget).To(BeTrue())
			Expect(sharedIPs).To(BeEmpty())
		})

		It("preserves a target that is still running in the informer", func() {
			sourcePod := runningKubevirtPod(t0)
			targetPod := runningKubevirtPod(t1)
			for _, pod := range []*corev1.Pod{&sourcePod, &targetPod} {
				pod.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = "true"
			}
			failedTarget, sharedIPs, err := GetFailedLiveMigrationTargetCleanup(initPodLister([]corev1.Pod{sourcePod, targetPod}), &targetPod)
			Expect(err).NotTo(HaveOccurred())
			Expect(failedTarget).To(BeFalse())
			Expect(sharedIPs).To(BeEmpty())
		})

		It("preserves node-local state shared with the active source", func() {
			sourcePod := runningKubevirtPod(t0)
			targetPod := failedKubevirtPod(t1)
			for _, pod := range []*corev1.Pod{&sourcePod, &targetPod} {
				pod.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = "true"
				pod.Spec.NodeName = "shared-node"
				pod.Annotations[ovntypes.OvnPodAnnotationName] = `{"default":{"ip_addresses":["10.0.0.3/24"],"mac_address":"0a:58:0a:00:00:03","role":"primary"}}`
			}
			failedTarget, sharedIPs, err := GetFailedLiveMigrationTargetCleanup(initPodLister([]corev1.Pod{sourcePod}), &targetPod)
			Expect(err).NotTo(HaveOccurred())
			Expect(failedTarget).To(BeTrue())
			Expect(sharedIPs.UnsortedList()).To(ConsistOf("10.0.0.3"))
		})

		It("preserves routes for a source identified by its node label", func() {
			source := runningKubevirtPod(t0)
			source.Spec.NodeName = "node"
			source.Labels[kubevirtv1.NodeNameLabel] = source.Spec.NodeName
			source.Annotations[ovntypes.OvnPodAnnotationName] = `{"default":{"ip_addresses":["10.128.2.5/24","fd10::5/64"],"mac_address":"0a:58:0a:80:02:05","role":"primary"}}`
			Expect(source.Annotations).NotTo(HaveKey(kubevirtv1.MigrationTargetReadyTimestamp))
			failed := failedKubevirtPod(t1)
			failed.Spec.NodeName = source.Spec.NodeName
			failed.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
			retired, shared, err := failedTargetCleanup(initPodLister([]corev1.Pod{source}), &failed, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(retired).To(BeTrue())
			Expect(shared.UnsortedList()).To(ConsistOf("10.128.2.5", "fd10::5"))
		})

		It("does not wait for a same-name replacement to inherit its IPs", func() {
			failed := failedKubevirtPod(t0)
			failed.Spec.NodeName, failed.UID = "node", "old"
			failed.Labels[kubevirtv1.MigrationJobLabel] = "failed"
			failed.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
			replacement := failed.DeepCopy()
			replacement.UID, replacement.Status.Phase = "new", corev1.PodPending
			retired, shared, err := GetFailedLiveMigrationTargetCleanup(initPodLister([]corev1.Pod{*replacement}), &failed)
			Expect(err).NotTo(HaveOccurred(), "the old UID must retire before the replacement can be annotated")
			Expect(retired).To(BeTrue())
			Expect(shared).To(BeEmpty())
		})

		DescribeTable("cleans up older failed targets without removing a newer target's SNAT",
			func(newerTargetPhase corev1.PodPhase, newerTargetReady bool, newerTargetNode string, annotated, canCleanUp bool) {
				sourcePod := runningKubevirtPod(t0)
				failedTargetPod := failedKubevirtPod(t1)
				newerTarget := newKubevirtPod(newerTargetPhase, t2)
				sourcePod.Spec.NodeName = "source-node"
				failedTargetPod.Spec.NodeName = "target-node"
				newerTarget.Spec.NodeName = newerTargetNode
				if annotated {
					newerTarget.Annotations[ovntypes.OvnPodAnnotationName] = `{"default":{"ip_addresses":["10.0.0.3/24"],"mac_address":"0a:58:0a:00:00:03","role":"primary"}}`
				}
				if newerTargetReady {
					newerTarget.Annotations[kubevirtv1.MigrationTargetReadyTimestamp] = "some-timestamp"
				}
				creationTime := time.Unix(1, 0)
				sourcePod.CreationTimestamp = metav1.NewTime(creationTime)
				failedTargetPod.CreationTimestamp = metav1.NewTime(creationTime.Add(time.Second))
				newerTarget.CreationTimestamp = metav1.NewTime(creationTime.Add(2 * time.Second))
				for _, pod := range []*corev1.Pod{&sourcePod, &failedTargetPod, &newerTarget} {
					pod.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = "true"
				}

				failedTarget, sharedIPs, err := GetFailedLiveMigrationTargetCleanup(
					initPodLister([]corev1.Pod{sourcePod, newerTarget}),
					&failedTargetPod,
				)

				if !annotated {
					Expect(err).To(MatchError(ContainSubstring("before handing off cleanup")))
					failedTarget, sharedIPs, err = GetFailedLiveMigrationTargetCleanup(initPodLister([]corev1.Pod{sourcePod}), &failedTargetPod)
					Expect(err).NotTo(HaveOccurred(), "retry cleanup after the unconfigured launcher disappears")
					Expect(failedTarget).To(BeTrue())
					Expect(sharedIPs).To(BeEmpty())
					return
				}
				Expect(err).NotTo(HaveOccurred())
				Expect(failedTarget).To(BeTrue(), "the older failed target still needs cleanup")
				Expect(sharedIPs.Has("10.0.0.3")).To(Equal(!canCleanUp), "preserve addresses used on the same node")
			},
			Entry("when the newer target also failed", corev1.PodFailed, false, "another-node", true, true),
			Entry("when the newer target is ready", corev1.PodRunning, true, "another-node", true, true),
			Entry("when the newer target is still running", corev1.PodRunning, false, "another-node", true, true),
			Entry("same node, pending target has no annotation", corev1.PodPending, false, "target-node", false, false),
			Entry("same node, target pending", corev1.PodPending, false, "target-node", true, false),
			Entry("same node, target running", corev1.PodRunning, false, "target-node", true, false),
			Entry("same node, target ready", corev1.PodRunning, true, "target-node", true, false),
			Entry("same node, target failed", corev1.PodFailed, false, "target-node", true, true),
		)

		It("does not classify a successfully completed source as a failed target", func() {
			completedSourcePod := completedKubevirtPod(t0)
			currentTargetPod := domainReadyKubevirtPod(t1)
			creationTime := time.Unix(1, 0)
			completedSourcePod.CreationTimestamp = metav1.NewTime(creationTime)
			currentTargetPod.CreationTimestamp = metav1.NewTime(creationTime.Add(time.Second))
			for _, pod := range []*corev1.Pod{&completedSourcePod, &currentTargetPod} {
				pod.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = "true"
			}

			failedTarget, sharedIPs, err := GetFailedLiveMigrationTargetCleanup(
				initPodLister([]corev1.Pod{currentTargetPod}),
				&completedSourcePod,
			)

			Expect(err).NotTo(HaveOccurred())
			Expect(failedTarget).To(BeFalse())
			Expect(sharedIPs).To(BeEmpty())
		})
	})

	Describe("findPodAnnotation", func() {
		It("waits for an annotation when launcher creation timestamps are equal", func() {
			sourcePod := runningKvSourcePod.DeepCopy()
			targetPod := duringMigrationKvTargetPod.DeepCopy()
			targetPod.CreationTimestamp = sourcePod.CreationTimestamp
			wf, shutdown := initWatchFactory([]corev1.Pod{*sourcePod, *targetPod})
			defer shutdown()

			for _, pod := range []*corev1.Pod{targetPod, sourcePod} {
				annotation, err := findPodAnnotation(wf, pod, ovntypes.DefaultNetworkName)
				Expect(err).To(MatchError(ContainSubstring("missing virtual machine pod annotation")), "ambiguous launchers must not allocate independently")
				Expect(annotation).To(BeNil())
			}

			sourcePod.Annotations[ovntypes.OvnPodAnnotationName] = `{"default":{"ip_addresses":["10.128.1.3/24"],"mac_address":"0a:58:0a:80:01:03","gateway_ips":["10.128.1.1"]}}`
			Expect(wf.PodCoreInformer().Informer().GetStore().Update(sourcePod)).To(Succeed())
			expected, err := util.UnmarshalPodAnnotation(sourcePod.Annotations, ovntypes.DefaultNetworkName)
			Expect(err).NotTo(HaveOccurred())
			inherited, err := findPodAnnotation(wf, targetPod, ovntypes.DefaultNetworkName)
			Expect(err).NotTo(HaveOccurred(), "the target must inherit the source addresses once available")
			Expect(inherited).To(Equal(expected))
		})

		It("does not inherit a completed launcher's released address", func() {
			previous := completedKubevirtPod(t0)
			previous.Annotations[ovntypes.OvnPodAnnotationName] = `{"default":{"ip_addresses":["10.128.1.3/24"],"mac_address":"0a:58:0a:80:01:03"}}`
			current := runningKubevirtPod(t1)
			wf, shutdown := initWatchFactory([]corev1.Pod{previous, current})
			defer shutdown()

			annotation, err := findPodAnnotation(wf, &current, ovntypes.DefaultNetworkName)
			Expect(err).NotTo(HaveOccurred())
			Expect(annotation).To(BeNil(), "the new launcher must allocate its own address")
		})

		It("allows the oldest VM pod to allocate when no related pod is annotated", func() {
			sourcePod := runningKvSourcePod
			targetPod := duringMigrationKvTargetPod
			wf, shutdown := initWatchFactory([]corev1.Pod{sourcePod, targetPod})
			defer shutdown()

			podAnnotation, err := findPodAnnotation(wf, &sourcePod, ovntypes.DefaultNetworkName)
			Expect(err).ToNot(HaveOccurred())
			Expect(podAnnotation).To(BeNil())
		})

		It("returns an error for newer VM pods until an older pod is annotated", func() {
			sourcePod := runningKvSourcePod
			targetPod := duringMigrationKvTargetPod
			wf, shutdown := initWatchFactory([]corev1.Pod{sourcePod, targetPod})
			defer shutdown()

			podAnnotation, err := findPodAnnotation(wf, &targetPod, ovntypes.DefaultNetworkName)
			Expect(err).To(MatchError(ContainSubstring("missing virtual machine pod annotation")))
			Expect(podAnnotation).To(BeNil())
		})
	})

	Describe("NewVMDescriptionFromPod", func() {
		It("returns nil for non-kubevirt pod", func() {
			pod := nonKubevirtPod()
			desc, err := NewVMDescriptionFromPod(&pod)
			Expect(err).ToNot(HaveOccurred())
			Expect(desc).To(BeNil())
		})

		It("returns correct key and finds owned pods for standard pod (vmName label == domain)", func() {
			sourcePod := runningKvSourcePod
			targetPod := duringMigrationKvTargetPod

			wf, shutdown := initWatchFactory([]corev1.Pod{sourcePod, targetPod, nonKubevirtPod()})
			defer shutdown()

			desc, err := NewVMDescriptionFromPod(&sourcePod)
			Expect(err).ToNot(HaveOccurred())
			Expect(desc).ToNot(BeNil())
			Expect(desc.Key().Name).To(Equal(vmName))

			pods, err := desc.OwnedPods(wf.PodCoreInformer().Lister())
			Expect(err).ToNot(HaveOccurred())
			Expect(pods).To(HaveLen(2))
			for _, p := range pods {
				Expect(p.Annotations[kubevirtv1.DomainAnnotation]).To(Equal(vmName))
			}
		})

		type vmDescriptionParams struct {
			pods           []corev1.Pod
			expectedVMName string
			expectedPods   int
		}
		DescribeTable("returns correct key and finds only owned pods",
			func(params vmDescriptionParams) {
				allPods := append(params.pods, nonKubevirtPod())
				wf, shutdown := initWatchFactory(allPods)
				defer shutdown()

				sourcePod := params.pods[0]
				desc, err := NewVMDescriptionFromPod(&sourcePod)
				Expect(err).ToNot(HaveOccurred())
				Expect(desc).ToNot(BeNil())
				Expect(desc.Key().Name).To(Equal(params.expectedVMName))

				pods, err := desc.OwnedPods(wf.PodCoreInformer().Lister())
				Expect(err).ToNot(HaveOccurred())
				Expect(pods).To(HaveLen(params.expectedPods))
				for _, p := range pods {
					Expect(p.Annotations[kubevirtv1.DomainAnnotation]).To(Equal(params.expectedVMName))
				}
			},
			Entry("when VM has hostname (vmName label != domain annotation)",
				vmDescriptionParams{
					pods: []corev1.Pod{
						newKubevirtPodWithHostname(corev1.PodRunning, t0, hostnameVMName, hostname),
						newKubevirtPodWithHostname(corev1.PodRunning, t4, hostnameVMName, hostname),
						newKubevirtPodWithHostname(corev1.PodRunning, t2, "other-vm", hostname),
					},
					expectedVMName: hostnameVMName,
					expectedPods:   2,
				},
			),
			Entry("when VM name exceeds 63 chars (truncated vmName label)",
				vmDescriptionParams{
					pods: []corev1.Pod{
						newKubevirtPodWithLongName(corev1.PodRunning, t0, longVMName),
						newKubevirtPodWithLongName(corev1.PodRunning, t4, longVMName),
					},
					expectedVMName: longVMName,
					expectedPods:   2,
				},
			),
			Entry("when multiple VMs share the same truncated vmName label",
				vmDescriptionParams{
					pods: func() []corev1.Pod {
						longVMName1 := "this-is-a-very-long-virtual-machine-name-that-exceeds-sixty-three-characters-vm1"
						longVMName2 := "this-is-a-very-long-virtual-machine-name-that-exceeds-sixty-three-characters-vm2"
						longVMName3 := "this-is-a-very-long-virtual-machine-name-that-exceeds-sixty-three-characters-vm3"
						return []corev1.Pod{
							newKubevirtPodWithLongName(corev1.PodRunning, t0, longVMName1),
							newKubevirtPodWithLongName(corev1.PodRunning, t4, longVMName1),
							newKubevirtPodWithLongName(corev1.PodRunning, t2, longVMName2),
							newKubevirtPodWithLongName(corev1.PodRunning, t3, longVMName3),
						}
					}(),
					expectedVMName: "this-is-a-very-long-virtual-machine-name-that-exceeds-sixty-three-characters-vm1",
					expectedPods:   2,
				},
			),
		)

		It("returns error when domain annotation is missing", func() {
			pod := corev1.Pod{
				TypeMeta: metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "virt-launcher-broken",
					Namespace: corev1.NamespaceDefault,
					Labels:    map[string]string{kubevirtv1.AppLabel: "virt-launcher"},
				},
			}
			desc, err := NewVMDescriptionFromPod(&pod)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("missing the mandatory kubevirt annotation"))
			Expect(desc).To(BeNil())
		})
	})
})

func completedKubevirtPod(creationOffset time.Duration) corev1.Pod {
	return newKubevirtPod(corev1.PodSucceeded, creationOffset)
}

func failedKubevirtPod(creationOffset time.Duration) corev1.Pod {
	return newKubevirtPod(corev1.PodFailed, creationOffset)
}

func runningKubevirtPod(creationOffset time.Duration) corev1.Pod {
	return newKubevirtPod(corev1.PodRunning, creationOffset)
}

func domainReadyKubevirtPod(creationOffset time.Duration) corev1.Pod {
	virtLauncherPod := newKubevirtPod(corev1.PodRunning, creationOffset)
	virtLauncherPod.Annotations[kubevirtv1.MigrationTargetReadyTimestamp] = "some-timestamp"
	return virtLauncherPod
}

func nonKubevirtPod() corev1.Pod {
	return corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Pod",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "some-pod",
			Namespace: corev1.NamespaceDefault,
		},
		Spec: corev1.PodSpec{},
	}
}

func newKubevirtPod(phase corev1.PodPhase, creationOffset time.Duration) corev1.Pod {
	return corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Pod",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			UID:               uuid.NewUUID(),
			Name:              "virt-launcher-" + vmName + rand.String(5),
			Namespace:         corev1.NamespaceDefault,
			Annotations:       map[string]string{kubevirtv1.DomainAnnotation: vmName},
			Labels:            map[string]string{kubevirtv1.AppLabel: "virt-launcher", kubevirtv1.VirtualMachineNameLabel: vmName},
			CreationTimestamp: metav1.Time{Time: time.Now().Add(creationOffset)},
		},
		Spec: corev1.PodSpec{},
		Status: corev1.PodStatus{
			Phase: phase,
		},
	}
}

func newKubevirtPodWithHostname(phase corev1.PodPhase, creationOffset time.Duration, vmName, hostname string) corev1.Pod {
	return corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Pod",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			UID:               uuid.NewUUID(),
			Name:              "virt-launcher-" + vmName + "-" + rand.String(5),
			Namespace:         corev1.NamespaceDefault,
			Annotations:       map[string]string{kubevirtv1.DomainAnnotation: vmName},
			Labels:            map[string]string{kubevirtv1.AppLabel: "virt-launcher", kubevirtv1.VirtualMachineNameLabel: hostname},
			CreationTimestamp: metav1.Time{Time: time.Now().Add(creationOffset)},
		},
		Spec: corev1.PodSpec{},
		Status: corev1.PodStatus{
			Phase: phase,
		},
	}
}

func newKubevirtPodWithLongName(phase corev1.PodPhase, creationOffset time.Duration, longVMName string) corev1.Pod {
	return corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Pod",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			UID:               uuid.NewUUID(),
			Name:              "virt-launcher-" + longVMName[:40] + "-" + rand.String(5),
			Namespace:         corev1.NamespaceDefault,
			Annotations:       map[string]string{kubevirtv1.DomainAnnotation: longVMName},
			Labels:            map[string]string{kubevirtv1.AppLabel: "virt-launcher", kubevirtv1.VirtualMachineNameLabel: longVMName[:63]},
			CreationTimestamp: metav1.Time{Time: time.Now().Add(creationOffset)},
		},
		Spec: corev1.PodSpec{},
		Status: corev1.PodStatus{
			Phase: phase,
		},
	}
}

var _ = Describe("CleanUpFailedLiveMigrationTargetPod", func() {
	const (
		sourceNodeName      = "node2"
		targetNodeName      = "node3"
		sourceNodeTransitIP = "100.88.0.2"
		targetNodeTransitIP = "100.88.0.3"
	)

	DescribeTable("preserves routes used by a newer migration on the failed target's node", func(zone string, newerTargetNode string, newerTargetPhase corev1.PodPhase, sourceGone bool, newerV6 string) {
		sourcePod := runningKubevirtPod(time.Duration(0))
		targetPod := failedKubevirtPod(time.Duration(1))
		targetPod.Labels[kubevirtv1.MigrationJobLabel] = "failed-migration"
		newerTargetPod := domainReadyKubevirtPod(time.Duration(2))
		newerTargetPod.Status.Phase = newerTargetPhase
		creationTime := time.Unix(1, 0)
		sourcePod.CreationTimestamp = metav1.NewTime(creationTime)
		targetPod.CreationTimestamp = metav1.NewTime(creationTime.Add(time.Second))
		newerTargetPod.CreationTimestamp = metav1.NewTime(creationTime.Add(2 * time.Second))
		for _, pod := range []*corev1.Pod{&sourcePod, &targetPod, &newerTargetPod} {
			pod.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = "true"
		}
		sourcePod.Spec.NodeName = sourceNodeName
		targetPod.Spec.NodeName = targetNodeName
		newerTargetPod.Spec.NodeName = newerTargetNode
		targetPod.Annotations[ovntypes.OvnPodAnnotationName] = `{"default":{"ip_addresses":["10.128.2.5/24","fd10::5/64"],"mac_address":"0a:58:0a:80:02:05","role":"primary"}}`
		if newerTargetPhase == corev1.PodPending {
			delete(newerTargetPod.Annotations, kubevirtv1.MigrationTargetReadyTimestamp)
			delete(newerTargetPod.Labels, kubevirtv1.NodeNameLabel)
			Expect(isPodReadyForRouting(&newerTargetPod)).To(BeFalse())
		}
		newerTargetPod.Annotations[ovntypes.OvnPodAnnotationName] = `{"default":{"ip_addresses":["10.128.2.5/24","` + newerV6 + `/64"],"mac_address":"0a:58:0a:80:02:05","role":"primary"}}`

		Expect(config.PrepareTestConfig()).To(Succeed())
		fakeClient := util.GetOVNClientset().GetOVNKubeControllerClientset()
		wf, err := factory.NewOVNKubeControllerWatchFactory(fakeClient, sourceNodeName)
		Expect(err).ToNot(HaveOccurred())
		defer wf.Shutdown()
		// The older failed target has already left the informer by the time its
		// delete is reconciled. The running source and newer target remain.
		for _, pod := range []*corev1.Pod{&sourcePod, &newerTargetPod} {
			if sourceGone && pod == &sourcePod {
				continue
			}
			_, err = fakeClient.KubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
		}
		targetNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: targetNodeName,
				Annotations: map[string]string{
					"k8s.ovn.org/node-transit-switch-port-ifaddr": `{"ipv4":"` + targetNodeTransitIP + `/16","ipv6":"fd88::3/64"}`,
				},
			},
		}
		_, err = fakeClient.KubeClient.CoreV1().Nodes().Create(context.Background(), targetNode, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		sourceNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: sourceNodeName,
				Annotations: map[string]string{
					"k8s.ovn.org/node-transit-switch-port-ifaddr": `{"ipv4":"` + sourceNodeTransitIP + `/16","ipv6":"fd88::2/64"}`,
				},
			},
		}
		_, err = fakeClient.KubeClient.CoreV1().Nodes().Create(context.Background(), sourceNode, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(wf.Start()).To(Succeed())

		vmRouteExternalIDs := map[string]string{
			OvnZoneExternalIDKey:         zone,
			VirtualMachineExternalIDsKey: vmName,
			NamespaceExternalIDsKey:      corev1.NamespaceDefault,
		}
		// Source routes must always survive. Target routes also survive if a
		// newer, still-running target on the same node can use them.
		sourceRoute := &nbdb.LogicalRouterStaticRoute{
			UUID:        "source-route-UUID",
			IPPrefix:    "10.128.2.5",
			Nexthop:     sourceNodeTransitIP,
			Policy:      &nbdb.LogicalRouterStaticRoutePolicyDstIP,
			ExternalIDs: vmRouteExternalIDs,
		}
		targetRoute := &nbdb.LogicalRouterStaticRoute{
			UUID:        "target-route-UUID",
			IPPrefix:    "10.128.2.5",
			Nexthop:     targetNodeTransitIP,
			Policy:      &nbdb.LogicalRouterStaticRoutePolicyDstIP,
			ExternalIDs: vmRouteExternalIDs,
		}
		if sourceGone {
			// Without the source pod, legacy remote routes cannot be attributed
			// by nexthop. Current routes record the node that installed them.
			sourceRoute.ExternalIDs = map[string]string{
				OvnZoneExternalIDKey: zone, VirtualMachineExternalIDsKey: vmName,
				NamespaceExternalIDsKey: corev1.NamespaceDefault, ovntypes.NodeExternalID: sourceNodeName,
			}
		}
		sourceRouteV6 := *sourceRoute
		sourceRouteV6.UUID = "source-route-v6-UUID"
		sourceRouteV6.IPPrefix = "fd10::5"
		sourceRouteV6.Nexthop = "fd88::2"
		targetRouteV6 := *targetRoute
		targetRouteV6.UUID = "target-route-v6-UUID"
		targetRouteV6.IPPrefix = "fd10::5"
		targetRouteV6.Nexthop = "fd88::3"
		if zone == OvnLocalZone {
			sourceOutputPort := ovntypes.RouterToSwitchPrefix + sourceNodeName
			targetOutputPort := ovntypes.RouterToSwitchPrefix + targetNodeName
			for _, route := range []*nbdb.LogicalRouterStaticRoute{sourceRoute, &sourceRouteV6} {
				route.OutputPort = &sourceOutputPort
				route.Nexthop = route.IPPrefix
			}
			for _, route := range []*nbdb.LogicalRouterStaticRoute{targetRoute, &targetRouteV6} {
				route.OutputPort = &targetOutputPort
				route.Nexthop = route.IPPrefix
			}
		}
		clusterRouter := &nbdb.LogicalRouter{
			UUID:         "cluster-router-UUID",
			Name:         ovntypes.OVNClusterRouter,
			StaticRoutes: []string{sourceRoute.UUID, targetRoute.UUID, sourceRouteV6.UUID, targetRouteV6.UUID},
		}
		nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{
			NBData: []libovsdbtest.TestData{sourceRoute, targetRoute, &sourceRouteV6, &targetRouteV6, clusterRouter},
		}, nil)
		Expect(err).ToNot(HaveOccurred())
		defer cleanup.Cleanup()

		Expect(CleanUpFailedLiveMigrationTargetPod(context.Background(), nbClient, wf, &targetPod, zone)).To(Succeed())

		expectedRouter := *clusterRouter
		expectedRouter.StaticRoutes = []string{sourceRoute.UUID, sourceRouteV6.UUID}
		expectedData := []libovsdbtest.TestData{sourceRoute, &sourceRouteV6, &expectedRouter}
		if newerTargetNode == targetNodeName && newerTargetPhase == corev1.PodRunning {
			expectedRouter.StaticRoutes = append(expectedRouter.StaticRoutes, targetRoute.UUID)
			expectedData = append(expectedData, targetRoute)
			if newerV6 == targetRouteV6.IPPrefix {
				expectedRouter.StaticRoutes = append(expectedRouter.StaticRoutes, targetRouteV6.UUID)
				expectedData = append(expectedData, &targetRouteV6)
			}
		}
		Eventually(nbClient).Should(libovsdbtest.HaveData(expectedData...), "failed to clean up migration target routes in zone %s on node %s", zone, targetNodeName)
	},
		Entry("local routes, newer target pending on the same node", OvnLocalZone, targetNodeName, corev1.PodPending, false, "fd10::5"),
		Entry("remote routes, newer target pending on the same node", OvnRemoteZone, targetNodeName, corev1.PodPending, false, "fd10::5"),
		Entry("local routes, only IPv4 is reused", OvnLocalZone, targetNodeName, corev1.PodRunning, false, "fd10::6"),
		Entry("remote routes, only IPv4 is reused", OvnRemoteZone, targetNodeName, corev1.PodRunning, false, "fd10::6"),
		Entry("local routes after the source disappears", OvnLocalZone, "node4", corev1.PodRunning, true, "fd10::5"),
		Entry("remote routes after the source disappears", OvnRemoteZone, "node4", corev1.PodRunning, true, "fd10::5"),
		Entry("local routes, newer target on another node", OvnLocalZone, "node4", corev1.PodRunning, false, "fd10::5"),
		Entry("remote routes, newer target on another node", OvnRemoteZone, "node4", corev1.PodRunning, false, "fd10::5"),
		Entry("local routes, newer target on the same node", OvnLocalZone, targetNodeName, corev1.PodRunning, false, "fd10::5"),
		Entry("remote routes, newer target on the same node", OvnRemoteZone, targetNodeName, corev1.PodRunning, false, "fd10::5"),
		Entry("local routes, newer target also failed", OvnLocalZone, targetNodeName, corev1.PodFailed, false, "fd10::5"),
		Entry("remote routes, newer target also failed", OvnRemoteZone, targetNodeName, corev1.PodFailed, false, "fd10::5"),
	)
})
