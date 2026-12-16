// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package kubevirt

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	kubevirtv1 "kubevirt.io/api/core/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	logicalswitchmanager "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/logical_switch_manager"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func TestLiveMigrationStatusIsTarget(t *testing.T) {
	target := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "target", UID: "target-uid"}}
	status := LiveMigrationStatus{TargetPod: target}
	require.True(t, status.IsTarget(target.DeepCopy()))
	require.False(t, status.IsTarget(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "source", UID: "source-uid"}}))
	// A recreated pod with the same name is not the original migration target.
	require.False(t, status.IsTarget(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: target.Name, UID: "replacement-uid"}}))
}

func TestDefaultNetworkGatewayGARP(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig())
	for _, tc := range []struct {
		name        string
		state       LiveMigrationState
		role        string
		gateways    []net.IP
		wantMAC     string
		invalid     bool
		sendFailed  bool
		notAllowed  bool
		hostNetwork bool
	}{
		{name: "ready target on any node", state: LiveMigrationTargetDomainReady, wantMAC: ARPProxyMAC},
		{name: "not ready", state: LiveMigrationInProgress},
		{name: "failed", state: LiveMigrationFailed},
		{name: "VM without bridge migration annotation", state: LiveMigrationTargetDomainReady, notAllowed: true},
		{name: "host network VM", state: LiveMigrationTargetDomainReady, hostNetwork: true},
		{name: "infrastructure network", state: LiveMigrationTargetDomainReady, role: types.NetworkRoleInfrastructure},
		{name: "IPv6 only", state: LiveMigrationTargetDomainReady, gateways: ovntest.MustParseIPs("fd00:1::1")},
		{name: "invalid annotation", state: LiveMigrationTargetDomainReady, invalid: true},
		{name: "retry send failure", state: LiveMigrationTargetDomainReady, wantMAC: ARPProxyMAC, sendFailed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gateways := tc.gateways
			if gateways == nil {
				gateways = ovntest.MustParseIPs("10.244.1.1", "fd00:1::1")
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{kubevirtv1.AppLabel: "virt-launcher"}},
				Spec:       corev1.PodSpec{NodeName: "target", HostNetwork: tc.hostNetwork},
			}
			annotations, err := util.MarshalPodAnnotation(nil, &util.PodAnnotation{
				IPs: ovntest.MustParseIPNets("10.244.1.8/24", "fd00:1::8/64"),
				MAC: ovntest.MustParseMAC("0a:58:0a:f4:01:08"), Gateways: gateways, Role: tc.role,
			}, types.DefaultNetworkName)
			require.NoError(t, err)
			pod.Annotations = annotations
			if tc.invalid {
				pod.Annotations = nil
			}
			if !tc.notAllowed {
				if pod.Annotations == nil {
					pod.Annotations = map[string]string{}
				}
				pod.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
			}
			// No node lookup is needed, even when returning to the subnet owner.
			r := NewClusterDefaultNetworkGatewayAnnouncer(types.K8sMgmtIntfName)
			calls := 0
			sendErr := errors.New("send failed")
			r.broadcastGARP = func(iface string, garp util.GARP) error {
				calls++
				require.Equal(t, types.K8sMgmtIntfName, iface)
				require.Equal(t, "10.244.1.1", garp.IP().String())
				require.Equal(t, tc.wantMAC, garp.MAC().String())
				if tc.sendFailed && calls == 1 {
					return sendErr
				}
				return nil
			}
			status := &LiveMigrationStatus{TargetPod: pod, State: tc.state}
			err = r.AnnounceIPv4AfterLiveMigration(status)
			switch {
			case tc.invalid:
				require.Error(t, err)
			case tc.sendFailed:
				require.ErrorIs(t, err, sendErr)
				require.NoError(t, r.AnnounceIPv4AfterLiveMigration(status))
				require.Equal(t, 2, calls)
			default:
				require.NoError(t, err)
				if tc.wantMAC == "" {
					require.Zero(t, calls)
				} else {
					require.Equal(t, 1, calls)
				}
			}
		})
	}
}

func TestLocalMigratablePodRoutingAndGateway(t *testing.T) {
	for _, tc := range []struct {
		name, transport                                             string
		home, notReady, source, ipv6Only, routeFailure, sendFailure bool
	}{
		{name: "foreign target"},
		{name: "no-overlay foreign target", transport: types.NetworkTransportNoOverlay},
		{name: "no-overlay IPv6 target", transport: types.NetworkTransportNoOverlay, ipv6Only: true},
		{name: "return home", home: true},
		{name: "in progress", notReady: true},
		{name: "source pod", source: true},
		{name: "IPv6 only", ipv6Only: true},
		{name: "routing failure", routeFailure: true},
		{name: "GARP retry", sendFailure: true},
		{name: "GARP retry after return-home cleanup", home: true, sendFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, config.PrepareTestConfig(), "failed to prepare the migration test configuration")
			config.Default.Transport = tc.transport
			t.Cleanup(func() {
				require.NoError(t, config.PrepareTestConfig(), "failed to restore the migration test configuration")
			})
			config.IPv4Mode, config.IPv6Mode = !tc.ipv6Only, tc.ipv6Only
			wf, err := factory.NewOVNKubeControllerWatchFactory(util.GetOVNClientset().GetOVNKubeControllerClientset(), "target")
			require.NoError(t, err, "failed to create the migration watch factory")
			t.Cleanup(wf.Shutdown)
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: "ns", UID: "target", CreationTimestamp: metav1.Now(),
					Labels:      map[string]string{kubevirtv1.AppLabel: "virt-launcher", kubevirtv1.VirtualMachineNameLabel: "vm"},
					Annotations: map[string]string{kubevirtv1.DomainAnnotation: "vm", kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation: ""}},
				Spec: corev1.PodSpec{NodeName: "target"}, Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}
			if !tc.notReady {
				pod.Annotations[kubevirtv1.MigrationTargetReadyTimestamp] = "ready"
			}
			podIP, gateway := "10.244.1.8/24", "10.244.1.1"
			if tc.ipv6Only {
				podIP, gateway = "fd00:1::8/64", "fd00:1::1"
			}
			podIPs := ovntest.MustParseIPNets(podIP)
			pod.Annotations, err = util.MarshalPodAnnotation(pod.Annotations, &util.PodAnnotation{
				IPs: podIPs, MAC: ovntest.MustParseMAC("0a:58:0a:f4:01:08"), Gateways: ovntest.MustParseIPs(gateway),
			}, types.DefaultNetworkName)
			require.NoError(t, err, "failed to annotate the migrated pod with %s", podIP)
			source := pod.DeepCopy()
			source.Name, source.UID, source.Spec.NodeName = "source", "source", "source"
			source.CreationTimestamp = metav1.NewTime(pod.CreationTimestamp.Add(-time.Minute))
			delete(source.Annotations, kubevirtv1.MigrationTargetReadyTimestamp)
			source.Labels[kubevirtv1.NodeNameLabel] = "source"
			for _, p := range []*corev1.Pod{source, pod} {
				require.NoError(t, wf.PodCoreInformer().Informer().GetStore().Add(p), "failed to cache pod %s", p.Name)
			}
			staleRoute := &nbdb.LogicalRouterStaticRoute{UUID: "stale", IPPrefix: "10.244.1.8", Nexthop: "10.244.1.8",
				Policy: ptr.To(nbdb.LogicalRouterStaticRoutePolicyDstIP), ExternalIDs: map[string]string{
					VirtualMachineExternalIDsKey: "vm", NamespaceExternalIDsKey: "ns", OvnZoneExternalIDKey: OvnLocalZone,
				}}
			initial := []libovsdbtest.TestData{&nbdb.LogicalRouter{Name: types.OVNClusterRouter, UUID: "router"}}
			if tc.routeFailure {
				// Without the cluster router, adding the VM host route must fail before GARP.
				initial = nil
			} else if tc.home {
				initial = []libovsdbtest.TestData{staleRoute, &nbdb.LogicalRouter{Name: types.OVNClusterRouter, UUID: "router", StaticRoutes: []string{"stale"}}}
			}
			nbClient, dbCtx, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: initial}, nil)
			require.NoError(t, err, "failed to start the migration test database")
			t.Cleanup(dbCtx.Cleanup)
			lsManager := logicalswitchmanager.NewLogicalSwitchManager()
			if tc.home {
				require.NoError(t, lsManager.AddOrUpdateSwitch("target", ovntest.MustParseIPNets("10.244.1.0/24"), nil, nil),
					"failed to configure the VM's home subnet on the target switch")
			}
			routeReady := func() bool {
				var routes []nbdb.LogicalRouterStaticRoute
				if err := nbClient.List(context.Background(), &routes); err != nil {
					return false
				}
				if tc.home {
					return len(routes) == 0
				}
				// Gateway reconciliation owns egress. Migration only adds
				// the host destination route to the current node switch.
				return len(routes) == 1 && routes[0].IPPrefix == podIPs[0].IP.String() &&
					ptr.Deref(routes[0].Policy, "") == nbdb.LogicalRouterStaticRoutePolicyDstIP &&
					ptr.Deref(routes[0].OutputPort, "") == "rtos-target"
			}
			if tc.source {
				pod = source
			}
			if tc.routeFailure || tc.ipv6Only || tc.notReady || tc.source {
				err = EnsureDefaultNetworkForLocalMigratablePod(wf, nbClient, lsManager, pod)
				if tc.routeFailure {
					require.ErrorContains(t, err, "failed adding static route",
						"the coordinator must report the failed VM route before attempting GARP")
					return
				}
				require.NoError(t, err, "failed to reconcile pod %s without an IPv4 announcement", pod.Name)
				if tc.ipv6Only {
					require.Eventually(t, routeReady, time.Second, 10*time.Millisecond,
						"expected only the IPv6 host route to the migration target")
				}
				return
			}
			r := NewClusterDefaultNetworkGatewayAnnouncer(types.K8sMgmtIntfName)
			calls := 0
			sendErr := errors.New("send failed")
			r.broadcastGARP = func(_ string, garp util.GARP) error {
				calls++
				require.Eventually(t, routeReady, time.Second, 10*time.Millisecond,
					"the VM destination route must reflect its current location before GARP")
				require.Equal(t, ARPProxyMAC, garp.MAC().String(), "GARP must advertise the proxy MAC")
				if tc.sendFailure && calls == 1 {
					return sendErr
				}
				return nil
			}
			reconcileAndAnnounce := func() error {
				t.Helper()
				require.NoError(t, ensureLocalZonePodAddressesToNodeRoute(wf, nbClient, lsManager, pod, types.DefaultNetworkName),
					"failed to reconcile the migration route for pod %s", pod.Name)
				status, discoverErr := DiscoverLiveMigrationStatus(wf.PodCoreInformer().Lister(), pod)
				require.NoError(t, discoverErr, "failed to discover migration status for pod %s", pod.Name)
				require.NotNil(t, status, "expected migration status for the ready target")
				return r.AnnounceIPv4AfterLiveMigration(status)
			}
			err = reconcileAndAnnounce()
			if tc.sendFailure {
				require.ErrorIs(t, err, sendErr, "expected the initial GARP failure to reach the caller")
				require.NoError(t, reconcileAndAnnounce(), "failed to retry GARP after reconciling the route")
				require.Equal(t, 2, calls, "expected one failed GARP and one retry")
			} else {
				require.NoError(t, err, "failed to announce the target gateway")
				require.Equal(t, 1, calls, "expected one GARP for the ready IPv4 target")
			}
		})
	}
}
