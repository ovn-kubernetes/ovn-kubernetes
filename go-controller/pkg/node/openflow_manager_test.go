// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onsi/gomega"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/exec"
	fakeexec "k8s.io/utils/exec/testing"
	"k8s.io/utils/ptr"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/generator/udn"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/bridgeconfig"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/vswitchd"
)

type bridgeRefreshFixture struct {
	ofm       *openflowManager
	bridge    *openflowBridge
	netInfo   util.NetInfo
	patchName string
	ips       []*net.IPNet
	resyncs   map[string]int
	resyncErr error
}

func newBridgeRefreshFixture(t *testing.T) *bridgeRefreshFixture {
	t.Helper()
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "initialize configuration")
	t.Cleanup(func() { _ = config.PrepareTestConfig() })
	config.IPv4Mode, config.IPv6Mode = true, true
	config.Gateway.Mode = config.GatewayModeShared
	config.Gateway.V4MasqueradeSubnet = "169.254.0.0/17"
	config.Gateway.V6MasqueradeSubnet = "fd69::/112"
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableUplink = true
	ovsClient, cleanup, err := libovsdbtest.NewOVSTestHarness(libovsdbtest.TestSetup{
		OVSData: []libovsdbtest.TestData{
			&vswitchd.OpenvSwitch{UUID: "ovs-root", Bridges: []string{"default-bridge"}},
			&vswitchd.Bridge{UUID: "default-bridge", Name: "breth0", Ports: []string{"default-physical", "default-patch"}},
			&vswitchd.Port{UUID: "default-physical", Name: "eth0", Interfaces: []string{"eth0"}},
			&vswitchd.Interface{UUID: "eth0", Name: "eth0", Ofport: ptr.To(1)},
			&vswitchd.Port{UUID: "default-patch", Name: "defaultpatch", Interfaces: []string{"defaultpatch"}},
			&vswitchd.Interface{UUID: "defaultpatch", Name: "defaultpatch", Type: "patch", Ofport: ptr.To(2)},
		},
	})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create OVS harness")
	t.Cleanup(cleanup.Cleanup)
	f := &bridgeRefreshFixture{
		ips:     ovntest.MustParseIPNets("172.28.0.3/24", "fd28::3/64"),
		resyncs: map[string]int{},
	}
	t.Cleanup(util.SetProcSysNetForTesting(t.TempDir()))
	g.Expect(util.SetExec(&fakeexec.FakeExec{DisableScripts: true, LookPathFunc: func(s string) (string, error) { return s, nil }})).To(gomega.Succeed(), "install command fake")
	t.Cleanup(util.ResetRunner)
	defaultBridge := bridgeconfig.TestDefaultBridgeConfigWithOVSClient(ovsClient, f.ips,
		ovntest.MustParseMAC("62:41:d0:54:3d:64"))
	defaultBridge.GetNetworkConfig(types.DefaultNetworkName).PatchPort = "defaultpatch"
	g.Expect(defaultBridge.ConfigureBridgePorts()).To(gomega.Succeed(), "configure default bridge ports")
	f.ofm = &openflowManager{
		defaultBridge:    newOpenflowBridge(defaultBridge),
		uplinkBridges:    map[string]*openflowBridge{},
		ovsClient:        ovsClient,
		flowChan:         make(chan struct{}, 1),
		localnetPortChan: make(chan struct{}, 1),
	}
	f.ofm.resyncServices = func(bridge *bridgeconfig.BridgeConfiguration) error {
		f.resyncs[bridge.GetBridgeName()]++
		g.Expect(f.ofm.staticFlowsMu.TryLock()).To(gomega.BeTrue(), "enqueue outside the static-flow lock")
		f.ofm.staticFlowsMu.Unlock()
		return f.resyncErr
	}
	return f
}

func newUplinkRefreshFixture(t *testing.T) *bridgeRefreshFixture {
	t.Helper()
	g := gomega.NewWithT(t)
	f := newBridgeRefreshFixture(t)
	f.bridge, f.netInfo, f.patchName = f.addBridge(t, "br-uplink", "blue", "eth1", f.ips)
	g.Expect(f.ofm.updateBridgeFlowCache(nil, nil)).To(gomega.Succeed(), "initialize bridge flows")
	f.ofm.updateBridgePMTUDFlowCache("PMTUD_test-node", []string{"172.28.0.8", "fd28::8"})
	return f
}

func (f *bridgeRefreshFixture) addBridge(t *testing.T, bridgeName, network, physical string, ips []*net.IPNet) (*openflowBridge, util.NetInfo, string) {
	t.Helper()
	g := gomega.NewWithT(t)
	c := f.ofm.ovsClient
	netInfo, err := util.ParseNADInfo(generateUplinkNAD(network, network, "test",
		types.Layer3Topology, "100.128.0.0/16/24,fd00:100::/48/64", types.NetworkRolePrimary, bridgeName))
	g.Expect(err).NotTo(gomega.HaveOccurred(), "parse uplink network")
	patchName := netInfo.GetNetworkScopedPatchPortName(bridgeName, "node-a")
	g.Expect(ops.CreateOrUpdateBridge(c, bridgeName, vswitchd.BridgeFailModeStandalone, 1400)).
		To(gomega.Succeed(), "create uplink bridge")
	row, err := ops.GetBridge(c, bridgeName)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "get uplink bridge")
	row.ExternalIDs = map[string]string{"bridge-uplink": physical}
	operations, err := c.Where(row).Update(row, &row.ExternalIDs)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "build uplink metadata")
	_, err = ops.TransactAndCheck(c, operations)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "set uplink metadata")
	g.Expect(ops.CreateOrUpdateOVSPort(c, bridgeName, physical, &vswitchd.Port{},
		&vswitchd.Interface{Type: "system", Ofport: ptr.To(1)})).To(gomega.Succeed(), "create physical port")
	g.Expect(ops.CreateOrUpdateOVSPort(c, bridgeName, patchName, &vswitchd.Port{},
		&vswitchd.Interface{Type: "patch", Ofport: ptr.To(3)})).To(gomega.Succeed(), "create patch port")
	bridge, err := bridgeconfig.NewUnmanagedBridgeConfiguration(c, bridgeName, bridgeName,
		"node-a", "physnet-"+network, ips, ovntest.MustParseMAC("62:41:d0:54:3d:64"), nil)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create bridge configuration")
	g.Expect(bridge.ConfigureBridgePorts()).To(gomega.Succeed(), "configure bridge ports")
	expectForwardingSysctls(g, bridgeName)
	masqIPs, err := udn.AllocateV4MasqueradeIPs(3)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "allocate IPv4 masquerade addresses")
	masqIPsV6, err := udn.AllocateV6MasqueradeIPs(3)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "allocate IPv6 masquerade addresses")
	g.Expect(bridge.AddNetworkConfig(netInfo, ovntest.MustParseIPNets("100.128.0.0/24", "fd00:100::/64"),
		ovntest.MustParseIPNets("100.128.0.2/24", "fd00:100::2/64"), 4, 0x1001, masqIPsV6, masqIPs)).
		To(gomega.Succeed(), "add network configuration")
	g.Expect(bridge.SetNetworkOfPatchPort(netInfo.GetNetworkName())).To(gomega.Succeed(), "cache initial patch port")
	uplink := newOpenflowBridge(bridge)
	f.ofm.uplinkBridges[bridgeName] = uplink
	return uplink, netInfo, patchName
}

func (f *bridgeRefreshFixture) serviceWatcher() *nodePortWatcher {
	npw := initFakeNodePortWatcher()
	npw.ofm = f.ofm
	npw.gwBridge = f.ofm.defaultBridge.BridgeConfiguration
	npw.ofportPhys = "1"
	return npw
}

func (f *bridgeRefreshFixture) changePort(t *testing.T, patchName string, ofport *int) {
	t.Helper()
	g := gomega.NewWithT(t)
	c := f.ofm.ovsClient
	iface, err := ops.GetOVSInterface(c, patchName)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "get patch interface")
	iface.Ofport = ofport
	operations, err := c.Where(iface).Update(iface, &iface.Ofport)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "build ofport update")
	_, err = ops.TransactAndCheck(c, operations)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "update patch ofport")
	g.Eventually(func(g gomega.Gomega) {
		current, err := ops.GetOVSInterface(c, patchName)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(current.Ofport).To(gomega.Equal(ofport))
	}, 3*time.Second, 10*time.Millisecond).Should(gomega.Succeed(), "observe the new patch ofport")
}

func newSharedRefreshFixture(t *testing.T) (*bridgeRefreshFixture, *ovntest.FakeExec) {
	t.Helper()
	f := newBridgeRefreshFixture(t)
	f.bridge = f.ofm.defaultBridge
	fexec := ovntest.NewFakeExec()
	require.NoError(t, util.SetExec(fexec))
	ni, err := util.ParseNADInfo(generateUplinkNAD("red", "red", "test",
		types.Layer3Topology, "100.128.0.0/16/24,fd00:100::/48/64", types.NetworkRolePrimary, ""))
	require.NoError(t, err)
	f.netInfo = ni
	v4, err := udn.AllocateV4MasqueradeIPs(3)
	require.NoError(t, err)
	v6, err := udn.AllocateV6MasqueradeIPs(3)
	require.NoError(t, err)
	require.NoError(t, f.bridge.AddNetworkConfig(ni, ovntest.MustParseIPNets("100.128.0.0/24", "fd00:100::/64"),
		ovntest.MustParseIPNets("100.128.0.2/24", "fd00:100::2/64"), 4, 0x1001, v6, v4))
	network := f.bridge.GetNetworkConfig(ni.GetNetworkName())
	network.Advertised.Store(true)
	f.patchName = network.PatchPort
	require.NoError(t, ops.CreateOrUpdateOVSPort(f.ofm.ovsClient, "breth0", f.patchName,
		&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(9)}))
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl mod-port breth0 9 no-flood"})
	require.NoError(t, f.bridge.SetNetworkOfPatchPort(ni.GetNetworkName()))
	require.NoError(t, f.ofm.updateBridgeFlowCache(nil, nil))
	f.ofm.updateBridgePMTUDFlowCache("PMTUD_test-node", []string{"172.28.0.8", "fd28::8"})
	return f, fexec
}

func TestSharedBridgePatchPortRecreated(t *testing.T) {
	const ingress = "priority=300, table=0, in_port=1, ip, ip_dst=100.128.0.0/24, actions=output:"
	for _, tc := range []struct {
		name     string
		periodic bool
		reuse    bool
	}{
		{name: "periodic refresh with vacant old port", periodic: true},
		{name: "requested sync with recycled old port", reuse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fexec := newSharedRefreshFixture(t)
			bridge := f.bridge
			client := f.ofm.ovsClient
			require.Contains(t, strings.Join(bridge.getFlowsByKey("DEFAULT"), "\n"), ingress+"9")
			// OVN can recreate a localnet patch between two syncs without
			// removing the network from ovnkube-node's configuration.
			require.NoError(t, ops.DeletePortWithInterfaces(client, "breth0", f.patchName))
			if tc.reuse {
				require.NoError(t, ops.CreateOrUpdateOVSPort(client, "breth0", "other",
					&vswitchd.Port{}, &vswitchd.Interface{Ofport: ptr.To(9)}))
			}
			require.NoError(t, ops.CreateOrUpdateOVSPort(client, "breth0", f.patchName,
				&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(10)}))
			nets, phys, port := bridge.GetPortConfigurations()
			require.NoError(t, checkPorts(client, nets, phys, port))
			_, err := f.ofm.refreshBridgeFlowCache(tc.periodic)
			require.NoError(t, err)
			require.Equal(t, "10", bridge.GetNetworkConfig(f.netInfo.GetNetworkName()).OfPortPatch)
			flows := strings.Join(bridge.flows(), "\n")
			require.Contains(t, flows, ingress+"10")
			require.Contains(t, flows, "ipv6_dst=fd00:100::/64, actions=output:10")
			require.NotContains(t, flows, "output:9")
			require.NotContains(t, flows, "in_port=9,")
			require.Contains(t, flows, "in_port=2,")
			require.Contains(t, strings.Join(bridge.getFlowsByKey("PMTUD_test-node"), "\n"), "in_port=10,")
			fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl -O OpenFlow13 --bundle replace-flows breth0 -"})
			fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl dump-ports-desc breth0"})
			fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl mod-port breth0 10 no-flood"})
			require.NoError(t, bridge.syncFlows())
			require.True(t, fexec.CalledMatchesExpected(), fexec.ErrorDesc())
		})
	}
}

func TestSharedBridgePatchPortSameOfport(t *testing.T) {
	f, fexec := newSharedRefreshFixture(t)
	client := f.ofm.ovsClient
	old, err := ops.GetOVSInterface(client, f.patchName)
	require.NoError(t, err)
	require.NoError(t, ops.DeletePortWithInterfaces(client, "breth0", f.patchName))
	require.NoError(t, ops.CreateOrUpdateOVSPort(client, "breth0", f.patchName,
		&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(9)}))
	current, err := ops.GetOVSInterface(client, f.patchName)
	require.NoError(t, err)
	require.NotEqual(t, old.UUID, current.UUID)

	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl dump-ports-desc breth0"})
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl mod-port breth0 9 no-flood"})
	require.NoError(t, f.ofm.reconcileFlows(portEventSync))
	require.True(t, fexec.CalledMatchesExpected(), fexec.ErrorDesc())
	// Another event for the same interface needs no OVS commands.
	require.NoError(t, f.ofm.reconcileFlows(portEventSync))
	require.True(t, fexec.CalledMatchesExpected(), fexec.ErrorDesc())
}

func TestSharedBridgePatchPortMissing(t *testing.T) {
	f, _ := newSharedRefreshFixture(t)
	client := f.ofm.ovsClient
	require.NoError(t, ops.DeletePortWithInterfaces(client, "breth0", f.patchName))
	nets, phys, port := f.bridge.GetPortConfigurations()
	require.NoError(t, checkPorts(client, nets, phys, port))
	changed, err := f.ofm.refreshBridgeFlowCache(true)
	require.NoError(t, err)
	require.True(t, changed)
	require.Nil(t, f.ofm.getActiveNetwork(f.netInfo))
	flows := strings.Join(f.bridge.flows(), "\n")
	require.NotContains(t, flows, "in_port=9,")
	require.NotContains(t, flows, "output:9")
	require.Contains(t, flows, "in_port=2,")

	require.NoError(t, ops.CreateOrUpdateOVSPort(client, "breth0", f.patchName,
		&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(12)}))
	changed, err = f.ofm.refreshBridgeFlowCache(false)
	require.NoError(t, err)
	require.True(t, changed)
	require.Contains(t, strings.Join(f.bridge.flows(), "\n"), "ip_dst=100.128.0.0/24, actions=output:12")
}

func TestSharedBridgePatchPortServiceReplay(t *testing.T) {
	f, fexec := newSharedRefreshFixture(t)
	npw := f.serviceWatcher()
	tenant := patchRecoveryService("tenant", 30080)
	other := patchRecoveryService("other", 30081)
	external := patchRecoveryService("public", 0)
	external.Spec.Type = corev1.ServiceTypeLoadBalancer
	external.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "2001:db8::42"}}
	external.Spec.ExternalIPs = []string{"192.0.2.1"}
	const tenantKey = "NodePort_tenant_web_tcp_30080"
	const otherKey = "NodePort_other_web_tcp_30081"
	keys := []string{"External_public_web_192.0.2.1_80", "Ingress_public_web_2001:db8::42_80"}
	require.NoError(t, npw.updateServiceFlowCache(tenant, f.netInfo, true, false, nil))
	require.NoError(t, npw.updateServiceFlowCache(other, &util.DefaultNetInfo{}, true, false, nil))
	// Only the retired patch should disappear from the ARP and ND outputs.
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl show breth0", Output: " 9(patch): addr:00:00:00:00:00:09\n" +
		" 19(other): addr:00:00:00:00:00:19\n LOCAL(breth0): addr:00:00:00:00:00:03\n"})
	require.NoError(t, npw.updateServiceFlowCache(external, &util.DefaultNetInfo{}, true, false, nil))
	for _, key := range keys {
		require.Contains(t, strings.Join(f.bridge.getFlowsByKey(key), "\n"), "output:9,19,LOCAL")
		require.Contains(t, strings.Join(f.bridge.getFlowsByKey(key), "\n"), "output:2")
		f.bridge.updateGroupCacheEntry(key, []string{"group_id=101,type=select,bucket=actions=output:2"})
	}
	require.Contains(t, strings.Join(f.bridge.getFlowsByKey(tenantKey), "\n"), "output:9")
	unaffected := f.bridge.getFlowsByKey(otherKey)
	require.NotEmpty(t, unaffected)
	f.bridge.updateGroupCacheEntry(tenantKey, []string{"group_id=100,type=select,bucket=actions=output:9"})

	var attempts int
	replayErr := errors.New("enqueue failed")
	var installed string
	observeFlowWrites(t, func(bridge, flows string) error {
		require.Equal(t, "breth0", bridge)
		installed = flows
		return nil
	})
	f.ofm.resyncSharedServices = func(networks, namespaces []string) error {
		require.True(t, f.ofm.staticFlowsMu.TryLock())
		f.ofm.staticFlowsMu.Unlock()
		require.Contains(t, installed, "ip_dst=100.128.0.0/24, actions=output:10")
		require.NotContains(t, installed, "output:9")
		require.Contains(t, installed, "arp_tpa=192.0.2.1, actions=output:19,LOCAL")
		require.Contains(t, installed, "nd_target=2001:db8::42, actions=output:19,LOCAL")
		require.Equal(t, []string{f.netInfo.GetNetworkName()}, networks)
		require.Equal(t, []string{"public", "tenant"}, namespaces)
		attempts++
		if attempts == 1 {
			return replayErr
		}
		return npw.updateServiceFlowCache(tenant, f.netInfo, true, false, nil)
	}
	f.changePort(t, f.patchName, ptr.To(10))
	require.ErrorIs(t, f.ofm.reconcileFlows(requestedSync), replayErr)
	require.Empty(t, f.bridge.getFlowsByKey(tenantKey))
	require.Empty(t, f.bridge.getGroupsByKey(tenantKey))
	for _, key := range keys {
		require.NotContains(t, strings.Join(f.bridge.getFlowsByKey(key), "\n"), "output:9")
		require.Contains(t, strings.Join(f.bridge.getFlowsByKey(key), "\n"), "output:2")
		require.NotEmpty(t, f.bridge.getGroupsByKey(key))
	}
	require.Equal(t, unaffected, f.bridge.getFlowsByKey(otherKey))
	require.NoError(t, f.ofm.reconcileFlows(requestedSync))
	require.NoError(t, f.ofm.reconcileFlows(periodicSync))
	require.Equal(t, 2, attempts)
	require.Contains(t, installed, "tp_dst=30080, actions=output:10")
	require.NoError(t, npw.updateServiceFlowCache(external, nil, false, false, nil))
	for _, key := range keys {
		require.Empty(t, f.bridge.getFlowsByKey(key))
		require.NotContains(t, f.bridge.serviceFlows, key)
	}
	require.NoError(t, npw.updateServiceFlowCache(tenant, nil, false, false, nil))
	require.NotContains(t, f.bridge.serviceFlows, tenantKey)
}

func TestSharedBridgePatchPortNewServiceDuringOutage(t *testing.T) {
	f, _ := newSharedRefreshFixture(t)
	npw := f.serviceWatcher()
	svc := patchRecoveryService("tenant", 30080)
	var installed string
	var installErr error
	observeFlowWrites(t, func(bridge, flows string) error {
		require.Equal(t, "breth0", bridge)
		if installErr == nil {
			installed = flows
		}
		return installErr
	})
	var attempts int
	f.ofm.resyncSharedServices = func(networks, namespaces []string) error {
		require.Equal(t, []string{f.netInfo.GetNetworkName()}, networks)
		require.Empty(t, namespaces)
		require.Contains(t, installed, "ip_dst=100.128.0.0/24, actions=output:10")
		attempts++
		return npw.updateServiceFlowCache(svc, f.netInfo, true, false, nil)
	}
	f.changePort(t, f.patchName, nil)
	require.NoError(t, f.ofm.reconcileFlows(requestedSync))
	require.ErrorContains(t, npw.updateServiceFlowCache(svc, f.netInfo, true, false, nil), "failed to get active network")
	require.Empty(t, f.bridge.serviceFlows)

	// Simulate exhausted Service retries. Only patch recovery can replay it.
	f.changePort(t, f.patchName, ptr.To(10))
	installErr = errors.New("replace-flows failed")
	require.NoError(t, f.ofm.reconcileFlows(requestedSync))
	require.Zero(t, attempts, "do not replay before a successful OVS write")
	installErr = nil
	require.NoError(t, f.ofm.reconcileFlows(periodicSync))
	require.NoError(t, f.ofm.reconcileFlows(requestedSync))
	require.Equal(t, 1, attempts)
	require.Contains(t, installed, "tp_dst=30080, actions=output:10")
}

func TestSharedBridgePatchPortRetryAfterFlowError(t *testing.T) {
	f, _ := newSharedRefreshFixture(t)
	config.Gateway.DisableUDNARPNDPFlood = false
	require.NoError(t, f.ofm.updateBridgeFlowCache(nil, nil))
	const (
		sharedMAC = "dl_dst=62:41:d0:54:3d:64, actions="
		arp       = "dl_dst=ff:ff:ff:ff:ff:ff, arp, actions="
		allNodes  = "dl_dst=33:33:00:00:00:01, icmp6, icmpv6_type=136, actions="
		ra        = "icmpv6_type=134 actions="
	)
	flows := strings.Join(f.bridge.flows(), "\n") + "\n"
	require.Contains(t, flows, sharedMAC+"output:2,output:9,NORMAL\n")
	require.Contains(t, flows, arp+"NORMAL,output:9\n")
	require.Contains(t, flows, allNodes+"NORMAL,output:9\n")
	require.Contains(t, flows, ra+"FLOOD,output:9\n")

	f.changePort(t, f.patchName, ptr.To(10))
	ipv6 := f.ips[1]
	f.ips[1] = f.ips[0]
	changed, err := f.ofm.refreshBridgeFlowCache(false)
	require.ErrorContains(t, err, "unable to determine IPv6 physical IP")
	require.True(t, changed)
	flows = strings.Join(f.bridge.flows(), "\n") + "\n"
	require.NotContains(t, flows, "output:9")
	require.Contains(t, flows, "ip_dst=100.128.0.0/24, actions=drop")
	require.Contains(t, flows, "ipv6_dst=fd00:100::/64, actions=drop")
	require.Contains(t, flows, "in_port=9, dl_src=62:41:d0:54:3d:64, actions=drop")
	require.Contains(t, flows, sharedMAC+"output:2,NORMAL\n")
	require.Contains(t, flows, arp+"NORMAL\n")
	require.Contains(t, flows, allNodes+"NORMAL\n")
	require.Contains(t, flows, ra+"FLOOD\n")

	f.ips[1] = ipv6
	changed, err = f.ofm.refreshBridgeFlowCache(false)
	require.NoError(t, err)
	require.True(t, changed)
	flows = strings.Join(f.bridge.flows(), "\n") + "\n"
	require.Contains(t, flows, "ip_dst=100.128.0.0/24, actions=output:10")
	require.Contains(t, flows, sharedMAC+"output:2,output:10,NORMAL\n")
	require.Contains(t, flows, arp+"NORMAL,output:10\n")
	require.Contains(t, flows, allNodes+"NORMAL,output:10\n")
	require.Contains(t, flows, ra+"FLOOD,output:10\n")
}

func TestSharedBridgePatchPortMultipleRetiredPorts(t *testing.T) {
	bridge := newOpenflowBridge(bridgeconfig.TestDefaultBridgeConfig())
	bridge.updateFlowCacheEntry("DEFAULT", []string{
		"priority=10,actions=output:2,output:9,output:90,output:11,NORMAL",
		"priority=11,in_port=9,actions=output:90,NORMAL",
		"priority=12,in_port=90,actions=output:9,output:11",
		"priority=13,actions=set_field:62:41:d0:54:3d:64->eth_dst,output:9",
		"priority=14,in_port=90,actions=output:110",
	})
	bridge.removeStalePatchOutputs(sets.New("9", "11"))
	require.Equal(t, []string{
		"priority=10,actions=output:2,output:90,NORMAL",
		"priority=11,in_port=9,actions=drop",
		"priority=12,in_port=90,actions=drop",
		"priority=13,actions=drop",
		"priority=14,in_port=90,actions=output:110",
	}, bridge.getFlowsByKey("DEFAULT"))
}

func TestSharedBridgePatchPortExternalGateway(t *testing.T) {
	f, fexec := newSharedRefreshFixture(t)
	client := f.ofm.ovsClient
	require.NoError(t, ops.CreateOrUpdateBridge(client, "breth1", vswitchd.BridgeFailModeStandalone, 1400))
	require.NoError(t, ops.CreateOrUpdateOVSPort(client, "breth1", "eth1",
		&vswitchd.Port{}, &vswitchd.Interface{Type: "system", Ofport: ptr.To(1)}))
	bc, err := bridgeconfig.NewUnmanagedBridgeConfiguration(client, "breth1", "breth1", "node-a",
		"physnet-external", f.ips, f.bridge.GetMAC(), nil)
	require.NoError(t, err)
	require.NoError(t, bc.AddNetworkConfig(&util.DefaultNetInfo{}, nil, nil, 1, 0, nil, nil))
	patch := bc.GetNetworkConfig(types.DefaultNetworkName).PatchPort
	require.NoError(t, ops.CreateOrUpdateOVSPort(client, "breth1", patch,
		&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(2)}))
	require.NoError(t, bc.ConfigureBridgePorts())
	external := newOpenflowBridge(bc)
	f.ofm.externalGatewayBridge = external
	network := f.bridge.GetNetworkConfig(f.netInfo.GetNetworkName())
	require.NoError(t, external.AddNetworkConfig(f.netInfo, network.NodeSubnets, network.ManagementIPs,
		4, 0x1001, network.V6MasqIPs, network.V4MasqIPs))
	externalNet := external.GetNetworkConfig(f.netInfo.GetNetworkName())
	externalNet.Advertised.Store(true)
	require.NoError(t, ops.CreateOrUpdateOVSPort(client, "breth1", externalNet.PatchPort,
		&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(9)}))
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl mod-port breth1 9 no-flood"})
	require.NoError(t, external.SetNetworkOfPatchPort(f.netInfo.GetNetworkName()))
	require.NoError(t, f.ofm.updateBridgeFlowCache(nil, nil))
	f.changePort(t, externalNet.PatchPort, ptr.To(11))
	changed, err := f.ofm.refreshBridgeFlowCache(false)
	require.NoError(t, err)
	require.True(t, changed)
	require.Contains(t, strings.Join(external.flows(), "\n"), "ip_dst=100.128.0.0/24, actions=output:11")
	require.Contains(t, strings.Join(f.bridge.flows(), "\n"), "ip_dst=100.128.0.0/24, actions=output:9")
}

func TestSharedBridgePatchPortConcurrentService(t *testing.T) {
	f, fexec := newSharedRefreshFixture(t)
	npw := f.serviceWatcher()
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "web"},
		Spec:       corev1.ServiceSpec{ExternalIPs: []string{"192.0.2.1"}, Ports: []corev1.ServicePort{{Protocol: corev1.ProtocolTCP, Port: 80}}},
	}
	// Pause between the Service's port lookup and its cache write.
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var workers sync.WaitGroup
	t.Cleanup(func() {
		unblock()
		workers.Wait()
	})
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl show breth0", Output: " 9(patch): addr:00:00:00:00:00:09\n", Action: func() error {
		close(entered)
		<-release
		return nil
	}})
	writerDone := make(chan error, 1)
	workers.Go(func() { writerDone <- npw.updateServiceFlowCache(svc, &util.DefaultNetInfo{}, true, false, nil) })
	g := gomega.NewWithT(t)
	g.Eventually(entered, 3*time.Second).Should(gomega.BeClosed())

	// A second writer for this Service must wait, but a different Service
	// on the same bridge can publish while the port lookup is stalled.
	deleteDone := make(chan error, 1)
	workers.Go(func() { deleteDone <- npw.updateServiceFlowCache(svc, nil, false, false, nil) })
	otherDone := make(chan error, 1)
	workers.Go(func() {
		otherDone <- npw.updateServiceFlowCache(patchRecoveryService("other", 30081), &util.DefaultNetInfo{}, true, false, nil)
	})
	g.Eventually(otherDone, 3*time.Second).Should(gomega.Receive(gomega.BeNil()))
	g.Consistently(deleteDone, 100*time.Millisecond).ShouldNot(gomega.Receive())
	f.changePort(t, f.patchName, ptr.To(10))
	refreshDone := make(chan error, 1)
	workers.Go(func() {
		_, err := f.ofm.refreshBridgeFlowCache(false)
		refreshDone <- err
	})
	g.Eventually(refreshDone, 3*time.Second).Should(gomega.Receive(gomega.BeNil()), "refresh while ovs-ofctl show is stalled")
	unblock()
	g.Eventually(writerDone, 3*time.Second).Should(gomega.Receive(gomega.MatchError(gomega.ContainSubstring("patch ports changed"))))
	g.Eventually(deleteDone, 3*time.Second).Should(gomega.Receive(gomega.BeNil()))
	const key = "External_test_web_192.0.2.1_80"
	require.Empty(t, f.bridge.getFlowsByKey(key))
	require.NotEmpty(t, f.bridge.getFlowsByKey("NodePort_other_web_tcp_30081"))
	require.NotContains(t, strings.Join(f.bridge.flows(), "\n"), "output:9")

	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl show breth0", Output: " 10(patch): addr:00:00:00:00:00:10\n"})
	require.NoError(t, npw.updateServiceFlowCache(svc, &util.DefaultNetInfo{}, true, false, nil))
	require.Contains(t, strings.Join(f.bridge.getFlowsByKey(key), "\n"), "arp_tpa=192.0.2.1, actions=output:10")
	require.True(t, fexec.CalledMatchesExpected(), fexec.ErrorDesc())
}

func TestOpenFlowManagerRefreshesUplinkPatchPort(t *testing.T) {
	for _, refreshStatic := range []bool{true, false} {
		trigger := requestedSync
		mode := "on-demand"
		if refreshStatic {
			mode = "periodic"
			trigger = periodicSync
		}
		t.Run(mode, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				ofport  *int
				missing bool
				want    string
			}{
				{name: "renumbered", ofport: ptr.To(2), want: "2"},
				{name: "unassigned"},
				{name: "invalid", ofport: ptr.To(-1)},
				{name: "missing", missing: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					g := gomega.NewWithT(t)
					f := newUplinkRefreshFixture(t)
					defaultFlows := f.ofm.getFlowsByKey("DEFAULT")
					f.bridge.updateServiceFlowsLocked("stale-service", serviceFlow{network: f.netInfo.GetNetworkName()},
						[]string{"actions=output:3"}, []string{"group_id=100,type=select,bucket=actions=output:3"})
					if tc.missing {
						g.Expect(ops.DeletePortWithInterfaces(f.ofm.ovsClient, "br-uplink", f.patchName)).
							To(gomega.Succeed(), "remove the patch port")
					} else {
						f.changePort(t, f.patchName, tc.ofport)
					}

					f.resyncErr = errors.New("service enqueue failed")
					err := f.ofm.reconcileFlows(trigger)
					g.Expect(err).To(gomega.MatchError(f.resyncErr), "report failed Service enqueue")
					g.Expect(f.bridge.getFlowsByKey("stale-service")).To(gomega.BeEmpty(), "withdraw before enqueue retry")
					g.Expect(f.bridge.getGroupsByKey("stale-service")).To(gomega.BeEmpty(), "withdraw group before enqueue retry")
					f.resyncErr = nil
					err = f.ofm.reconcileFlows(trigger)
					g.Expect(err).NotTo(gomega.HaveOccurred(), "retry Service enqueue")
					g.Expect(f.resyncs["br-uplink"]).To(gomega.Equal(2), "retry only the failed enqueue")
					g.Expect(f.bridge.GetNetworkConfig(f.netInfo.GetNetworkName()).OfPortPatch).
						To(gomega.Equal(tc.want), "publish the current ofport")
					g.Expect(f.bridge.getFlowsByKey("stale-service")).To(gomega.BeEmpty(), "discard stale Service flows")
					g.Expect(f.bridge.getGroupsByKey("stale-service")).To(gomega.BeEmpty(), "discard stale Service groups")
					flows := strings.Join(f.bridge.getFlowsByKey("DEFAULT"), "\n")
					g.Expect(flows).NotTo(gomega.ContainSubstring("in_port=3,"), "remove old patch matches")
					g.Expect(flows).NotTo(gomega.ContainSubstring("output:3"), "remove old patch actions")
					if tc.want != "" {
						g.Expect(flows).To(gomega.ContainSubstring("in_port="+tc.want+","), "match the new patch port")
						g.Expect(flows).To(gomega.ContainSubstring("output:"+tc.want), "output to the new patch port")
						for _, flow := range f.bridge.getFlowsByKey("PMTUD_test-node") {
							g.Expect(flow).To(gomega.ContainSubstring("in_port="+tc.want+","), "refresh PMTUD matches")
						}
						g.Expect(f.bridge.getFlowsByKey("PMTUD_test-node")).To(gomega.HaveLen(2), "preserve both PMTUD families")
					} else {
						g.Expect(f.bridge.GetActiveNetworkBridgeConfigCopy(f.netInfo.GetNetworkName())).
							To(gomega.BeNil(), "do not expose an unready network")
						g.Expect(f.bridge.getFlowsByKey("PMTUD_test-node")).To(gomega.BeEmpty(), "remove unready PMTUD matches")
						if tc.missing {
							g.Expect(ops.CreateOrUpdateOVSPort(f.ofm.ovsClient, "br-uplink", f.patchName,
								&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(8)})).
								To(gomega.Succeed(), "restore a ready patch port")
						} else {
							f.changePort(t, f.patchName, ptr.To(8))
						}
						err = f.ofm.reconcileFlows(trigger)
						g.Expect(err).NotTo(gomega.HaveOccurred(), "recover the restored port")
						g.Expect(f.bridge.GetNetworkConfig(f.netInfo.GetNetworkName()).OfPortPatch).
							To(gomega.Equal("8"), "use the restored port")
						pmtud := f.bridge.getFlowsByKey("PMTUD_test-node")
						g.Expect(pmtud).To(gomega.HaveLen(2))
						g.Expect(pmtud).To(gomega.HaveEach(gomega.ContainSubstring("in_port=8,")))
					}
					g.Expect(f.ofm.getFlowsByKey("DEFAULT")).To(gomega.ConsistOf(defaultFlows), "preserve default bridge flows")
					calls := f.resyncs["br-uplink"]
					changed, err := f.ofm.refreshBridgeFlowCache(refreshStatic)
					g.Expect(err).NotTo(gomega.HaveOccurred(), "refresh unchanged ports")
					g.Expect(changed).To(gomega.BeFalse(), "unchanged ports need no flow sync")
					g.Expect(f.resyncs["br-uplink"]).To(gomega.Equal(calls), "unchanged ports need no Service replay")
					f.ofm.deleteBridgePMTUDFlowCache("PMTUD_test-node")
					g.Expect(f.bridge.getFlowsByKey("PMTUD_test-node")).To(gomega.BeEmpty(), "remove deleted node PMTUD flows")
					g.Expect(f.ofm.pmtudFlowIPs).NotTo(gomega.HaveKey("PMTUD_test-node"), "forget deleted node PMTUD inputs")
				})
			}
		})
	}
}

func TestUplinkRefreshPreservesOtherNetworkServices(t *testing.T) {
	f := newUplinkRefreshFixture(t)
	red, err := util.ParseNADInfo(generateUplinkNAD("red", "red", "other",
		types.Layer3Topology, "100.129.0.0/16/24,fd00:101::/48/64", types.NetworkRolePrimary, "br-uplink"))
	require.NoError(t, err)
	v4, err := udn.AllocateV4MasqueradeIPs(4)
	require.NoError(t, err)
	v6, err := udn.AllocateV6MasqueradeIPs(4)
	require.NoError(t, err)
	require.NoError(t, f.bridge.AddNetworkConfig(red,
		ovntest.MustParseIPNets("100.129.0.0/24", "fd00:101::/64"),
		ovntest.MustParseIPNets("100.129.0.2/24", "fd00:101::2/64"), 5, 0x1002, v6, v4))
	patch := f.bridge.GetNetworkConfig(red.GetNetworkName()).PatchPort
	require.NoError(t, ops.CreateOrUpdateOVSPort(f.ofm.ovsClient, "br-uplink", patch, &vswitchd.Port{},
		&vswitchd.Interface{Type: "patch", Ofport: ptr.To(8)}))
	require.NoError(t, f.bridge.SetNetworkOfPatchPort(red.GetNetworkName()))
	require.NoError(t, f.ofm.updateBridgeFlowCache(nil, nil))

	npw := f.serviceWatcher()
	npw.nodeIPManager = &addressManager{cidrs: sets.New("172.28.0.3/24")}
	npw.gatewayIPv4, npw.gatewayIPv6 = "172.28.0.3", "fd28::3"
	fexec := ovntest.NewFakeExec()
	require.NoError(t, util.SetExec(fexec))
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl show br-uplink",
		Output: " LOCAL(br-uplink): addr:00:00:00:00:00:01\n 3(blue): addr:00:00:00:00:00:03\n 8(red): addr:00:00:00:00:00:08\n"})
	other := patchRecoveryService("other", 30081)
	other.Spec.ExternalIPs = []string{"192.0.2.1"}
	require.NoError(t, npw.updateServiceFlowCache(other, red, true, false, nil))
	require.True(t, fexec.CalledMatchesExpected(), fexec.ErrorDesc())
	svc := patchRecoveryService("host", 30082)
	svc.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal
	lbe := util.PortToLBEndpoints{util.GetServicePortKey(corev1.ProtocolTCP, ""): {
		{Port: 8080, V4IPs: []string{"172.28.0.3"}}, {Port: 9090, V4IPs: []string{"172.28.0.3"}},
	}}
	require.NoError(t, npw.updateServiceFlowCache(svc, red, true, true, lbe))
	const key = "NodePort_host_web_tcp_30082"
	groups := f.bridge.getGroupsByKey(key)
	require.NotEmpty(t, groups)

	var written string
	observeFlowWrites(t, func(b, flows string) error {
		if b == "br-uplink" {
			written = flows
		}
		return nil
	})
	require.NoError(t, f.bridge.syncFlows())
	require.Contains(t, written, "arp_tpa=192.0.2.1, actions=output:LOCAL,3")
	require.Contains(t, written, "tp_dst=30081, actions=output:8")
	require.Contains(t, written, "tp_dst=30082, actions=group:")
	f.changePort(t, f.patchName, ptr.To(10))
	written = ""
	f.resyncErr = errors.New("enqueue failed")
	require.ErrorIs(t, f.ofm.reconcileFlows(portEventSync), f.resyncErr)
	require.Contains(t, written, "output:10")
	require.Equal(t, "8", f.bridge.GetNetworkConfig(red.GetNetworkName()).OfPortPatch)
	require.Contains(t, written, "arp_tpa=192.0.2.1, actions=output:LOCAL\n")
	require.Contains(t, written, "tp_dst=30081, actions=output:8")
	require.Contains(t, written, "tp_dst=30082, actions=group:")
	require.Equal(t, groups, f.bridge.getGroupsByKey(key))
	require.Equal(t, 1, f.resyncs["br-uplink"])
}

func TestUplinkRefreshReplaysSuccessfulBridges(t *testing.T) {
	g := gomega.NewWithT(t)
	f := newUplinkRefreshFixture(t)
	otherIPs := ovntest.MustParseIPNets("172.29.0.3/24", "fd29::3/64")
	other, otherNet, otherPatch := f.addBridge(t, "br-other", "red", "eth2", otherIPs)
	g.Expect(f.ofm.updateBridgeFlowCache(nil, nil)).To(gomega.Succeed(), "initialize both uplinks")
	f.changePort(t, f.patchName, ptr.To(8))
	f.changePort(t, otherPatch, ptr.To(9))
	// Losing one family's address prevents this bridge's flows from rebuilding.
	ipv6 := otherIPs[1]
	otherIPs[1] = otherIPs[0]
	err := f.ofm.reconcileFlows(periodicSync)
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("unable to determine IPv6 physical IP")), "report failed bridge rebuild")

	g.Expect(f.resyncs["br-uplink"]).To(gomega.Equal(1), "replay the healthy bridge without waiting for the other")
	g.Expect(f.resyncs["br-other"]).To(gomega.BeZero(), "do not replay a bridge with failed static flows")
	g.Expect(other.getFlowsByKey("DEFAULT")).To(gomega.Equal([]string{"table=0,priority=0,actions=drop"}), "fail closed")
	g.Expect(other.getFlowsByKey("NORMAL")).To(gomega.BeEmpty(), "remove forwarding fallback")

	udng := &UserDefinedNetworkGateway{NetInfo: otherNet, gateway: &gateway{openflowManager: f.ofm}, openflowBridgeName: "br-other"}
	require.NoError(t, f.ofm.updateBridgeFlowCache(nil, nil))
	require.ErrorContains(t, udng.syncUplinkBridgeFlows(), "awaiting port or flow recovery")

	// A Service retry can race with the next static flow rebuild.
	npw := f.serviceWatcher()
	svc := patchRecoveryService("tenant", 30080)
	require.ErrorContains(t, npw.updateServiceFlowCache(svc, otherNet, true, false, nil), "waiting for Uplink bridge")
	require.Empty(t, other.getFlowsByKey("NodePort_tenant_web_tcp_30080"))
	const localnet = "patch-localnet_ovn_localnet_port-to-br-int"
	require.NoError(t, ops.CreateOrUpdateOVSPort(f.ofm.ovsClient, "breth0", localnet,
		&vswitchd.Port{ExternalIDs: map[string]string{"ovn-localnet-port": "localnet_ovn_localnet_port"}},
		&vswitchd.Interface{Type: "patch", Ofport: ptr.To(15)}))

	err = f.ofm.reconcileFlows(periodicSync)
	g.Expect(err).To(gomega.HaveOccurred(), "retry failed bridge generation")
	require.Contains(t, strings.Join(f.ofm.getFlowsByKey("DEFAULT"), "\n"), "priority=102", "refresh localnet flows on the healthy bridge")
	g.Expect(f.resyncs["br-uplink"]).To(gomega.Equal(1), "do not replay unchanged healthy bridges")
	otherIPs[1] = ipv6
	err = f.ofm.reconcileFlows(periodicSync)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "recover the other bridge")
	require.NoError(t, udng.syncUplinkBridgeFlows())
	g.Expect(f.resyncs["br-other"]).To(gomega.Equal(1), "replay after the failed bridge recovers")
	require.NoError(t, npw.updateServiceFlowCache(svc, otherNet, true, false, nil))
	require.Contains(t, strings.Join(other.getFlowsByKey("NodePort_tenant_web_tcp_30080"), "\n"), "output:9")
	g.Expect(f.resyncs["br-uplink"]).To(gomega.Equal(1), "keep replay scoped to the recovered bridge")
	g.Expect(strings.Join(other.getFlowsByKey("DEFAULT"), "\n")).To(gomega.ContainSubstring("in_port=9,"), "use recovered patch port")
}

func patchRecoveryService(namespace string, port int32) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "web"},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeNodePort, ClusterIP: "10.96.0.12", Ports: []corev1.ServicePort{{Protocol: corev1.ProtocolTCP, Port: 80, NodePort: port}}},
	}
}

func TestUplinkRefreshReplaysDespiteDefaultBridgeFailure(t *testing.T) {
	f := newUplinkRefreshFixture(t)
	f.changePort(t, "defaultpatch", ptr.To(-1))
	f.changePort(t, f.patchName, ptr.To(8))
	var installed string
	observeFlowWrites(t, func(bridge, flows string) error {
		require.Equal(t, "br-uplink", bridge)
		installed = flows
		return nil
	})
	replayed := false
	f.ofm.resyncServices = func(*bridgeconfig.BridgeConfiguration) error {
		require.Contains(t, installed, "output:8", "install before replay can block")
		require.NotContains(t, installed, "output:3")
		replayed = true
		return nil
	}
	require.ErrorContains(t, f.ofm.reconcileFlows(periodicSync), "interface defaultpatch has no valid ofport")
	require.True(t, replayed)
}

func TestUplinkRetryAfterFlowInstallError(t *testing.T) {
	f := newUplinkRefreshFixture(t)
	f.changePort(t, f.patchName, ptr.To(8))
	fail := true
	observeFlowWrites(t, func(bridge, flows string) error {
		if bridge == "br-uplink" {
			require.Contains(t, flows, "output:8")
		}
		if bridge == "br-uplink" && fail {
			return errors.New("replace-flows failed")
		}
		return nil
	})
	require.NoError(t, f.ofm.reconcileFlows(requestedSync))
	require.Zero(t, f.resyncs["br-uplink"])
	fail = false
	require.NoError(t, f.ofm.reconcileFlows(requestedSync))
	require.Equal(t, 1, f.resyncs["br-uplink"])
}

func TestUplinkRefreshPreservesUnchangedFlows(t *testing.T) {
	g := gomega.NewWithT(t)
	f := newUplinkRefreshFixture(t)
	f.bridge.updateFlowCacheEntry("current-service", []string{"actions=output:3"})
	f.bridge.updateGroupCacheEntry("current-service", []string{"group_id=100,type=select,bucket=actions=output:3"})
	before := f.bridge.flows()
	// An unnecessary rebuild would fail on these addresses.
	f.ips[1] = f.ips[0]
	changed, err := f.ofm.refreshBridgeFlowCache(false)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "do not rebuild unchanged ports")
	g.Expect(changed).To(gomega.BeFalse(), "unchanged ports need no flow sync")
	g.Expect(f.bridge.flows()).To(gomega.ConsistOf(before), "preserve static and Service flows")
	g.Expect(f.bridge.getGroupsByKey("current-service")).To(gomega.HaveLen(1), "preserve Service groups")
	g.Expect(f.resyncs).To(gomega.BeEmpty(), "unchanged ports need no Service replay")
}

type flowSyncObserver struct {
	*fakeexec.FakeExec
	onWrite func(bridge, flows string) error
}

func observeFlowWrites(t *testing.T, onWrite func(bridge, flows string) error) {
	t.Helper()
	require.NoError(t, util.SetExec(&flowSyncObserver{
		FakeExec: &fakeexec.FakeExec{DisableScripts: true, LookPathFunc: func(s string) (string, error) { return s, nil }},
		onWrite:  onWrite,
	}))
}

func (e *flowSyncObserver) Command(cmd string, args ...string) exec.Cmd {
	if len(args) != 6 || args[3] != "replace-flows" {
		return e.FakeExec.Command(cmd, args...)
	}
	fc := &fakeexec.FakeCmd{}
	fc.RunScript = []fakeexec.FakeAction{func() ([]byte, []byte, error) {
		data, err := io.ReadAll(fc.Stdin)
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, e.onWrite(args[4], string(data))
	}}
	return fakeexec.InitFakeCmd(fc, cmd, args...)
}

func TestUplinkRefreshInstallsSafeFlowsOnError(t *testing.T) {
	for _, trigger := range []string{"periodic", "port event"} {
		t.Run(trigger, func(t *testing.T) {
			g := gomega.NewWithT(t)
			f := newUplinkRefreshFixture(t)
			f.changePort(t, f.patchName, ptr.To(8))
			f.ips[1] = f.ips[0]
			var safeSyncs atomic.Int32
			observeFlowWrites(t, func(bridge, flows string) error {
				if bridge == "br-uplink" && strings.Contains(flows, "table=0,priority=0,actions=drop") && !strings.Contains(flows, "output:") && !strings.Contains(flows, "NORMAL") {
					safeSyncs.Add(1)
				}
				return nil
			})
			stop := make(chan struct{})
			var wg sync.WaitGroup
			f.ofm.Run(stop, &wg)
			t.Cleanup(func() { close(stop); wg.Wait() })
			timeout := 20 * time.Second
			if trigger == "port event" {
				timeout = 3 * time.Second
				f.ofm.notifyLocalnetPortChange()
			}
			g.Eventually(safeSyncs.Load, timeout, 20*time.Millisecond).
				Should(gomega.BeNumerically(">", 0), "install drop-only flows without another flow request")
		})
	}
}

func TestUplinkFlowRequestsDoNotPostponePeriodicRefresh(t *testing.T) {
	g := gomega.NewWithT(t)
	f := newUplinkRefreshFixture(t)
	g.Expect(util.SetExec(&fakeexec.FakeExec{
		DisableScripts: true,
		LookPathFunc:   func(s string) (string, error) { return s, nil },
	})).To(gomega.Succeed(), "ignore flow installation commands")
	f.changePort(t, f.patchName, nil)
	_, err := f.ofm.refreshBridgeFlowCache(false)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "retire unassigned port")
	var resyncs atomic.Int32
	f.ofm.resyncServices = func(*bridgeconfig.BridgeConfiguration) error {
		resyncs.Add(1)
		f.ofm.requestFlowSync()
		return nil
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	f.ofm.Run(stop, &wg)
	t.Cleanup(func() { close(stop); wg.Wait() })
	f.changePort(t, f.patchName, ptr.To(11))
	f.ofm.requestFlowSync()
	g.Eventually(func() string {
		active := f.bridge.GetActiveNetworkBridgeConfigCopy(f.netInfo.GetNetworkName())
		if active == nil {
			return ""
		}
		return active.OfPortPatch
	}, 3*time.Second, 10*time.Millisecond).Should(gomega.Equal("11"), "recover through requested sync")
	g.Eventually(resyncs.Load, 3*time.Second, 10*time.Millisecond).Should(gomega.Equal(int32(1)), "replay recovered Services")

	const localnetPort = "patch-localnet_ovn_localnet_port-to-br-int"
	g.Expect(ops.CreateOrUpdateOVSPort(f.ofm.ovsClient, "breth0", localnetPort,
		&vswitchd.Port{ExternalIDs: map[string]string{"ovn-localnet-port": "localnet_ovn_localnet_port"}},
		&vswitchd.Interface{Type: "patch", Ofport: ptr.To(12)})).To(gomega.Succeed(), "create localnet port without a notification")
	g.Consistently(func() bool {
		f.ofm.requestFlowSync()
		return strings.Contains(strings.Join(f.ofm.getFlowsByKey("DEFAULT"), "\n"), "priority=102")
	}, 500*time.Millisecond, 50*time.Millisecond).Should(gomega.BeFalse(), "requests alone do not re-render unrelated static flows")
	g.Eventually(func() bool {
		f.ofm.requestFlowSync()
		return strings.Contains(strings.Join(f.ofm.getFlowsByKey("DEFAULT"), "\n"), "priority=102")
	}, 20*time.Second, 100*time.Millisecond).Should(gomega.BeTrue(), "flow requests must not postpone periodic refresh")
	g.Expect(resyncs.Load()).To(gomega.Equal(int32(1)), "unchanged ports must not create a replay loop")
}

func TestOpenFlowManagerLocalnetPortEvents(t *testing.T) {
	ofm := &openflowManager{
		defaultBridge:    newOpenflowBridge(bridgeconfig.TestDefaultBridgeConfig()),
		uplinkBridges:    map[string]*openflowBridge{},
		localnetPortChan: make(chan struct{}, 1),
	}

	assertNotified := func(want bool) {
		t.Helper()
		select {
		case <-ofm.localnetPortChan:
			if !want {
				t.Fatal("unexpected localnet port notification")
			}
		default:
			if want {
				t.Fatal("expected localnet port notification")
			}
		}
	}

	before := &vswitchd.Interface{Name: "patch-breth0_blue_node-to-br-int", Type: "patch", Ofport: ptr.To(-1)}
	after := *before
	after.Ofport = ptr.To(12)
	ofm.handleLocalnetPortEvent(vswitchd.InterfaceTable, before, &after)
	assertNotified(true)
	after.Statistics = map[string]int{"rx_packets": 1}
	ofm.handleLocalnetPortEvent(vswitchd.InterfaceTable, &after, &after)
	assertNotified(false)
	after.Name = "patch-other_blue_node-to-br-int"
	ofm.handleLocalnetPortEvent(vswitchd.InterfaceTable, nil, &after)
	assertNotified(false)

	gatewayPort := &vswitchd.Port{
		ExternalIDs: map[string]string{"ovn-localnet-port": "breth0_node"},
	}
	ofm.handleLocalnetPortEvent(vswitchd.PortTable, nil, gatewayPort)
	assertNotified(false)

	localnetPort := &vswitchd.Port{
		ExternalIDs: map[string]string{"ovn-localnet-port": "blue_ovn_localnet_port"},
	}
	ofm.handleLocalnetPortEvent(vswitchd.PortTable, nil, localnetPort)
	assertNotified(true)

	// Updates that don't change whether the row is a localnet topology port
	// must not trigger flow regeneration, for example statistics updates.
	ofm.handleLocalnetPortEvent(vswitchd.PortTable, localnetPort, &vswitchd.Port{
		ExternalIDs: map[string]string{"ovn-localnet-port": "blue_ovn_localnet_port"},
		Statistics:  map[string]int{"rx_packets": 1},
	})
	assertNotified(false)

	ofm.handleLocalnetPortEvent(vswitchd.BridgeTable,
		&vswitchd.Bridge{Name: "br-int", Ports: []string{"port-1"}},
		&vswitchd.Bridge{Name: "br-int", Ports: []string{"port-1", "port-2"}})
	assertNotified(false)

	ofm.handleLocalnetPortEvent(vswitchd.BridgeTable,
		&vswitchd.Bridge{Name: "breth0", Ports: []string{"port-1"}},
		&vswitchd.Bridge{Name: "breth0", Ports: []string{"port-1"}})
	assertNotified(false)

	ofm.handleLocalnetPortEvent(vswitchd.BridgeTable,
		&vswitchd.Bridge{Name: "breth0", Ports: []string{"port-1"}},
		&vswitchd.Bridge{Name: "breth0", Ports: []string{"port-1", "localnet-port"}})
	assertNotified(true)
}

func TestOpenFlowManagerLocalnetPortFlowLifecycle(t *testing.T) {
	if err := config.PrepareTestConfig(); err != nil {
		t.Fatalf("failed to prepare test config: %v", err)
	}
	t.Cleanup(func() {
		_ = config.PrepareTestConfig()
	})
	config.IPv4Mode = true
	config.IPv6Mode = false
	config.Gateway.Mode = config.GatewayModeShared

	const (
		bridgeName       = "breth0"
		bridgeUUID       = "breth0-uuid"
		localnetPortName = "patch-blue_ovn_localnet_port-to-br-int"
		localnetPortUUID = "localnet-port-uuid"
	)
	ovsClient, ovsCleanup, err := libovsdbtest.NewOVSTestHarness(libovsdbtest.TestSetup{
		OVSData: []libovsdbtest.TestData{
			&vswitchd.OpenvSwitch{UUID: "root-ovs", Bridges: []string{bridgeUUID}},
			&vswitchd.Bridge{UUID: bridgeUUID, Name: bridgeName},
		},
	})
	if err != nil {
		t.Fatalf("failed to create OVS test harness: %v", err)
	}
	t.Cleanup(ovsCleanup.Cleanup)

	_, bridgeIPNet, err := net.ParseCIDR("10.1.253.253/16")
	if err != nil {
		t.Fatalf("failed to parse bridge IP: %v", err)
	}
	bridgeIPNet.IP = net.ParseIP("10.1.253.253")
	bridgeMAC, err := net.ParseMAC("48:b0:2d:00:00:04")
	if err != nil {
		t.Fatalf("failed to parse bridge MAC: %v", err)
	}
	bridge := bridgeconfig.TestDefaultBridgeConfigWithOVSClient(
		ovsClient, []*net.IPNet{bridgeIPNet}, bridgeMAC)
	ofManager, err := newGatewayOpenFlowManager(bridge, nil, ovsClient)
	if err != nil {
		t.Fatalf("failed to create OpenFlow manager: %v", err)
	}

	_, hostSubnet, err := net.ParseCIDR("10.1.0.0/16")
	if err != nil {
		t.Fatalf("failed to parse host subnet: %v", err)
	}
	if err := ofManager.updateBridgeFlowCache(nil, []*net.IPNet{hostSubnet}); err != nil {
		t.Fatalf("failed to initialize bridge flow cache: %v", err)
	}

	countPriority102Flows := func() int {
		count := 0
		for _, flow := range ofManager.getFlowsByKey("DEFAULT") {
			if strings.Contains(flow, "priority=102") {
				count++
			}
		}
		return count
	}
	if count := countPriority102Flows(); count != 0 {
		t.Fatalf("expected no priority-102 flows before adding a localnet port, got %d", count)
	}

	fexec := ovntest.NewFakeExec()
	fexec.AddRepeatedFakeCmd(&ovntest.ExpectedCmd{
		Cmd: "ovs-ofctl -O OpenFlow13 --bundle replace-flows breth0 -",
	}, 3)
	if err := util.SetExec(fexec); err != nil {
		t.Fatalf("failed to set fake exec: %v", err)
	}
	t.Cleanup(util.ResetRunner)

	stopChan := make(chan struct{})
	var doneWg sync.WaitGroup
	ofManager.Run(stopChan, &doneWg)
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			close(stopChan)
			doneWg.Wait()
		}
	})

	localnetInterface := &vswitchd.Interface{
		UUID: "localnet-interface-uuid",
		Name: localnetPortName,
		Type: "patch",
	}
	interfaceOps, err := ovsClient.Create(localnetInterface)
	if err != nil {
		t.Fatalf("failed to create localnet interface operations: %v", err)
	}
	localnetPort := &vswitchd.Port{
		UUID:        localnetPortUUID,
		Name:        localnetPortName,
		Interfaces:  []string{localnetInterface.UUID},
		ExternalIDs: map[string]string{"ovn-localnet-port": "blue_ovn_localnet_port"},
	}
	portOps, err := ovsClient.Create(localnetPort)
	if err != nil {
		t.Fatalf("failed to create localnet port operations: %v", err)
	}
	ovsBridge := &vswitchd.Bridge{Name: bridgeName}
	if err := ovsClient.Get(context.Background(), ovsBridge); err != nil {
		t.Fatalf("failed to get gateway bridge: %v", err)
	}
	bridgeOps, err := ovsClient.Where(ovsBridge).Mutate(ovsBridge, model.Mutation{
		Field:   &ovsBridge.Ports,
		Mutator: ovsdb.MutateOperationInsert,
		Value:   []string{localnetPort.UUID},
	})
	if err != nil {
		t.Fatalf("failed to create bridge mutation operations: %v", err)
	}
	ovsOperations := append(interfaceOps, portOps...)
	ovsOperations = append(ovsOperations, bridgeOps...)
	if _, err := ops.TransactAndCheck(ovsClient, ovsOperations); err != nil {
		t.Fatalf("failed to add localnet port to gateway bridge: %v", err)
	}

	waitForCondition := func(description string, condition func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if condition() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", description)
	}
	waitForCondition("localnet flows to be installed", func() bool {
		return countPriority102Flows() == 2 && fexec.CalledMatchesExpectedAtLeastN(1)
	})

	if err := ops.DeletePortWithInterfaces(ovsClient, bridgeName, localnetPortName); err != nil {
		t.Fatalf("failed to remove localnet port from gateway bridge: %v", err)
	}
	waitForCondition("localnet flows to be removed", func() bool {
		return countPriority102Flows() == 0 && fexec.CalledMatchesExpectedAtLeastN(2)
	})

	close(stopChan)
	doneWg.Wait()
	stopped = true
	if !fexec.CalledMatchesExpected() {
		t.Fatal(fexec.ErrorDesc())
	}
}

func TestStringListsEqual(t *testing.T) {
	tests := []struct {
		name string
		a    []string
		b    []string
		want bool
	}{
		{name: "same order", a: []string{"flow-a", "flow-b"}, b: []string{"flow-a", "flow-b"}, want: true},
		{name: "different order", a: []string{"flow-a", "flow-b"}, b: []string{"flow-b", "flow-a"}, want: true},
		{name: "different flow", a: []string{"flow-a", "flow-b"}, b: []string{"flow-a", "flow-c"}, want: false},
		{name: "different duplicate count", a: []string{"flow-a", "flow-a"}, b: []string{"flow-a", "flow-b"}, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := stringListsEqual(test.a, test.b); got != test.want {
				t.Fatalf("stringListsEqual() = %t, want %t", got, test.want)
			}
		})
	}
}

// newUplinkBridgeOVSClient returns an OVSDB client whose database holds the
// given bridges, each with a single physical port of the given ofport.
func newUplinkBridgeOVSClient(t *testing.T, bridgePhysPorts map[string]struct {
	physIntf string
	ofport   int
}) libovsdbclient.Client {
	t.Helper()
	root := &vswitchd.OpenvSwitch{UUID: "root-ovs"}
	data := []libovsdbtest.TestData{root}
	for bridgeName, phys := range bridgePhysPorts {
		root.Bridges = append(root.Bridges, bridgeName+"-uuid")
		data = append(data,
			&vswitchd.Bridge{UUID: bridgeName + "-uuid", Name: bridgeName, Ports: []string{phys.physIntf + "-port-uuid"}},
			&vswitchd.Port{UUID: phys.physIntf + "-port-uuid", Name: phys.physIntf, Interfaces: []string{phys.physIntf + "-iface-uuid"}},
			&vswitchd.Interface{UUID: phys.physIntf + "-iface-uuid", Name: phys.physIntf, Type: "system", Ofport: ptr.To(phys.ofport)},
		)
	}
	ovsClient, cleanup, err := libovsdbtest.NewOVSTestHarness(libovsdbtest.TestSetup{OVSData: data})
	if err != nil {
		t.Fatalf("failed to create OVS test harness: %v", err)
	}
	t.Cleanup(cleanup.Cleanup)
	return ovsClient
}

// The last network of an Uplink bridge is torn down after the admin deleted
// the bridge: the flow cleanup cannot run, but there is nothing left to clean
// up and the bridge must be deregistered so the port check stops tracking it.
func TestOpenFlowManagerDropsVanishedUplinkBridgeOnCleanup(t *testing.T) {
	fexec := ovntest.NewFakeExec()
	if err := util.SetExec(fexec); err != nil {
		t.Fatalf("failed to set fake exec: %v", err)
	}
	t.Cleanup(util.ResetRunner)
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{
		Cmd: "ovs-ofctl -O OpenFlow13 --bundle replace-flows uup1 -",
		Err: errors.New("ovs-ofctl: uup1 is not a bridge or a socket"),
	})

	bridge := newOpenflowBridge(bridgeconfig.TestUplinkBridgeConfig("uup1", "eth2", "1"))
	if err := bridge.AddNetworkConfig(&util.DefaultNetInfo{}, nil, nil, 0, 0, nil, nil); err != nil {
		t.Fatalf("failed to add network config: %v", err)
	}
	ofm := &openflowManager{
		defaultBridge: newOpenflowBridge(bridgeconfig.TestDefaultBridgeConfig()),
		uplinkBridges: map[string]*openflowBridge{"uup1": bridge},
		ovsClient: newUplinkBridgeOVSClient(t, map[string]struct {
			physIntf string
			ofport   int
		}{}),
	}

	if err := ofm.delNetwork(&util.DefaultNetInfo{}, "uup1"); err != nil {
		t.Fatalf("expected cleanup of a vanished uplink bridge to succeed, got %v", err)
	}
	if _, found := ofm.getUplinkBridge("uup1"); found {
		t.Fatal("expected vanished uplink bridge to be deregistered")
	}
	if !fexec.CalledMatchesExpected() {
		t.Fatal("expected cleanup to attempt a flow replacement first")
	}
}

// A flow cleanup failure on a bridge that still exists is a real error: the
// bridge stays registered so the next cleanup attempt can retry it.
func TestOpenFlowManagerKeepsExistingUplinkBridgeOnCleanupFailure(t *testing.T) {
	fexec := ovntest.NewFakeExec()
	if err := util.SetExec(fexec); err != nil {
		t.Fatalf("failed to set fake exec: %v", err)
	}
	t.Cleanup(util.ResetRunner)
	expectedErr := errors.New("ovs-vswitchd not responding")
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{
		Cmd: "ovs-ofctl -O OpenFlow13 --bundle replace-flows uup1 -",
		Err: expectedErr,
	})

	bridge := newOpenflowBridge(bridgeconfig.TestUplinkBridgeConfig("uup1", "eth2", "1"))
	if err := bridge.AddNetworkConfig(&util.DefaultNetInfo{}, nil, nil, 0, 0, nil, nil); err != nil {
		t.Fatalf("failed to add network config: %v", err)
	}
	ofm := &openflowManager{
		defaultBridge: newOpenflowBridge(bridgeconfig.TestDefaultBridgeConfig()),
		uplinkBridges: map[string]*openflowBridge{"uup1": bridge},
		ovsClient: newUplinkBridgeOVSClient(t, map[string]struct {
			physIntf string
			ofport   int
		}{"uup1": {physIntf: "eth2", ofport: 1}}),
	}

	err := ofm.delNetwork(&util.DefaultNetInfo{}, "uup1")
	if !errors.Is(err, expectedErr) {
		t.Fatalf("expected flow replacement error, got %v", err)
	}
	if _, found := ofm.getUplinkBridge("uup1"); !found {
		t.Fatal("expected existing uplink bridge to stay registered after a cleanup failure")
	}
}

// An Uplink bridge the admin deleted skips its port check and every flow sync
// instead of exiting the process on its vanished ports, like a bridge whose
// check failed; it stays registered until its last network's cleanup.
func TestOpenFlowManagerPortCheckSkipsDeletedUplinkBridge(t *testing.T) {
	if err := config.PrepareTestConfig(); err != nil {
		t.Fatalf("failed to prepare test config: %v", err)
	}
	fexec := ovntest.NewLooseCompareFakeExec()
	if err := util.SetExec(fexec); err != nil {
		t.Fatalf("failed to set fake exec: %v", err)
	}
	t.Cleanup(util.ResetRunner)

	type physPort = struct {
		physIntf string
		ofport   int
	}
	ofm := &openflowManager{
		defaultBridge: newOpenflowBridge(bridgeconfig.TestDefaultBridgeConfig()),
		uplinkBridges: map[string]*openflowBridge{
			"uup1": newOpenflowBridge(bridgeconfig.TestUplinkBridgeConfig("uup1", "eth2", "1")),
			// uup2's physical port lost its netdevice: OVS reports ofport -1.
			"uup2": newOpenflowBridge(bridgeconfig.TestUplinkBridgeConfig("uup2", "eth3", "1")),
			// uup3 was deleted.
			"uup3": newOpenflowBridge(bridgeconfig.TestUplinkBridgeConfig("uup3", "eth4", "1")),
		},
		ovsClient: newUplinkBridgeOVSClient(t, map[string]physPort{
			"uup1": {physIntf: "eth2", ofport: 1},
			"uup2": {physIntf: "eth3", ofport: -1},
		}),
	}

	if _, err := ofm.refreshBridgeFlowCache(false); err != nil {
		t.Fatalf("failed to refresh uplink bridges: %v", err)
	}
	if _, found := ofm.getUplinkBridge("uup3"); !found {
		t.Fatal("expected the deleted bridge to stay registered until its network cleanup")
	}
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl -O OpenFlow13 --bundle replace-flows breth0 -"})
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl -O OpenFlow13 --bundle replace-flows uup1 -"})
	ofm.syncFlows()
	for _, bridgeName := range []string{"uup2", "uup3"} {
		if found, err := ofm.syncUplinkBridgeFlows(bridgeName); found || err != nil {
			t.Fatalf("expected the gateway sync of %s to be skipped and reported as not found, got found=%v err=%v",
				bridgeName, found, err)
		}
	}
	if !fexec.CalledMatchesExpected() {
		t.Fatalf("expected both syncs to skip the failed bridges: %s", fexec.ErrorDesc())
	}

	// The deleted bridge is back with the same ports: the next check clears it.
	ofm.ovsClient = newUplinkBridgeOVSClient(t, map[string]physPort{
		"uup1": {physIntf: "eth2", ofport: 1},
		"uup3": {physIntf: "eth4", ofport: 1},
	})
	if _, err := ofm.refreshBridgeFlowCache(false); err != nil {
		t.Fatalf("failed to refresh uplink bridges: %v", err)
	}
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl -O OpenFlow13 --bundle replace-flows uup3 -"})
	if found, err := ofm.syncUplinkBridgeFlows("uup3"); !found || err != nil {
		t.Fatalf("expected the gateway sync of the recreated bridge to succeed, got found=%v err=%v", found, err)
	}
	if !fexec.CalledMatchesExpected() {
		t.Fatalf("expected the recreated bridge flows to be replaced: %s", fexec.ErrorDesc())
	}
}

func TestOpenFlowManagerDeletesGroupCacheWithFlowCache(t *testing.T) {
	ofm := &openflowManager{
		defaultBridge: newOpenflowBridge(bridgeconfig.TestDefaultBridgeConfig()),
		uplinkBridges: map[string]*openflowBridge{},
	}
	key := "NodePort_namespace1_service1_tcp_31111"

	ofm.updateFlowCacheEntry(key, []string{"cookie=0x123, priority=110, actions=group:100"})
	ofm.updateGroupCacheEntry(key, []string{"group_id=100,type=select,bucket=actions=output:LOCAL"})

	ofm.deleteFlowsByKey(key)

	if flows := ofm.getFlowsByKey(key); flows != nil {
		t.Fatalf("expected flow cache entry to be deleted, got %#v", flows)
	}
	if groups := ofm.getGroupsByKey(key); groups != nil {
		t.Fatalf("expected group cache entry to be deleted, got %#v", groups)
	}
}

func TestOpenFlowManagerCleansUnusedUplinkBridgeFlows(t *testing.T) {
	fexec := ovntest.NewFakeExec()
	if err := util.SetExec(fexec); err != nil {
		t.Fatalf("failed to set fake exec: %v", err)
	}
	t.Cleanup(util.ResetRunner)
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{
		Cmd: "ovs-ofctl -O OpenFlow13 --bundle replace-flows breth0 -",
	})
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{
		Cmd: "ovs-ofctl -O OpenFlow13 del-groups breth0 group_id=100",
	})

	bridge := newOpenflowBridge(bridgeconfig.TestDefaultBridgeConfig())
	bridge.updateFlowCacheEntry("stale", []string{"table=0,priority=100,actions=drop"})
	bridge.updateGroupCacheEntry("stale", []string{"group_id=100,type=select,bucket=actions=drop"})
	bridge.installedGroups = map[string]struct{}{"100": {}}
	ofm := &openflowManager{
		defaultBridge: newOpenflowBridge(bridgeconfig.TestDefaultBridgeConfig()),
		uplinkBridges: map[string]*openflowBridge{
			"breth0": bridge,
		},
	}

	if err := ofm.delNetwork(&util.DefaultNetInfo{}, "breth0"); err != nil {
		t.Fatalf("failed to delete network from uplink bridge: %v", err)
	}

	if len(ofm.uplinkBridges) != 0 {
		t.Fatalf("expected unused uplink bridge to be removed, got %d entries", len(ofm.uplinkBridges))
	}
	if flows := bridge.getFlowsByKey("NORMAL"); len(flows) != 1 {
		t.Fatalf("expected NORMAL flow to remain, got %#v", flows)
	}
	if flows := bridge.getFlowsByKey("stale"); flows != nil {
		t.Fatalf("expected stale flow cache entry to be deleted, got %#v", flows)
	}
	if groups := bridge.getGroupsByKey("stale"); groups != nil {
		t.Fatalf("expected stale group cache entry to be deleted, got %#v", groups)
	}
	if len(bridge.installedGroups) != 0 {
		t.Fatalf("expected stale installed groups to be deleted, got %#v", bridge.installedGroups)
	}
	if bridge.GetNetConfigLen() != 0 {
		t.Fatalf("expected %s network config to be removed", types.DefaultNetworkName)
	}
	if !fexec.CalledMatchesExpected() {
		t.Fatalf("expected cleanup to replace flows on the unused uplink bridge")
	}
}

func TestOpenFlowManagerSyncsUplinkBridgeFlows(t *testing.T) {
	if err := config.PrepareTestConfig(); err != nil {
		t.Fatalf("failed to prepare test config: %v", err)
	}
	fexec := ovntest.NewFakeExec()
	if err := util.SetExec(fexec); err != nil {
		t.Fatalf("failed to set fake exec: %v", err)
	}
	t.Cleanup(util.ResetRunner)
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{
		Cmd: "ovs-ofctl -O OpenFlow13 --bundle replace-flows breth0 -",
	})

	ofBridge := newOpenflowBridge(bridgeconfig.TestDefaultBridgeConfig())
	ofBridge.updateFlowCacheEntry("NORMAL", []string{"table=0,priority=0,actions=NORMAL"})
	ofm := &openflowManager{
		defaultBridge: newOpenflowBridge(bridgeconfig.TestDefaultBridgeConfig()),
		uplinkBridges: map[string]*openflowBridge{
			"breth0": ofBridge,
		},
	}

	found, err := ofm.syncUplinkBridgeFlows("breth0")
	if err != nil {
		t.Fatalf("failed to sync uplink bridge flows: %v", err)
	}
	if !found {
		t.Fatal("expected uplink bridge to be found")
	}
	if !fexec.CalledMatchesExpected() {
		t.Fatal("expected uplink bridge flows to be replaced")
	}

	expectedErr := errors.New("failed to replace flows")
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{
		Cmd: "ovs-ofctl -O OpenFlow13 --bundle replace-flows breth0 -",
		Err: expectedErr,
	})
	found, err = ofm.syncUplinkBridgeFlows("breth0")
	if !found {
		t.Fatal("expected uplink bridge to be found when flow sync fails")
	}
	if !errors.Is(err, expectedErr) {
		t.Fatalf("expected flow replacement error, got %v", err)
	}

	found, err = ofm.syncUplinkBridgeFlows("missing")
	if err != nil {
		t.Fatalf("unexpected error for missing uplink bridge: %v", err)
	}
	if found {
		t.Fatal("expected missing uplink bridge not to be found")
	}
}

func TestOpenFlowManagerDefaultTargetUsesDefaultBridgeSet(t *testing.T) {
	defaultBridge := bridgeconfig.TestDefaultBridgeConfig()
	externalGatewayBridge := bridgeconfig.TestDefaultBridgeConfig()
	defaultBridge.DelNetworkConfig(&util.DefaultNetInfo{})
	externalGatewayBridge.DelNetworkConfig(&util.DefaultNetInfo{})
	ofm := &openflowManager{
		defaultBridge:         newOpenflowBridge(defaultBridge),
		externalGatewayBridge: newOpenflowBridge(externalGatewayBridge),
		uplinkBridges:         map[string]*openflowBridge{},
	}

	if err := ofm.addNetwork(defaultOpenFlowBridgeSetName, nil, &util.DefaultNetInfo{}, nil, nil, 0, 0, nil, nil); err != nil {
		t.Fatalf("failed to add network to default bridge set: %v", err)
	}

	if netConfig := ofm.defaultBridge.GetNetworkConfig(types.DefaultNetworkName); netConfig == nil {
		t.Fatalf("expected default bridge network config to be added")
	}
	if netConfig := ofm.externalGatewayBridge.GetNetworkConfig(types.DefaultNetworkName); netConfig == nil {
		t.Fatalf("expected external gateway bridge network config to be added")
	}
	if len(ofm.uplinkBridges) != 0 {
		t.Fatalf("expected default bridge target to avoid uplink bridge cache, got %d entries", len(ofm.uplinkBridges))
	}

	if err := ofm.delNetwork(&util.DefaultNetInfo{}, defaultOpenFlowBridgeSetName); err != nil {
		t.Fatalf("failed to delete network from default bridge set: %v", err)
	}
	if netConfig := ofm.defaultBridge.GetNetworkConfig(types.DefaultNetworkName); netConfig != nil {
		t.Fatalf("expected default bridge network config to be removed")
	}
	if netConfig := ofm.externalGatewayBridge.GetNetworkConfig(types.DefaultNetworkName); netConfig != nil {
		t.Fatalf("expected external gateway bridge network config to be removed")
	}
}

func TestOpenFlowManagerDefaultNetOVSBridgeFinder(t *testing.T) {
	const nodeName = "multi-homing-worker-0.maiqueb.org"

	testCases := []struct {
		name                  string
		desc                  string
		owner                 string
		ifaceType             string
		inputPortInfo         []string
		expectedBridgeName    string
		expectedPatchPortName string
	}{
		{
			name: "matching name on the active bridge with the wrong type", ifaceType: "internal",
			inputPortInfo: []string{"patch-br-ex_" + nodeName + "-to-br-int"},
		},
		{
			name:               "stale bridge before the active bridge",
			inputPortInfo:      []string{"patch-br-old_" + nodeName + "-to-br-int", "patch-br-ex_" + nodeName + "-to-br-int"},
			expectedBridgeName: "br-ex", expectedPatchPortName: "patch-br-ex_" + nodeName + "-to-br-int",
		},
		{
			name: "matching name on the wrong bridge", owner: "br-old",
			inputPortInfo: []string{"patch-br-ex_" + nodeName + "-to-br-int"},
		},
		{
			name:                  "empty input ports",
			inputPortInfo:         nil,
			expectedBridgeName:    "",
			expectedPatchPortName: "",
		},
		{
			name:                  "input ports without patch ports",
			inputPortInfo:         []string{"port1"},
			expectedBridgeName:    "",
			expectedPatchPortName: "",
		},
		{
			name: "input ports with a patch port",
			inputPortInfo: []string{
				"port1", "port2",
				"patch-br-ex_multi-homing-worker-0.maiqueb.org-to-br-int",
			},
			expectedBridgeName:    "br-ex",
			expectedPatchPortName: "patch-br-ex_multi-homing-worker-0.maiqueb.org-to-br-int",
		},
		{
			name: "input ports with a patch port for a localnet network",
			inputPortInfo: []string{
				"port1", "port2",
				"patch-vlan2003_ovn_localnet_port-to-br-int",
			},
			expectedBridgeName:    "",
			expectedPatchPortName: "",
		},
		{
			name: "input ports with a patch port for the default network and a localnet",
			inputPortInfo: []string{
				"port1", "port2",
				"patch-vlan2003_ovn_localnet_port-to-br-int",
				"patch-br-ex_multi-homing-worker-0.maiqueb.org-to-br-int",
			},
			expectedBridgeName:    "br-ex",
			expectedPatchPortName: "patch-br-ex_multi-homing-worker-0.maiqueb.org-to-br-int",
		},
		{
			name: "input ports with a patch port for the default network, a localnet, and an extra primary UDN",
			inputPortInfo: []string{
				"port1", "port2",
				"patch-vlan2003_ovn_localnet_port-to-br-int",
				"patch-br-ex_tenant-blue_multi-homing-worker-0.maiqueb.org-to-br-int",
				"patch-br-ex_multi-homing-worker-0.maiqueb.org-to-br-int",
			},
			expectedBridgeName:    "br-ex",
			expectedPatchPortName: "patch-br-ex_multi-homing-worker-0.maiqueb.org-to-br-int",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			active := &vswitchd.Bridge{UUID: "active", Name: "br-ex"}
			old := &vswitchd.Bridge{UUID: "old", Name: "br-old"}
			data := []libovsdbtest.TestData{
				&vswitchd.OpenvSwitch{UUID: "root", Bridges: []string{active.UUID, old.UUID},
					ExternalIDs: map[string]string{"ovn-bridge-mappings": "other:br-old," + types.PhysicalNetworkName + ":br-ex"}},
				active, old,
			}
			for _, name := range tc.inputPortInfo {
				port := &vswitchd.Port{UUID: name + "-port", Name: name, Interfaces: []string{name + "-iface"}}
				owner := active
				if tc.owner == "br-old" || strings.HasPrefix(name, "patch-br-old_") {
					owner = old
				}
				owner.Ports = append(owner.Ports, port.UUID)
				ifaceType := tc.ifaceType
				if ifaceType == "" {
					ifaceType = "patch"
				}
				data = append(data, port, &vswitchd.Interface{UUID: name + "-iface", Name: name, Type: ifaceType})
			}
			c, cleanup, err := libovsdbtest.NewOVSTestHarness(libovsdbtest.TestSetup{OVSData: data})
			require.NoError(t, err)
			t.Cleanup(cleanup.Cleanup)
			bridgeName, patchPortName, err := defaultNetworkPatchPort(c, nodeName)
			require.NoError(t, err)
			if bridgeName != tc.expectedBridgeName {
				t.Errorf("Expected bridge name %q got %q", tc.expectedBridgeName, bridgeName)
			}
			if patchPortName != tc.expectedPatchPortName {
				t.Errorf("Expected patch port name %q got %q", tc.expectedPatchPortName, patchPortName)
			}
		})
	}
}

// --allow-no-uplink can leave physIntf empty. checkPorts must skip the phys
// ofport check in that case (GetOVSInterface("") cannot look up a zero Name).
func TestCheckPortsAllowNoUplink(t *testing.T) {
	if err := config.PrepareTestConfig(); err != nil {
		t.Fatalf("PrepareTestConfig: %v", err)
	}
	t.Cleanup(func() {
		_ = config.PrepareTestConfig()
	})
	config.Gateway.AllowNoUplink = true
	if err := checkPorts(nil, nil, "", ""); err != nil {
		t.Fatalf("checkPorts with AllowNoUplink and empty physIntf: %v", err)
	}
}
