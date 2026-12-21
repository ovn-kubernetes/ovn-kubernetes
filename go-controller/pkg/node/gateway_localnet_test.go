// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package node

import (
	"context"
	"net"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/knftables"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/bridgeconfig"
	nodenft "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/nftables"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

type localGatewayTestManagementPort struct{ addresses []*net.IPNet }

func (p localGatewayTestManagementPort) GetAddresses() []*net.IPNet { return p.addresses }
func (p localGatewayTestManagementPort) GetInterfaceName() string   { return types.K8sMgmtIntfName }

func TestLocalGatewayMigratedVMSNAT(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig(), "failed to prepare local gateway configuration")
	t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig(), "failed to restore gateway configuration") })
	config.Gateway.Mode = config.GatewayModeLocal
	config.IPv4Mode, config.IPv6Mode = true, true
	config.Default.ClusterSubnets = []config.CIDRNetworkEntry{
		{CIDR: ovntest.MustParseIPNet("10.128.0.0/16"), HostSubnetLength: 24},
		{CIDR: ovntest.MustParseIPNet("10.129.0.0/16"), HostSubnetLength: 24},
		{CIDR: ovntest.MustParseIPNet("fd00::/48"), HostSubnetLength: 64},
	}
	nodeSubnets := ovntest.MustParseIPNets("10.128.1.0/24", "fd00:0:0:1::/64")
	subnets := getLocalGatewaySNATSubnets()
	require.Len(t, subnets, 3, "SNAT must cover both IPv4 subnets and the IPv6 subnet")
	// Retained addresses are outside this node's subnets but must be masqueraded.
	for _, address := range []string{"10.128.2.9", "10.129.3.9", "fd00:0:0:2::9"} {
		covered := false
		for _, subnet := range subnets {
			covered = covered || subnet.Contains(net.ParseIP(address))
		}
		require.True(t, covered, "retained VM address %s lacks SNAT", address)
	}
	nft := nodenft.SetFakeNFTablesHelper()
	bridge := bridgeconfig.TestDefaultBridgeConfig()
	gw := &gateway{
		nodeIPManager: &addressManager{mgmtPort: localGatewayTestManagementPort{
			addresses: ovntest.MustParseIPNets("10.128.1.2/24", "fd00:0:0:1::2/64"),
		}},
		openflowManager: &openflowManager{defaultBridge: newOpenflowBridge(bridge)},
	}
	tx := nft.NewTransaction()
	tx.Add(&knftables.Set{Name: types.NFTRemoteNodeIPsv4, Type: "ipv4_addr"})
	tx.Add(&knftables.Set{Name: types.NFTRemoteNodeIPsv6, Type: "ipv6_addr"})
	require.NoError(t, nft.Run(context.Background(), tx), "failed to create remote node IP sets")
	require.NoError(t, initLocalGatewayNFTNATRules(t.Context(), false, nodeSubnets...), "failed to seed host-subnet SNAT rules")
	util.SetFakeIPTablesHelpers()
	require.NoError(t, initLocalGateway(t.Context(), gw.nodeIPManager.mgmtPort, false), "failed to initialize the local gateway")
	require.Len(t, nft.Table.Chains[nftablesPodSubnetMasqChain].Rules, 3, "expected one masquerade rule per cluster subnet")
	require.Equal(t, "ip saddr 10.128.0.0/16 masquerade", nft.Table.Chains[nftablesPodSubnetMasqChain].Rules[0].Rule,
		"startup must expand SNAT beyond the local IPv4 host subnet")
	require.Len(t, nft.Table.Chains[nftablesLocalGatewayMasqChain].Rules, 3, "expected one host rule per family and a jump to pod SNAT")
	// Reconciliation replaces old host-subnet rules rather than accumulating them.
	require.NoError(t, addOrUpdateLocalGatewayPodSubnetNFTRules(t.Context(), false, nodeSubnets...),
		"failed to restore pre-upgrade host-subnet rules")
	require.NoError(t, gw.updateSNATRules(t.Context()), "failed to replace host-subnet rules with cluster SNAT")
	for range 2 {
		require.NoError(t, gw.updateSNATRules(t.Context()), "failed to reconcile existing cluster SNAT rules")
		rules := nft.Table.Chains[nftablesPodSubnetMasqChain].Rules
		require.Len(t, rules, 3, "repeated reconciliation must not duplicate masquerade rules")
		require.Equal(t, "ip saddr 10.128.0.0/16 masquerade", rules[0].Rule, "missing SNAT for the first IPv4 cluster subnet")
		require.Equal(t, "ip saddr 10.129.0.0/16 masquerade", rules[1].Rule, "missing SNAT for the second IPv4 cluster subnet")
		require.Equal(t, "ip6 saddr fd00::/48 masquerade", rules[2].Rule, "missing SNAT for the IPv6 cluster subnet")
	}
	// EgressIP/EgressService source NAT at priority 100 must still run first.
	require.Equal(t, "101", string(*nft.Table.Chains[nftablesLocalGatewayMasqChain].Priority),
		"local masquerade must follow EgressIP and EgressService SNAT")
	bridge.GetNetworkConfig(types.DefaultNetworkName).Advertised.Store(true)
	require.NoError(t, gw.updateSNATRules(t.Context()), "failed to reconcile SNAT after advertising the network")
	rules := nft.Table.Chains[nftablesPodSubnetMasqChain].Rules
	require.Len(t, rules, 3, "advertisement must retain one rule per cluster subnet")
	require.Equal(t, "ip saddr 10.128.0.0/16 ip daddr @"+types.NFTRemoteNodeIPsv4+" masquerade", rules[0].Rule,
		"advertised IPv4 pods should only use SNAT for remote nodes")
	require.Equal(t, "ip6 saddr fd00::/48 ip6 daddr @"+types.NFTRemoteNodeIPsv6+" masquerade", rules[2].Rule,
		"advertised IPv6 pods should only use SNAT for remote nodes")
	for _, transport := range []string{"", types.NetworkTransportNoOverlay} {
		config.Default.Transport = transport
		require.Equal(t, subnets, getLocalGatewaySNATSubnets(), "transport %s must cover retained VM addresses", transport)
		require.NoError(t, gw.updateSNATRules(t.Context()), "failed to reconcile advertised SNAT for transport %q", transport)
		require.Equal(t, "ip saddr 10.128.0.0/16 ip daddr @"+types.NFTRemoteNodeIPsv4+" masquerade", nft.Table.Chains[nftablesPodSubnetMasqChain].Rules[0].Rule,
			"transport %q must preserve the remote-node restriction", transport)
	}
	config.Gateway.Mode = config.GatewayModeShared
	require.NoError(t, gw.updateSNATRules(t.Context()), "failed to reconcile SNAT after switching to shared mode")
	require.Empty(t, nft.Table.Chains[nftablesPodSubnetMasqChain].Rules, "shared mode must remove local pod SNAT rules")
}

func TestGatewayInitSNATModeTransitions(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig(), "failed to prepare gateway mode transitions")
	t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig(), "failed to restore gateway configuration") })
	config.IPv4Mode, config.IPv6Mode = true, true
	config.Gateway.NodeportEnable = false
	// Startup must reconcile SNAT without an EgressIP sync or UDN event.
	config.OVNKubernetesFeature.EnableEgressIP = false
	config.OVNKubernetesFeature.EnableMultiNetwork = false
	config.OVNKubernetesFeature.EnableNetworkSegmentation = false
	config.Default.ClusterSubnets = []config.CIDRNetworkEntry{
		{CIDR: ovntest.MustParseIPNet("10.128.0.0/16"), HostSubnetLength: 24},
		{CIDR: ovntest.MustParseIPNet("fd00::/48"), HostSubnetLength: 64},
	}
	nodeSubnets := ovntest.MustParseIPNets("10.128.1.0/24", "fd00:0:0:1::/64")
	nft := nodenft.SetFakeNFTablesHelper()
	util.SetFakeIPTablesHelpers()
	// Preserve host state across restarts, starting with pre-upgrade SNAT rules.
	require.NoError(t, initLocalGatewayNFTNATRules(t.Context(), false, nodeSubnets...), "failed to install pre-upgrade SNAT rules")
	for _, mode := range []config.GatewayMode{
		config.GatewayModeShared, config.GatewayModeLocal, config.GatewayModeLocal,
		config.GatewayModeShared, config.GatewayModeLocal,
	} {
		t.Run(string(mode), func(t *testing.T) {
			config.Gateway.Mode = mode
			wf, err := factory.NewNodeWatchFactory(&util.OVNNodeClientset{KubeClient: fake.NewSimpleClientset()}, "node")
			require.NoError(t, err, "failed to create the node watch factory")
			stop := make(chan struct{})
			wg := &sync.WaitGroup{}
			t.Cleanup(func() {
				close(stop)
				wg.Wait()
				wf.Shutdown()
			})
			require.NoError(t, wf.Start(), "failed to start the node watch factory")
			gw := &gateway{
				watchFactory: wf,
				nodeIPManager: &addressManager{mgmtPort: localGatewayTestManagementPort{
					addresses: ovntest.MustParseIPNets("10.128.1.2/24", "fd00:0:0:1::2/64"),
				}},
				openflowManager: &openflowManager{defaultBridge: newOpenflowBridge(bridgeconfig.TestDefaultBridgeConfig())},
			}
			if mode == config.GatewayModeLocal {
				// The local-mode pre-start path creates the base chains before Init.
				require.NoError(t, initLocalGateway(t.Context(), gw.nodeIPManager.mgmtPort, false),
					"failed to initialize local gateway chains before startup")
			}
			require.NoError(t, gw.Init(stop, wg), "gateway startup failed in %s mode", mode)
			rules := nft.Table.Chains[nftablesPodSubnetMasqChain].Rules
			if mode == config.GatewayModeShared {
				require.Empty(t, rules, "shared startup must remove local pod SNAT")
			} else {
				require.Len(t, rules, 2, "expected one pod SNAT rule per IP family on startup")
				require.Equal(t, "ip saddr 10.128.0.0/16 masquerade", rules[0].Rule, "local startup must restore IPv4 cluster SNAT")
				require.Equal(t, "ip6 saddr fd00::/48 masquerade", rules[1].Rule, "local startup must restore IPv6 cluster SNAT")
				require.Equal(t, "101", string(*nft.Table.Chains[nftablesLocalGatewayMasqChain].Priority),
					"gateway restart must preserve SNAT priority")
			}
		})
	}
}
