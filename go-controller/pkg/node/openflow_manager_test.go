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
	g.Expect(bridge.SetNetworkOfPatchPort(netInfo.GetNetworkName(), false)).To(gomega.Succeed(), "cache initial patch port")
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
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read the updated patch interface from OVSDB")
		g.Expect(current.Ofport).To(gomega.Equal(ofport), "wait for the requested ofport assignment")
	}, 3*time.Second, 10*time.Millisecond).Should(gomega.Succeed(), "observe the new patch ofport")
}

func registerSharedPatch(t *testing.T, f *bridgeRefreshFixture) {
	t.Helper()
	ni, err := util.ParseNADInfo(generateUplinkNAD("red", "red", "test",
		types.Layer3Topology, "100.128.0.0/16/24,fd00:100::/48/64", types.NetworkRolePrimary, ""))
	require.NoError(t, err, "parse the advertised UDN")
	f.netInfo = ni
	v4, err := udn.AllocateV4MasqueradeIPs(3)
	require.NoError(t, err, "allocate IPv4 masquerade addresses for the shared bridge")
	v6, err := udn.AllocateV6MasqueradeIPs(3)
	require.NoError(t, err, "allocate IPv6 masquerade addresses for the shared bridge")
	require.NoError(t, f.bridge.AddNetworkConfig(ni, ovntest.MustParseIPNets("100.128.0.0/24", "fd00:100::/64"),
		ovntest.MustParseIPNets("100.128.0.2/24", "fd00:100::2/64"), 4, 0x1001, v6, v4), "register the advertised network on breth0")
	network := f.bridge.GetNetworkConfig(ni.GetNetworkName())
	network.Advertised.Store(true)
	f.patchName = network.PatchPort
	require.NoError(t, ops.CreateOrUpdateOVSPort(f.ofm.ovsClient, "breth0", f.patchName,
		&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(9)}), "create the original shared bridge patch")
}

func newSharedRefreshFixture(t *testing.T) (*bridgeRefreshFixture, *ovntest.FakeExec) {
	t.Helper()
	f := newBridgeRefreshFixture(t)
	f.bridge = f.ofm.defaultBridge
	fexec := ovntest.NewFakeExec()
	require.NoError(t, util.SetExec(fexec), "install the shared bridge command fake")
	registerSharedPatch(t, f)
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl mod-port breth0 9 no-flood"})
	require.NoError(t, f.bridge.SetNetworkOfPatchPort(f.netInfo.GetNetworkName(), false), "record the shared patch and disable flooding")
	require.NoError(t, f.ofm.updateBridgeFlowCache(nil, nil), "populate the initial shared bridge flows")
	f.ofm.updateBridgePMTUDFlowCache("PMTUD_test-node", []string{"172.28.0.8", "fd28::8"})
	return f, fexec
}

func TestSharedBridgePatchPortAddedAfterStartup(t *testing.T) {
	f := newBridgeRefreshFixture(t)
	f.bridge = f.ofm.defaultBridge
	require.NoError(t, f.ofm.updateBridgeFlowCache(nil, nil), "start with only the default network")
	f.ofm.patchRefreshRunning.Store(true)
	npw := f.serviceWatcher()
	svc := patchRecoveryService("public", 0)
	svc.Spec.ExternalIPs = []string{"192.0.2.1"}
	const key = "External_public_web_192.0.2.1_80"
	fexec := ovntest.NewFakeExec()
	require.NoError(t, util.SetExec(fexec), "install bridge commands")
	const local = " LOCAL(breth0): addr:00:00:00:00:00:01\n"
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl show breth0", Output: local})
	require.NoError(t, npw.updateServiceFlowCache(svc, &util.DefaultNetInfo{}, createServiceFlows, false, nil), "install an existing ExternalIP")
	registerSharedPatch(t, f)
	name := f.netInfo.GetNetworkName()
	require.ErrorContains(t, f.ofm.setNetworkOfPatchPort(defaultOpenFlowBridgeSetName, name), "waiting for patch refresh", "the waiter must not hide the first assignment")
	require.Len(t, f.ofm.localnetPortChan, 1, "request a refresh even if the OVS event arrived before network registration")
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl -O OpenFlow13 --bundle replace-flows breth0 -"})
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl dump-ports-desc breth0"})
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl mod-port breth0 9 no-flood"})
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl show breth0", Output: " 9(red): addr:00:00:00:00:00:09\n" + local})
	f.ofm.resyncSharedServices = func(networks, namespaces []string) error {
		require.Equal(t, []string{name}, networks, "include the new UDN")
		require.Equal(t, []string{"public"}, namespaces, "replay existing bypasses outside the new network")
		return npw.updateServiceFlowCache(svc, &util.DefaultNetInfo{}, refreshServiceFlows, false, nil)
	}
	require.NoError(t, f.ofm.reconcileFlows(portEventSync), "replay after the patch comes up")
	require.Contains(t, strings.Join(f.bridge.getFlowsByKey(key), "\n"), "arp_tpa=192.0.2.1, actions=output:9,LOCAL", "deliver existing ARP requests to the new patch")
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl mod-port breth0 9 no-flood"})
	require.NoError(t, f.ofm.setNetworkOfPatchPort(defaultOpenFlowBridgeSetName, name), "complete setup after refresh")
	require.True(t, fexec.CalledMatchesExpected(), fexec.ErrorDesc())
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
			require.Contains(t, strings.Join(bridge.getFlowsByKey("DEFAULT"), "\n"), ingress+"9", "direct IPv4 subnet traffic to the original patch")
			// OVN can recreate a localnet patch between two syncs without
			// removing the network from ovnkube-node's configuration.
			require.NoError(t, ops.DeletePortWithInterfaces(client, "breth0", f.patchName), "remove the original UDN patch")
			if tc.reuse {
				require.NoError(t, ops.CreateOrUpdateOVSPort(client, "breth0", "other",
					&vswitchd.Port{}, &vswitchd.Interface{Ofport: ptr.To(9)}), "reuse the old ofport on an unrelated interface")
			}
			require.NoError(t, ops.CreateOrUpdateOVSPort(client, "breth0", f.patchName,
				&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(10)}), "recreate the patch on port 10")
			nets, phys, port := bridge.GetPortConfigurations()
			require.NoError(t, checkPorts(client, nets, phys, port), "allow UDN renumbering during the physical and default port checks")
			_, err := f.ofm.refreshBridgeFlowCache(tc.periodic)
			require.NoError(t, err, "refresh shared bridge flows after patch replacement")
			require.Equal(t, "10", bridge.GetNetworkConfig(f.netInfo.GetNetworkName()).OfPortPatch, "publish the replacement ofport")
			flows := strings.Join(bridge.flows(), "\n")
			require.Contains(t, flows, ingress+"10", "update IPv4 ingress steering")
			require.Contains(t, flows, "ipv6_dst=fd00:100::/64, actions=output:10", "update IPv6 ingress steering")
			require.NotContains(t, flows, "output:9", "remove output to the retired patch")
			require.NotContains(t, flows, "in_port=9,", "remove matches on the retired patch")
			require.Contains(t, flows, "in_port=2,", "preserve the default network patch")
			require.Contains(t, strings.Join(bridge.getFlowsByKey("PMTUD_test-node"), "\n"), "in_port=10,", "move PMTUD checks to the replacement")
			fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl -O OpenFlow13 --bundle replace-flows breth0 -"})
			fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl dump-ports-desc breth0"})
			fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl mod-port breth0 10 no-flood"})
			require.NoError(t, bridge.syncFlows(), "install the refreshed shared bridge flows")
			require.True(t, fexec.CalledMatchesExpected(), fexec.ErrorDesc())
		})
	}
}

func TestSharedBridgePatchPortSameOfport(t *testing.T) {
	f, fexec := newSharedRefreshFixture(t)
	client := f.ofm.ovsClient
	old, err := ops.GetOVSInterface(client, f.patchName)
	require.NoError(t, err, "read the original patch identity")
	require.NoError(t, ops.DeletePortWithInterfaces(client, "breth0", f.patchName), "remove the original patch interface")
	require.NoError(t, ops.CreateOrUpdateOVSPort(client, "breth0", f.patchName,
		&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(9)}), "recreate the same patch name and ofport")
	current, err := ops.GetOVSInterface(client, f.patchName)
	require.NoError(t, err, "read the replacement interface")
	require.NotEqual(t, old.UUID, current.UUID, "ensure the test replaced the interface")

	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl dump-ports-desc breth0", Err: errors.New("port lookup failed")})
	require.ErrorContains(t, f.ofm.reconcileFlows(portEventSync), "failed to check no-flood state", "report the failed lookup without rewriting flows")
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl dump-ports-desc breth0"})
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl mod-port breth0 9 no-flood"})
	require.NoError(t, f.ofm.reconcileFlows(portEventSync), "restore no-flood on the recreated patch")
	require.True(t, fexec.CalledMatchesExpected(), fexec.ErrorDesc())
	// Another event for the same interface needs no OVS commands.
	require.NoError(t, f.ofm.reconcileFlows(portEventSync), "ignore a duplicate event after restoring no-flood")
	require.True(t, fexec.CalledMatchesExpected(), fexec.ErrorDesc())
}

func TestSharedBridgePatchPortNoFloodFailureAllowsReplay(t *testing.T) {
	f, fexec := newSharedRefreshFixture(t)
	f.changePort(t, f.patchName, ptr.To(10))
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl -O OpenFlow13 --bundle replace-flows breth0 -"})
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl dump-ports-desc breth0"})
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl mod-port breth0 10 no-flood", Err: context.DeadlineExceeded})
	replays := 0
	f.ofm.resyncSharedServices = func(networks, namespaces []string) error {
		require.Equal(t, []string{f.netInfo.GetNetworkName()}, networks, "replay the recovered UDN")
		require.Empty(t, namespaces, "no unrelated Service needs replay")
		replays++
		return nil
	}
	require.NoError(t, f.ofm.reconcileFlows(portEventSync), "process the accepted replacement")
	require.Equal(t, 1, replays, "a failed flag repair must not block Service replay")
	require.True(t, f.bridge.NeedsNoFloodSync(), "remember the failed flag repair")
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl dump-ports-desc breth0"})
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl mod-port breth0 10 no-flood"})
	require.NoError(t, f.ofm.reconcileFlows(portEventSync), "retry just the flag on an unchanged event")
	require.False(t, f.bridge.NeedsNoFloodSync(), "complete flag repair")
	require.Equal(t, 1, replays, "do not repeat Service replay")
	require.True(t, fexec.CalledMatchesExpected(), fexec.ErrorDesc())
}

func TestSharedBridgePatchPortMissing(t *testing.T) {
	f, _ := newSharedRefreshFixture(t)
	client := f.ofm.ovsClient
	require.NoError(t, ops.DeletePortWithInterfaces(client, "breth0", f.patchName), "remove the patch before the periodic check")
	nets, phys, port := f.bridge.GetPortConfigurations()
	require.NoError(t, checkPorts(client, nets, phys, port), "allow the missing UDN patch to reach recovery")
	changed, err := f.ofm.refreshBridgeFlowCache(true)
	require.NoError(t, err, "withdraw rules for the missing patch")
	require.True(t, changed, "flag the withdrawn rules for installation")
	require.Nil(t, f.ofm.getActiveNetwork(f.netInfo), "exclude the missing patch from active networks")
	flows := strings.Join(f.bridge.flows(), "\n")
	require.NotContains(t, flows, "in_port=9,", "retire matches on the missing port")
	require.NotContains(t, flows, "output:9", "stop forwarding to the missing port")
	require.Contains(t, flows, "in_port=2,", "preserve default network ingress")

	require.NoError(t, ops.CreateOrUpdateOVSPort(client, "breth0", f.patchName,
		&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(12)}), "restore the patch on port 12")
	changed, err = f.ofm.refreshBridgeFlowCache(false)
	require.NoError(t, err, "rebuild flows after the patch returns")
	require.True(t, changed, "flag restored rules for installation")
	require.Contains(t, strings.Join(f.bridge.flows(), "\n"), "ip_dst=100.128.0.0/24, actions=output:12", "resume forwarding to the restored patch")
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
	require.NoError(t, npw.updateServiceFlowCache(tenant, f.netInfo, refreshServiceFlows, false, nil), "cache the tenant NodePort")
	require.NoError(t, npw.updateServiceFlowCache(other, &util.DefaultNetInfo{}, refreshServiceFlows, false, nil), "cache the unaffected NodePort")
	// Only the retired patch should disappear from the ARP and ND outputs.
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl show breth0", Output: " 9(patch): addr:00:00:00:00:00:09\n" +
		" 19(other): addr:00:00:00:00:00:19\n LOCAL(breth0): addr:00:00:00:00:00:03\n"})
	require.NoError(t, npw.updateServiceFlowCache(external, &util.DefaultNetInfo{}, refreshServiceFlows, false, nil), "cache the public Service and its bypasses")
	for _, key := range keys {
		require.Contains(t, strings.Join(f.bridge.getFlowsByKey(key), "\n"), "output:9,19,LOCAL", "include the patch and both healthy destinations")
		require.Contains(t, strings.Join(f.bridge.getFlowsByKey(key), "\n"), "output:2", "steer the public Service to the default patch")
		f.bridge.updateGroupCacheEntry(key, []string{"group_id=101,type=select,bucket=actions=output:2"})
	}
	require.Contains(t, strings.Join(f.bridge.getFlowsByKey(tenantKey), "\n"), "output:9", "steer the tenant Service to its initial patch")
	unaffected := f.bridge.getFlowsByKey(otherKey)
	require.NotEmpty(t, unaffected, "record the unaffected NodePort before replay")
	f.bridge.updateGroupCacheEntry(tenantKey, []string{"group_id=100,type=select,bucket=actions=output:9"})

	var attempts int
	replayErr := errors.New("enqueue failed")
	var installed string
	observeFlowWrites(t, func(bridge, flows string) error {
		require.Equal(t, "breth0", bridge, "replace flows on the shared gateway")
		installed = flows
		return nil
	})
	f.ofm.resyncSharedServices = func(networks, namespaces []string) error {
		require.True(t, f.ofm.staticFlowsMu.TryLock(), "release the static flow lock before replay")
		f.ofm.staticFlowsMu.Unlock()
		require.Contains(t, installed, "ip_dst=100.128.0.0/24, actions=output:10", "install the new patch before enqueueing Services")
		require.NotContains(t, installed, "output:9", "withdraw the retired output before replay")
		require.Contains(t, installed, "arp_tpa=192.0.2.1, actions=output:19,LOCAL", "preserve healthy ARP destinations")
		require.Contains(t, installed, "nd_target=2001:db8::42, actions=output:19,LOCAL", "preserve healthy IPv6 neighbor discovery destinations")
		require.Equal(t, []string{f.netInfo.GetNetworkName()}, networks, "limit network replay to the recovered UDN")
		require.Equal(t, []string{"public", "tenant"}, namespaces, "include tenant and bypass dependencies only")
		attempts++
		if attempts == 1 {
			return replayErr
		}
		return npw.updateServiceFlowCache(tenant, f.netInfo, refreshServiceFlows, false, nil)
	}
	f.changePort(t, f.patchName, ptr.To(10))
	require.ErrorIs(t, f.ofm.reconcileFlows(requestedSync), replayErr, "report the failed replay enqueue")
	require.Empty(t, f.bridge.getFlowsByKey(tenantKey), "withdraw stale tenant steering while replay is pending")
	require.Empty(t, f.bridge.getGroupsByKey(tenantKey), "retire the group associated with the stale rule")
	for _, key := range keys {
		require.NotContains(t, strings.Join(f.bridge.getFlowsByKey(key), "\n"), "output:9", "prune the retired patch from the cached bypass")
		require.Contains(t, strings.Join(f.bridge.getFlowsByKey(key), "\n"), "output:2", "preserve public Service steering")
		require.NotEmpty(t, f.bridge.getGroupsByKey(key), "keep the unaffected Service group")
	}
	require.Equal(t, unaffected, f.bridge.getFlowsByKey(otherKey), "leave the unrelated NodePort unchanged")
	require.NoError(t, f.ofm.reconcileFlows(requestedSync), "retry the failed Service enqueue")
	require.NoError(t, f.ofm.reconcileFlows(periodicSync), "install replayed rules on the periodic sync")
	require.Equal(t, 2, attempts, "stop retrying after successful replay")
	require.Contains(t, installed, "tp_dst=30080, actions=output:10", "forward the replayed NodePort to port 10")
	require.NoError(t, npw.updateServiceFlowCache(external, nil, deleteServiceFlows, false, nil), "delete the public Service")
	for _, key := range keys {
		require.Empty(t, f.bridge.getFlowsByKey(key), "remove deleted public Service flows")
		require.NotContains(t, f.bridge.serviceFlows, key, "forget deleted bypass dependencies")
	}
	require.NoError(t, npw.updateServiceFlowCache(tenant, nil, deleteServiceFlows, false, nil), "delete the tenant Service")
	require.NotContains(t, f.bridge.serviceFlows, tenantKey, "forget the deleted tenant dependency")
}

func TestSharedBridgePatchPortNewServiceDuringOutage(t *testing.T) {
	f, _ := newSharedRefreshFixture(t)
	npw := f.serviceWatcher()
	svc := patchRecoveryService("tenant", 30080)
	var installed string
	var installErr error
	observeFlowWrites(t, func(bridge, flows string) error {
		require.Equal(t, "breth0", bridge, "write the recovered rules to breth0")
		if installErr == nil {
			installed = flows
		}
		return installErr
	})
	var attempts int
	f.ofm.resyncSharedServices = func(networks, namespaces []string) error {
		require.Equal(t, []string{f.netInfo.GetNetworkName()}, networks, "replay the restored network despite an empty cache")
		require.Empty(t, namespaces, "no cached Service should contribute a namespace")
		require.Contains(t, installed, "ip_dst=100.128.0.0/24, actions=output:10", "install the restored subnet route before replay")
		attempts++
		return npw.updateServiceFlowCache(svc, f.netInfo, refreshServiceFlows, false, nil)
	}
	f.changePort(t, f.patchName, nil)
	require.NoError(t, f.ofm.reconcileFlows(requestedSync), "reconcile the missing patch")
	require.ErrorContains(t, npw.updateServiceFlowCache(svc, f.netInfo, refreshServiceFlows, false, nil), "failed to get active network", "reject a new Service while its network is unavailable")
	require.Empty(t, f.bridge.serviceFlows, "leave the failed Service out of the flow cache")

	// Simulate exhausted Service retries. Only patch recovery can replay it.
	f.changePort(t, f.patchName, ptr.To(10))
	installErr = errors.New("replace-flows failed")
	require.NoError(t, f.ofm.reconcileFlows(requestedSync), "defer replay when the flow write fails")
	require.Zero(t, attempts, "do not replay before a successful OVS write")
	installErr = nil
	require.NoError(t, f.ofm.reconcileFlows(portEventSync), "retry the shared bridge write on an unchanged port event")
	require.Equal(t, 1, attempts, "replay immediately on the port event")
	require.NoError(t, f.ofm.reconcileFlows(requestedSync), "install the replayed Service")
	require.Equal(t, 1, attempts, "replay the new Service exactly once")
	require.Contains(t, installed, "tp_dst=30080, actions=output:10", "direct the new NodePort to the restored patch")
}

func TestSharedBridgePatchPortRetryAfterFlowError(t *testing.T) {
	f, _ := newSharedRefreshFixture(t)
	config.Gateway.DisableUDNARPNDPFlood = false
	require.NoError(t, f.ofm.updateBridgeFlowCache(nil, nil), "populate shared rules before invalidating IPv6 configuration")
	const (
		sharedMAC = "dl_dst=62:41:d0:54:3d:64, actions="
		arp       = "dl_dst=ff:ff:ff:ff:ff:ff, arp, actions="
		allNodes  = "dl_dst=33:33:00:00:00:01, icmp6, icmpv6_type=136, actions="
		ra        = "icmpv6_type=134 actions="
	)
	flows := strings.Join(f.bridge.flows(), "\n") + "\n"
	require.Contains(t, flows, sharedMAC+"output:2,output:9,NORMAL\n", "forward shared MAC traffic to both patches initially")
	require.Contains(t, flows, arp+"NORMAL,output:9\n", "include the original UDN in ARP delivery")
	require.Contains(t, flows, allNodes+"NORMAL,output:9\n", "include the original UDN in IPv6 neighbor discovery")
	require.Contains(t, flows, ra+"FLOOD,output:9\n", "include the original UDN in router advertisements")

	f.changePort(t, f.patchName, ptr.To(10))
	ipv6 := f.ips[1]
	f.ips[1] = f.ips[0]
	changed, err := f.ofm.refreshBridgeFlowCache(false)
	require.ErrorContains(t, err, "unable to determine IPv6 physical IP", "report the missing IPv6 address during rebuild")
	require.True(t, changed, "publish fallback rules despite the rebuild error")
	flows = strings.Join(f.bridge.flows(), "\n") + "\n"
	require.NotContains(t, flows, "output:9", "withdraw every stale output")
	require.Contains(t, flows, "ip_dst=100.128.0.0/24, actions=drop", "prevent IPv4 traffic from falling through to a lower priority rule")
	require.Contains(t, flows, "ipv6_dst=fd00:100::/64, actions=drop", "prevent IPv6 traffic from falling through to a lower priority rule")
	require.Contains(t, flows, "in_port=9, dl_src=62:41:d0:54:3d:64, actions=drop", "reject traffic arriving on the recycled ofport")
	require.Contains(t, flows, sharedMAC+"output:2,NORMAL\n", "preserve default patch and normal switching")
	require.Contains(t, flows, arp+"NORMAL\n", "preserve normal ARP delivery")
	require.Contains(t, flows, allNodes+"NORMAL\n", "preserve normal IPv6 neighbor discovery")
	require.Contains(t, flows, ra+"FLOOD\n", "keep router advertisements on the remaining ports")

	f.ips[1] = ipv6
	changed, err = f.ofm.refreshBridgeFlowCache(false)
	require.NoError(t, err, "retry after restoring the IPv6 address")
	require.True(t, changed, "replace the temporary drop rules")
	flows = strings.Join(f.bridge.flows(), "\n") + "\n"
	require.Contains(t, flows, "ip_dst=100.128.0.0/24, actions=output:10", "resume subnet steering to the new port")
	require.Contains(t, flows, sharedMAC+"output:2,output:10,NORMAL\n", "restore both shared MAC destinations")
	require.Contains(t, flows, arp+"NORMAL,output:10\n", "resume ARP delivery on the new patch")
	require.Contains(t, flows, allNodes+"NORMAL,output:10\n", "resume IPv6 neighbor discovery on the new patch")
	require.Contains(t, flows, ra+"FLOOD,output:10\n", "resume router advertisements on the new patch")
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
	}, bridge.getFlowsByKey("DEFAULT"), "remove only retired outputs and drop unsafe matches")
}

func TestSharedBridgePatchPortExternalGateway(t *testing.T) {
	f, fexec := newSharedRefreshFixture(t)
	client := f.ofm.ovsClient
	require.NoError(t, ops.CreateOrUpdateBridge(client, "breth1", vswitchd.BridgeFailModeStandalone, 1400), "create the external gateway bridge")
	require.NoError(t, ops.CreateOrUpdateOVSPort(client, "breth1", "eth1",
		&vswitchd.Port{}, &vswitchd.Interface{Type: "system", Ofport: ptr.To(1)}), "attach the external physical interface")
	bc, err := bridgeconfig.NewUnmanagedBridgeConfiguration(client, "breth1", "breth1", "node-a",
		"physnet-external", f.ips, f.bridge.GetMAC(), nil)
	require.NoError(t, err, "initialize the external gateway configuration")
	require.NoError(t, bc.AddNetworkConfig(&util.DefaultNetInfo{}, nil, nil, 1, 0, nil, nil), "register the default network on the external bridge")
	patch := bc.GetNetworkConfig(types.DefaultNetworkName).PatchPort
	require.NoError(t, ops.CreateOrUpdateOVSPort(client, "breth1", patch,
		&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(2)}), "attach the default network patch")
	require.NoError(t, bc.ConfigureBridgePorts(), "resolve external bridge ports")
	external := newOpenflowBridge(bc)
	f.ofm.externalGatewayBridge = external
	network := f.bridge.GetNetworkConfig(f.netInfo.GetNetworkName())
	require.NoError(t, external.AddNetworkConfig(f.netInfo, network.NodeSubnets, network.ManagementIPs,
		4, 0x1001, network.V6MasqIPs, network.V4MasqIPs), "register the UDN on the external gateway")
	externalNet := external.GetNetworkConfig(f.netInfo.GetNetworkName())
	externalNet.Advertised.Store(true)
	require.NoError(t, ops.CreateOrUpdateOVSPort(client, "breth1", externalNet.PatchPort,
		&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(9)}), "create the external gateway UDN patch")
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl mod-port breth1 9 no-flood"})
	require.NoError(t, external.SetNetworkOfPatchPort(f.netInfo.GetNetworkName(), false), "cache the external patch ofport")
	require.NoError(t, f.ofm.updateBridgeFlowCache(nil, nil), "render both gateway bridges")
	f.changePort(t, externalNet.PatchPort, ptr.To(11))
	changed, err := f.ofm.refreshBridgeFlowCache(false)
	require.NoError(t, err, "refresh the external gateway after renumbering")
	require.True(t, changed, "schedule a write for the changed external bridge")
	require.Contains(t, strings.Join(external.flows(), "\n"), "ip_dst=100.128.0.0/24, actions=output:11", "steer external traffic to the replacement patch")
	require.Contains(t, strings.Join(f.bridge.flows(), "\n"), "ip_dst=100.128.0.0/24, actions=output:9", "keep the original patch on the primary bridge")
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
	workers.Go(func() {
		writerDone <- npw.updateServiceFlowCache(svc, &util.DefaultNetInfo{}, refreshServiceFlows, false, nil)
	})
	g := gomega.NewWithT(t)
	g.Eventually(entered, 3*time.Second).Should(gomega.BeClosed(), "wait for the Service port lookup to stall")

	// A second writer for this Service must wait, but a different Service
	// on the same bridge can publish while the port lookup is stalled.
	deleteDone := make(chan error, 1)
	workers.Go(func() { deleteDone <- npw.updateServiceFlowCache(svc, nil, deleteServiceFlows, false, nil) })
	otherDone := make(chan error, 1)
	workers.Go(func() {
		otherDone <- npw.updateServiceFlowCache(patchRecoveryService("other", 30081), &util.DefaultNetInfo{}, refreshServiceFlows, false, nil)
	})
	g.Eventually(otherDone, 3*time.Second).Should(gomega.Receive(gomega.BeNil()), "publish an unrelated Service while the lookup is blocked")
	g.Consistently(deleteDone, 100*time.Millisecond).ShouldNot(gomega.Receive(), "serialize deletion with the outstanding Service update")
	f.changePort(t, f.patchName, ptr.To(10))
	refreshDone := make(chan error, 1)
	workers.Go(func() {
		_, err := f.ofm.refreshBridgeFlowCache(false)
		refreshDone <- err
	})
	g.Eventually(refreshDone, 3*time.Second).Should(gomega.Receive(gomega.BeNil()), "refresh while ovs-ofctl show is stalled")
	unblock()
	g.Eventually(writerDone, 3*time.Second).Should(gomega.Receive(gomega.MatchError(gomega.ContainSubstring("patch ports changed"))), "reject the stale port list when the lookup finishes")
	g.Eventually(deleteDone, 3*time.Second).Should(gomega.Receive(gomega.BeNil()), "allow deletion after the first writer exits")
	const key = "External_test_web_192.0.2.1_80"
	require.Empty(t, f.bridge.getFlowsByKey(key), "keep the stale ExternalIP rule out of the cache")
	require.NotEmpty(t, f.bridge.getFlowsByKey("NodePort_other_web_tcp_30081"), "preserve the concurrent NodePort")
	require.NotContains(t, strings.Join(f.bridge.flows(), "\n"), "output:9", "never publish the old bypass destination")

	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl show breth0", Output: " 10(patch): addr:00:00:00:00:00:10\n"})
	require.NoError(t, npw.updateServiceFlowCache(svc, &util.DefaultNetInfo{}, refreshServiceFlows, false, nil), "retry with a fresh port list")
	require.Contains(t, strings.Join(f.bridge.getFlowsByKey(key), "\n"), "arp_tpa=192.0.2.1, actions=output:10", "publish the refreshed ARP bypass")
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
						g.Expect(pmtud).To(gomega.HaveLen(2), "restore both PMTUD address families")
						g.Expect(pmtud).To(gomega.HaveEach(gomega.ContainSubstring("in_port=8,")), "bind every restored PMTUD rule to port 8")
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

func TestUplinkRefreshPreservesBypassOnPortLookupFailure(t *testing.T) {
	f := newUplinkRefreshFixture(t)
	npw := f.serviceWatcher()
	svc := patchRecoveryService("tenant", 30080)
	svc.Spec.Type = corev1.ServiceTypeLoadBalancer
	svc.Spec.ExternalIPs = []string{"192.0.2.1"}
	svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "2001:db8::42"}}
	fexec := ovntest.NewFakeExec()
	require.NoError(t, util.SetExec(fexec), "install the port lookup fake")
	const cmd = "ovs-ofctl show br-uplink"
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: cmd, Output: " 8(other): addr:00:00:00:00:00:08\n LOCAL(br-uplink): addr:00:00:00:00:00:01\n"})
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: cmd, Err: context.DeadlineExceeded})
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: cmd, Output: " 9(other): addr:00:00:00:00:00:09\n LOCAL(br-uplink): addr:00:00:00:00:00:01\n"})
	refresh := func() error { return npw.updateServiceFlowCache(svc, f.netInfo, refreshServiceFlows, false, nil) }
	require.NoError(t, refresh(), "cache both working bypasses")
	before := f.bridge.flows()
	require.Contains(t, strings.Join(before, "\n"), "arp_tpa=192.0.2.1, actions=output:8,LOCAL", "forward ARP to the other patch")
	require.Contains(t, strings.Join(before, "\n"), "nd_target=2001:db8::42, actions=output:8,LOCAL", "forward ND to the other patch")
	require.ErrorIs(t, refresh(), context.DeadlineExceeded, "propagate the lookup timeout for Service retry")
	require.ElementsMatch(t, before, f.bridge.flows(), "keep both bypasses unchanged on failure")
	require.NoError(t, refresh(), "retry after the port lookup recovers")
	flows := strings.Join(f.bridge.flows(), "\n")
	require.Contains(t, flows, "arp_tpa=192.0.2.1, actions=output:9,LOCAL", "publish the new ARP destination")
	require.Contains(t, flows, "nd_target=2001:db8::42, actions=output:9,LOCAL", "publish the new ND destination")
	require.True(t, fexec.CalledMatchesExpected(), fexec.ErrorDesc())
}

func TestUplinkRefreshPreservesOtherNetworkServices(t *testing.T) {
	f := newUplinkRefreshFixture(t)
	red, err := util.ParseNADInfo(generateUplinkNAD("red", "red", "other",
		types.Layer3Topology, "100.129.0.0/16/24,fd00:101::/48/64", types.NetworkRolePrimary, "br-uplink"))
	require.NoError(t, err, "parse the second Uplink tenant")
	v4, err := udn.AllocateV4MasqueradeIPs(4)
	require.NoError(t, err, "allocate IPv4 masquerade addresses for red")
	v6, err := udn.AllocateV6MasqueradeIPs(4)
	require.NoError(t, err, "allocate IPv6 masquerade addresses for red")
	require.NoError(t, f.bridge.AddNetworkConfig(red,
		ovntest.MustParseIPNets("100.129.0.0/24", "fd00:101::/64"),
		ovntest.MustParseIPNets("100.129.0.2/24", "fd00:101::2/64"), 5, 0x1002, v6, v4), "register red on the same Uplink as blue")
	patch := f.bridge.GetNetworkConfig(red.GetNetworkName()).PatchPort
	require.NoError(t, ops.CreateOrUpdateOVSPort(f.ofm.ovsClient, "br-uplink", patch, &vswitchd.Port{},
		&vswitchd.Interface{Type: "patch", Ofport: ptr.To(8)}), "create the red patch on port 8")
	require.NoError(t, f.bridge.SetNetworkOfPatchPort(red.GetNetworkName(), false), "record the red patch ofport")
	require.NoError(t, f.ofm.updateBridgeFlowCache(nil, nil), "render the shared Uplink configuration")

	npw := f.serviceWatcher()
	npw.nodeIPManager = &addressManager{cidrs: sets.New("172.28.0.3/24")}
	npw.gatewayIPv4, npw.gatewayIPv6 = "172.28.0.3", "fd28::3"
	fexec := ovntest.NewFakeExec()
	require.NoError(t, util.SetExec(fexec), "install the Uplink port lookup fake")
	fexec.AddFakeCmd(&ovntest.ExpectedCmd{Cmd: "ovs-ofctl show br-uplink",
		Output: " LOCAL(br-uplink): addr:00:00:00:00:00:01\n 3(blue): addr:00:00:00:00:00:03\n 8(red): addr:00:00:00:00:00:08\n"})
	other := patchRecoveryService("other", 30081)
	other.Spec.ExternalIPs = []string{"192.0.2.1"}
	require.NoError(t, npw.updateServiceFlowCache(other, red, refreshServiceFlows, false, nil), "cache the red NodePort and ExternalIP")
	require.True(t, fexec.CalledMatchesExpected(), fexec.ErrorDesc())
	svc := patchRecoveryService("host", 30082)
	svc.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal
	lbe := util.PortToLBEndpoints{util.GetServicePortKey(corev1.ProtocolTCP, ""): {
		{Port: 8080, V4IPs: []string{"172.28.0.3"}}, {Port: 9090, V4IPs: []string{"172.28.0.3"}},
	}}
	require.NoError(t, npw.updateServiceFlowCache(svc, red, refreshServiceFlows, true, lbe), "install host-network forwarding for red")
	const key = "NodePort_host_web_tcp_30082"
	groups := f.bridge.getGroupsByKey(key)
	require.NotEmpty(t, groups, "create a group for both red host backends")

	var written string
	observeFlowWrites(t, func(b, flows string) error {
		if b == "br-uplink" {
			written = flows
		}
		return nil
	})
	require.NoError(t, f.bridge.syncFlows(), "install both tenants before changing the blue patch")
	require.Contains(t, written, "arp_tpa=192.0.2.1, actions=output:LOCAL,3", "include blue in the original ARP bypass")
	require.Contains(t, written, "tp_dst=30081, actions=output:8", "verify initial red NodePort forwarding")
	require.Contains(t, written, "tp_dst=30082, actions=group:", "verify initial red host group steering")
	f.changePort(t, f.patchName, ptr.To(10))
	written = ""
	f.resyncErr = errors.New("enqueue failed")
	require.ErrorIs(t, f.ofm.reconcileFlows(portEventSync), f.resyncErr, "propagate the failed replay enqueue")
	require.Contains(t, written, "output:10", "forward blue to the replacement patch")
	require.Equal(t, "8", f.bridge.GetNetworkConfig(red.GetNetworkName()).OfPortPatch, "preserve the red patch assignment")
	require.Contains(t, written, "arp_tpa=192.0.2.1, actions=output:LOCAL\n", "keep host ARP delivery while removing blue")
	require.Contains(t, written, "tp_dst=30081, actions=output:8", "preserve red NodePort traffic during replay failure")
	require.Contains(t, written, "tp_dst=30082, actions=group:", "preserve red host-backend steering")
	require.Equal(t, groups, f.bridge.getGroupsByKey(key), "keep the red group and its original buckets")
	require.Equal(t, 1, f.resyncs["br-uplink"], "enqueue one replay for the changed Uplink")
}

type patchLookupObserver struct {
	libovsdbclient.Client
	patchName string
	onLookup  func()
}

func (c *patchLookupObserver) Where(models ...model.Model) libovsdbclient.ConditionalAPI {
	if iface, ok := models[0].(*vswitchd.Interface); ok && iface.Name == c.patchName && c.onLookup != nil {
		c.onLookup()
		c.onLookup = nil
	}
	return c.Client.Where(models...)
}

func TestUplinkRefreshReplaysSuccessfulBridges(t *testing.T) {
	g := gomega.NewWithT(t)
	f := newUplinkRefreshFixture(t)
	client := &patchLookupObserver{Client: f.ofm.ovsClient}
	f.ofm.ovsClient = client
	otherIPs := ovntest.MustParseIPNets("172.29.0.3/24", "fd29::3/64")
	other, otherNet, otherPatch := f.addBridge(t, "br-other", "red", "eth2", otherIPs)
	g.Expect(f.ofm.updateBridgeFlowCache(nil, nil)).To(gomega.Succeed(), "initialize both uplinks")
	f.changePort(t, f.patchName, ptr.To(8))
	f.changePort(t, otherPatch, ptr.To(9))
	// The physical port has recovered, but the patch cache is still stale.
	other.portCheckFailed.Store(true)
	var blockedDuringRefresh bool
	client.patchName = otherPatch
	client.onLookup = func() { blockedDuringRefresh = other.portCheckFailed.Load() }
	// Losing one family's address prevents this bridge's flows from rebuilding.
	ipv6 := otherIPs[1]
	otherIPs[1] = otherIPs[0]
	err := f.ofm.reconcileFlows(periodicSync)
	require.True(t, blockedDuringRefresh, "keep direct sync blocked until the patch cache is rebuilt")
	require.False(t, other.portCheckFailed.Load(), "allow the run loop to install the fallback after the port recovers")
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("unable to determine IPv6 physical IP")), "report failed bridge rebuild")

	g.Expect(f.resyncs["br-uplink"]).To(gomega.Equal(1), "replay the healthy bridge without waiting for the other")
	g.Expect(f.resyncs["br-other"]).To(gomega.BeZero(), "do not replay a bridge with failed static flows")
	g.Expect(other.getFlowsByKey("DEFAULT")).To(gomega.Equal([]string{"table=0,priority=0,actions=drop"}), "fail closed")
	g.Expect(other.getFlowsByKey("NORMAL")).To(gomega.BeEmpty(), "remove forwarding fallback")

	udng := &UserDefinedNetworkGateway{NetInfo: otherNet, gateway: &gateway{openflowManager: f.ofm}, openflowBridgeName: "br-other"}
	require.NoError(t, f.ofm.updateBridgeFlowCache(nil, nil), "keep the failed bridge on its fallback during a static update")
	require.ErrorContains(t, udng.syncUplinkBridgeFlows(), "awaiting port or flow recovery", "reject direct sync of the drop-only fallback")

	// A Service retry can race with the next static flow rebuild.
	npw := f.serviceWatcher()
	svc := patchRecoveryService("tenant", 30080)
	require.ErrorContains(t, npw.updateServiceFlowCache(svc, otherNet, refreshServiceFlows, false, nil), "waiting for Uplink bridge", "defer new Service steering until the bridge recovers")
	require.Empty(t, other.getFlowsByKey("NodePort_tenant_web_tcp_30080"), "leave the fallback free of NodePort rules")
	const localnet = "patch-localnet_ovn_localnet_port-to-br-int"
	require.NoError(t, ops.CreateOrUpdateOVSPort(f.ofm.ovsClient, "breth0", localnet,
		&vswitchd.Port{ExternalIDs: map[string]string{"ovn-localnet-port": "localnet_ovn_localnet_port"}},
		&vswitchd.Interface{Type: "patch", Ofport: ptr.To(15)}), "add a localnet port to the healthy bridge")

	err = f.ofm.reconcileFlows(periodicSync)
	g.Expect(err).To(gomega.HaveOccurred(), "retry failed bridge generation")
	require.Contains(t, strings.Join(f.ofm.getFlowsByKey("DEFAULT"), "\n"), "priority=102", "refresh localnet flows on the healthy bridge")
	g.Expect(f.resyncs["br-uplink"]).To(gomega.Equal(1), "do not replay unchanged healthy bridges")
	otherIPs[1] = ipv6
	err = f.ofm.reconcileFlows(periodicSync)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "recover the other bridge")
	require.NoError(t, udng.syncUplinkBridgeFlows(), "allow direct gateway sync after recovery")
	g.Expect(f.resyncs["br-other"]).To(gomega.Equal(1), "replay after the failed bridge recovers")
	require.NoError(t, npw.updateServiceFlowCache(svc, otherNet, refreshServiceFlows, false, nil), "program the pending Service on the recovered Uplink")
	require.Contains(t, strings.Join(other.getFlowsByKey("NodePort_tenant_web_tcp_30080"), "\n"), "output:9", "use the restored patch for the retried NodePort")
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
		require.Equal(t, "br-uplink", bridge, "skip the failed default bridge during installation")
		installed = flows
		return nil
	})
	replayed := false
	f.ofm.resyncServices = func(*bridgeconfig.BridgeConfiguration) error {
		require.Contains(t, installed, "output:8", "install before replay can block")
		require.NotContains(t, installed, "output:3", "discard the retired patch before replay")
		replayed = true
		return nil
	}
	require.ErrorContains(t, f.ofm.reconcileFlows(periodicSync), "interface defaultpatch has no valid ofport", "surface the failed default port check")
	require.True(t, replayed, "replay the healthy Uplink despite the default bridge failure")
}

func TestUplinkRetryAfterFlowInstallError(t *testing.T) {
	f := newUplinkRefreshFixture(t)
	f.changePort(t, f.patchName, ptr.To(5))
	require.NoError(t, f.ofm.setNetworkOfPatchPort("br-uplink", f.netInfo.GetNetworkName()), "setup can update a port before the refresh loop starts")
	require.Equal(t, "5", f.bridge.GetNetworkConfig(f.netInfo.GetNetworkName()).OfPortPatch, "publish the initial assignment without waiting for the loop")

	// Drive the running loop one event at a time.
	f.ofm.patchRefreshRunning.Store(true)
	f.changePort(t, f.patchName, ptr.To(8))
	require.ErrorContains(t, f.ofm.setNetworkOfPatchPort("br-uplink", f.netInfo.GetNetworkName()), "waiting for patch refresh",
		"a gateway retry must leave the old ofport visible to the Run loop")
	var writes []string
	fail := true
	observeFlowWrites(t, func(bridge, flows string) error {
		writes = append(writes, bridge)
		if bridge == "br-uplink" {
			require.Contains(t, flows, "output:8", "every replacement must use the new patch")
			if fail {
				return errors.New("replace-flows failed")
			}
		}
		return nil
	})
	require.NoError(t, f.ofm.reconcileFlows(requestedSync), "stage the renumbered patch")
	require.Zero(t, f.resyncs["br-uplink"], "defer replay until OVS accepts the replacement")

	fail = false
	writes = nil
	require.NoError(t, f.ofm.reconcileFlows(portEventSync), "retry the failed write despite the unchanged cache")
	require.Equal(t, 1, f.resyncs["br-uplink"], "replay after the successful retry")
	require.NoError(t, f.ofm.setNetworkOfPatchPort("br-uplink", f.netInfo.GetNetworkName()), "resume gateway setup after the refresh")
	require.NoError(t, f.ofm.reconcileFlows(portEventSync), "ignore another unchanged event")
	require.Equal(t, []string{"br-uplink"}, writes, "retry only the failed bridge once")
}

func TestUplinkRefreshWithdrawsStaleFlowsDespiteGroupFailure(t *testing.T) {
	f := newUplinkRefreshFixture(t)
	var written string
	observer := observeFlowWrites(t, func(bridge, flows string) error {
		if bridge == "br-uplink" {
			written = flows
		}
		return nil
	})
	const current = "priority=110,tcp,tp_dst=30080,actions=group:100"
	const pending = "priority=110,tcp,tp_dst=30081,actions=group:101"
	const changed = "priority=110,tcp,tp_dst=30082,actions=group:102"
	f.bridge.updateFlowCacheEntry("changed", []string{changed})
	const originalGroup = "group_id=102,type=select,bucket=actions=output:LOCAL"
	f.bridge.updateGroupCacheEntry("changed", []string{originalGroup})
	f.bridge.updateFlowCacheEntry("current", []string{current})
	f.bridge.updateGroupCacheEntry("current", []string{"group_id=100,type=select,bucket=actions=LOCAL"})
	require.NoError(t, f.bridge.syncFlows(), "install the first Service before patch recovery")
	require.Contains(t, written, "output:3", "install the original patch rules")

	f.bridge.updateGroupCacheEntry("changed", []string{"group_id=102,type=select,bucket=actions=output:8"})
	f.bridge.updateFlowCacheEntry("pending", []string{pending})
	f.bridge.updateGroupCacheEntry("pending", []string{"group_id=101,type=select,bucket=actions=LOCAL"})
	observer.groupErr = errors.New("mod-group failed")
	observer.groupDump = "OFPST_GROUP_DESC reply (OF1.3):\n group_id=100,type=select,bucket=actions=LOCAL\n group_id=102,type=select,bucket=actions=output:8\n"
	f.changePort(t, f.patchName, ptr.To(8))
	require.NoError(t, f.ofm.reconcileFlows(portEventSync), "withdraw stale forwarding despite group errors")
	require.NotContains(t, written, "output:3", "withdraw the retired patch")
	require.Contains(t, written, "output:8", "install the replacement patch")
	require.Contains(t, written, current, "keep forwarding through the previously installed group")
	require.Contains(t, written, "tp_dst=30082,actions=drop", "an existing group with retired buckets cannot serve the new rules")
	require.Contains(t, written, "tp_dst=30081,actions=drop", "avoid referencing a group OVS rejected")
	require.Equal(t, 1, f.resyncs["br-uplink"], "the recovered network can replay immediately")

	// OVS accepted the bucket change but the command returned an error.
	// Reverting to the old definition also fails, so only the ID is known.
	f.bridge.updateGroupCacheEntry("changed", []string{originalGroup})
	written = ""
	require.NoError(t, f.ofm.reconcileFlows(portEventSync), "retry while group updates still fail")
	require.Contains(t, written, "tp_dst=30082,actions=drop", "withhold a group with an ambiguous last write even after reverting")
	require.Contains(t, written, "tp_dst=30081,actions=drop", "a failed group must not be recorded as installed")
	observer.groupErr = nil
	require.NoError(t, f.ofm.reconcileFlows(portEventSync), "retry group installation on the next event")
	require.Contains(t, written, pending, "restore the original match after installing its group")
	require.Contains(t, written, changed, "restore forwarding after updating the buckets")
	require.Equal(t, 1, f.resyncs["br-uplink"], "group retries must not repeat Service replay")
}

func TestUplinkRefreshAfterPhysicalPortRecovery(t *testing.T) {
	f := newUplinkRefreshFixture(t)
	f.changePort(t, "eth1", ptr.To(-1))
	require.NoError(t, f.ofm.reconcileFlows(requestedSync), "skip the bridge while its physical port is down")
	require.True(t, f.bridge.portCheckFailed.Load(), "block direct writes while the port is unavailable")
	f.ips[0] = ovntest.MustParseIPNets("172.28.0.7/24")[0]
	require.NoError(t, f.ofm.updateBridgeFlowCache(nil, nil), "defer the address change on the unavailable bridge")
	f.changePort(t, "eth1", ptr.To(1))
	var written string
	observeFlowWrites(t, func(bridge, flows string) error {
		if bridge == "br-uplink" {
			written = flows
		}
		return nil
	})
	require.NoError(t, f.ofm.reconcileFlows(requestedSync), "rebuild before the first write after physical recovery")
	require.Contains(t, written, "nat(src=172.28.0.7)", "use the new physical IP even though the patch did not change")
	require.NotContains(t, written, "nat(src=172.28.0.3)", "retire the previous physical IP")
}

func TestUplinkRefreshRecreatedBridgeLosesGroups(t *testing.T) {
	f := newUplinkRefreshFixture(t)
	var written string
	observer := observeFlowWrites(t, func(bridge, flows string) error {
		if bridge == "br-uplink" {
			written = flows
		}
		return nil
	})
	const flow = "priority=110,tcp,tp_dst=30080,actions=group:100"
	f.bridge.updateFlowCacheEntry("current", []string{flow})
	const desired = "group_id=100,type=select,bucket=actions=ct(commit,table=6,zone=64003,nat(dst=172.28.0.3:8080))," +
		"bucket=actions=ct(commit,table=6,zone=64003,nat(dst=172.28.0.3:9090))"
	f.bridge.updateGroupCacheEntry("current", []string{desired})
	require.NoError(t, f.bridge.syncFlows(), "install the Service group on the old bridge")
	require.Contains(t, written, flow, "forward through the original group")

	// The Run loop can miss the deletion entirely between two refreshes.
	c := f.ofm.ovsClient
	require.NoError(t, ops.DeleteBridge(c, "br-uplink"), "delete the bridge and its groups")
	require.NoError(t, ops.CreateOrUpdateBridge(c, "br-uplink", vswitchd.BridgeFailModeStandalone, 1400), "reuse the bridge name")
	require.NoError(t, ops.CreateOrUpdateOVSPort(c, "br-uplink", "eth1", &vswitchd.Port{},
		&vswitchd.Interface{Type: "system", Ofport: ptr.To(1)}), "restore the physical port")
	require.NoError(t, ops.CreateOrUpdateOVSPort(c, "br-uplink", f.patchName, &vswitchd.Port{},
		&vswitchd.Interface{Type: "patch", Ofport: ptr.To(8)}), "move the patch to the replacement bridge")
	observer.groupErr = errors.New("mod-group failed")
	require.NoError(t, f.ofm.reconcileFlows(portEventSync), "publish recovery flows on the new bridge")
	require.Contains(t, written, "output:8", "use the recreated patch")
	require.Contains(t, written, "tp_dst=30080,actions=drop", "withdraw the reference to the missing group")
	require.NotContains(t, written, "group:100", "avoid rejecting the replacement bundle")
	observer.groupDump = " " + strings.Replace(desired, ":9090", ":7070", 1) + "\n"
	require.NoError(t, f.ofm.reconcileFlows(portEventSync), "retry with a reused group ID")
	require.Contains(t, written, "tp_dst=30080,actions=drop", "reject the new bridge's unrelated buckets")
	require.NotContains(t, written, "group:100", "a matching ID alone is insufficient")
	observer.groupDump = " " + desired + "\n"
	require.NoError(t, f.ofm.reconcileFlows(portEventSync), "retry with both live backends restored")
	require.Contains(t, written, flow, "reuse the exact live definition while mod-group still fails")
	observer.groupErr = nil
	require.NoError(t, f.ofm.reconcileFlows(portEventSync), "retry the group update")
	require.Contains(t, written, flow, "restore forwarding through the newly installed group")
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
	onWrite   func(bridge, flows string) error
	groupErr  error
	groupDump string
}

func observeFlowWrites(t *testing.T, onWrite func(bridge, flows string) error) *flowSyncObserver {
	t.Helper()
	observer := &flowSyncObserver{
		FakeExec: &fakeexec.FakeExec{DisableScripts: true, LookPathFunc: func(s string) (string, error) { return s, nil }},
		onWrite:  onWrite,
	}
	require.NoError(t, util.SetExec(observer), "capture flow replacements")
	return observer
}

func (e *flowSyncObserver) CommandContext(ctx context.Context, cmd string, args ...string) exec.Cmd {
	if len(args) == 4 && args[2] == "dump-groups" {
		fc := &fakeexec.FakeCmd{RunScript: []fakeexec.FakeAction{func() ([]byte, []byte, error) {
			return []byte(e.groupDump), nil, nil
		}}}
		return fakeexec.InitFakeCmd(fc, cmd, args...)
	}
	return e.FakeExec.CommandContext(ctx, cmd, args...)
}

func (e *flowSyncObserver) Command(cmd string, args ...string) exec.Cmd {
	if len(args) == 6 && args[3] == "mod-group" && e.groupErr != nil {
		fc := &fakeexec.FakeCmd{RunScript: []fakeexec.FakeAction{func() ([]byte, []byte, error) {
			return nil, nil, e.groupErr
		}}}
		return fakeexec.InitFakeCmd(fc, cmd, args...)
	}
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
	stats := after
	stats.Statistics = map[string]int{"rx_packets": 1}
	ofm.handleLocalnetPortEvent(vswitchd.InterfaceTable, &after, &stats)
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
	bridge.installedGroups = map[string]string{"100": "group_id=100,type=select,bucket=actions=LOCAL"}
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
