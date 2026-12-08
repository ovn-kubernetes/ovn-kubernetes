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
	for _, gap := range []string{"port", "interface", "bridge", "membership"} {
		for _, deviceID := range []string{"", "0000:c5:03.1"} {
			t.Run(gap+"/"+deviceID, func(t *testing.T) {
				require.NoError(t, config.PrepareTestConfig())
				t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig()) })
				const sandbox = "sandbox-0123456789"
				c, _ := newShimOVSTestServer(t, []libovsdbtest.TestData{
					&vswitchd.OpenvSwitch{UUID: "root", Bridges: []string{"bridge"}},
					&vswitchd.Bridge{UUID: "bridge", Name: "br-int", Ports: []string{"port"}},
					&vswitchd.Port{UUID: "port", Name: "rep0", Interfaces: []string{"iface"}},
					&vswitchd.Interface{UUID: "iface", Name: "rep0", ExternalIDs: map[string]string{"sandbox": sandbox}},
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
				if deviceID == "" || gap == "membership" {
					require.NoError(t, err, "veth teardown and ports outside br-int remain best effort")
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
				require.Eventually(t, func() bool {
					_, err := ovsops.GetOVSPort(c, "rep0")
					return errors.Is(err, client.ErrNotFound)
				}, time.Second, time.Millisecond, "the retry must remove the representor port")
				links.AssertExpectations(t)
			})
		}
	}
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
