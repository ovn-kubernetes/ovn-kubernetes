// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package cni

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"

	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"

	ovncnitypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/cni/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	ovsops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	utilmocks "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/mocks"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/vswitchd"
)

func TestDeletePortIncompleteMonitor(t *testing.T) {
	for _, gap := range []string{"port", "interface", "bridge", "membership", "port-uuid"} {
		for _, deviceID := range []string{"", "0000:c5:03.1"} {
			t.Run(gap+"/"+deviceID, func(t *testing.T) {
				require.NoError(t, config.PrepareTestConfig(), "initialize the OVS monitor test configuration")
				t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig(), "reset the OVS monitor test configuration") })
				const sandbox = "sandbox-0123456789"
				ids := map[string]string{"sandbox": sandbox}
				if deviceID != "" {
					ids["vf-netdev-name"] = "vf0"
				}
				c, _ := newShimOVSTestServer(t, []libovsdbtest.TestData{
					&vswitchd.OpenvSwitch{UUID: "root", Bridges: []string{"bridge", "external"}},
					&vswitchd.Bridge{UUID: "bridge", Name: "br-int", Ports: []string{"port"}},
					// Without the br-int name filter, br-ex would satisfy the port exclusion check.
					&vswitchd.Bridge{UUID: "external", Name: "br-ex"},
					&vswitchd.Port{UUID: "port", Name: "rep0", Interfaces: []string{"iface"}},
					&vswitchd.Interface{UUID: "iface", Name: "rep0", ExternalIDs: ids},
				})
				oldNetlink, oldSriov := util.GetNetLinkOps(), util.GetSriovnetOps()
				links := new(utilmocks.NetLinkOps)
				util.SetNetLinkOpMockInst(links)
				sriov := new(utilmocks.SriovnetOps)
				util.SetSriovnetOpsInst(sriov)
				t.Cleanup(func() {
					util.SetNetLinkOpMockInst(oldNetlink)
					util.SetSriovnetOpsInst(oldSriov)
				})
				pr := &PodRequest{Command: CNIDel, SandboxID: sandbox, netName: types.DefaultNetworkName,
					Netns: "/proc/self/ns/net", IfName: "eth0", CNIConf: &ovncnitypes.NetConf{DeviceID: deviceID}}
				stale := &incompleteTopologyClient{Client: c, gap: gap}
				err := pr.deletePort(stale, "rep0", "ns", "pod")
				if deviceID == "" {
					require.NoError(t, err, "veth teardown remains best effort with incomplete topology")
				} else {
					require.ErrorContains(t, err, "retry VF cleanup", "incomplete VF topology must be retried")
					// Exercise the runtime-facing return as well as deletePort.
					links.On("LinkByName", "eth0").Return(nil, fmt.Errorf("container link absent")).Maybe()
					sriov.On("GetUplinkRepresentor", deviceID).Return("uplink", nil)
					sriov.On("GetVfIndexByPciAddress", deviceID).Return(1, nil)
					sriov.On("GetVfRepresentor", "uplink", 1).Return("rep0", nil)
					err = (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, stale, &PodInterfaceInfo{}, nil, nil)
					require.ErrorContains(t, err, "retry VF cleanup", "DEL must report the incomplete VF topology")
				}
				links.AssertNotCalled(t, "LinkByName", "rep0")
				links.AssertNotCalled(t, "LinkSetDown", mock.Anything)
				_, err = ovsops.GetOVSPort(c, "rep0")
				require.NoError(t, err, "an incomplete monitor must not remove the port")
				links.On("LinkByName", "rep0").Return(nil, fmt.Errorf("host link absent")).Once()
				require.NoError(t, pr.deletePort(c, "rep0", "ns", "pod"), "retry after the monitor catches up")
				requirePortRemoved(t, c, "rep0", "the retry must remove the representor port")
				links.AssertExpectations(t)
			})
		}
	}
}

func TestSandboxSweepSkipsBondMember(t *testing.T) {
	pr := &PodRequest{Command: CNIDel, SandboxID: vethDelSandbox, IfName: "eth0",
		netName: types.DefaultNetworkName, CNIConf: &ovncnitypes.NetConf{}}
	c, _ := newShimOVSTestServer(t, []libovsdbtest.TestData{
		&vswitchd.OpenvSwitch{UUID: "root", Bridges: []string{"bridge"}},
		&vswitchd.Bridge{UUID: "bridge", Name: "br-int", Ports: []string{"bond"}},
		&vswitchd.Port{UUID: "bond", Name: "bond0", Interfaces: []string{"first", "second"}},
		&vswitchd.Interface{UUID: "first", Name: "rep0", ExternalIDs: map[string]string{"sandbox": pr.SandboxID, "vf-netdev-name": "vf0"}},
		&vswitchd.Interface{UUID: "second", Name: "rep1"},
	})
	for attempt := 1; attempt <= 2; attempt++ {
		err := (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil)
		require.NoError(t, err, "default DEL attempt %d must skip rep0 in bond0 without retry", attempt)
	}
	remaining, err := pr.hasUnsweptInterfaces(c, nil)
	require.NoError(t, err, "check bond membership after a missed sweep")
	require.False(t, remaining, "bond0 must not block DEL when the monitor misses rep0")
	bond, err := ovsops.GetOVSPort(c, "bond0")
	require.NoError(t, err, "the sweep must preserve bond0")
	require.Len(t, bond.Interfaces, 2, "both interfaces must remain in bond0")
}

func TestSandboxSweepRetriesUnmarkedRepresentor(t *testing.T) {
	pr, c, links := newVFDelFixture(t, types.DefaultNetworkName)
	pr.CNIConf.DeviceID = "" // The default veth provides no device information for the primary UDN.
	require.NoError(t, ovsops.DeletePortWithInterfaces(c, "br-int", "rep0"), "isolate the unmarked port's monitor failure")
	ops, err := ovsops.CreateOrUpdateOVSPortOps(c, nil, "br-int", "udn-rep", &vswitchd.Port{}, &vswitchd.Interface{
		ExternalIDs: map[string]string{"sandbox": pr.SandboxID, "pod-if-name": primaryUDNIfName, types.NADExternalID: "ns/blue"},
	})
	require.NoError(t, err, "build the primary UDN port without VF markers")
	_, err = ovsops.TransactAndCheck(c, ops)
	require.NoError(t, err, "add the primary UDN representor to br-int")
	require.Eventually(t, func() bool {
		_, lookupErr := ovsops.GetOVSInterface(c, "udn-rep")
		return lookupErr == nil
	}, time.Second, time.Millisecond, "the sweep must see the Interface before simulating a missing Port")
	stale := &incompleteTopologyClient{Client: c, gap: "port"}
	links.On("LinkByName", "udn-rep").Return(nil, errors.New("netlink lookup failed")).Once()
	_, err = pr.deleteSandboxPorts(stale)
	require.ErrorContains(t, err, "retry VF cleanup", "a failed link lookup must not mask a missing Port row")

	rep := &netlink.Device{LinkAttrs: netlink.LinkAttrs{Name: "udn-rep"}}
	links.On("LinkByName", "udn-rep").Return(rep, nil).Times(3)
	for _, gap := range []string{"port", "port-uuid"} {
		stale.gap = gap
		_, err = pr.deleteSandboxPorts(stale)
		require.ErrorContains(t, err, "retry VF cleanup", "monitor gap %s must not hide the unmarked representor", gap)
	}
	links.AssertNotCalled(t, "LinkSetDown", mock.Anything)

	links.On("LinkSetDown", rep).Return(nil).Once()
	_, err = pr.deleteSandboxPorts(c)
	require.NoError(t, err, "retry the sweep after the Port monitor catches up")
	_, err = ovsops.GetOVSInterfaceFromDB(context.Background(), c, "udn-rep")
	require.ErrorIs(t, err, client.ErrNotFound, "the retry must remove the unmarked representor from OVS")
	links.AssertNotCalled(t, "LinkDelete", rep)
	links.AssertExpectations(t)
}

type incompleteTopologyClient struct {
	client.Client
	gap string
}

func (c *incompleteTopologyClient) Where(rows ...model.Model) client.ConditionalAPI {
	return &incompleteTopologyQuery{ConditionalAPI: c.Client.Where(rows...), gap: c.gap}
}

type incompleteTopologyQuery struct {
	client.ConditionalAPI
	gap string
}

func (q *incompleteTopologyQuery) List(ctx context.Context, result interface{}) error {
	if err := q.ConditionalAPI.List(ctx, result); err != nil {
		return err
	}
	switch rows := result.(type) {
	case *[]*vswitchd.Port:
		switch q.gap {
		case "port":
			*rows = nil
		case "port-uuid":
			// OVS replaced the Port but kept the same Interface.
			for _, port := range *rows {
				port.UUID = "12345678-1234-1234-1234-123456789abc"
			}
		case "interface":
			for _, port := range *rows {
				port.Interfaces = []string{"previous-interface-uuid"}
			}
		}
	case *[]*vswitchd.Bridge:
		if q.gap == "bridge" {
			*rows = nil
		} else if q.gap == "membership" {
			for _, bridge := range *rows {
				bridge.Ports = nil
			}
		}
	}
	return nil
}
