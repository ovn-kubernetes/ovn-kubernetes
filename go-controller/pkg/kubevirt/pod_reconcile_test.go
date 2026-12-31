// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package kubevirt

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onsi/gomega"
	"github.com/stretchr/testify/require"
	kubevirtv1 "kubevirt.io/api/core/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	listersv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	logicalswitchmanager "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/logical_switch_manager"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

type pausedDHCPDeleteClient struct {
	libovsdbclient.Client
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *pausedDHCPDeleteClient) Transact(ctx context.Context, operations ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	for _, op := range operations {
		if op.Table == nbdb.DHCPOptionsTable && op.Op == ovsdb.OperationDelete {
			c.once.Do(func() { close(c.started) })
			select {
			case <-c.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	return c.Client.Transact(ctx, operations...)
}

func waitForVMWorkerAtLock(t *testing.T, caller string) {
	t.Helper()
	require.Eventually(t, func() bool {
		return ovntest.GoroutineHasFrames(caller, "sync.(*Mutex).Lock")
	}, time.Second, time.Millisecond, "%s must reach the VM lock", caller)
}

func TestRemoteSourceReplayPreservesReplacementDHCP(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig())
	config.IPv4Mode, config.IPv6Mode = true, false
	wf, err := factory.NewOVNKubeControllerWatchFactory(util.GetOVNClientset().GetOVNKubeControllerClientset(), "target")
	require.NoError(t, err)
	t.Cleanup(wf.Shutdown)
	source := runningKubevirtPod(0)
	source.Name, source.UID, source.Spec.NodeName = "source", "source", "source"
	source.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
	source.Labels[kubevirtv1.NodeNameLabel] = "source"
	source.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
	ips := ovntest.MustParseIPNets("10.244.1.8/24")
	source.Annotations, err = util.MarshalPodAnnotation(source.Annotations, &util.PodAnnotation{
		IPs: ips, MAC: ovntest.MustParseMAC("0a:58:0a:f4:01:08"),
	}, types.DefaultNetworkName)
	require.NoError(t, err)
	failed := source.DeepCopy()
	failed.Name, failed.UID, failed.Spec.NodeName = "failed", "failed", "target"
	failed.Status.Phase = corev1.PodFailed
	failed.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
	for _, pod := range []*corev1.Pod{&source, failed} {
		require.NoError(t, wf.PodCoreInformer().Informer().GetStore().Add(pod))
	}
	require.NoError(t, wf.NodeCoreInformer().Informer().GetStore().Add(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "source", Annotations: map[string]string{
			"k8s.ovn.org/node-subnets":                    `{"default":["10.244.2.0/24"]}`,
			"k8s.ovn.org/node-transit-switch-port-ifaddr": `{"ipv4":"100.88.0.2/16"}`,
		}},
	}))
	replacement := failed.DeepCopy()
	replacement.Name, replacement.UID, replacement.Status.Phase = "replacement", "replacement", corev1.PodPending
	replacement.CreationTimestamp = metav1.NewTime(time.Unix(3, 0))
	staleDHCP := &nbdb.DHCPOptions{UUID: "stale-dhcp", Cidr: "10.244.1.0/24", ExternalIDs: map[string]string{
		string(libovsdbops.ObjectNameKey): source.Namespace + "/" + vmName, OvnZoneExternalIDKey: OvnLocalZone,
	}}
	port := &nbdb.LogicalSwitchPort{UUID: "replacement-port", Name: util.GetLogicalPortName(replacement.Namespace, replacement.Name)}
	nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{
		&nbdb.LogicalRouter{Name: types.OVNClusterRouter}, staleDHCP, port,
		&nbdb.LogicalSwitchPort{UUID: "failed-port", Name: util.GetLogicalPortName(failed.Namespace, failed.Name), Dhcpv4Options: &staleDHCP.UUID},
		&nbdb.LogicalSwitch{Name: "target", Ports: []string{"failed-port", port.UUID}},
		&nbdb.LogicalSwitchPort{UUID: "source-port", Name: util.GetLogicalPortName(source.Namespace, source.Name), Dhcpv4Options: &staleDHCP.UUID},
		&nbdb.LogicalSwitch{Name: "source", Ports: []string{"source-port"}},
	}}, nil)
	require.NoError(t, err)
	t.Cleanup(cleanup.Cleanup)
	paused := &pausedDHCPDeleteClient{Client: nbClient, started: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(paused.release) })
	var workers sync.WaitGroup
	defer func() {
		release()
		done := make(chan struct{})
		go func() { workers.Wait(); close(done) }()
		gomega.NewWithT(t).Eventually(done, 5*time.Second).Should(gomega.BeClosed())
	}()
	sourceResult := make(chan error, 1)
	workers.Add(1)
	go func() {
		defer workers.Done()
		sourceResult <- EnsureRemoteZonePodAddressesToNodeRoute(context.Background(), wf, paused, &source, "target")
	}()
	g := gomega.NewWithT(t)
	g.Eventually(paused.started, 5*time.Second).Should(gomega.BeClosed(), "pause source replay after it observes the failed target")
	require.NoError(t, wf.PodCoreInformer().Informer().GetStore().Add(replacement))
	targetResult := make(chan error, 1)
	workers.Add(1)
	go func() {
		defer workers.Done()
		targetResult <- EnsureDHCPOptionsForLSP(context.Background(), types.DefaultNetworkControllerName, nbClient, replacement, ips, port)
	}()
	waitForVMWorkerAtLock(t, "kubevirt.EnsureDHCPOptionsForLSP")
	g.Expect(targetResult).NotTo(gomega.Receive(), "DHCP setup must wait for the in-flight cleanup")
	release()
	g.Eventually(sourceResult, 5*time.Second).Should(gomega.Receive(gomega.Succeed()))
	g.Eventually(targetResult, 5*time.Second).Should(gomega.Receive(gomega.Succeed()))
	readDHCP := func() ([]nbdb.DHCPOptions, error) {
		var options []nbdb.DHCPOptions
		err := nbClient.List(context.Background(), &options)
		return options, err
	}
	readPort := func() (*nbdb.LogicalSwitchPort, error) {
		return libovsdbops.GetLogicalSwitchPort(nbClient, &nbdb.LogicalSwitchPort{Name: port.Name})
	}
	g.Eventually(readPort, 5*time.Second).Should(gomega.HaveField("Dhcpv4Options", gomega.Not(gomega.BeNil())))
	committedPort, err := readPort()
	require.NoError(t, err)
	g.Eventually(readDHCP, 5*time.Second).Should(gomega.ConsistOf(gomega.HaveField("UUID", gomega.Equal(*committedPort.Dhcpv4Options))), "the replacement's DHCP must survive source replay")
	require.NoError(t, EnsureRemoteZonePodAddressesToNodeRoute(context.Background(), wf, nbClient, &source, "target"))
	g.Eventually(readPort, 5*time.Second).Should(gomega.HaveField("Dhcpv4Options", gomega.Equal(committedPort.Dhcpv4Options)), "source replay must preserve the replacement LSP's DHCP reference")
	g.Eventually(readDHCP, 5*time.Second).Should(gomega.ConsistOf(gomega.HaveField("UUID", gomega.Equal(*committedPort.Dhcpv4Options))), "subsequent source replay must preserve live launcher references")
	replacement = replacement.DeepCopy()
	replacement.Status.Phase = corev1.PodFailed
	require.NoError(t, wf.PodCoreInformer().Informer().GetStore().Update(replacement))
	require.NoError(t, EnsureRemoteZonePodAddressesToNodeRoute(context.Background(), wf, nbClient, &source, "target"))
	g.Eventually(readDHCP, 5*time.Second).Should(gomega.BeEmpty(), "unused DHCP must still be removed after the replacement fails")
}

func TestMigrationCancellationWhileWaitingForVMLock(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig())
	pod := completedKubevirtPod(0)
	pod.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
	wf, err := factory.NewOVNKubeControllerWatchFactory(util.GetOVNClientset().GetOVNKubeControllerClientset(), "node")
	require.NoError(t, err, "create the launcher informer")
	t.Cleanup(wf.Shutdown)
	nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{}, nil)
	require.NoError(t, err, "start the migration database")
	t.Cleanup(cleanup.Cleanup)
	vm, err := NewVMDescriptionFromPod(&pod)
	require.NoError(t, err, "identify the VM")
	key := vm.Key().String()
	for _, tc := range []struct {
		name string
		run  func(context.Context) error
	}{
		{"local routing", func(ctx context.Context) error {
			return EnsureDefaultNetworkForLocalMigratablePod(ctx, wf, nbClient, logicalswitchmanager.NewLogicalSwitchManager(), &pod, nil, config.Default.ClusterSubnets)
		}},
		{"remote routing", func(ctx context.Context) error {
			return EnsureRemoteZonePodAddressesToNodeRoute(ctx, wf, nbClient, &pod, "node")
		}},
		{"VM cleanup", func(ctx context.Context) error {
			return CleanUpLiveMigratablePod(ctx, nbClient, wf, &pod)
		}},
		{"target cleanup", func(ctx context.Context) error {
			return CleanUpFailedLiveMigrationTargetPod(ctx, nbClient, wf, &pod, OvnRemoteZone)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			liveMigrationVMLocks.LockKey(key)
			defer liveMigrationVMLocks.UnlockKey(key)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- tc.run(ctx) }()
			require.Eventually(t, func() bool {
				return ovntest.GoroutineHasFrames("kubevirt.WithLiveMigrationVMLock", "LockKeyWithContext")
			}, 5*time.Second, time.Millisecond, "worker must wait for the VM lock")
			cancel()
			gomega.NewWithT(t).Eventually(result, 5*time.Second).Should(gomega.Receive(gomega.MatchError(context.Canceled)),
				"cancellation must drain the worker while another launcher holds the lock")
		})
	}
}

func TestLiveMigrationCleanupRechecksOwnershipUnderLock(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig())
	pod := completedKubevirtPod(0)
	pod.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
	wf, err := factory.NewOVNKubeControllerWatchFactory(util.GetOVNClientset().GetOVNKubeControllerClientset(), "node")
	require.NoError(t, err)
	t.Cleanup(wf.Shutdown)
	ids := map[string]string{string(libovsdbops.ObjectNameKey): pod.Namespace + "/" + vmName, OvnZoneExternalIDKey: OvnLocalZone}
	dhcp := &nbdb.DHCPOptions{UUID: "dhcp", Cidr: "10.244.1.0/24", ExternalIDs: ids}
	route := &nbdb.LogicalRouterStaticRoute{UUID: "route", IPPrefix: "10.244.1.8", Nexthop: "10.244.1.8", ExternalIDs: ids}
	initial := []libovsdbtest.TestData{
		dhcp, route,
		&nbdb.LogicalSwitchPort{UUID: "port", Name: "launcher", Dhcpv4Options: &dhcp.UUID},
		&nbdb.LogicalSwitch{UUID: "switch", Name: "node", Ports: []string{"port"}},
		&nbdb.LogicalRouter{UUID: "router", Name: types.OVNClusterRouter, StaticRoutes: []string{route.UUID}},
	}
	nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: initial}, nil)
	require.NoError(t, err)
	t.Cleanup(cleanup.Cleanup)
	vm, err := NewVMDescriptionFromPod(&pod)
	require.NoError(t, err)
	key := vm.Key().String()
	liveMigrationVMLocks.LockKey(key)
	release := sync.OnceFunc(func() { liveMigrationVMLocks.UnlockKey(key) })
	cleaned := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		cleaned <- CleanUpLiveMigratablePod(context.Background(), nbClient, wf, &pod)
	}()
	defer func() {
		release()
		gomega.NewWithT(t).Eventually(finished, 5*time.Second).Should(gomega.BeClosed(), "VM cleanup worker must finish")
	}()
	// sync.Mutex waits are not durably blocked in synctest. Observe this
	// specific cleanup at the contested lock before publishing the launcher.
	waitForVMWorkerAtLock(t, "kubevirt.CleanUpLiveMigratablePod")
	newLauncher := runningKubevirtPod(time.Second)
	require.NoError(t, wf.PodCoreInformer().Informer().GetStore().Add(&newLauncher))
	release()
	select {
	case err := <-cleaned:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("VM cleanup did not finish after releasing the lock")
	}

	gomega.NewWithT(t).Eventually(nbClient, 5*time.Second).Should(libovsdbtest.HaveData(initial...), "cleanup must preserve the new launcher's shared DHCP and routes")
}

func TestUnscheduledMigrationTargetDoesNotTakeRoutingOwnership(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig())
	wf, err := factory.NewOVNKubeControllerWatchFactory(util.GetOVNClientset().GetOVNKubeControllerClientset(), "source")
	require.NoError(t, err, "create the VM informer fixture")
	t.Cleanup(wf.Shutdown)
	source := runningKubevirtPod(0)
	source.Spec.NodeName = "source"
	source.Labels[kubevirtv1.NodeNameLabel] = "source"
	source.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
	target := source.DeepCopy()
	target.Name, target.UID, target.Spec.NodeName = "target", "target", ""
	target.CreationTimestamp = metav1.NewTime(source.CreationTimestamp.Add(time.Second))
	target.Status.Phase = corev1.PodPending
	delete(target.Labels, kubevirtv1.NodeNameLabel)
	for _, pod := range []*corev1.Pod{&source, target} {
		require.NoError(t, wf.PodCoreInformer().Informer().GetStore().Add(pod), "publish the migration launchers")
	}
	sourceReady, err := virtualMachinePodReadyForRouting(wf.PodCoreInformer().Lister(), &source)
	require.NoError(t, err, "check source routing eligibility")
	require.NotNil(t, sourceReady, "an unscheduled target must not displace the source")
	targetReady, err := virtualMachinePodReadyForRouting(wf.PodCoreInformer().Lister(), target)
	require.NoError(t, err, "check target routing eligibility")
	require.Nil(t, targetReady, "two empty node names do not indicate readiness")
}

func TestRoutingWithSameSecondLaunchers(t *testing.T) {
	source := runningKubevirtPod(0)
	source.Spec.NodeName, source.UID = "source", "source"
	source.Labels[kubevirtv1.NodeNameLabel] = "source"
	source.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
	target := source.DeepCopy()
	target.Name, target.UID, target.Spec.NodeName = "target", "target", "target"
	target.Labels[kubevirtv1.MigrationJobLabel] = "migration"
	ready := target.DeepCopy()
	ready.Annotations[kubevirtv1.MigrationTargetReadyTimestamp] = "ready"
	failed := target.DeepCopy()
	failed.Status.Phase = corev1.PodFailed
	for _, tc := range []struct {
		name   string
		target *corev1.Pod
		owner  *corev1.Pod
	}{
		{"pending", target, &source},
		{"ready", ready, ready},
		{"failed", failed, &source},
	} {
		t.Run(tc.name, func(t *testing.T) {
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			for _, launcher := range []*corev1.Pod{tc.target, &source} {
				require.NoError(t, indexer.Add(launcher))
			}
			for _, launcher := range []*corev1.Pod{&source, tc.target} {
				got, err := virtualMachinePodReadyForRouting(listersv1.NewPodLister(indexer), launcher)
				require.NoError(t, err)
				require.Equal(t, launcher == tc.owner, got != nil, "routing eligibility for %s", launcher.Name)
			}
		})
	}
}

// Replace the launcher's cached snapshot after Get but before the VM pod list.
type changingPodIndexer struct {
	cache.Indexer
	next *corev1.Pod
}

func (i changingPodIndexer) GetByKey(key string) (interface{}, bool, error) {
	current, found, err := i.Indexer.GetByKey(key)
	if err != nil || !found {
		return current, found, err
	}
	return current, true, i.Indexer.Update(i.next)
}

func TestRoutingRechecksTargetInMigrationSnapshot(t *testing.T) {
	target := domainReadyKubevirtPod(0)
	target.Spec.NodeName, target.UID = "target", "initial"
	target.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
	failed := target.DeepCopy()
	failed.Status.Phase = corev1.PodFailed
	replacement := target.DeepCopy()
	replacement.UID = "replacement"
	for _, next := range []*corev1.Pod{failed, replacement} {
		t.Run(string(next.UID), func(t *testing.T) {
			index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			require.NoError(t, index.Add(&target), "publish ready target")
			lister := listersv1.NewPodLister(changingPodIndexer{index, next})
			ready, err := virtualMachinePodReadyForRouting(lister, &target)
			require.NoError(t, err, "read migration status")
			require.Nil(t, ready, "routing must ignore the stale ready target")
		})
	}
}

func TestStaleReadyTargetCannotRestoreRoutesAfterFailure(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig())
	source := runningKubevirtPod(0)
	source.Spec.NodeName = "source"
	source.Labels[kubevirtv1.NodeNameLabel] = "source"
	source.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
	target := source.DeepCopy()
	target.Name, target.UID, target.Spec.NodeName = "target", "target", "target"
	target.CreationTimestamp = metav1.NewTime(source.CreationTimestamp.Add(time.Second))
	target.Annotations[kubevirtv1.MigrationTargetReadyTimestamp] = "ready"
	wf, err := factory.NewOVNKubeControllerWatchFactory(util.GetOVNClientset().GetOVNKubeControllerClientset(), "target")
	require.NoError(t, err)
	t.Cleanup(wf.Shutdown)
	for _, pod := range []*corev1.Pod{&source, target} {
		require.NoError(t, wf.PodCoreInformer().Informer().GetStore().Add(pod))
	}
	ready, err := virtualMachinePodReadyForRouting(wf.PodCoreInformer().Lister(), target)
	require.NoError(t, err)
	require.NotNil(t, ready, "the initial target snapshot can own the routes")
	nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{
		&nbdb.LogicalRouter{Name: types.OVNClusterRouter},
	}}, nil)
	require.NoError(t, err, "create the route writer fixture")
	t.Cleanup(cleanup.Cleanup)
	target.Annotations, err = util.MarshalPodAnnotation(target.Annotations, &util.PodAnnotation{
		IPs: ovntest.MustParseIPNets("10.244.1.8/24"), MAC: ovntest.MustParseMAC("0a:58:0a:f4:01:08"),
	}, types.DefaultNetworkName)
	require.NoError(t, err, "annotate the ready target")
	require.NoError(t, wf.PodCoreInformer().Informer().GetStore().Update(target))
	require.NoError(t, wf.NodeCoreInformer().Informer().GetStore().Add(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "target", Annotations: map[string]string{
			"k8s.ovn.org/node-subnets":                    `{"default":["10.244.2.0/24"]}`,
			"k8s.ovn.org/node-transit-switch-port-ifaddr": `{"ipv4":"100.88.0.2/16"}`,
		}},
	}))
	require.NoError(t, EnsureRemoteZonePodAddressesToNodeRoute(context.Background(), wf, nbClient, target, "source"), "a ready target must program a route before the race")
	g := gomega.NewWithT(t)
	readRoutes := func() ([]nbdb.LogicalRouterStaticRoute, error) {
		var routes []nbdb.LogicalRouterStaticRoute
		err := nbClient.List(context.Background(), &routes)
		return routes, err
	}
	g.Eventually(readRoutes, 5*time.Second).Should(gomega.HaveLen(1), "verify the route writer's positive path")
	vm, err := NewVMDescriptionFromPod(target)
	require.NoError(t, err)
	key := vm.Key().String()
	liveMigrationVMLocks.LockKey(key)
	unlock := sync.OnceFunc(func() { liveMigrationVMLocks.UnlockKey(key) })
	defer unlock()
	result := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		result <- EnsureRemoteZonePodAddressesToNodeRoute(context.Background(), wf, nbClient, target, "source")
	}()
	defer func() { unlock(); g.Eventually(done, 5*time.Second).Should(gomega.BeClosed(), "join the route writer") }()
	waitForVMWorkerAtLock(t, "kubevirt.EnsureRemoteZonePodAddressesToNodeRoute")
	failed := target.DeepCopy()
	failed.Status.Phase = corev1.PodFailed
	require.NoError(t, wf.PodCoreInformer().Informer().GetStore().Update(failed))
	ready, err = virtualMachinePodReadyForRouting(wf.PodCoreInformer().Lister(), target)
	require.NoError(t, err)
	require.Nil(t, ready, "the old Running snapshot must not restore the failed target's routes")
	require.NoError(t, DeleteRoutingForMigratedPod(context.Background(), nbClient, failed), "clean up the failed target under the held VM lock")
	g.Eventually(readRoutes, 5*time.Second).Should(gomega.BeEmpty(), "observe cleanup before releasing the stale writer")
	unlock()
	g.Eventually(result, 5*time.Second).Should(gomega.Receive(gomega.Succeed()), "the blocked writer must recheck readiness under the VM lock")
	var routes []nbdb.LogicalRouterStaticRoute
	require.NoError(t, nbClient.List(context.Background(), &routes))
	require.Empty(t, routes, "a stale ready snapshot must not create target routes after failure")
}

func TestRemoteRouteWriterUsesAnnotationPublishedWhileWaiting(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig())
	target := runningKubevirtPod(0)
	target.Spec.NodeName = "target"
	target.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
	wf, err := factory.NewOVNKubeControllerWatchFactory(util.GetOVNClientset().GetOVNKubeControllerClientset(), "source")
	require.NoError(t, err)
	t.Cleanup(wf.Shutdown)
	require.NoError(t, wf.PodCoreInformer().Informer().GetStore().Add(&target))
	require.NoError(t, wf.NodeCoreInformer().Informer().GetStore().Add(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "target", Annotations: map[string]string{
			"k8s.ovn.org/node-subnets":                    `{"default":["10.244.2.0/24","fd00:2::/64"]}`,
			"k8s.ovn.org/node-transit-switch-port-ifaddr": `{"ipv4":"100.88.0.2/16","ipv6":"fd97::2/64"}`,
		}},
	}))
	nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{
		&nbdb.LogicalRouter{Name: types.OVNClusterRouter},
	}}, nil)
	require.NoError(t, err)
	t.Cleanup(cleanup.Cleanup)
	vm, err := NewVMDescriptionFromPod(&target)
	require.NoError(t, err)
	key := vm.Key().String()
	liveMigrationVMLocks.LockKey(key)
	unlock := sync.OnceFunc(func() { liveMigrationVMLocks.UnlockKey(key) })
	defer unlock()
	result := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		result <- EnsureRemoteZonePodAddressesToNodeRoute(context.Background(), wf, nbClient, &target, "source")
	}()
	g := gomega.NewWithT(t)
	defer func() { unlock(); g.Eventually(done, 5*time.Second).Should(gomega.BeClosed()) }()
	waitForVMWorkerAtLock(t, "kubevirt.EnsureRemoteZonePodAddressesToNodeRoute")
	ready := target.DeepCopy()
	ready.Annotations[kubevirtv1.MigrationTargetReadyTimestamp] = "ready"
	ready.Annotations, err = util.MarshalPodAnnotation(ready.Annotations, &util.PodAnnotation{
		IPs: ovntest.MustParseIPNets("10.244.1.8/24", "fd00:1::8/64"), MAC: ovntest.MustParseMAC("0a:58:0a:f4:01:08"),
	}, types.DefaultNetworkName)
	require.NoError(t, err)
	require.NoError(t, wf.PodCoreInformer().Informer().GetStore().Update(ready))
	unlock()
	g.Eventually(result, 5*time.Second).Should(gomega.Receive(gomega.Succeed()), "use the annotation that arrived while waiting")
	g.Eventually(func() ([]nbdb.LogicalRouterStaticRoute, error) {
		var routes []nbdb.LogicalRouterStaticRoute
		err := nbClient.List(context.Background(), &routes)
		return routes, err
	}, 5*time.Second).Should(gomega.ConsistOf(
		gomega.SatisfyAll(gomega.HaveField("IPPrefix", "10.244.1.8"), gomega.HaveField("Nexthop", "100.88.0.2")),
		gomega.SatisfyAll(gomega.HaveField("IPPrefix", "fd00:1::8"), gomega.HaveField("Nexthop", "fd97::2")),
	))
}

func TestSourceRoutingSurvivesFailedTargetAndPendingReplacement(t *testing.T) {
	for _, zone := range []string{OvnLocalZone, OvnRemoteZone} {
		t.Run(zone, func(t *testing.T) {
			require.NoError(t, config.PrepareTestConfig())
			config.IPv4Mode, config.IPv6Mode = true, true
			wf, err := factory.NewOVNKubeControllerWatchFactory(util.GetOVNClientset().GetOVNKubeControllerClientset(), "source")
			require.NoError(t, err)
			t.Cleanup(wf.Shutdown)
			source := runningKubevirtPod(0)
			source.Spec.NodeName = "source"
			source.UID = "source"
			source.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
			source.Labels[kubevirtv1.NodeNameLabel] = "source"
			source.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
			source.Annotations, err = util.MarshalPodAnnotation(source.Annotations, &util.PodAnnotation{
				IPs: ovntest.MustParseIPNets("10.244.1.8/24", "fd01::8/64"), MAC: ovntest.MustParseMAC("0a:58:0a:f4:01:08"),
			}, types.DefaultNetworkName)
			require.NoError(t, err)
			failed := source.DeepCopy()
			failed.Name, failed.UID, failed.Spec.NodeName = "failed", "failed", "failed"
			failed.Status.Phase = corev1.PodFailed
			failed.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
			pending := source.DeepCopy()
			pending.Name, pending.UID, pending.Spec.NodeName = "pending", "pending", "pending"
			pending.Status.Phase = corev1.PodPending
			pending.CreationTimestamp = metav1.NewTime(time.Unix(3, 0))
			for _, pod := range []*corev1.Pod{&source, failed, pending} {
				require.NoError(t, wf.PodCoreInformer().Informer().GetStore().Add(pod))
			}
			require.NoError(t, wf.NodeCoreInformer().Informer().GetStore().Add(&corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "source", Annotations: map[string]string{
					util.OvnNodeID:                                "4",
					"k8s.ovn.org/node-subnets":                    `{"default":["10.244.2.0/24","fd02::/64"]}`,
					"k8s.ovn.org/node-transit-switch-port-ifaddr": `{"ipv4":"100.88.0.2/16","ipv6":"fd88::2/64"}`,
				}},
			}))
			preparedDHCP := &nbdb.DHCPOptions{UUID: "target-dhcp", Cidr: "10.244.1.0/24", ExternalIDs: map[string]string{
				string(libovsdbops.ObjectNameKey): source.Namespace + "/" + vmName, OvnZoneExternalIDKey: OvnLocalZone,
			}}
			nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{
				&nbdb.LogicalRouter{UUID: "router", Name: types.OVNClusterRouter},
				preparedDHCP,
				&nbdb.LogicalSwitchPort{UUID: "target-port", Name: util.GetLogicalPortName(pending.Namespace, pending.Name), Dhcpv4Options: &preparedDHCP.UUID},
				&nbdb.LogicalSwitch{UUID: "switch", Name: "target-node", Ports: []string{"target-port"}},
			}}, nil)
			require.NoError(t, err)
			t.Cleanup(cleanup.Cleanup)
			if zone == OvnLocalZone {
				err = EnsureDefaultNetworkForLocalMigratablePod(context.Background(), wf, nbClient, logicalswitchmanager.NewLogicalSwitchManager(), &source, nil,
					[]config.CIDRNetworkEntry{{CIDR: ovntest.MustParseIPNet("10.244.0.0/16"), HostSubnetLength: 24}, {CIDR: ovntest.MustParseIPNet("fd00::/16"), HostSubnetLength: 64}})
			} else {
				err = EnsureRemoteZonePodAddressesToNodeRoute(context.Background(), wf, nbClient, &source, pending.Spec.NodeName)
			}
			require.NoError(t, err)
			g := gomega.NewWithT(t)
			var expectedRoutes []interface{}
			for i, prefix := range []string{"10.244.1.8", "fd01::8"} {
				path := gomega.HaveField("Nexthop", []string{"100.88.0.2", "fd88::2"}[i])
				if zone == OvnLocalZone {
					path = gomega.SatisfyAll(gomega.HaveField("Nexthop", prefix),
						gomega.HaveField("OutputPort", gomega.Equal(ptr.To(types.RouterToSwitchPrefix+source.Spec.NodeName))))
				}
				expectedRoutes = append(expectedRoutes, gomega.SatisfyAll(
					gomega.HaveField("IPPrefix", prefix), path,
					gomega.HaveField("ExternalIDs", gomega.SatisfyAll(
						gomega.HaveKeyWithValue(OvnZoneExternalIDKey, zone),
						gomega.HaveKeyWithValue(types.NodeExternalID, source.Spec.NodeName))),
				))
			}
			g.Eventually(func() ([]*nbdb.LogicalRouterStaticRoute, error) {
				return libovsdbops.FindLogicalRouterStaticRoutesWithPredicate(nbClient, func(route *nbdb.LogicalRouterStaticRoute) bool {
					return externalIDsContainsVM(route.ExternalIDs, &ktypes.NamespacedName{Namespace: source.Namespace, Name: vmName})
				})
			}, 5*time.Second).Should(gomega.ConsistOf(expectedRoutes...), "both source routes must have the expected zone, owner, and path")
			var dhcpOptions []nbdb.DHCPOptions
			require.NoError(t, nbClient.List(context.Background(), &dhcpOptions))
			require.Len(t, dhcpOptions, 1, "source replay must preserve DHCP prepared for the pending target")
			// Once the replacement is ready, an old source replay must not
			// reclaim the route from it.
			for _, signal := range []string{"timestamp", "node label"} {
				t.Run(signal, func(t *testing.T) {
					ready := pending.DeepCopy()
					ready.Status.Phase = corev1.PodRunning
					if signal == "timestamp" {
						ready.Annotations[kubevirtv1.MigrationTargetReadyTimestamp] = "ready"
					} else {
						ready.Labels[kubevirtv1.NodeNameLabel] = ready.Spec.NodeName
					}
					require.NoError(t, wf.PodCoreInformer().Informer().GetStore().Update(ready), "publish target readiness")
					sourceReady, err := virtualMachinePodReadyForRouting(wf.PodCoreInformer().Lister(), &source)
					require.NoError(t, err, "check source routing eligibility")
					require.Nil(t, sourceReady, "the source must stop writing once the target qualifies")
					targetReady, err := virtualMachinePodReadyForRouting(wf.PodCoreInformer().Lister(), ready)
					require.NoError(t, err, "check target routing eligibility")
					require.NotNil(t, targetReady, "the target must use the same readiness decision")
				})
			}
		})
	}
}

func TestFailedMigrationRouteCleanupUsesCurrentOwnership(t *testing.T) {
	for _, test := range []struct {
		name, targetAddress, survivorIPv6 string
		owned, replacement                bool
	}{
		{name: "owned routes without a target node", owned: true},
		{name: "legacy routes without a target node"},
		{name: "legacy route for an address the survivor no longer uses", survivorIPv6: "fd01::9"},
		{name: "same-name replacement waiting after a transit address change", targetAddress: "100.88.0.4", survivorIPv6: "fd01::9", replacement: true},
		{name: "legacy routes after a target transit address change", targetAddress: "100.88.0.4"},
		{name: "legacy routes with current target addresses", targetAddress: "100.88.0.3"},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.NoError(t, config.PrepareTestConfig())
			config.IPv4Mode, config.IPv6Mode = true, true
			wf, err := factory.NewOVNKubeControllerWatchFactory(util.GetOVNClientset().GetOVNKubeControllerClientset(), "local")
			require.NoError(t, err)
			t.Cleanup(wf.Shutdown)
			source := runningKubevirtPod(0)
			source.Spec.NodeName, source.UID = "source", "source"
			source.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
			source.Labels[kubevirtv1.NodeNameLabel] = "source"
			source.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
			source.Annotations, err = util.MarshalPodAnnotation(source.Annotations, &util.PodAnnotation{
				IPs: ovntest.MustParseIPNets("10.244.1.8/24", "fd01::8/64"), MAC: ovntest.MustParseMAC("0a:58:0a:f4:01:08"),
			}, types.DefaultNetworkName)
			require.NoError(t, err)
			failed := source.DeepCopy()
			failed.Name, failed.UID, failed.Spec.NodeName = "failed", "failed", "target"
			failed.Status.Phase = corev1.PodFailed
			failed.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
			if test.survivorIPv6 != "" {
				delete(source.Annotations, types.OvnPodAnnotationName)
				source.Annotations, err = util.MarshalPodAnnotation(source.Annotations, &util.PodAnnotation{
					IPs: ovntest.MustParseIPNets("10.244.1.8/24", test.survivorIPv6+"/64"), MAC: ovntest.MustParseMAC("0a:58:0a:f4:01:08"),
				}, types.DefaultNetworkName)
				require.NoError(t, err)
			}
			require.NoError(t, wf.PodCoreInformer().Informer().GetStore().Add(&source))
			if test.replacement {
				replacement := failed.DeepCopy()
				replacement.UID = "replacement"
				replacement.Status.Phase = corev1.PodPending
				delete(replacement.Annotations, types.OvnPodAnnotationName)
				require.NoError(t, wf.PodCoreInformer().Informer().GetStore().Add(replacement))
			}
			if test.targetAddress != "" {
				require.NoError(t, wf.NodeCoreInformer().Informer().GetStore().Add(&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: "target", Annotations: map[string]string{
						"k8s.ovn.org/node-transit-switch-port-ifaddr": fmt.Sprintf(`{"ipv4":%q,"ipv6":%q}`, test.targetAddress+"/16", "fd88::"+strings.TrimPrefix(test.targetAddress, "100.88.0.")+"/64"),
					}},
				}))
			}
			require.NoError(t, wf.NodeCoreInformer().Informer().GetStore().Add(&corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "source", Annotations: map[string]string{
					"k8s.ovn.org/node-subnets":                    `{"default":["10.244.2.0/24","fd02::/64"]}`,
					"k8s.ovn.org/node-transit-switch-port-ifaddr": `{"ipv4":"100.88.0.2/16","ipv6":"fd88::2/64"}`,
				}},
			}))
			router := &nbdb.LogicalRouter{UUID: "router", Name: types.OVNClusterRouter}
			initial := []libovsdbtest.TestData{router}
			var sourceRoutes []*nbdb.LogicalRouterStaticRoute
			for _, node := range []string{"source", "target"} {
				for i, prefix := range []string{"10.244.1.8", "fd01::8"} {
					if test.survivorIPv6 != "" && node == "source" && i == 1 {
						prefix = test.survivorIPv6
					}
					nexthops := []string{"100.88.0.2", "fd88::2"}
					if node == "target" {
						nexthops = []string{"100.88.0.3", "fd88::3"}
					}
					route := &nbdb.LogicalRouterStaticRoute{
						UUID: node + prefix, IPPrefix: prefix, Nexthop: nexthops[i], Policy: ptr.To(nbdb.LogicalRouterStaticRoutePolicyDstIP),
						ExternalIDs: map[string]string{OvnZoneExternalIDKey: OvnRemoteZone, VirtualMachineExternalIDsKey: vmName, NamespaceExternalIDsKey: source.Namespace},
					}
					if test.owned {
						route.ExternalIDs[types.NodeExternalID] = node
					}
					if node == "source" {
						sourceRoutes = append(sourceRoutes, route)
					}
					router.StaticRoutes = append(router.StaticRoutes, route.UUID)
					initial = append(initial, route)
				}
			}
			nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: initial}, nil)
			require.NoError(t, err)
			t.Cleanup(cleanup.Cleanup)
			g := gomega.NewWithT(t)
			err = CleanUpFailedLiveMigrationTargetPod(context.Background(), nbClient, wf, failed, OvnRemoteZone)
			if test.owned || test.targetAddress == "100.88.0.3" {
				require.NoError(t, err, "node ownership must suffice after the target node disappears")
				expectedRouter := *router
				expectedRouter.StaticRoutes = []string{sourceRoutes[0].UUID, sourceRoutes[1].UUID}
				g.Eventually(nbClient, 5*time.Second).Should(libovsdbtest.HaveData(&expectedRouter, sourceRoutes[0], sourceRoutes[1]), "delete target routes while retaining both source routes")
			} else {
				require.ErrorContains(t, err, "cannot identify legacy VM routes for target node target")
				survivorIPv6 := "fd01::8"
				if test.survivorIPv6 != "" {
					survivorIPv6 = test.survivorIPv6
					// Only the shared IPv4 route needs replay. No launcher will
					// repair the legacy route for the failed target's IPv6 address.
					router.StaticRoutes = router.StaticRoutes[:3]
					initial = initial[:4]
				}
				g.Eventually(nbClient, 5*time.Second).Should(libovsdbtest.HaveData(initial...), "preserve ambiguous routes until the survivor repairs routing")
				require.NoError(t, EnsureRemoteZonePodAddressesToNodeRoute(context.Background(), wf, nbClient, &source, "local"))
				g.Eventually(func() ([]nbdb.LogicalRouterStaticRoute, error) {
					var routes []nbdb.LogicalRouterStaticRoute
					err := nbClient.List(context.Background(), &routes)
					return routes, err
				}, 5*time.Second).Should(gomega.ConsistOf(
					gomega.SatisfyAll(gomega.HaveField("IPPrefix", "10.244.1.8"), gomega.HaveField("Nexthop", "100.88.0.2"), gomega.HaveField("ExternalIDs", gomega.HaveKeyWithValue(types.NodeExternalID, "source"))),
					gomega.SatisfyAll(gomega.HaveField("IPPrefix", survivorIPv6), gomega.HaveField("Nexthop", "fd88::2"), gomega.HaveField("ExternalIDs", gomega.HaveKeyWithValue(types.NodeExternalID, "source"))),
				))
				require.NoError(t, CleanUpFailedLiveMigrationTargetPod(context.Background(), nbClient, wf, failed, OvnRemoteZone), "cleanup should complete after source replay repairs legacy ownership")
			}
		})
	}
}
