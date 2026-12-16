// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/onsi/gomega"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilnet "k8s.io/utils/net"
	"k8s.io/utils/ptr"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func defaultEgressPolicyExternalIDs(router, match string, priority int) map[string]string {
	return libovsdbops.NewDbObjectIDs(libovsdbops.LogicalRouterPolicyDefaultEgress, types.DefaultEgressControllerName,
		map[libovsdbops.ExternalIDKey]string{
			libovsdbops.RouterNameKey: router,
			libovsdbops.PriorityKey:   fmt.Sprint(priority),
			libovsdbops.MatchKey:      match,
		}).GetExternalIDs()
}

func defaultEgressRouteExternalIDs(router, prefix string) map[string]string {
	return libovsdbops.NewDbObjectIDs(libovsdbops.LogicalRouterStaticRouteDefaultEgress, types.DefaultEgressControllerName,
		map[libovsdbops.ExternalIDKey]string{
			libovsdbops.RouterNameKey: router,
			libovsdbops.CIDRKey:       libovsdbops.BuildCIDRKey(prefix),
		}).GetExternalIDs()
}

// appendDefaultEgressExpectedPolicies describes the common gateway policy fixture.
// The explicit priorities and actions also document the intended precedence.
func appendDefaultEgressExpectedPolicies(data []libovsdbtest.TestData, router *nbdb.LogicalRouter, nodeName string, ni util.NetInfo, subnets, joinIPs []*net.IPNet) []libovsdbtest.TestData {
	add := func(priority int, match, action string, nextHops []string) {
		uuid := fmt.Sprintf("%s-%d-%s", router.Name, priority, match)
		p := &nbdb.LogicalRouterPolicy{UUID: uuid, Priority: priority, Match: match, Action: action, Nexthops: nextHops, ExternalIDs: defaultEgressPolicyExternalIDs(router.Name, match, priority)}
		if !slices.Contains(router.Policies, uuid) {
			router.Policies = append(router.Policies, uuid)
		}
		data = append(data, p)
	}
	for _, subnet := range subnets {
		ipv6 := utilnet.IsIPv6CIDR(subnet)
		family, transit := "ip4", config.ClusterManager.V4TransitSubnet
		if ipv6 {
			family, transit = "ip6", config.ClusterManager.V6TransitSubnet
		}
		var clusters, destinations []string
		for _, s := range ni.Subnets() {
			if utilnet.IsIPv6CIDR(s.CIDR) == ipv6 {
				clusters = append(clusters, s.CIDR.String())
			}
		}
		destinations = slices.Clone(clusters)
		for _, s := range ni.JoinSubnets() {
			if utilnet.IsIPv6CIDR(s) == ipv6 {
				destinations = append(destinations, s.String())
			}
		}
		destinations = append(destinations, transit)
		add(90, fmt.Sprintf("%s.mcast || %s.dst == {%s}", family, family, strings.Join(destinations, ", ")), "allow", nil)
		add(80, fmt.Sprintf("%s && inport == %q", family, ni.GetNetworkScopedRouterToSwitchPortName(nodeName)), "allow", nil)
		joinIP, _ := util.MatchFirstIPNetFamily(ipv6, joinIPs)
		add(70, fmt.Sprintf("%s.src == {%s}", family, strings.Join(clusters, ", ")), "reroute", []string{joinIP.IP.String()})
	}
	return data
}

func TestDefaultEgressGatewayCleanup(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig(), "failed to prepare gateway test configuration")
	router := &nbdb.LogicalRouter{UUID: "cr", Name: types.OVNClusterRouter, Policies: []string{"fallback", "feature"}, StaticRoutes: []string{"default"}}
	feature := &nbdb.LogicalRouterPolicy{UUID: "feature", Priority: 100, Match: "ip4.src == 10.128.1.3", Action: "reroute", Nexthops: []string{"100.64.0.9"}}
	data := []libovsdbtest.TestData{router, feature,
		&nbdb.LogicalRouterPolicy{UUID: "fallback", Priority: 70, Match: "ip4.src == {10.128.0.0/16}", Action: "reroute",
			Nexthops: []string{"100.64.0.2"}, ExternalIDs: defaultEgressPolicyExternalIDs(router.Name, "ip4.src == {10.128.0.0/16}", 70)},
		&nbdb.LogicalRouterStaticRoute{UUID: "default", IPPrefix: "0.0.0.0/0", Nexthop: "10.128.1.2", ExternalIDs: defaultEgressRouteExternalIDs(router.Name, "0.0.0.0/0")},
	}
	client, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: data}, nil)
	require.NoError(t, err, "failed to initialize the gateway test database")
	t.Cleanup(cleanup.Cleanup)
	ni := &util.DefaultNetInfo{}
	for _, node := range []string{"remote", "local"} {
		manager := NewGatewayManagerForCleanup(client, ni, router.Name, types.OVNJoinSwitch, ni.GetNetworkScopedGWRouterName(node), node)
		require.NoError(t, manager.Cleanup("local"), "failed to clean up the %s gateway", node)
		if node == "local" {
			router.Policies = []string{"feature"}
			router.StaticRoutes = nil
			data = []libovsdbtest.TestData{router, feature}
		}
		gomega.NewWithT(t).Expect(client).To(libovsdbtest.HaveData(data), "unexpected policies after cleaning up the %s gateway", node)
	}
}

func TestDefaultEgressCleanupRetry(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig(), "failed to prepare gateway test configuration")
	t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig(), "failed to restore gateway configuration") })
	config.IPv4Mode = true
	ni := &util.DefaultNetInfo{}
	for _, tc := range []struct {
		name               string
		failNextHopCleanup bool
	}{
		{name: "default egress only"},
		{name: "default egress and next-hop policy", failNextHopCleanup: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := &nbdb.LogicalRouter{UUID: "cr", Name: types.OVNClusterRouter, Policies: []string{"egress"}}
			policy := &nbdb.LogicalRouterPolicy{UUID: "egress", Priority: 80, Match: "ip4 && inport == \"rtos-local\"", Action: "allow"}
			policy.ExternalIDs = defaultEgressPolicyExternalIDs(router.Name, policy.Match, policy.Priority)
			gr := &nbdb.LogicalRouter{UUID: "gr", Name: ni.GetNetworkScopedGWRouterName("local"), Ports: []string{"join"}}
			port := &nbdb.LogicalRouterPort{UUID: "join", Name: types.GWRouterToJoinSwitchPrefix + gr.Name, Networks: []string{"100.64.0.2/16"}}
			ext := ni.GetNetworkScopedExtSwitchName("local")
			data := []libovsdbtest.TestData{
				router, policy, gr, port,
				&nbdb.LogicalSwitch{UUID: "ext", Name: ext},
				&nbdb.LogicalSwitch{UUID: "egress-ext", Name: types.EgressGWSwitchPrefix + ext},
				&nbdb.StaticMACBinding{UUID: "mac", LogicalPort: types.GWRouterToExtSwitchPrefix + gr.Name,
					IP: config.Gateway.MasqueradeIPs.V4DummyNextHopMasqueradeIP.String(), MAC: "0a:58:00:00:00:01"},
			}
			remaining := []libovsdbtest.TestData{router, policy}
			if tc.failNextHopCleanup {
				// A retry needs the join port IP to find this policy.
				viaGR := &nbdb.LogicalRouterPolicy{UUID: "via-gr", Priority: 100, Match: "ip4.src == 10.128.1.3",
					Action: "reroute", Nexthops: []string{"100.64.0.2"}}
				router.Policies = append(router.Policies, viaGR.UUID)
				data = append(data, viaGR)
				remaining = append(remaining, gr, port, viaGR)
			}
			client, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: data}, nil)
			require.NoError(t, err, "failed to seed the local gateway")
			t.Cleanup(cleanup.Cleanup)

			failing := &podCleanupFailureClient{Client: client, failDeleteTable: nbdb.LogicalRouterPolicyTable}
			manager := NewGatewayManagerForCleanup(failing, ni, router.Name, types.OVNJoinSwitch, gr.Name, "local")
			err = manager.Cleanup("local")
			require.ErrorContains(t, err, "failed to clean up local default egress", "cleanup must report the failed policy deletion")
			if tc.failNextHopCleanup {
				require.ErrorContains(t, err, "failed to delete policy route", "cleanup must also report the next-hop failure")
			}
			g := gomega.NewWithT(t)
			g.Expect(client).To(libovsdbtest.HaveData(remaining), "only failed policies and their dependencies should remain")

			manager = NewGatewayManagerForCleanup(client, ni, router.Name, types.OVNJoinSwitch, gr.Name, "local")
			require.NoError(t, manager.Cleanup("local"), "retry should finish gateway cleanup")
			router.Policies = nil
			g.Expect(client).To(libovsdbtest.HaveData([]libovsdbtest.TestData{router}), "retry left gateway state behind")
		})
	}
}

func TestGatewayCleanupRetriesDummyMACBindings(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig(), "failed to prepare gateway test configuration")
	t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig(), "failed to restore gateway configuration") })
	config.IPv4Mode = true
	ni, err := util.ParseNADInfo(ovntest.GenerateNAD("blue", "nad", "default",
		types.Layer3Topology, "192.168.0.0/16", types.NetworkRolePrimary))
	require.NoError(t, err, "failed to build the stale primary UDN")
	cr := &nbdb.LogicalRouter{UUID: "cr", Name: ni.GetNetworkScopedClusterRouterName()}
	gr := &nbdb.LogicalRouter{UUID: "gr", Name: ni.GetNetworkScopedGWRouterName("local"), ExternalIDs: standardNonDefaultNetworkExtIDs(ni)}
	binding := &nbdb.StaticMACBinding{UUID: "mac", LogicalPort: types.GWRouterToExtSwitchPrefix + gr.Name,
		IP: config.Gateway.MasqueradeIPs.V4DummyNextHopMasqueradeIP.String(), MAC: "0a:58:00:00:00:01"}
	ext := &nbdb.LogicalSwitch{UUID: "ext", Name: ni.GetNetworkScopedExtSwitchName("local")}
	client, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{
		NBData: []libovsdbtest.TestData{cr, gr, binding, ext},
	}, nil)
	require.NoError(t, err, "failed to seed the stale UDN gateway")
	t.Cleanup(cleanup.Cleanup)

	failing := &podCleanupFailureClient{Client: client, failDeleteTable: nbdb.StaticMACBindingTable}
	err = cleanupGatewayRoutersForNetworkFromDB(failing, ni, cr.Name, ni.GetNetworkScopedJoinSwitchName(), "local")
	require.ErrorContains(t, err, "injected Static_MAC_Binding cleanup failure", "cleanup must report the binding failure")
	g := gomega.NewWithT(t)
	g.Expect(client).To(libovsdbtest.HaveData(cr, gr, binding), "only the external switch should be removed before retry")

	err = cleanupGatewayRoutersForNetworkFromDB(client, ni, cr.Name, ni.GetNetworkScopedJoinSwitchName(), "local")
	require.NoError(t, err, "failed to retry stale UDN cleanup")
	g.Expect(client).To(libovsdbtest.HaveData(cr), "retry must remove the dummy MAC binding and gateway router")
}

// A controller restart can observe the previous version's gateway annotation
// while the node manager is still preparing host rules. No NB cutover is safe
// until both families (and every configured CIDR) are ready.
func TestDefaultEgressWaitsForHostSNAT(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig(), "failed to prepare gateway test configuration")
	t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig(), "failed to restore gateway configuration") })
	config.Gateway.Mode = config.GatewayModeLocal
	config.Default.ClusterSubnets = []config.CIDRNetworkEntry{
		{CIDR: ovntest.MustParseIPNet("10.128.0.0/16"), HostSubnetLength: 24},
		{CIDR: ovntest.MustParseIPNet("10.129.0.0/16"), HostSubnetLength: 24},
		{CIDR: ovntest.MustParseIPNet("fd00::/48"), HostSubnetLength: 64},
	}
	router := &nbdb.LogicalRouter{UUID: "cr", Name: types.OVNClusterRouter, StaticRoutes: []string{"old"}}
	data := []libovsdbtest.TestData{router, &nbdb.LogicalRouterStaticRoute{
		UUID: "old", IPPrefix: "10.128.0.0/16", Policy: ptr.To("src-ip"), Nexthop: "100.64.0.2",
	}}
	client, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: data}, nil)
	require.NoError(t, err, "failed to initialize the gateway test database")
	t.Cleanup(cleanup.Cleanup)
	ni := &util.DefaultNetInfo{}
	manager := NewGatewayManagerForCleanup(client, ni, router.Name, types.OVNJoinSwitch, "GR_node", "node")
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}
	for _, ready := range [][]string{nil, {"10.128.0.0/16"}, {"10.128.0.0/16", "10.129.0.0/16"}, {"10.128.0.0/16", "fd00::/48"}} {
		cfg := &GatewayConfig{
			annoConfig:  &util.L3GatewayConfig{Mode: config.GatewayModeLocal, LocalGatewaySNATSubnets: ready},
			hostSubnets: ovntest.MustParseIPNets("10.128.1.0/24", "fd00:0:0:1::/64"),
		}
		require.ErrorContains(t, manager.SyncGateway(node, cfg, "node"), "waiting for local gateway host SNAT",
			"gateway should wait for all cluster subnets when ready=%v", ready)
		gomega.NewWithT(t).Expect(client).To(libovsdbtest.HaveData(data),
			"gateway changed the old source route before SNAT was ready, ready=%v", ready)
	}
}

func TestDefaultEgressDisabledGatewayCleanup(t *testing.T) {
	for _, mode := range []config.GatewayMode{config.GatewayModeShared, config.GatewayModeLocal} {
		t.Run(string(mode), func(t *testing.T) {
			require.NoError(t, config.PrepareTestConfig(), "failed to prepare gateway test configuration")
			t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig(), "failed to restore gateway configuration") })
			config.Gateway.Mode = mode
			config.Default.ClusterSubnets = []config.CIDRNetworkEntry{
				{CIDR: ovntest.MustParseIPNet("10.128.0.0/16"), HostSubnetLength: 24},
				{CIDR: ovntest.MustParseIPNet("fd00::/48"), HostSubnetLength: 64},
			}
			ni := &util.DefaultNetInfo{}
			router := &nbdb.LogicalRouter{UUID: "cr", Name: types.OVNClusterRouter}
			feature := &nbdb.LogicalRouterPolicy{UUID: "feature", Priority: 100,
				Match: "ip4.src == 10.128.1.3", Action: "reroute", Nexthops: []string{"100.64.0.9"}}
			reply := &nbdb.LogicalRouterPolicy{UUID: "reply", Priority: 102,
				Match: "pkt.mark == 42", Action: "allow"}
			node := &nbdb.LogicalRouterPolicy{UUID: "node", Priority: 102,
				Match: "ip4.dst == 192.0.2.10", Action: "allow", Options: map[string]string{"pkt_mark": "1008"}}
			router.Policies = []string{feature.UUID, reply.UUID, node.UUID}
			data := []libovsdbtest.TestData{router, feature, reply, node}
			data = appendDefaultEgressExpectedPolicies(data, router, "local", ni,
				ovntest.MustParseIPNets("10.128.1.0/24", "fd00:0:0:1::/64"),
				ovntest.MustParseIPNets("100.64.0.2/16", "fd98::2/64"))
			// Gateway cleanup must preserve the feature policies and exemptions.
			expectedRouter := *router
			expectedRouter.Policies = []string{feature.UUID, reply.UUID, node.UUID}
			expected := []libovsdbtest.TestData{&expectedRouter, feature, reply, node}
			for _, prefix := range []string{"0.0.0.0/0", "::/0"} {
				nextHop := "100.64.0.2"
				if prefix == "::/0" {
					nextHop = "fd98::2"
				}
				if mode == config.GatewayModeLocal {
					nextHop = "10.128.1.2"
					if prefix == "::/0" {
						nextHop = "fd00:0:0:1::2"
					}
				}
				route := &nbdb.LogicalRouterStaticRoute{UUID: prefix, IPPrefix: prefix, Nexthop: nextHop,
					ExternalIDs: defaultEgressRouteExternalIDs(router.Name, prefix)}
				router.StaticRoutes = append(router.StaticRoutes, route.UUID)
				data = append(data, route)
			}
			client, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: data}, nil)
			require.NoError(t, err, "failed to initialize the disabled gateway test database")
			t.Cleanup(cleanup.Cleanup)
			g := gomega.NewWithT(t)
			remote := NewGatewayManagerForCleanup(client, ni, router.Name, types.OVNJoinSwitch, "GR_remote", "remote")
			require.NoError(t, remote.Cleanup("local"), "failed to clean up the remote gateway")
			g.Expect(client).To(libovsdbtest.HaveData(data), "remote cleanup changed local egress")
			require.NoError(t, remote.SyncGateway(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "remote"}},
				&GatewayConfig{annoConfig: &util.L3GatewayConfig{Mode: config.GatewayModeDisabled}}, "local"), "failed to disable the remote gateway")
			g.Expect(client).To(libovsdbtest.HaveData(data), "disabling the remote gateway changed local egress")
			manager := NewGatewayManagerForCleanup(client, ni, router.Name, types.OVNJoinSwitch, "GR_local", "local")
			for attempt := range 2 {
				require.NoError(t, manager.SyncGateway(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "local"}},
					&GatewayConfig{annoConfig: &util.L3GatewayConfig{Mode: config.GatewayModeDisabled}}, "local"), "failed to disable the local gateway on attempt %d", attempt+1)
				g.Expect(client).To(libovsdbtest.HaveData(expected), "unexpected state after local gateway cleanup on attempt %d", attempt+1)
			}
		})
	}
}
