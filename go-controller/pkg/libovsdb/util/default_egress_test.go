// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"context"
	"fmt"
	"net"
	"testing"

	cnitypes "github.com/containernetworking/cni/pkg/types"
	"github.com/google/uuid"
	"github.com/onsi/gomega"
	"github.com/stretchr/testify/require"

	"k8s.io/utils/ptr"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"

	ovncnitypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/cni/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

// A row can exist in the database but be attached to the wrong router.
// Follow both sets of references and compare every field except the generated UUIDs.
func requireRouterState(t *testing.T, client libovsdbclient.Client, name, stage string, wantRoutes, wantPolicies []libovsdbtest.TestData) {
	t.Helper()
	routes, err := libovsdbops.GetRouterLogicalRouterStaticRoutesWithPredicate(client, &nbdb.LogicalRouter{Name: name},
		func(*nbdb.LogicalRouterStaticRoute) bool { return true })
	require.NoError(t, err, "failed to read routes on %s during %s", name, stage)
	g := gomega.NewWithT(t)
	g.Expect(routes).To(libovsdbtest.ConsistOfIgnoringUUIDs(wantRoutes...), "unexpected routes on %s during %s", name, stage)
	policies, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(client, name, func(*nbdb.LogicalRouterPolicy) bool { return true })
	require.NoError(t, err, "failed to read policies on %s during %s", name, stage)
	g.Expect(policies).To(libovsdbtest.ConsistOfIgnoringUUIDs(wantPolicies...), "unexpected policies on %s during %s", name, stage)
}

func expectedDefaultRoute(ni util.NetInfo, prefix, nextHop string) *nbdb.LogicalRouterStaticRoute {
	ids := defaultEgressRouteIDs(ni.GetNetworkScopedClusterRouterName(), prefix).GetExternalIDs()
	if ni.IsUserDefinedNetwork() {
		ids[types.NetworkExternalID] = ni.GetNetworkName()
		ids[types.TopologyExternalID] = ni.TopologyType()
	}
	return &nbdb.LogicalRouterStaticRoute{IPPrefix: prefix, Nexthop: nextHop, ExternalIDs: ids}
}

func expectedOverlayPolicies(router, port string, subnet *net.IPNet) []libovsdbtest.TestData {
	family, destinations, gateway := "ip4", "100.64.0.0/16, 100.88.0.0/16", "100.64.0.2"
	if subnet.IP.To4() == nil {
		family, destinations, gateway = "ip6", "fd98::/64, fd97::/64", "fd98::2"
	}
	// Both modes send traffic arriving over transit to the gateway router,
	// even when the default route for local pods points to the management port.
	policies := []nbdb.LogicalRouterPolicy{
		{Priority: 90, Match: fmt.Sprintf("%s.mcast || %s.dst == {%s, %s}", family, family, subnet, destinations), Action: "allow"},
		{Priority: 80, Match: fmt.Sprintf("%s && inport == %q", family, port), Action: "allow"},
		{Priority: 70, Match: fmt.Sprintf("%s.src == {%s}", family, subnet), Action: "reroute", Nexthops: []string{gateway}},
	}
	expected := make([]libovsdbtest.TestData, len(policies))
	for i := range policies {
		p := &policies[i]
		p.ExternalIDs = defaultEgressPolicyIDs(router, p.Match, p.Priority).GetExternalIDs()
		expected[i] = p
	}
	return expected
}

func TestReconcileDefaultEgress(t *testing.T) {
	for _, network := range []struct {
		name, transport string
		udn             bool
	}{
		{"cdn-overlay", "", false},
		{"cdn-no-overlay", types.NetworkTransportNoOverlay, false},
		{"udn-overlay", "", true},
		{"udn-no-overlay", types.NetworkTransportNoOverlay, true},
		{"udn-evpn", types.NetworkTransportEVPN, true},
	} {
		for _, mode := range []config.GatewayMode{config.GatewayModeLocal, config.GatewayModeShared} {
			if network.transport == types.NetworkTransportEVPN && mode == config.GatewayModeShared {
				continue // EVPN supports local gateway mode only.
			}
			t.Run(network.name+"/"+string(mode), func(t *testing.T) {
				require.NoError(t, config.PrepareTestConfig(), "failed to prepare default egress configuration")
				t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig(), "failed to restore gateway configuration") })
				config.Gateway.Mode = mode
				config.IPv4Mode, config.IPv6Mode = true, true
				config.Default.ClusterSubnets = []config.CIDRNetworkEntry{
					{CIDR: ovntest.MustParseIPNet("10.128.0.0/14"), HostSubnetLength: 24},
					{CIDR: ovntest.MustParseIPNet("fd00::/48"), HostSubnetLength: 64},
				}
				config.Default.Transport = network.transport
				var netInfo util.NetInfo = &util.DefaultNetInfo{}
				if network.udn {
					var err error
					netInfo, err = util.NewNetInfo(&ovncnitypes.NetConf{
						NetConf:  cnitypes.NetConf{Name: "test-udn"},
						Topology: types.Layer3Topology, Role: types.NetworkRolePrimary,
						Transport:  network.transport,
						Subnets:    "10.128.0.0/14/24,fd00::/48/64",
						JoinSubnet: "100.64.0.0/16,fd98::/64",
					})
					require.NoError(t, err, "failed to build the %s network", network.name)
				}
				router := &nbdb.LogicalRouter{UUID: "cr", Name: netInfo.GetNetworkScopedClusterRouterName()}
				otherRouter := &nbdb.LogicalRouter{UUID: "gr", Name: "GR_node"}
				data := []libovsdbtest.TestData{router, otherRouter}
				// Seed the previous mode's host routes. Only local mode
				// used the management port, and EVPN has no shared mode.
				oldV4, oldV6 := "100.64.0.99", "fd98::99"
				if mode == config.GatewayModeShared || network.transport == types.NetworkTransportEVPN {
					oldV4, oldV6 = "10.128.1.2", "fd00:0:0:1::2"
				}
				legacy := []*nbdb.LogicalRouterStaticRoute{
					{UUID: "host-v4", IPPrefix: "10.128.1.0/24", Nexthop: oldV4, Policy: ptr.To("src-ip")},
					{UUID: "host-v6", IPPrefix: "fd00:0:0:1::/64", Nexthop: oldV6, Policy: ptr.To("src-ip")},
					{UUID: "cluster-v4", IPPrefix: "10.128.0.0/14", Nexthop: "100.64.0.99", Policy: ptr.To("src-ip")},
					{UUID: "old-cluster-v4", IPPrefix: "10.128.0.0/16", Nexthop: "100.64.0.99", Policy: ptr.To("src-ip")},
					{UUID: "cluster-v6", IPPrefix: "fd00::/48", Nexthop: "fd98::99", Policy: ptr.To("src-ip")},
				}
				for _, route := range legacy {
					router.StaticRoutes = append(router.StaticRoutes, route.UUID)
					data = append(data, route)
				}
				var serviceRoute *nbdb.LogicalRouterStaticRoute
				if network.udn && network.transport != types.NetworkTransportEVPN {
					serviceRoute = &nbdb.LogicalRouterStaticRoute{
						UUID: "udn-service", IPPrefix: "172.30.0.10", Nexthop: "10.128.1.2", Policy: ptr.To("dst-ip"),
						ExternalIDs: map[string]string{
							types.NetworkExternalID:           netInfo.GetNetworkName(),
							types.TopologyExternalID:          netInfo.TopologyType(),
							types.UDNEnabledServiceExternalID: "test/service",
						},
					}
					router.StaticRoutes = append(router.StaticRoutes, serviceRoute.UUID)
					data = append(data, serviceRoute)
				}
				// VM ingress routes, host-specific feature routes and GR routes must survive.
				vm := &nbdb.LogicalRouterStaticRoute{UUID: "vm", IPPrefix: "10.128.2.3/32", Nexthop: "10.128.2.3", OutputPort: ptr.To("rtos-node")}
				feature := &nbdb.LogicalRouterStaticRoute{UUID: "feature", IPPrefix: "10.128.1.8/32", Nexthop: "100.64.0.9", Policy: ptr.To("src-ip")}
				meg := &nbdb.LogicalRouterStaticRoute{UUID: "meg", IPPrefix: "10.128.1.0/24", Nexthop: "192.0.2.1", Policy: ptr.To("src-ip")}
				router.StaticRoutes = append(router.StaticRoutes, vm.UUID, feature.UUID)
				otherRouter.StaticRoutes = []string{meg.UUID}
				data = append(data, vm, feature, meg)
				features := []nbdb.LogicalRouterPolicy{
					{UUID: "meg-policy", Priority: 501, Match: "ip4.src == $meg", Action: "reroute", Nexthops: []string{"100.64.0.2"}},
					{UUID: "reply", Priority: 102, Match: "pkt.mark == 42", Action: "allow"},
					{UUID: "node", Priority: 102, Match: "ip4.src == 10.128.1.8 && ip4.dst == 192.0.2.1", Action: "allow", Options: map[string]string{"pkt_mark": "1008"}},
					{UUID: "esvc", Priority: 101, Match: "ip4.src == 10.128.1.7", Action: "reroute", Nexthops: []string{"100.64.0.8"}},
					{UUID: "eip", Priority: 100, Match: "ip4.src == 10.128.1.8", Action: "reroute", Nexthops: []string{"100.64.0.9", "100.64.0.10"}},
				}
				var wantPolicies []libovsdbtest.TestData
				for i, policy := range features {
					router.Policies = append(router.Policies, policy.UUID)
					data = append(data, &features[i])
					wantPolicies = append(wantPolicies, &features[i])
				}
				// The old cluster subnet must disappear from both directions.
				for _, stale := range []*nbdb.LogicalRouterPolicy{
					{UUID: "old-destination", Priority: 90, Match: "ip4.mcast || ip4.dst == {10.128.0.0/16, 100.64.0.0/16, 100.88.0.0/16}", Action: "allow"},
					{UUID: "old-source", Priority: 70, Match: "ip4.src == {10.128.0.0/16}", Action: "reroute", Nexthops: []string{"100.64.0.99"}},
				} {
					stale.ExternalIDs = defaultEgressPolicyIDs(router.Name, stale.Match, stale.Priority).GetExternalIDs()
					router.Policies = append(router.Policies, stale.UUID)
					data = append(data, stale)
				}
				if network.transport == "" {
					port := netInfo.GetNetworkScopedRouterToSwitchPortName("node")
					for _, subnet := range netInfo.Subnets() {
						wantPolicies = append(wantPolicies, expectedOverlayPolicies(router.Name, port, subnet.CIDR)...)
					}
				}
				client, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: data}, nil)
				require.NoError(t, err, "failed to seed existing routes and policies")
				t.Cleanup(cleanup.Cleanup)
				local := ovntest.MustParseIPNets("10.128.1.0/24", "fd00:0:0:1::/64")
				grIPs := []net.IP{net.ParseIP("100.64.0.2"), net.ParseIP("fd98::2")}
				oppositeMode := config.GatewayModeLocal
				if mode == config.GatewayModeLocal {
					oppositeMode = config.GatewayModeShared
				}
				// Upgrade, repeat reconciliation, switch modes, and switch back.
				// Check both families and preserved feature state after every step.
				modes := []config.GatewayMode{mode, mode, oppositeMode, oppositeMode, mode}
				if network.transport == types.NetworkTransportEVPN {
					modes = []config.GatewayMode{mode, mode}
				}
				for step, currentMode := range modes {
					config.Gateway.Mode = currentMode
					require.NoError(t, ReconcileDefaultEgress(client, router.Name, "node", netInfo, local, grIPs),
						"failed to reconcile default egress in %s mode", currentMode)
					v4Hop, v6Hop := "100.64.0.2", "fd98::2"
					if currentMode == config.GatewayModeLocal {
						v4Hop, v6Hop = "10.128.1.2", "fd00:0:0:1::2"
						// The local default replaces the service route. Only the
						// service controller can recreate it on a return to shared mode.
						serviceRoute = nil
					}
					wantRoutes := []libovsdbtest.TestData{
						vm, feature, expectedDefaultRoute(netInfo, "0.0.0.0/0", v4Hop), expectedDefaultRoute(netInfo, "::/0", v6Hop),
					}
					if serviceRoute != nil {
						wantRoutes = append(wantRoutes, serviceRoute)
					}
					stage := fmt.Sprintf("step %d (%s gateway)", step+1, currentMode)
					requireRouterState(t, client, router.Name, stage, wantRoutes, wantPolicies)
					requireRouterState(t, client, otherRouter.Name, stage, []libovsdbtest.TestData{meg}, nil)
				}
			})
		}
	}
}

func TestDefaultEgressIPFamilyRemoval(t *testing.T) {
	for _, mode := range []config.GatewayMode{config.GatewayModeShared, config.GatewayModeLocal} {
		for _, keepIPv6 := range []bool{false, true} {
			t.Run(string(mode)+"/"+util.IPFamilyName(keepIPv6), func(t *testing.T) {
				require.NoError(t, config.PrepareTestConfig(), "failed to prepare default egress configuration")
				t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig(), "failed to restore gateway configuration") })
				config.Gateway.Mode = mode
				config.IPv4Mode, config.IPv6Mode = true, true
				config.Default.ClusterSubnets = []config.CIDRNetworkEntry{
					{CIDR: ovntest.MustParseIPNet("10.128.0.0/16"), HostSubnetLength: 24},
					{CIDR: ovntest.MustParseIPNet("fd00::/48"), HostSubnetLength: 64},
				}
				local := ovntest.MustParseIPNets("10.128.1.0/24", "fd00:0:0:1::/64")
				gatewayIPs := ovntest.MustParseIPs("100.64.0.2", "fd98::2")
				keep := 0
				if keepIPv6 {
					keep = 1
				}
				prefixes := []string{"0.0.0.0/0", "::/0"}
				removedPrefix := prefixes[1-keep]
				router := &nbdb.LogicalRouter{UUID: "cr", Name: types.OVNClusterRouter}
				otherRouter := &nbdb.LogicalRouter{UUID: "other", Name: "other-router", StaticRoutes: []string{"other-default"}}
				otherDefault := &nbdb.LogicalRouterStaticRoute{UUID: "other-default", IPPrefix: removedPrefix,
					Nexthop: gatewayIPs[1-keep].String(), ExternalIDs: defaultEgressRouteIDs(otherRouter.Name, removedPrefix).GetExternalIDs()}
				client, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{
					NBData: []libovsdbtest.TestData{router, otherRouter, otherDefault},
				}, nil)
				require.NoError(t, err, "failed to seed the second router's default")
				t.Cleanup(cleanup.Cleanup)
				ni := &util.DefaultNetInfo{}
				require.NoError(t, ReconcileDefaultEgress(client, router.Name, "node", ni, local, gatewayIPs),
					"failed to install dual-stack defaults")

				owned := defaultEgressRouteIDs(router.Name, removedPrefix).GetExternalIDs()
				preserved := []*nbdb.LogicalRouterStaticRoute{
					{IPPrefix: removedPrefix, Nexthop: gatewayIPs[1-keep].String()},
					{IPPrefix: removedPrefix, Nexthop: gatewayIPs[1-keep].String(), Policy: ptr.To("src-ip")},
					{IPPrefix: "10.128.2.3/32", Nexthop: "10.128.2.3", ExternalIDs: defaultEgressRouteIDs(router.Name, "10.128.2.3/32").GetExternalIDs()},
				}
				// Test explicit dst-ip as well as the nil policy installed above.
				stale := &nbdb.LogicalRouterStaticRoute{IPPrefix: removedPrefix, Nexthop: gatewayIPs[1-keep].String(),
					Policy: ptr.To("dst-ip"), ExternalIDs: owned}
				ops, err := libovsdbops.CreateLogicalRouterStaticRoutesOps(client, nil, router.Name, append(preserved, stale)...)
				require.NoError(t, err, "failed to build routes for IP family removal")
				_, err = libovsdbops.TransactAndCheck(client, ops)
				require.NoError(t, err, "failed to install stale and unrelated routes")

				config.IPv4Mode, config.IPv6Mode = !keepIPv6, keepIPv6
				config.Default.ClusterSubnets = config.Default.ClusterSubnets[keep : keep+1]
				nextHop := gatewayIPs[keep].String()
				if mode == config.GatewayModeLocal {
					nextHop = ni.GetNodeManagementIP(local[keep]).IP.String()
				}
				wantPolicies := expectedOverlayPolicies(router.Name, "rtos-node", config.Default.ClusterSubnets[0].CIDR)
				wantRoutes := []libovsdbtest.TestData{expectedDefaultRoute(ni, prefixes[keep], nextHop)}
				for _, route := range preserved {
					wantRoutes = append(wantRoutes, route)
				}
				for range 2 {
					require.NoError(t, ReconcileDefaultEgress(client, router.Name, "node", ni,
						local[keep:keep+1], gatewayIPs[keep:keep+1]), "failed to reconcile after disabling %s", removedPrefix)
					stage := "removal of " + removedPrefix
					requireRouterState(t, client, router.Name, stage, wantRoutes, wantPolicies)
					requireRouterState(t, client, otherRouter.Name, stage, []libovsdbtest.TestData{otherDefault}, nil)
				}
			})
		}
	}
}

func TestDefaultEgressSingleStackUDNUpgrade(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig(), "failed to prepare default egress configuration")
	t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig(), "failed to restore gateway configuration") })
	config.IPv4Mode, config.IPv6Mode = true, true
	ni, err := util.NewNetInfo(&ovncnitypes.NetConf{
		NetConf:  cnitypes.NetConf{Name: "blue"},
		Topology: types.Layer3Topology, Role: types.NetworkRolePrimary,
		Subnets: "10.128.0.0/16/24", JoinSubnet: "100.64.0.0/16,fd98::/64",
	})
	require.NoError(t, err, "failed to build an IPv4-only UDN")
	// Shared gateways used to install a default for each GR join address.
	ids := map[string]string{types.NetworkExternalID: ni.GetNetworkName(), types.TopologyExternalID: types.Layer3Topology}
	v4 := &nbdb.LogicalRouterStaticRoute{UUID: "v4", IPPrefix: "0.0.0.0/0", Nexthop: "100.64.0.2", ExternalIDs: ids}
	v6 := &nbdb.LogicalRouterStaticRoute{UUID: "v6", IPPrefix: "::/0", Nexthop: "fd98::2", ExternalIDs: ids}
	other := &nbdb.LogicalRouterStaticRoute{UUID: "other", IPPrefix: "::/0", Nexthop: "fd98::3", ExternalIDs: ids}
	unowned := &nbdb.LogicalRouterStaticRoute{UUID: "unowned", IPPrefix: "::/0", Nexthop: "fd98::2"}
	router := &nbdb.LogicalRouter{Name: ni.GetNetworkScopedClusterRouterName(), UUID: "cr",
		StaticRoutes: []string{v4.UUID, v6.UUID, other.UUID, unowned.UUID}}
	client, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{
		NBData: []libovsdbtest.TestData{router, v4, v6, other, unowned},
	}, nil)
	require.NoError(t, err, "failed to seed legacy shared gateway routes")
	t.Cleanup(cleanup.Cleanup)
	local := ovntest.MustParseIPNets("10.128.1.0/24")
	gatewayIPs := ovntest.MustParseIPs(v4.Nexthop, v6.Nexthop)
	wantPolicies := expectedOverlayPolicies(router.Name, ni.GetNetworkScopedRouterToSwitchPortName("node"), ni.Subnets()[0].CIDR)
	for _, mode := range []config.GatewayMode{config.GatewayModeShared, config.GatewayModeLocal} {
		config.Gateway.Mode = mode
		require.NoError(t, ReconcileDefaultEgress(client, router.Name, "node", ni, local, gatewayIPs),
			"failed to reconcile IPv4-only UDN in %s mode", mode)
		nextHop := v4.Nexthop
		if mode == config.GatewayModeLocal {
			nextHop = "10.128.1.2"
		}
		requireRouterState(t, client, router.Name, string(mode), []libovsdbtest.TestData{
			expectedDefaultRoute(ni, v4.IPPrefix, nextHop), other, unowned,
		}, wantPolicies)
	}
}

func TestDefaultEgressPolicyIdentity(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig(), "failed to prepare default egress configuration")
	t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig(), "failed to restore gateway configuration") })
	routers := []*nbdb.LogicalRouter{
		{UUID: "default", Name: types.OVNClusterRouter},
		{UUID: "udn", Name: "blue_ovn_cluster_router"},
	}
	client, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{
		NBData: []libovsdbtest.TestData{routers[0], routers[1]},
	}, nil)
	require.NoError(t, err, "failed to create routers for policy identity checks")
	t.Cleanup(cleanup.Cleanup)
	identities := map[string]bool{}
	for _, router := range routers {
		for _, match := range []string{"ip4.mcast", "ip6.mcast"} {
			for _, priority := range []int{80, 90} {
				policy := defaultEgressPolicy(router.Name, match, priority, "allow")
				id := policy.ExternalIDs[types.PrimaryIDKey]
				require.NotContains(t, identities, id,
					"duplicate policy ID for router %s, priority %d, match %s", router.Name, priority, match)
				identities[id] = true
				for range 2 {
					ops, err := upsertDefaultEgressPolicyOps(client, nil, router.Name, policy)
					require.NoError(t, err, "failed to build operations for policy %s", id)
					_, err = libovsdbops.TransactAndCheck(client, ops)
					require.NoError(t, err, "failed to reconcile policy %s", id)
					// Use a fresh model with only its ID: no UUID or predicate.
					found, err := libovsdbops.GetLogicalRouterPolicy(client, &nbdb.LogicalRouterPolicy{ExternalIDs: policy.ExternalIDs})
					require.NoError(t, err, "failed to find policy %s by primary ID", id)
					require.Equal(t, match, found.Match, "primary ID %s selected a different match", id)
					require.Equal(t, priority, found.Priority, "primary ID %s selected a different priority", id)
					policy = defaultEgressPolicy(router.Name, match, priority, "allow")
				}
			}
		}
	}
	var policies []nbdb.LogicalRouterPolicy
	require.NoError(t, client.List(context.Background(), &policies), "failed to list policies after repeated reconciliation")
	require.Len(t, policies, len(identities), "each policy identity must have exactly one row")
}

func TestDefaultEgressTransportTransition(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig(), "failed to prepare default egress configuration")
	t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig(), "failed to restore gateway configuration") })
	config.Gateway.Mode = config.GatewayModeLocal
	config.Default.ClusterSubnets = []config.CIDRNetworkEntry{{CIDR: ovntest.MustParseIPNet("10.128.0.0/16"), HostSubnetLength: 24}}
	router := &nbdb.LogicalRouter{UUID: "cr", Name: types.OVNClusterRouter, Policies: []string{"node", "reply"}}
	exemptions := []libovsdbtest.TestData{
		&nbdb.LogicalRouterPolicy{UUID: "node", Priority: 102, Match: "ip4.dst == 192.0.2.1", Action: "allow", Options: map[string]string{"pkt_mark": "1008"}},
		&nbdb.LogicalRouterPolicy{UUID: "reply", Priority: 102, Match: "pkt.mark == 42", Action: "allow"},
	}
	data := append([]libovsdbtest.TestData{router}, exemptions...)
	client, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: data}, nil)
	require.NoError(t, err, "failed to seed the node and reply exemptions")
	t.Cleanup(cleanup.Cleanup)
	ni := &util.DefaultNetInfo{}
	wantRoutes := []libovsdbtest.TestData{expectedDefaultRoute(ni, "0.0.0.0/0", "10.128.1.2")}
	for step, transport := range []string{"", types.NetworkTransportNoOverlay, "", types.NetworkTransportNoOverlay} {
		config.Default.Transport = transport
		name := transport
		wantPolicies := exemptions
		if transport == "" {
			name = "Geneve"
			wantPolicies = append(wantPolicies, expectedOverlayPolicies(router.Name, "rtos-node", config.Default.ClusterSubnets[0].CIDR)...)
		}
		stage := fmt.Sprintf("step %d (%s)", step+1, name)
		require.NoError(t, ReconcileDefaultEgress(client, router.Name, "node", ni,
			ovntest.MustParseIPNets("10.128.1.0/24"), ovntest.MustParseIPs("100.64.0.2")), "failed to reconcile during %s", stage)
		requireRouterState(t, client, router.Name, stage, wantRoutes, wantPolicies)
	}
}

func TestDefaultEgressDuplicatePolicyError(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig(), "failed to prepare default egress configuration")
	t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig(), "failed to restore gateway configuration") })
	config.Default.ClusterSubnets = []config.CIDRNetworkEntry{{CIDR: ovntest.MustParseIPNet("10.128.0.0/16"), HostSubnetLength: 24}}
	router := &nbdb.LogicalRouter{
		UUID: uuid.NewString(), Name: types.OVNClusterRouter, Policies: []string{uuid.NewString(), uuid.NewString()},
	}
	data := []libovsdbtest.TestData{router}
	for _, id := range router.Policies {
		policy := defaultEgressPolicy(router.Name, "ip4.src == {10.128.0.0/16}", 70, "reroute")
		policy.UUID = id
		policy.Nexthops = []string{"100.64.0.2"}
		data = append(data, policy)
	}
	client, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: data}, nil)
	require.NoError(t, err, "failed to seed the duplicate default egress policies")
	t.Cleanup(cleanup.Cleanup)
	err = ReconcileDefaultEgress(client, router.Name, "node", &util.DefaultNetInfo{},
		ovntest.MustParseIPNets("10.128.1.0/24"), ovntest.MustParseIPs("100.64.0.2"))
	require.ErrorContains(t, err, `router "ovn_cluster_router" (priority 70, match "ip4.src == {10.128.0.0/16}")`,
		"duplicate policy error must identify the router, priority and match")
	require.ErrorContains(t, err, "multiple results", "policy reconciliation must report the ambiguous lookup")
	gomega.NewWithT(t).Expect(client).To(libovsdbtest.HaveDataExact(data...),
		"ambiguous priority-70 policies must leave both original policies attached and no default route installed")
}
