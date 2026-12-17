// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package cni

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"

	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	ovncnitypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/cni/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	ovsops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	utilmocks "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/mocks"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/vswitchd"
)

func requirePortCount(t *testing.T, c client.Client, want int, msgAndArgs ...any) {
	t.Helper()
	require.Eventually(t, func() bool {
		return len(c.Cache().Table(vswitchd.PortTable).Rows()) == want
	}, time.Second, time.Millisecond, msgAndArgs...)
}

func requirePortRemoved(t *testing.T, c client.Client, name string, msgAndArgs ...any) {
	t.Helper()
	require.Eventually(t, func() bool {
		_, err := ovsops.GetOVSPort(c, name)
		return errors.Is(err, client.ErrNotFound)
	}, time.Second, time.Millisecond, msgAndArgs...)
}

func readQoSRows(t *testing.T, c client.Client, msgAndArgs ...any) []ovsdb.Row {
	t.Helper()
	rows, err := ovsops.TransactAndCheck(c, []ovsdb.Operation{{Op: ovsdb.OperationSelect, Table: vswitchd.QoSTable}})
	require.NoError(t, err, msgAndArgs...)
	return rows[0].Rows
}

func newVFDelFixture(t *testing.T, network string) (*PodRequest, client.Client, *utilmocks.NetLinkOps) {
	t.Helper()
	return newVFDelFixtureOnBridge(t, network, "br-int")
}

func newVFDelFixtureOnBridge(t *testing.T, network, bridge string) (*PodRequest, client.Client, *utilmocks.NetLinkOps) {
	t.Helper()
	require.NoError(t, config.PrepareTestConfig(), "initialize VF DEL test configuration")
	t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig(), "reset VF DEL test configuration") })
	// A VF representor must be resolved by device ID even with a short sandbox ID.
	const sandbox = "vf-del"
	ids := map[string]string{"sandbox": sandbox, "vf-netdev-name": "vf0"}
	if network != types.DefaultNetworkName {
		// net1 is the second attachment of the same NAD.
		ids["pod-if-name"] = "net1"
		ids[types.NADExternalID] = util.GetIndexedNADKey("ns/"+network, 1)
	}
	qos := "port_qos"
	root := &vswitchd.OpenvSwitch{UUID: "root", Bridges: []string{"bridge"}}
	data := []libovsdbtest.TestData{
		root,
		&vswitchd.Bridge{UUID: "bridge", Name: bridge, Ports: []string{"port"}},
		&vswitchd.Port{UUID: "port", Name: "rep0", Interfaces: []string{"iface"}, QOS: &qos},
		&vswitchd.Interface{UUID: "iface", Name: "rep0", ExternalIDs: ids},
		&vswitchd.QoS{UUID: qos, Type: "linux-htb", ExternalIDs: map[string]string{"sandbox": sandbox}},
		&vswitchd.QoS{UUID: "orphan", Type: "linux-htb", ExternalIDs: map[string]string{"sandbox": sandbox}},
	}
	if bridge != "br-int" {
		root.Bridges = append(root.Bridges, "integration")
		data = append(data, &vswitchd.Bridge{UUID: "integration", Name: "br-int"})
	}
	c, _ := newShimOVSTestServer(t, data)
	originalSriov, originalNetlink := util.GetSriovnetOps(), util.GetNetLinkOps()
	t.Cleanup(func() {
		util.SetSriovnetOpsInst(originalSriov)
		util.SetNetLinkOpMockInst(originalNetlink)
	})
	sriovOps := new(utilmocks.SriovnetOps)
	sriovOps.On("GetUplinkRepresentor", "0000:c5:03.1").Return("uplink", nil)
	sriovOps.On("GetVfIndexByPciAddress", "0000:c5:03.1").Return(1, nil)
	sriovOps.On("GetVfRepresentor", "uplink", 1).Return("rep0", nil)
	util.SetSriovnetOpsInst(sriovOps)
	links := new(utilmocks.NetLinkOps)
	links.On("LinkByName", "rep0").Return(nil, fmt.Errorf("link absent")).Maybe()
	links.On("ConntrackDeleteFilters", mock.Anything, mock.Anything, mock.Anything).Return(uint(1), nil).Maybe()
	util.SetNetLinkOpMockInst(links)
	pr := &PodRequest{
		Command: CNIDel, PodNamespace: "ns", PodName: "pod", SandboxID: sandbox,
		IfName: "net1", Netns: filepath.Join(t.TempDir(), "gone"), netName: network,
		CNIConf: &ovncnitypes.NetConf{DeviceID: "0000:c5:03.1"},
	}
	pr.CNIConf.PrevResult = &current.Result{CNIVersion: "1.0.0", IPs: []*current.IPConfig{{
		Address: net.IPNet{IP: net.ParseIP("10.0.0.5"), Mask: net.CIDRMask(24, 32)},
	}}}
	return pr, c, links
}

func TestUnconfigureVFWithoutNamespace(t *testing.T) {
	for _, network := range []string{types.DefaultNetworkName, "blue"} {
		t.Run(network, func(t *testing.T) {
			pr, c, links := newVFDelFixture(t, network)
			info := &PodInterfaceInfo{}
			ops := &defaultPodRequestInterfaceOps{}
			require.NoError(t, ops.UnconfigureInterface(pr, c, info, nil, nil), "initial VF DEL must succeed after the namespace is gone")
			requirePortCount(t, c, 0, "initial VF DEL must remove the representor port")
			require.Empty(t, readQoSRows(t, c, "read QoS rows after the initial VF DEL"), "both referenced and orphaned QoS must be removed")
			require.NoError(t, ops.UnconfigureInterface(pr, c, info, nil, nil), "DEL remains idempotent")
			links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 0)
		})
	}
}

func TestVFIODeleteFlushesConntrack(t *testing.T) {
	pr, c, links := newVFDelFixture(t, types.DefaultNetworkName)
	pr.IsVFIO = true
	err := (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil)
	require.NoError(t, err, "VFIO DEL must succeed without opening a container namespace")
	links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 1)
}

func TestUnconfigureVFRejectsReusedRepresentor(t *testing.T) {
	pr, c, links := newVFDelFixture(t, "blue")
	iface, err := ovsops.GetOVSInterface(c, "rep0")
	require.NoError(t, err, "read the representor interface before simulating VF reuse")
	iface.ExternalIDs["sandbox"] = "new-sandbox"
	ops, err := c.Where(iface).Update(iface, &iface.ExternalIDs)
	require.NoError(t, err, "build the representor ownership update")
	_, err = ovsops.TransactAndCheck(c, ops)
	require.NoError(t, err, "assign the representor to the new sandbox")
	require.NoError(t, (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil),
		"DEL for the old sandbox must succeed after VF reuse")
	_, err = ovsops.GetOVSPort(c, "rep0")
	require.NoError(t, err, "the new sandbox's representor port must survive the old DEL")
	links.AssertNotCalled(t, "LinkByName", mock.Anything)
	links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 0)
}

func TestUnconfigureDefaultVFAlsoCleansSandboxPorts(t *testing.T) {
	pr, c, links := newVFDelFixture(t, types.DefaultNetworkName)
	info := &PodInterfaceInfo{}
	ops, err := ovsops.CreateOrUpdateOVSPortOps(c, nil, "br-int", "udn-veth", &vswitchd.Port{}, &vswitchd.Interface{
		ExternalIDs: map[string]string{"sandbox": pr.SandboxID, "pod-if-name": primaryUDNIfName, types.NADExternalID: "ns/blue"},
	})
	require.NoError(t, err, "build operations to add the primary UDN veth port")
	ops, err = ovsops.CreateOrUpdateOVSPortOps(c, ops, "br-int", "secondary-rep", &vswitchd.Port{}, &vswitchd.Interface{
		ExternalIDs: map[string]string{"sandbox": pr.SandboxID, "pod-if-name": "net2", types.NADExternalID: "ns/red"},
	})
	require.NoError(t, err, "build operations to add the unmarked secondary representor port")
	_, err = ovsops.TransactAndCheck(c, ops)
	require.NoError(t, err, "add the primary UDN and secondary ports to br-int")
	udnLink := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "udn-veth"}}
	links.On("LinkByName", "udn-veth").Return(udnLink, nil).Once()
	links.On("LinkDelete", udnLink).Return(nil).Once()
	// A vhost-vDPA representor has neither vf-netdev-name nor vf-is-vfio.
	secondaryRep := &netlink.Device{LinkAttrs: netlink.LinkAttrs{Name: "secondary-rep"}}
	links.On("LinkByName", "secondary-rep").Return(secondaryRep, nil).Once()
	links.On("LinkSetDown", secondaryRep).Return(nil).Once()
	require.NoError(t, (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, info, nil, nil),
		"default VF DEL must succeed with primary and secondary attachments")
	requirePortCount(t, c, 0, "default VF DEL must remove the default, primary UDN and leftover secondary ports")
	links.AssertNotCalled(t, "LinkDelete", secondaryRep)
	links.AssertNotCalled(t, "LinkSetDown", udnLink)
	links.AssertExpectations(t)
}

type sweepLockClient struct {
	client.Client
	lockStarted chan struct{}
}

func (c *sweepLockClient) CurrentEndpoint() string {
	// LockOVSInterfaces needs the socket path after the sweep selects rep0.
	close(c.lockStarted)
	return c.Client.CurrentEndpoint()
}

func TestSandboxSweepWaitsForReclaimedRepresentor(t *testing.T) {
	for _, podIfName := range []string{primaryUDNIfName, "net2"} {
		t.Run(podIfName, func(t *testing.T) {
			pr, c, links := newVFDelFixture(t, types.DefaultNetworkName)
			pr.CNIConf.DeviceID = "" // The default veth request has no VF DeviceID.
			representor, err := ovsops.GetOVSInterface(c, "rep0")
			require.NoError(t, err, "read the representor before updating its attachment metadata")
			representor.ExternalIDs["pod-if-name"] = podIfName
			representor.ExternalIDs[types.NADExternalID] = "ns/blue"
			if podIfName != primaryUDNIfName {
				delete(representor.ExternalIDs, "vf-netdev-name")
				// DEL identifies this representor before ADD reclaims it under the lock.
				links.On("LinkByName", "rep0").Unset()
				links.On("LinkByName", "rep0").Return(&netlink.Device{LinkAttrs: netlink.LinkAttrs{Name: "rep0"}}, nil).Once()
			}
			metadataOps, err := c.Where(representor).Update(representor, &representor.ExternalIDs)
			require.NoError(t, err, "build the representor metadata update")
			_, err = ovsops.TransactAndCheck(c, metadataOps)
			require.NoError(t, err, "record the representor's attachment")
			require.Eventually(t, func() bool {
				iface, getErr := ovsops.GetOVSInterface(c, "rep0")
				return getErr == nil && iface.ExternalIDs["pod-if-name"] == podIfName
			}, time.Second, time.Millisecond, "wait for the updated attachment metadata in the monitor")
			release, err := ovsops.LockOVSInterfaces(context.Background(), c, "rep0")
			require.NoError(t, err, "acquire representor lock before simulating VF reuse")
			sweep := &sweepLockClient{Client: c, lockStarted: make(chan struct{})}
			done := make(chan error, 1)
			workerDone := make(chan struct{})
			t.Cleanup(func() {
				release()
				<-workerDone
			})
			go func() {
				defer close(workerDone)
				_, sweepErr := pr.deleteSandboxPorts(sweep)
				done <- sweepErr
			}()
			// Transferring ownership before DEL selects rep0 would let an empty sweep pass.
			select {
			case <-sweep.lockStarted:
			case sweepErr := <-done:
				t.Fatalf("sandbox cleanup finished before attempting the representor lock: %v", sweepErr)
			case <-time.After(types.OVSDBTimeout):
				t.Fatal("sandbox cleanup did not attempt the representor lock")
			}
			iface, err := ovsops.GetOVSInterface(c, "rep0")
			require.NoError(t, err, "read the representor while DEL waits for the lock")
			iface.ExternalIDs["sandbox"] = "new-sandbox"
			ops, err := c.Where(iface).Update(iface, &iface.ExternalIDs)
			require.NoError(t, err, "build the sandbox ownership update for the reclaimed VF")
			_, err = ovsops.TransactAndCheck(c, ops)
			require.NoError(t, err, "transfer representor ownership before releasing the lock")
			release()
			select {
			case err = <-done:
				require.NoError(t, err, "finish cleanup after the representor lock is released")
			case <-time.After(types.OVSDBTimeout):
				t.Fatal("sandbox cleanup did not finish after releasing the lock")
			}
			retained, err := ovsops.GetOVSInterfaceFromDB(context.Background(), c, "rep0")
			require.NoError(t, err, "read representor after the new sandbox claims it")
			require.Equal(t, "new-sandbox", retained.ExternalIDs["sandbox"], "cleanup must preserve the reclaimed representor")
			if podIfName == primaryUDNIfName {
				links.AssertNotCalled(t, "LinkByName", mock.Anything)
			} else {
				links.AssertNumberOfCalls(t, "LinkByName", 1)
			}
			links.AssertNotCalled(t, "LinkSetDown", mock.Anything)
			links.AssertNotCalled(t, "LinkDelete", mock.Anything)
		})
	}
}

func TestUnconfigureDefaultVFContinuesAfterLookupFailure(t *testing.T) {
	pr, c, links := newVFDelFixture(t, types.DefaultNetworkName)
	info := &PodInterfaceInfo{}
	err := (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, &vfDelSandboxListErrorClient{Client: c}, info, nil, nil)
	require.ErrorContains(t, err, "unexpected sandbox interface scan", "DEL must report the failed primary UDN lookup")
	requirePortCount(t, c, 0, "the default VF port must still be removed after the primary UDN lookup fails")
	links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 0)
}

func TestSecondaryVFDelAfterDefaultSweep(t *testing.T) {
	pr, c, links := newVFDelFixture(t, "blue")
	pr.nadName = "ns/blue"
	sriovOps := new(utilmocks.SriovnetOps)
	sriovOps.On("GetUplinkRepresentor", pr.CNIConf.DeviceID).Return("", os.ErrNotExist).Twice()
	util.SetSriovnetOpsInst(sriovOps)
	ops := &defaultPodRequestInterfaceOps{}
	info := &PodInterfaceInfo{}
	err := ops.UnconfigureInterface(pr, c, info, nil, nil)
	require.ErrorIs(t, err, os.ErrNotExist, "secondary DEL must report the unresolved representor")
	_, err = ovsops.GetOVSInterfaceFromDB(t.Context(), c, "rep0")
	require.NoError(t, err, "secondary DEL must leave unresolved ports for the default sweep")
	links.AssertNotCalled(t, "LinkByName", mock.Anything)
	require.Len(t, readQoSRows(t, c, "read QoS after the representor lookup failure"), 1, "only the referenced QoS row should remain")

	// Multus continues to default DEL before retrying the failed secondary.
	defaultReq := *pr
	defaultReq.netName, defaultReq.IfName = types.DefaultNetworkName, "eth0"
	defaultReq.CNIConf = &ovncnitypes.NetConf{}
	require.NoError(t, ops.UnconfigureInterface(&defaultReq, c, info, nil, nil), "default DEL must sweep the secondary port")
	_, err = ovsops.GetOVSInterfaceFromDB(t.Context(), c, "rep0")
	require.ErrorIs(t, err, client.ErrNotFound, "the default sweep must remove the stale representor")
	require.NoError(t, ops.UnconfigureInterface(pr, c, info, nil, nil), "secondary DEL must succeed after the sweep")
	links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 0)
	sriovOps.AssertExpectations(t)
}

func TestDefaultVFDelRetriesMissedPort(t *testing.T) {
	pr, c, links := newVFDelFixture(t, types.DefaultNetworkName)
	failure := errors.New("representor sysfs unavailable")
	sriovOps := new(utilmocks.SriovnetOps)
	sriovOps.On("GetUplinkRepresentor", pr.CNIConf.DeviceID).Return("", failure)
	util.SetSriovnetOpsInst(sriovOps)
	ops := &defaultPodRequestInterfaceOps{}
	info := &PodInterfaceInfo{}
	stale := &interfaceLookupErrorClient{Client: c} // The monitor returns no rows.
	dbErr := errors.New("OVSDB read failed")
	unavailable := &vfDelErrorClient{Client: stale, stage: "read", err: dbErr}
	err := ops.UnconfigureInterface(pr, unavailable, info, nil, nil)
	require.ErrorIs(t, err, failure, "an unconfirmed sweep must preserve the lookup error")
	require.ErrorIs(t, err, dbErr, "DEL must also report the OVSDB failure")

	err = ops.UnconfigureInterface(pr, stale, info, nil, nil)
	require.ErrorIs(t, err, failure, "OVSDB still has a port the monitor missed")
	links.AssertNotCalled(t, "LinkByName", mock.Anything)
	require.NoError(t, ops.UnconfigureInterface(pr, c, info, nil, nil), "a successful sweep must clear the lookup error")
	_, err = ovsops.GetOVSInterfaceFromDB(t.Context(), c, "rep0")
	require.ErrorIs(t, err, client.ErrNotFound, "the sweep must remove the unresolved default VF")
	links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 0)
}

func TestVFDelSkipsPortOutsideBrInt(t *testing.T) {
	for _, network := range []string{types.DefaultNetworkName, "blue"} {
		t.Run(network, func(t *testing.T) {
			pr, c, links := newVFDelFixtureOnBridge(t, network, "br-other")
			sriovOps := new(utilmocks.SriovnetOps)
			sriovOps.On("GetUplinkRepresentor", pr.CNIConf.DeviceID).Return("", os.ErrNotExist).Once()
			util.SetSriovnetOpsInst(sriovOps)
			err := (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil)
			require.NoError(t, err, "a port on another bridge must not block DEL")
			bridge, err := ovsops.GetPortBridge(c, "rep0")
			require.NoError(t, err, "the port must remain attached")
			require.Equal(t, "br-other", bridge.Name, "DEL must preserve the foreign bridge's port")
			links.AssertNotCalled(t, "LinkByName", "rep0")
			sriovOps.AssertExpectations(t)
		})
	}
}

func TestUnconfigureWithMissingAuxiliaryDevice(t *testing.T) {
	originalSriov := util.GetSriovnetOps()
	pr, c, links := newVFDelFixture(t, types.DefaultNetworkName)
	util.SetSriovnetOpsInst(originalSriov)
	pr.CNIConf.DeviceID = "ovn_kubernetes_test.sf.0"

	ops := &defaultPodRequestInterfaceOps{}
	info := &PodInterfaceInfo{}
	require.NoError(t, ops.UnconfigureInterface(pr, c, info, nil, nil), "DEL must clean up a permanently removed SF")
	_, err := ovsops.GetOVSInterfaceFromDB(t.Context(), c, "rep0")
	require.ErrorIs(t, err, client.ErrNotFound, "the removed SF must have no remaining OVS interface")
	require.NoError(t, ops.UnconfigureInterface(pr, c, info, nil, nil), "repeated DEL must succeed after the SF and port are gone")
	links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 0)
}

func TestUnconfigureDefaultVFContinuesAfterPortFailure(t *testing.T) {
	pr, c, links := newVFDelFixture(t, types.DefaultNetworkName)
	info := &PodInterfaceInfo{}
	portOps, err := ovsops.CreateOrUpdateOVSPortOps(c, nil, "br-int", "udn-veth", &vswitchd.Port{}, &vswitchd.Interface{
		ExternalIDs: map[string]string{"sandbox": pr.SandboxID, "pod-if-name": primaryUDNIfName, types.NADExternalID: "ns/blue"},
	})
	require.NoError(t, err, "build operations to add the primary UDN veth port")
	_, err = ovsops.TransactAndCheck(c, portOps)
	require.NoError(t, err, "add the primary UDN veth port to br-int")
	links.On("LinkByName", "udn-veth").Return(nil, fmt.Errorf("host link absent")).Once()
	iface, err := ovsops.GetOVSInterface(c, "rep0")
	require.NoError(t, err, "read the default VF interface UUID for error injection")
	failure := fmt.Errorf("injected representor delete failure")
	failingClient := &sandboxPortDeleteErrorClient{Client: c, uuid: iface.UUID, err: failure}
	err = (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, failingClient, info, nil, nil)
	require.ErrorIs(t, err, failure, "initial DEL must report the default VF port deletion failure")
	_, err = ovsops.GetOVSPort(c, "rep0")
	require.NoError(t, err, "the default VF port must remain for retry")
	requirePortRemoved(t, c, "udn-veth", "initial DEL must remove the primary UDN port even if default VF port deletion fails")
	require.NoError(t, (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, info, nil, nil),
		"default VF DEL must succeed on retry after the deletion failure clears")
	requirePortCount(t, c, 0, "retry must remove the remaining default VF port")
	links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 0)
}

type sandboxPortDeleteErrorClient struct {
	client.Client
	uuid string
	err  error
}

func (c *sandboxPortDeleteErrorClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	for _, op := range ops {
		if op.Op == ovsdb.OperationDelete && op.Table == vswitchd.InterfaceTable {
			for _, condition := range op.Where {
				if condition.Column == "_uuid" && condition.Value == (ovsdb.UUID{GoUUID: c.uuid}) {
					return nil, c.err
				}
			}
		}
	}
	return c.Client.Transact(ctx, ops...)
}

func TestUnconfigureDefaultVethCleansSandboxPorts(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig(), "initialize default veth DEL test configuration")
	t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig(), "reset default veth DEL test configuration") })
	info := &PodInterfaceInfo{}
	const sandbox = "veth-del-sandbox-0123456789"
	defaultVeth := sandbox[:15]
	c, _ := newShimOVSTestServer(t, []libovsdbtest.TestData{
		&vswitchd.OpenvSwitch{UUID: "root", Bridges: []string{"bridge"}},
		&vswitchd.Bridge{UUID: "bridge", Name: "br-int", Ports: []string{"default", "primary", "secondary", "foreign"}},
		&vswitchd.Port{UUID: "default", Name: defaultVeth, Interfaces: []string{"default_iface"}},
		&vswitchd.Interface{UUID: "default_iface", Name: defaultVeth, ExternalIDs: map[string]string{"sandbox": sandbox}},
		&vswitchd.Port{UUID: "primary", Name: "rep0", Interfaces: []string{"primary_iface"}},
		&vswitchd.Interface{UUID: "primary_iface", Name: "rep0", ExternalIDs: map[string]string{
			"sandbox": sandbox, "pod-if-name": primaryUDNIfName, types.NADExternalID: "ns/blue", "vf-netdev-name": "vf0",
		}},
		&vswitchd.Port{UUID: "secondary", Name: "secondary-rep", Interfaces: []string{"secondary_iface"}},
		&vswitchd.Interface{UUID: "secondary_iface", Name: "secondary-rep", ExternalIDs: map[string]string{
			"sandbox": sandbox, "pod-if-name": "net1", types.NADExternalID: "ns/red", "iface-id-ver": "pod-uid", "vf-is-vfio": "true",
		}},
		&vswitchd.Port{UUID: "foreign", Name: "other-sandbox", Interfaces: []string{"foreign_iface"}},
		&vswitchd.Interface{UUID: "foreign_iface", Name: "other-sandbox", ExternalIDs: map[string]string{
			"sandbox": "other-sandbox", "iface-id-ver": "pod-uid",
		}},
	})
	originalNetlink := util.GetNetLinkOps()
	t.Cleanup(func() { util.SetNetLinkOpMockInst(originalNetlink) })
	links := new(utilmocks.NetLinkOps)
	links.On("LinkByName", "eth0").Return(nil, fmt.Errorf("container link absent")).Maybe()
	links.On("LinkByName", defaultVeth).Return(nil, fmt.Errorf("host link absent")).Once()
	representor := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "rep0"}}
	links.On("LinkByName", "rep0").Return(representor, nil).Once()
	links.On("LinkSetDown", representor).Return(nil).Once()
	secondaryRep := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "secondary-rep"}}
	links.On("LinkByName", "secondary-rep").Return(secondaryRep, nil).Once()
	links.On("LinkSetDown", secondaryRep).Return(nil).Once()
	util.SetNetLinkOpMockInst(links)
	pr := &PodRequest{Command: CNIDel, SandboxID: sandbox, IfName: "eth0", Netns: "/proc/self/ns/net",
		netName: types.DefaultNetworkName, CNIConf: &ovncnitypes.NetConf{}}
	require.NoError(t, (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, info, nil, nil),
		"default veth DEL must succeed with an additional primary UDN VF")
	requirePortCount(t, c, 1, "only the other sandbox's port must remain after default veth DEL")
	_, err := ovsops.GetOVSPort(c, "other-sandbox")
	require.NoError(t, err, "the port belonging to another sandbox must survive default veth DEL")
	_, err = ovsops.GetOVSPort(c, "secondary-rep")
	require.ErrorIs(t, err, client.ErrNotFound, "default DEL must detach the leftover secondary port")
	links.AssertNotCalled(t, "LinkDelete", secondaryRep)
	links.AssertNotCalled(t, "LinkByName", "other-sandbox")
	links.AssertNotCalled(t, "LinkDelete", representor)
	links.AssertExpectations(t)
}

func TestUnconfigureVFReturnsCleanupErrors(t *testing.T) {
	for _, stage := range []string{"read", "build", "delete"} {
		t.Run(stage, func(t *testing.T) {
			pr, c, links := newVFDelFixture(t, types.DefaultNetworkName)
			failure := fmt.Errorf("injected %s failure", stage)
			ops := &defaultPodRequestInterfaceOps{}
			err := ops.UnconfigureInterface(pr, &vfDelErrorClient{Client: c, stage: stage, err: failure}, &PodInterfaceInfo{}, nil, nil)
			require.ErrorIs(t, err, failure, "initial VF DEL must propagate the injected %s failure", stage)
			_, err = ovsops.GetOVSPort(c, "rep0")
			require.NoError(t, err, "failed cleanup leaves the port for retry")
			require.Len(t, readQoSRows(t, c, "read QoS rows after the injected %s failure", stage), 1, "independent orphan QoS cleanup still runs on failure")
			require.NoError(t, ops.UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil), "VF DEL must succeed on retry after the %s failure clears", stage)
			requirePortCount(t, c, 0, "retry must remove the VF representor port after the %s failure clears", stage)
			links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 0)
		})
	}
}

func TestMissingNetNSDuringOpen(t *testing.T) {
	err := &os.PathError{Op: "open", Path: "/run/netns/pod", Err: os.ErrNotExist}
	require.True(t, isMissingNetNS(err), "the namespace can disappear after Statfs succeeds")
	err.Err = os.ErrPermission
	require.False(t, isMissingNetNS(err), "permission failures must remain retryable")
}

func TestUnconfigureNamespaceErrorScope(t *testing.T) {
	for _, mode := range []string{"local VF", "DPU host"} {
		t.Run(mode, func(t *testing.T) {
			pr, c, links := newVFDelFixture(t, types.DefaultNetworkName)
			pr.Netns = filepath.Join(t.TempDir(), "netns")
			// The runtime can unmount the namespace before removing its file.
			require.NoError(t, os.WriteFile(pr.Netns, nil, 0600), "create the file representing an unmounted namespace")
			err := (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, &PodInterfaceInfo{IsDPUHostMode: mode == "DPU host"}, nil, nil)
			if mode == "local VF" {
				require.NoError(t, err, "local VF DEL must succeed after the namespace is unmounted")
				links.AssertCalled(t, "LinkByName", "rep0")
				links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 0)
				requirePortCount(t, c, 0, "local VF DEL must remove the representor port after the namespace is unmounted")
			} else {
				require.ErrorContains(t, err, "failed to get container namespace", "%s DEL must report the unmounted namespace", mode)
				links.AssertNotCalled(t, "LinkByName", mock.Anything)
			}
		})
	}
}

func TestUnconfigureVFJoinsNamespaceAndCleanupErrors(t *testing.T) {
	for _, stage := range []string{"success", "delete failure"} {
		t.Run(stage, func(t *testing.T) {
			pr, c, links := newVFDelFixture(t, types.DefaultNetworkName)
			file := filepath.Join(t.TempDir(), "file")
			require.NoError(t, os.WriteFile(file, nil, 0600), "create the regular file used to trigger ENOTDIR")
			// ENOTDIR makes Statfs fail without either namespace-absent type.
			pr.Netns = filepath.Join(file, "netns")
			failure := fmt.Errorf("injected port deletion failure")
			failingClient := &vfDelErrorClient{Client: c, err: failure}
			if stage == "delete failure" {
				failingClient.stage = "delete"
			}
			err := (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, failingClient, &PodInterfaceInfo{}, nil, nil)
			require.ErrorContains(t, err, "failed to get container namespace", "initial VF DEL must report the namespace access failure")
			require.ErrorContains(t, err, "failed to Statfs", "initial VF DEL must preserve the error from the namespace filesystem check")
			links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 0)
			if stage == "delete failure" {
				require.ErrorIs(t, err, failure, "initial VF DEL must also report the injected port deletion failure")
				_, lookupErr := ovsops.GetOVSPort(c, "rep0")
				require.NoError(t, lookupErr, "failed cleanup leaves the port for retry")
			} else {
				requirePortCount(t, c, 0, "initial DEL must remove the VF port despite the namespace access failure")
			}
			pr.Netns = filepath.Join(t.TempDir(), "gone")
			require.NoError(t, (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil),
				"VF DEL must succeed on retry once the namespace is gone")
			requirePortCount(t, c, 0, "no VF representor port should remain after retry")
		})
	}
}

type vfDelErrorClient struct {
	client.Client
	stage string
	err   error
}

type vfDelSandboxListErrorClient struct{ client.Client }

func (c *vfDelSandboxListErrorClient) WhereCache(predicate interface{}) client.ConditionalAPI {
	return &vfDelSandboxListErrorQuery{ConditionalAPI: c.Client.WhereCache(predicate)}
}

type vfDelSandboxListErrorQuery struct{ client.ConditionalAPI }

func (q *vfDelSandboxListErrorQuery) List(ctx context.Context, result interface{}) error {
	if _, ok := result.(*[]*vswitchd.Interface); ok {
		return fmt.Errorf("unexpected sandbox interface scan")
	}
	return q.ConditionalAPI.List(ctx, result)
}

func (c *vfDelErrorClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	for _, op := range ops {
		if (c.stage == "read" && op.Op == ovsdb.OperationSelect && op.Table == vswitchd.InterfaceTable) ||
			(c.stage == "delete" && op.Op == ovsdb.OperationDelete && op.Table == vswitchd.InterfaceTable) {
			return nil, c.err
		}
	}
	return c.Client.Transact(ctx, ops...)
}

func (c *vfDelErrorClient) Where(rows ...model.Model) client.ConditionalAPI {
	query := c.Client.Where(rows...)
	if c.stage == "build" {
		return &vfDelBuildErrorQuery{ConditionalAPI: query, err: c.err}
	}
	return query
}

type vfDelBuildErrorQuery struct {
	client.ConditionalAPI
	err error
}

func (q *vfDelBuildErrorQuery) Delete() ([]ovsdb.Operation, error) { return nil, q.err }
