// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package bridgeconfig

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k8snetworkplumbingwg/sriovnet"
	"github.com/onsi/gomega"

	"k8s.io/utils/ptr"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	libovsdbmodel "github.com/ovn-kubernetes/libovsdb/model"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	uplinkv1alpha1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/uplink/v1alpha1"
	ovsops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	ovntypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	utilmocks "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/mocks"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/vswitchd"
)

type blockingListOVSClient struct {
	libovsdbclient.Client
	listEntered  chan int32
	releaseFirst chan struct{}
	listCalls    atomic.Int32
}

func (c *blockingListOVSClient) List(ctx context.Context, result interface{}) error {
	call := c.listCalls.Add(1)
	c.listEntered <- call
	if call == 1 {
		<-c.releaseFirst
	}
	return c.Client.List(ctx, result)
}

func TestBridgedGatewayNodeSetupSerializesBridgeMappingUpdates(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	t.Cleanup(func() { _ = config.PrepareTestConfig() })
	config.IPv4Mode = false
	config.IPv6Mode = false

	ovsClient, cleanup, err := libovsdbtest.NewOVSTestHarness(
		libovsdbtest.TestSetup{OVSData: []libovsdbtest.TestData{
			&vswitchd.OpenvSwitch{UUID: "root-ovs"},
		}},
	)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	t.Cleanup(cleanup.Cleanup)

	client := &blockingListOVSClient{
		Client:       ovsClient,
		listEntered:  make(chan int32, 2),
		releaseFirst: make(chan struct{}),
	}
	firstDone := make(chan error, 1)
	go func() {
		_, err := bridgedGatewayNodeSetup(client, "node-a", "br-a", "phys-a")
		firstDone <- err
	}()
	if call := <-client.listEntered; call != 1 {
		t.Fatalf("expected first bridge-mapping read, got call %d", call)
	}

	secondStarted := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		close(secondStarted)
		_, err := bridgedGatewayNodeSetup(client, "node-a", "br-b", "phys-b")
		secondDone <- err
	}()
	<-secondStarted
	enteredConcurrently := false
	select {
	case <-client.listEntered:
		enteredConcurrently = true
	case <-time.After(100 * time.Millisecond):
	}
	close(client.releaseFirst)
	if err := <-firstDone; err != nil {
		t.Fatalf("first bridge-mapping update failed: %v", err)
	}
	if !enteredConcurrently {
		select {
		case call := <-client.listEntered:
			if call != 2 {
				t.Fatalf("expected second bridge-mapping read, got call %d", call)
			}
		case <-time.After(time.Second):
			t.Fatal("second bridge-mapping update did not run")
		}
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second bridge-mapping update failed: %v", err)
	}
	if enteredConcurrently {
		t.Fatal("bridge-mapping read-modify-write operations ran concurrently")
	}

	ovs, err := ovsops.GetOpenvSwitch(ovsClient)
	if err != nil {
		t.Fatalf("failed to read bridge mappings: %v", err)
	}
	mappings := map[string]string{}
	for _, mapping := range strings.Split(ovs.ExternalIDs["ovn-bridge-mappings"], ",") {
		parts := strings.SplitN(mapping, ":", 2)
		if len(parts) == 2 {
			mappings[parts[0]] = parts[1]
		}
	}
	if mappings["phys-a"] != "br-a" || mappings["phys-b"] != "br-b" {
		t.Fatalf("concurrent updates lost a bridge mapping: %#v", mappings)
	}
}

func TestBridgedGatewayNodeSetupRejectsMappingSeparators(t *testing.T) {
	g := gomega.NewWithT(t)
	ovsClient, cleanup, err := libovsdbtest.NewOVSTestHarness(
		libovsdbtest.TestSetup{OVSData: []libovsdbtest.TestData{
			&vswitchd.OpenvSwitch{UUID: "root-ovs", ExternalIDs: map[string]string{"ovn-bridge-mappings": "physnet:br-ex"}},
		}},
	)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	t.Cleanup(cleanup.Cleanup)

	for _, name := range []string{"net:br-evil", "net,evil:br-evil", "physnet:br-evil,net"} {
		_, err := bridgedGatewayNodeSetup(ovsClient, "node-a", "br-a", name)
		g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("cannot contain")), name)
	}
	ovs, err := ovsops.GetOpenvSwitch(ovsClient)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(ovs.ExternalIDs["ovn-bridge-mappings"]).To(gomega.Equal("physnet:br-ex"))
}

func TestGetStaticFDBPort(t *testing.T) {
	tests := []struct {
		name     string
		bridge   *BridgeConfiguration
		expected string
	}{
		{
			name: "uses bridge when representor is absent",
			bridge: &BridgeConfiguration{
				bridgeName: "br-ex",
			},
			expected: "br-ex",
		},
		{
			name: "uses representor when present",
			bridge: &BridgeConfiguration{
				bridgeName: "ovsbr1",
				gwIfaceRep: "pf0hpf",
			},
			expected: "pf0hpf",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.bridge.GetStaticFDBPort(); got != tc.expected {
				t.Fatalf("expected static FDB port %q, got %q", tc.expected, got)
			}
		})
	}
}

func TestGatewayHostOVSInterfaceResolvesSmartNICRepresentor(t *testing.T) {
	g := gomega.NewWithT(t)
	bridgeUUID := "ovsbr1-uuid"
	repPortUUID := "pf0vf1-rep-port-uuid"
	ovsClient, ovsCleanup, err := libovsdbtest.NewOVSTestHarness(libovsdbtest.TestSetup{
		OVSData: []libovsdbtest.TestData{
			&vswitchd.OpenvSwitch{UUID: "root-ovs", Bridges: []string{bridgeUUID}},
			&vswitchd.Bridge{UUID: bridgeUUID, Name: "ovsbr1", Ports: []string{repPortUUID}},
			&vswitchd.Port{UUID: repPortUUID, Name: "pf0vf1_rep"},
		},
	})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	t.Cleanup(ovsCleanup.Cleanup)

	fsOps := utilmocks.NewFileSystemOps(t)
	origFSOps := util.GetFileSystemOps()
	util.SetFileSystemOps(fsOps)
	t.Cleanup(func() {
		util.SetFileSystemOps(origFSOps)
	})
	fsOps.On("Readlink", "/sys/class/net/pf0vf1/device").
		Return("../../0000:00:00.1", nil)

	sriovOps := utilmocks.NewSriovnetOps(t)
	origSriovOps := util.GetSriovnetOps()
	util.SetSriovnetOpsInst(sriovOps)
	t.Cleanup(func() {
		util.SetSriovnetOpsInst(origSriovOps)
	})
	sriovOps.On("GetUplinkRepresentor", "0000:00:00.1").Return("pf0", nil)
	sriovOps.On("GetVfIndexByPciAddress", "0000:00:00.1").Return(1, nil)
	sriovOps.On("GetVfRepresentor", "pf0", 1).Return("pf0vf1_rep", nil)

	rep, err := gatewayHostOVSInterface(ovsClient, "ovsbr1", "pf0vf1")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(rep).To(gomega.Equal("pf0vf1_rep"))
}

func TestGatewayHostOVSInterfaceResolvesOVSPort(t *testing.T) {
	tests := []struct {
		name        string
		bridges     []*vswitchd.Bridge
		expectedRep string
		expectedErr string
	}{
		{
			name: "gateway interface belongs to the expected bridge",
			bridges: []*vswitchd.Bridge{
				{UUID: "ovsbr1-uuid", Name: "ovsbr1", Ports: []string{"gateway-port-uuid"}},
			},
			expectedRep: "eth1",
		},
		{
			name: "gateway interface belongs to another bridge",
			bridges: []*vswitchd.Bridge{
				{UUID: "ovsbr2-uuid", Name: "ovsbr2", Ports: []string{"gateway-port-uuid"}},
			},
			expectedErr: "gateway interface eth1 belongs to OVS bridge ovsbr2, expected ovsbr1",
		},
		{
			name: "gateway port belongs to multiple bridges",
			bridges: []*vswitchd.Bridge{
				{UUID: "ovsbr1-uuid", Name: "ovsbr1", Ports: []string{"gateway-port-uuid"}},
				{UUID: "ovsbr2-uuid", Name: "ovsbr2", Ports: []string{"gateway-port-uuid"}},
			},
			expectedErr: "failed to resolve OVS bridge for gateway interface eth1: OVSDB corruption",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bridgeUUIDs := make([]string, 0, len(tc.bridges))
			ovsData := []libovsdbtest.TestData{
				&vswitchd.Port{UUID: "gateway-port-uuid", Name: "eth1"},
			}
			for _, bridge := range tc.bridges {
				bridgeUUIDs = append(bridgeUUIDs, bridge.UUID)
				ovsData = append(ovsData, bridge)
			}
			ovsData = append(ovsData, &vswitchd.OpenvSwitch{UUID: "root-ovs", Bridges: bridgeUUIDs})

			ovsClient, ovsCleanup, err := libovsdbtest.NewOVSTestHarness(libovsdbtest.TestSetup{OVSData: ovsData})
			if err != nil {
				t.Fatalf("failed to create OVS test harness: %v", err)
			}
			t.Cleanup(ovsCleanup.Cleanup)

			rep, err := gatewayHostOVSInterface(ovsClient, "ovsbr1", "eth1")
			if tc.expectedErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.expectedErr) {
					t.Fatalf("expected error containing %q, got %v", tc.expectedErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("gatewayHostOVSInterface failed: %v", err)
			}
			if rep != tc.expectedRep {
				t.Fatalf("expected gateway OVS interface %q, got %q", tc.expectedRep, rep)
			}
		})
	}
}

// newDPUUnmanagedBridgeHarness prepares the scaffolding shared by the
// unmanaged bridge configuration tests: a DPU-mode node config restored on
// cleanup, an OVSDB with one bridge holding the eth1 uplink and one
// (Port, Interface) pair per representor name, a fake exec, and a fresh sriovnet mock installed for the test.
func newDPUUnmanagedBridgeHarness(t *testing.T, bridgeName string, bridgeExternalIDs map[string]string,
	repNames ...string) (libovsdbclient.Client, *ovntest.FakeExec, *utilmocks.SriovnetOps) {
	t.Helper()
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	t.Cleanup(func() {
		_ = config.PrepareTestConfig()
		util.ResetRunner()
	})
	config.IPv4Mode = false
	config.OvnKubeNode.Mode = ovntypes.NodeModeDPU

	bridgeUUID := bridgeName + "-uuid"
	portUUIDs := []string{"eth1-port-uuid"}
	ovsData := []libovsdbtest.TestData{
		&vswitchd.Port{UUID: "eth1-port-uuid", Name: "eth1", Interfaces: []string{"eth1-interface-uuid"}},
		&vswitchd.Interface{UUID: "eth1-interface-uuid", Name: "eth1", Type: "system", Ofport: ptr.To(7)},
	}
	for i, repName := range repNames {
		portUUID := repName + "-port-uuid"
		interfaceUUID := repName + "-interface-uuid"
		portUUIDs = append(portUUIDs, portUUID)
		ovsData = append(ovsData,
			&vswitchd.Port{UUID: portUUID, Name: repName, Interfaces: []string{interfaceUUID}},
			&vswitchd.Interface{UUID: interfaceUUID, Name: repName, Type: "system", Ofport: ptr.To(8 + i)},
		)
	}
	ovsData = append(ovsData,
		&vswitchd.OpenvSwitch{UUID: "root-ovs", Bridges: []string{bridgeUUID}},
		&vswitchd.Bridge{
			UUID:        bridgeUUID,
			Name:        bridgeName,
			Ports:       portUUIDs,
			ExternalIDs: bridgeExternalIDs,
		},
	)
	ovsClient, ovsCleanup, err := libovsdbtest.NewOVSTestHarness(libovsdbtest.TestSetup{OVSData: ovsData})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	t.Cleanup(ovsCleanup.Cleanup)

	sriovOps := utilmocks.NewSriovnetOps(t)
	origSriovOps := util.GetSriovnetOps()
	util.SetSriovnetOpsInst(sriovOps)
	t.Cleanup(func() {
		util.SetSriovnetOpsInst(origSriovOps)
	})
	fexec := ovntest.NewFakeExec()
	g.Expect(util.SetExec(fexec)).To(gomega.Succeed())
	return ovsClient, fexec, sriovOps
}

func TestNewUnmanagedBridgeConfigurationResolvesDPUHostRepresentor(t *testing.T) {
	g := gomega.NewWithT(t)
	ovsClient, fexec, sriovOps := newDPUUnmanagedBridgeHarness(t, "ovsbr1",
		map[string]string{"bridge-uplink": "eth1"}, "pfhpf0")
	// FindHostRepresentorByPeerMAC walks the bridge ports in map order and
	// returns on the first match, so expectations for the other ports may
	// legitimately go unused.
	sriovOps.On("GetRepresentorPortFlavour", "eth1").
		Return(sriovnet.PortFlavour(sriovnet.PORT_FLAVOUR_UNKNOWN), fmt.Errorf("not a representor")).
		Maybe()
	sriovOps.On("GetRepresentorPortFlavour", "pfhpf0").
		Return(sriovnet.PortFlavour(sriovnet.PORT_FLAVOUR_PCI_PF), nil)
	sriovOps.On("GetDevlinkPortFunctionMacAddress", "pfhpf0").
		Return(ovntest.MustParseMAC("00:11:22:33:44:55"), nil)

	bridge, err := NewUnmanagedBridgeConfiguration(
		ovsClient,
		"ovsbr1",
		"pf0",
		"node-a",
		"physnet-blue",
		ovntest.MustParseIPNets("172.28.0.2/24"),
		ovntest.MustParseMAC("00:11:22:33:44:55"),
		nil,
	)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "the PF-backed unmanaged bridge configuration must succeed")
	g.Expect(bridge.GetGatewayIfaceRep()).To(gomega.Equal("pfhpf0"),
		"the PF representor must be selected as the gateway representor")
	g.Expect(bridge.GetStaticFDBPort()).To(gomega.Equal("pfhpf0"),
		"the static FDB entry must be pinned to the PF representor")
	g.Expect(bridge.ConfigureBridgePorts()).To(gomega.Succeed())
	g.Expect(bridge.ofPortPhys).To(gomega.Equal("7"))
	g.Expect(bridge.ofPortHost).To(gomega.Equal("8"))
	g.Expect(fexec.CalledMatchesExpected()).To(gomega.BeTrue(), fexec.ErrorDesc())
}

func TestConfigureBridgeVLANWaitsForVSwitchd(t *testing.T) {
	g := gomega.NewWithT(t)
	oldVLAN := config.Gateway.VLANID
	t.Cleanup(func() { config.Gateway.VLANID = oldVLAN })
	config.Gateway.VLANID = 42
	c, cleanup, err := libovsdbtest.NewOVSTestHarness(libovsdbtest.TestSetup{OVSData: []libovsdbtest.TestData{
		&vswitchd.OpenvSwitch{UUID: "root", Bridges: []string{"bridge"}},
		&vswitchd.Bridge{UUID: "bridge", Name: "br-ex", Ports: []string{"port"}},
		&vswitchd.Port{UUID: "port", Name: "br-ex", Interfaces: []string{"iface"}},
		&vswitchd.Interface{UUID: "iface", Name: "br-ex", Type: "internal"},
	}})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	t.Cleanup(cleanup.Cleanup)
	bridge := &BridgeConfiguration{ovsClient: c, bridgeName: "br-ex"}
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		done <- bridge.ConfigureBridgePorts()
	}()
	t.Cleanup(func() {
		stop := libovsdbtest.EmulateVSwitchdConfig(c)
		defer stop()
		<-finished
	})
	g.Eventually(func() int {
		ovs, err := ovsops.GetOpenvSwitch(c)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read configuration sequence after the VLAN update")
		return ovs.NextCfg
	}, time.Second, 10*time.Millisecond).Should(gomega.Equal(1), "the VLAN transaction must request ovs-vswitchd acknowledgement")
	select {
	case err := <-done:
		t.Fatalf("VLAN configuration returned before acknowledgement: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	port, err := ovsops.GetOVSPort(c, "br-ex")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "read the bridge's host port after the VLAN transaction")
	g.Expect(port.Tag).To(gomega.Equal(ptr.To(42)), "the VLAN must be committed before ovs-vswitchd acknowledges it")
	stop := libovsdbtest.EmulateVSwitchdConfig(c)
	defer stop()
	g.Eventually(done, time.Second, 10*time.Millisecond).Should(gomega.Receive(gomega.Succeed()), "VLAN configuration must finish after acknowledgement")
}

// TestNewUnmanagedBridgeConfigurationResolvesDPUHostFunctionRepresentor covers
// the common host VF layout: the host assigns its own VF MAC, so the DPU
// eswitch reports no function MAC for the VF representor and only the published
// host function indices can identify it.
func TestNewUnmanagedBridgeConfigurationResolvesDPUHostFunctionRepresentor(t *testing.T) {
	g := gomega.NewWithT(t)
	ovsClient, fexec, sriovOps := newDPUUnmanagedBridgeHarness(t, "br-hostvf0", nil, "pf0vf0")
	sriovOps.On("GetVfRepresentorDPU", "0", "0").Return("pf0vf0", nil)
	sriovOps.On("GetRepresentorPortFlavour", "eth1").
		Return(sriovnet.PortFlavour(sriovnet.PORT_FLAVOUR_UNKNOWN), fmt.Errorf("not a representor"))
	sriovOps.On("GetRepresentorPortFlavour", "pf0vf0").
		Return(sriovnet.PortFlavour(sriovnet.PORT_FLAVOUR_PCI_VF), nil)
	// The eswitch holds no function MAC for a host assigned VF MAC, so the
	// representor offers no identity to verify against.
	sriovOps.On("GetDevlinkPortFunctionMacAddress", "pf0vf0").
		Return(nil, fmt.Errorf("devlink port function for netdev pf0vf0 does not report a usable hardware address"))

	bridge, err := NewUnmanagedBridgeConfiguration(
		ovsClient,
		"br-hostvf0",
		"enp4s0f0v0",
		"node-a",
		"physnet-blue",
		ovntest.MustParseIPNets("172.28.0.2/24"),
		ovntest.MustParseMAC("4e:68:cd:ae:2b:f5"),
		&uplinkv1alpha1.HostFunction{PFID: 0, VFID: ptr.To(int32(0))},
	)
	g.Expect(err).NotTo(gomega.HaveOccurred(),
		"an unreadable eswitch function MAC must not block gateway representor resolution")
	g.Expect(bridge.GetGatewayIfaceRep()).To(gomega.Equal("pf0vf0"),
		"the representor of the published host function must be selected as the gateway representor")
	g.Expect(bridge.GetStaticFDBPort()).To(gomega.Equal("pf0vf0"),
		"the static FDB entry must be pinned to the host function representor")
	g.Expect(fexec.CalledMatchesExpected()).To(gomega.BeTrue(), fexec.ErrorDesc())
}

// TestDPUGatewayRepresentorFallback covers the non-happy branches of
// dpuGatewayRepresentor: the MAC scan fallback when the host function lookup
// fails or resolves a representor that is not on the bridge, and the combined
// error when both resolution paths fail.
func TestDPUGatewayRepresentorFallback(t *testing.T) {
	hostMAC := ovntest.MustParseMAC("4e:68:cd:ae:2b:f5")
	hostFunction := &uplinkv1alpha1.HostFunction{PFID: 0, VFID: ptr.To(int32(0))}

	// The MAC scan walks the bridge ports in map order, so the eth1 probe may
	// legitimately go unused when pf0vf0 matches first.
	mockUplinkNotARepresentor := func(sriovOps *utilmocks.SriovnetOps) {
		sriovOps.On("GetRepresentorPortFlavour", "eth1").
			Return(sriovnet.PortFlavour(sriovnet.PORT_FLAVOUR_UNKNOWN), fmt.Errorf("not a representor")).
			Maybe()
	}

	t.Run("falls back to the MAC scan when the host function lookup fails", func(t *testing.T) {
		g := gomega.NewWithT(t)
		ovsClient, _, sriovOps := newDPUUnmanagedBridgeHarness(t, "br-hostvf0", nil, "pf0vf0")
		sriovOps.On("GetVfRepresentorDPU", "0", "0").
			Return("", fmt.Errorf("failed to get VF representor"))
		mockUplinkNotARepresentor(sriovOps)
		sriovOps.On("GetRepresentorPortFlavour", "pf0vf0").
			Return(sriovnet.PortFlavour(sriovnet.PORT_FLAVOUR_PCI_VF), nil)
		sriovOps.On("GetDevlinkPortFunctionMacAddress", "pf0vf0").
			Return(hostMAC, nil)

		bridge, err := ovsops.GetBridge(ovsClient, "br-hostvf0")
		g.Expect(err).NotTo(gomega.HaveOccurred())
		rep, err := dpuGatewayRepresentor(ovsClient, bridge, hostFunction, hostMAC, "node-a")
		g.Expect(err).NotTo(gomega.HaveOccurred(),
			"a failed host function lookup must fall back to the MAC scan")
		g.Expect(rep).To(gomega.Equal("pf0vf0"))
	})

	t.Run("falls back to the MAC scan when the resolved representor is not on the bridge", func(t *testing.T) {
		g := gomega.NewWithT(t)
		ovsClient, _, sriovOps := newDPUUnmanagedBridgeHarness(t, "br-hostvf0", nil, "pf0vf0")
		// The indices resolve a representor that is not attached to the
		// uplink bridge, with no eswitch function MAC to veto it early.
		sriovOps.On("GetVfRepresentorDPU", "0", "0").Return("pf9vf9", nil)
		sriovOps.On("GetRepresentorPortFlavour", "pf9vf9").
			Return(sriovnet.PortFlavour(sriovnet.PORT_FLAVOUR_PCI_VF), nil)
		sriovOps.On("GetDevlinkPortFunctionMacAddress", "pf9vf9").
			Return(nil, fmt.Errorf("no usable hardware address"))
		mockUplinkNotARepresentor(sriovOps)
		sriovOps.On("GetRepresentorPortFlavour", "pf0vf0").
			Return(sriovnet.PortFlavour(sriovnet.PORT_FLAVOUR_PCI_VF), nil)
		sriovOps.On("GetDevlinkPortFunctionMacAddress", "pf0vf0").
			Return(hostMAC, nil)

		bridge, err := ovsops.GetBridge(ovsClient, "br-hostvf0")
		g.Expect(err).NotTo(gomega.HaveOccurred())
		rep, err := dpuGatewayRepresentor(ovsClient, bridge, hostFunction, hostMAC, "node-a")
		g.Expect(err).NotTo(gomega.HaveOccurred(),
			"a representor on another bridge must be rejected and fall back to the MAC scan")
		g.Expect(rep).To(gomega.Equal("pf0vf0"))
	})

	t.Run("combines the errors when both resolution paths fail", func(t *testing.T) {
		g := gomega.NewWithT(t)
		ovsClient, _, sriovOps := newDPUUnmanagedBridgeHarness(t, "br-hostvf0", nil, "pf0vf0")
		sriovOps.On("GetVfRepresentorDPU", "0", "0").
			Return("", fmt.Errorf("failed to get VF representor"))
		mockUplinkNotARepresentor(sriovOps)
		// The only representor on the bridge peers with some other host MAC.
		sriovOps.On("GetRepresentorPortFlavour", "pf0vf0").
			Return(sriovnet.PortFlavour(sriovnet.PORT_FLAVOUR_PCI_VF), nil)
		sriovOps.On("GetDevlinkPortFunctionMacAddress", "pf0vf0").
			Return(ovntest.MustParseMAC("00:11:22:33:44:66"), nil)

		bridge, err := ovsops.GetBridge(ovsClient, "br-hostvf0")
		g.Expect(err).NotTo(gomega.HaveOccurred())
		_, err = dpuGatewayRepresentor(ovsClient, bridge, hostFunction, hostMAC, "node-a")
		g.Expect(err).To(gomega.MatchError(util.ErrHostRepresentorNotFound),
			"the MAC scan miss must stay inspectable in the combined error")
		g.Expect(err.Error()).To(gomega.ContainSubstring("host function pf0vf0 did not resolve one either"),
			"the combined error must carry the host function failure as well")
	})
}

func TestNewUnmanagedBridgeConfigurationResolvesDPUHostVFRepresentor(t *testing.T) {
	g := gomega.NewWithT(t)
	// No bridge-uplink external-id: the physical uplink must be derived by
	// skipping the VF representors.
	ovsClient, fexec, sriovOps := newDPUUnmanagedBridgeHarness(t, "br-hostvf0", nil, "pf0vf0", "pf0vf7")
	// The walk returns on the first match (pf0vf7), so the probes of the
	// other ports may legitimately go unused depending on map order.
	sriovOps.On("GetRepresentorPortFlavour", "eth1").
		Return(sriovnet.PortFlavour(sriovnet.PORT_FLAVOUR_UNKNOWN), fmt.Errorf("not a representor")).
		Maybe()
	sriovOps.On("GetRepresentorPortFlavour", "pf0vf0").
		Return(sriovnet.PortFlavour(sriovnet.PORT_FLAVOUR_PCI_VF), nil).
		Maybe()
	sriovOps.On("GetDevlinkPortFunctionMacAddress", "pf0vf0").
		Return(ovntest.MustParseMAC("00:11:22:33:44:66"), nil).
		Maybe()
	sriovOps.On("GetRepresentorPortFlavour", "pf0vf7").
		Return(sriovnet.PortFlavour(sriovnet.PORT_FLAVOUR_PCI_VF), nil)
	sriovOps.On("GetDevlinkPortFunctionMacAddress", "pf0vf7").
		Return(ovntest.MustParseMAC("00:11:22:33:44:55"), nil)

	bridge, err := NewUnmanagedBridgeConfiguration(
		ovsClient,
		"br-hostvf0",
		"enp4s0f0v0",
		"node-a",
		"physnet-blue",
		ovntest.MustParseIPNets("172.28.0.2/24"),
		ovntest.MustParseMAC("00:11:22:33:44:55"),
		nil,
	)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "the VF-backed unmanaged bridge configuration must succeed")
	g.Expect(bridge.GetGatewayIfaceRep()).To(gomega.Equal("pf0vf7"),
		"the VF representor whose peer MAC matches must be selected as the gateway representor")
	g.Expect(bridge.GetStaticFDBPort()).To(gomega.Equal("pf0vf7"),
		"the static FDB entry must be pinned to the matching VF representor")
	g.Expect(fexec.CalledMatchesExpected()).To(gomega.BeTrue(), fexec.ErrorDesc())
}

func TestGatewayWaitsForRepresentorOfport(t *testing.T) {
	g := gomega.NewWithT(t)
	c, cleanup, err := libovsdbtest.NewOVSTestHarness(libovsdbtest.TestSetup{OVSData: []libovsdbtest.TestData{
		&vswitchd.OpenvSwitch{UUID: "root", Bridges: []string{"bridge"}},
		&vswitchd.Bridge{UUID: "bridge", Name: "br-ex", Ports: []string{"patch", "rep"}},
		&vswitchd.Port{UUID: "patch", Name: "patch0", Interfaces: []string{"patch-iface"}},
		&vswitchd.Interface{UUID: "patch-iface", Name: "patch0", Type: "patch", Ofport: ptr.To(3)},
		&vswitchd.Port{UUID: "rep", Name: "rep0", Interfaces: []string{"rep-iface"}},
		&vswitchd.Interface{UUID: "rep-iface", Name: "rep0"},
	}})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	t.Cleanup(cleanup.Cleanup)
	bridge := &BridgeConfiguration{ovsClient: c, bridgeName: "br-ex", gwIfaceRep: "rep0",
		netConfig: map[string]*BridgeUDNConfiguration{"default": {PatchPort: "patch0"}}}
	g.Expect(bridge.IsGatewayReady()).To(gomega.BeFalse(), "ready patch ports must not hide a pending representor")
	iface, err := ovsops.GetOVSInterface(c, "rep0")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	for _, ofport := range []int{-1, 7} {
		iface.Ofport = ptr.To(ofport)
		operations, err := c.Where(iface).Update(iface, &iface.Ofport)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		_, err = ovsops.TransactAndCheck(c, operations)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(bridge.IsGatewayReady()).To(gomega.Equal(ofport > 0))
	}
	g.Expect(bridge.ConfigureBridgePorts()).To(gomega.Succeed())
	g.Expect(bridge.ofPortHost).To(gomega.Equal("7"))
}

func newPatchPortMoveHarness(t *testing.T) (libovsdbclient.Client, *BridgeConfiguration, *BridgeUDNConfiguration) {
	t.Helper()
	g := gomega.NewWithT(t)
	c, cleanup, err := libovsdbtest.NewOVSTestHarness(libovsdbtest.TestSetup{OVSData: []libovsdbtest.TestData{
		&vswitchd.OpenvSwitch{UUID: "root", Bridges: []string{"old-bridge", "new-bridge"}},
		&vswitchd.Bridge{UUID: "old-bridge", Name: "br-old", Ports: []string{"patch"}},
		&vswitchd.Bridge{UUID: "new-bridge", Name: "br-new"},
		&vswitchd.Port{UUID: "patch", Name: "patch-br-new", Interfaces: []string{"patch-iface"}},
		&vswitchd.Interface{UUID: "patch-iface", Name: "patch-br-new", Type: "patch", Ofport: ptr.To(3)},
	}})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	t.Cleanup(cleanup.Cleanup)
	netConfig := &BridgeUDNConfiguration{PatchPort: "patch-br-new"}
	bridge := &BridgeConfiguration{ovsClient: c, bridgeName: "br-new",
		netConfig: map[string]*BridgeUDNConfiguration{"blue": netConfig}}
	return c, bridge, netConfig
}

func TestPatchPortWaitsForTargetBridge(t *testing.T) {
	g := gomega.NewWithT(t)
	c, bridge, netConfig := newPatchPortMoveHarness(t)

	// The localnet name can change before the bridge mapping. OVN first
	// creates the new-named port on the old bridge, then recreates it.
	g.Expect(bridge.SetNetworkOfPatchPort("blue", false)).NotTo(gomega.Succeed(),
		"must not use the old bridge's ofport")
	g.Expect(netConfig.OfPortPatch).To(gomega.BeEmpty())
	g.Expect(bridge.IsGatewayReady()).To(gomega.BeFalse())
	g.Expect(bridge.ConfigureBridgePorts()).NotTo(gomega.Succeed())

	g.Expect(ovsops.DeletePortWithInterfaces(c, "br-old", "patch-br-new")).To(gomega.Succeed())
	g.Expect(bridge.SetNetworkOfPatchPort("blue", false)).NotTo(gomega.Succeed(),
		"must retry while OVN recreates the patch port")
	g.Expect(ovsops.CreateOrUpdateOVSPort(c, "br-new", "patch-br-new",
		&vswitchd.Port{}, &vswitchd.Interface{Type: "patch"})).To(gomega.Succeed())
	iface, err := ovsops.GetOVSInterface(c, "patch-br-new")
	g.Expect(err).NotTo(gomega.HaveOccurred())
	for _, ofport := range []*int{nil, ptr.To(-1)} {
		iface.Ofport = ofport
		operations, err := c.Where(iface).Update(iface, &iface.Ofport)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		_, err = ovsops.TransactAndCheck(c, operations)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(bridge.SetNetworkOfPatchPort("blue", false)).NotTo(gomega.Succeed(),
			"must wait for ovs-vswitchd to assign the new ofport")
		g.Expect(bridge.IsGatewayReady()).To(gomega.BeFalse())
		g.Expect(netConfig.OfPortPatch).To(gomega.BeEmpty())
	}

	iface.Ofport = ptr.To(2)
	operations, err := c.Where(iface).Update(iface, &iface.Ofport)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	_, err = ovsops.TransactAndCheck(c, operations)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(bridge.IsGatewayReady()).To(gomega.BeTrue())
	g.Expect(bridge.SetNetworkOfPatchPort("blue", false)).To(gomega.Succeed())
	g.Expect(netConfig.OfPortPatch).To(gomega.Equal("2"))
	g.Expect(bridge.ConfigureBridgePorts()).To(gomega.Succeed())
}

func TestRefreshUDNPatchPortsWaitsForTargetBridge(t *testing.T) {
	g := gomega.NewWithT(t)
	c, bridge, netConfig := newPatchPortMoveHarness(t)
	netConfig.OfPortPatch = "3"
	bridge.netConfig["green"] = &BridgeUDNConfiguration{PatchPort: "patch-green"}
	g.Expect(ovsops.CreateOrUpdateOVSPort(c, "br-new", "patch-green",
		&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(8)})).
		To(gomega.Succeed(), "create another network's ready patch port")

	client := &replacingPatchPortClient{Client: c}
	bridge.ovsClient = client
	changed, err := bridge.RefreshUDNPatchPorts()
	g.Expect(client.bridgeReads).To(gomega.Equal(1), "index the target bridge once for both patches")
	g.Expect(client.readsBeforeBridge).To(gomega.Equal(2), "check membership after reading both patch interfaces")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "a port on the old bridge is temporarily unassigned")
	g.Expect(changed).To(gomega.Equal(map[string]string{"blue": "3", "green": ""}), "discard the old bridge's cached ofport")
	g.Expect(netConfig.OfPortPatch).To(gomega.BeEmpty(), "do not use an ofport from another bridge")
	g.Expect(bridge.netConfig["green"].OfPortPatch).To(gomega.Equal("8"), "continue refreshing other networks")

	g.Expect(ovsops.DeletePortWithInterfaces(c, "br-old", "patch-br-new")).To(gomega.Succeed(), "remove old patch")
	g.Expect(ovsops.CreateOrUpdateOVSPort(c, "br-new", "patch-br-new",
		&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(2)})).
		To(gomega.Succeed(), "recreate the patch on its target bridge")
	changed, err = bridge.RefreshUDNPatchPorts()
	g.Expect(client.bridgeReads).To(gomega.Equal(2), "read fresh membership after the patch moves")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "refresh the moved port")
	g.Expect(changed).To(gomega.Equal(map[string]string{"blue": ""}), "recover the moved network")
	g.Expect(netConfig.OfPortPatch).To(gomega.Equal("2"), "use the target bridge's ofport")
}

func TestRefreshUDNPatchPortsRejectsDuplicateOfports(t *testing.T) {
	g := gomega.NewWithT(t)
	c, bridge, blue := newPatchPortMoveHarness(t)
	g.Expect(ovsops.DeletePortWithInterfaces(c, "br-old", blue.PatchPort)).To(gomega.Succeed(), "detach the old blue patch")
	blue.OfPortPatch = "9"
	bridge.netConfig["green"] = &BridgeUDNConfiguration{PatchPort: "patch-green", OfPortPatch: "8"}
	bridge.netConfig["red"] = &BridgeUDNConfiguration{PatchPort: "patch-red", OfPortPatch: "6"}
	setPatch := func(name string, port int) {
		t.Helper()
		g.Expect(ovsops.CreateOrUpdateOVSPort(c, "br-new", name, &vswitchd.Port{},
			&vswitchd.Interface{Type: "patch", Ofport: ptr.To(port)})).To(gomega.Succeed(), "set %s to ofport %d", name, port)
	}
	// The two interface reads straddle a move of port 9 from blue to green.
	setPatch(blue.PatchPort, 9)
	setPatch("patch-green", 9)
	setPatch("patch-red", 7)
	changed, err := bridge.RefreshUDNPatchPorts()
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("duplicate ofport 9")), "report the conflicting port")
	g.Expect(changed).To(gomega.Equal(map[string]string{"blue": "9", "green": "8", "red": "6"}), "retire both old owners and refresh the healthy patch")
	g.Expect(blue.OfPortPatch).To(gomega.BeEmpty(), "withdraw the old owner even though its lookup was unchanged")
	g.Expect(bridge.netConfig["green"].OfPortPatch).To(gomega.BeEmpty(), "withhold the new owner while the port is ambiguous")
	g.Expect(bridge.netConfig["red"].OfPortPatch).To(gomega.Equal("7"), "preserve unrelated forwarding")

	iface, err := ovsops.GetOVSInterface(c, blue.PatchPort)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "find blue for the new ofport assignment")
	iface.Ofport = ptr.To(11)
	operations, err := c.Where(iface).Update(iface, &iface.Ofport)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "build the new port assignment")
	_, err = ovsops.TransactAndCheck(c, operations)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "assign the new ofport to blue")
	changed, err = bridge.RefreshUDNPatchPorts()
	g.Expect(err).NotTo(gomega.HaveOccurred(), "accept distinct port assignments on the next refresh")
	g.Expect(changed).To(gomega.Equal(map[string]string{"blue": "", "green": ""}), "restore only the withdrawn networks")
	g.Expect(blue.OfPortPatch).To(gomega.Equal("11"), "publish blue on its new port")
	g.Expect(bridge.netConfig["green"].OfPortPatch).To(gomega.Equal("9"), "publish green as the sole owner of port 9")
}

type replacingPatchPortClient struct {
	libovsdbclient.Client
	replace           func()
	readErr           error
	bridgeReads       int
	interfaceReads    int
	readsBeforeBridge int
}

func (c *replacingPatchPortClient) Where(models ...libovsdbmodel.Model) libovsdbclient.ConditionalAPI {
	if _, ok := models[0].(*vswitchd.Bridge); ok {
		c.bridgeReads++
		c.readsBeforeBridge = c.interfaceReads
	}
	if _, ok := models[0].(*vswitchd.Interface); ok {
		c.interfaceReads++
	}
	api := c.Client.Where(models...)
	if iface, ok := models[0].(*vswitchd.Interface); ok && iface.Name == "patch-br-new" && (c.replace != nil || c.readErr != nil) {
		replace := c.replace
		c.replace = nil
		return &afterPatchPortRead{ConditionalAPI: api, replace: replace, readErr: c.readErr}
	}
	return api
}

type afterPatchPortRead struct {
	libovsdbclient.ConditionalAPI
	replace func()
	readErr error
}

func (c *afterPatchPortRead) List(ctx context.Context, result interface{}) error {
	if c.readErr != nil {
		return c.readErr
	}
	err := c.ConditionalAPI.List(ctx, result)
	if err == nil {
		c.replace()
	}
	return err
}

func TestPatchPortRejectsReplacedInterface(t *testing.T) {
	g := gomega.NewWithT(t)
	c, bridge, netConfig := newPatchPortMoveHarness(t)
	bridge.ovsClient = &replacingPatchPortClient{Client: c, replace: func() {
		// Replace the interface after its old ofport is read, but before
		// the new port's bridge membership is checked.
		g.Expect(ovsops.DeletePortWithInterfaces(c, "br-old", "patch-br-new")).To(gomega.Succeed())
		g.Expect(ovsops.CreateOrUpdateOVSPort(c, "br-new", "patch-br-new",
			&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(2)})).To(gomega.Succeed())
	}}
	g.Expect(bridge.SetNetworkOfPatchPort("blue", false)).NotTo(gomega.Succeed(),
		"must not pair the old interface's ofport with the new port's membership")
	g.Expect(netConfig.OfPortPatch).To(gomega.BeEmpty())
	g.Expect(bridge.SetNetworkOfPatchPort("blue", false)).To(gomega.Succeed())
	g.Expect(netConfig.OfPortPatch).To(gomega.Equal("2"))
}

func TestRefreshUDNPatchPortsRejectsReplacedInterface(t *testing.T) {
	g := gomega.NewWithT(t)
	c, bridge, netConfig := newPatchPortMoveHarness(t)
	netConfig.OfPortPatch = "3"
	bridge.ovsClient = &replacingPatchPortClient{Client: c, replace: func() {
		g.Expect(ovsops.DeletePortWithInterfaces(c, "br-old", "patch-br-new")).To(gomega.Succeed(), "remove old interface")
		g.Expect(ovsops.CreateOrUpdateOVSPort(c, "br-new", "patch-br-new",
			&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(2)})).
			To(gomega.Succeed(), "replace the interface between lookups")
	}}
	changed, err := bridge.RefreshUDNPatchPorts()
	g.Expect(err).NotTo(gomega.HaveOccurred(), "interface replacement is transient")
	g.Expect(changed).To(gomega.Equal(map[string]string{"blue": "3"}), "retire the replaced interface's ofport")
	g.Expect(netConfig.OfPortPatch).To(gomega.BeEmpty(), "do not combine old interface with new port membership")
	changed, err = bridge.RefreshUDNPatchPorts()
	g.Expect(err).NotTo(gomega.HaveOccurred(), "retry after replacement")
	g.Expect(changed).To(gomega.Equal(map[string]string{"blue": ""}), "report the replacement on retry")
	g.Expect(netConfig.OfPortPatch).To(gomega.Equal("2"), "use the new interface's ofport")
}

func TestRefreshUDNPatchPortsRejectsConcurrentRenumber(t *testing.T) {
	g := gomega.NewWithT(t)
	c, bridge, blue := newPatchPortMoveHarness(t)
	g.Expect(ovsops.DeletePortWithInterfaces(c, "br-old", blue.PatchPort)).To(gomega.Succeed(), "remove the old patch")
	g.Expect(ovsops.CreateOrUpdateOVSPort(c, "br-new", blue.PatchPort,
		&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(3)})).To(gomega.Succeed(), "install blue on the target bridge")
	g.Expect(bridge.SetNetworkOfPatchPort("blue", false)).To(gomega.Succeed(), "record the original ofport")
	bridge.ovsClient = &replacingPatchPortClient{Client: c, replace: func() {
		iface, err := ovsops.GetOVSInterface(c, blue.PatchPort)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read the current interface")
		iface.Ofport = ptr.To(8)
		operations, err := c.Where(iface).Update(iface, &iface.Ofport)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "prepare a renumber without replacing the interface")
		_, err = ovsops.TransactAndCheck(c, operations)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "renumber between the interface and bridge reads")
	}}
	changed, err := bridge.RefreshUDNPatchPorts()
	g.Expect(err).NotTo(gomega.HaveOccurred(), "an in-flight renumber is transient")
	g.Expect(changed).To(gomega.Equal(map[string]string{"blue": "3"}), "retire the old number during this pass")
	g.Expect(blue.OfPortPatch).To(gomega.BeEmpty(), "withhold the unstable assignment")
	g.Expect(bridge.SetNetworkOfPatchPort("blue", true)).NotTo(gomega.Succeed(), "a setup retry cannot hide a withdrawn patch")
	changed, err = bridge.RefreshUDNPatchPorts()
	g.Expect(err).NotTo(gomega.HaveOccurred(), "read the stable assignment")
	g.Expect(changed).To(gomega.Equal(map[string]string{"blue": ""}), "report the return for bypass replay")
	g.Expect(blue.OfPortPatch).To(gomega.Equal("8"), "use the new number")
	g.Expect(bridge.SetNetworkOfPatchPort("blue", true)).To(gomega.Succeed(), "resume setup after refresh")
}

func TestRefreshUDNPatchPortsContinuesAfterLookupError(t *testing.T) {
	g := gomega.NewWithT(t)
	c, bridge, netConfig := newPatchPortMoveHarness(t)
	netConfig.OfPortPatch = "3"
	bridge.netConfig["green"] = &BridgeUDNConfiguration{PatchPort: "patch-green"}
	g.Expect(ovsops.CreateOrUpdateOVSPort(c, "br-new", "patch-green",
		&vswitchd.Port{}, &vswitchd.Interface{Type: "patch", Ofport: ptr.To(8)})).To(gomega.Succeed(), "create a healthy patch alongside the failed lookup")
	bridge.ovsClient = &replacingPatchPortClient{Client: c, readErr: fmt.Errorf("injected interface read failure")}

	changed, err := bridge.RefreshUDNPatchPorts()
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("injected interface read failure")), "report the failed interface lookup")
	g.Expect(changed).To(gomega.Equal(map[string]string{"blue": "3", "green": ""}), "report withdrawals even if a lookup fails")
	g.Expect(netConfig.OfPortPatch).To(gomega.BeEmpty(), "retire the unverifiable port")
	g.Expect(bridge.netConfig["green"].OfPortPatch).To(gomega.Equal("8"), "refresh the other network")
}
