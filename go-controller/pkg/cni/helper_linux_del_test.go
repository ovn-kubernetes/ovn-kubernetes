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

func newVFDelFixture(t *testing.T, network string) (*PodRequest, client.Client, *utilmocks.NetLinkOps) {
	t.Helper()
	require.NoError(t, config.PrepareTestConfig())
	t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig()) })
	const sandbox = "vf-del-sandbox-0123456789"
	qos := "port_qos"
	c, _ := newShimOVSTestServer(t, []libovsdbtest.TestData{
		&vswitchd.OpenvSwitch{UUID: "root", Bridges: []string{"bridge"}},
		&vswitchd.Bridge{UUID: "bridge", Name: "br-int", Ports: []string{"port"}},
		&vswitchd.Port{UUID: "port", Name: "rep0", Interfaces: []string{"iface"}, QOS: &qos},
		&vswitchd.Interface{UUID: "iface", Name: "rep0", ExternalIDs: map[string]string{"sandbox": sandbox, "vf-netdev-name": "vf0"}},
		&vswitchd.QoS{UUID: qos, Type: "linux-htb", ExternalIDs: map[string]string{"sandbox": sandbox}},
		&vswitchd.QoS{UUID: "orphan", Type: "linux-htb", ExternalIDs: map[string]string{"sandbox": sandbox}},
	})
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
		for _, segmented := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/segmented=%t", network, segmented), func(t *testing.T) {
				pr, c, links := newVFDelFixture(t, network)
				config.OVNKubernetesFeature.EnableMultiNetwork = segmented
				config.OVNKubernetesFeature.EnableNetworkSegmentation = segmented
				ops := &defaultPodRequestInterfaceOps{}
				require.NoError(t, ops.UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil))
				require.Eventually(t, func() bool {
					return len(c.Cache().Table(vswitchd.PortTable).Rows()) == 0
				}, time.Second, time.Millisecond)
				rows, err := ovsops.TransactAndCheck(c, []ovsdb.Operation{{Op: ovsdb.OperationSelect, Table: vswitchd.QoSTable}})
				require.NoError(t, err)
				require.Empty(t, rows[0].Rows, "both referenced and orphaned QoS must be removed")
				require.NoError(t, ops.UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil), "DEL remains idempotent")
				links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 2)
			})
		}
	}
}

func TestUnconfigureVFRejectsReusedRepresentor(t *testing.T) {
	pr, c, links := newVFDelFixture(t, "blue")
	iface, err := ovsops.GetOVSInterface(c, "rep0")
	require.NoError(t, err)
	iface.ExternalIDs["sandbox"] = "new-sandbox"
	ops, err := c.Where(iface).Update(iface, &iface.ExternalIDs)
	require.NoError(t, err)
	_, err = ovsops.TransactAndCheck(c, ops)
	require.NoError(t, err)
	require.NoError(t, (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil))
	_, err = ovsops.GetOVSPort(c, "rep0")
	require.NoError(t, err)
	links.AssertNotCalled(t, "LinkByName", mock.Anything)
	links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 1)
}

func TestUnconfigureDefaultVFAlsoCleansPrimaryUDN(t *testing.T) {
	pr, c, links := newVFDelFixture(t, types.DefaultNetworkName)
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	ops, err := ovsops.CreateOrUpdateOVSPortOps(c, nil, "br-int", "udn-veth", &vswitchd.Port{}, &vswitchd.Interface{
		ExternalIDs: map[string]string{"sandbox": pr.SandboxID, "pod-if-name": primaryUDNIfName, types.NADExternalID: "ns/blue"},
	})
	require.NoError(t, err)
	_, err = ovsops.TransactAndCheck(c, ops)
	require.NoError(t, err)
	udnLink := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "udn-veth"}}
	links.On("LinkByName", "udn-veth").Return(udnLink, nil).Twice()
	links.On("LinkDelete", udnLink).Return(nil).Once()
	require.NoError(t, (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil))
	require.Eventually(t, func() bool { return len(c.Cache().Table(vswitchd.PortTable).Rows()) == 0 }, time.Second, time.Millisecond)
	links.AssertNumberOfCalls(t, "LinkByName", 3)
	links.AssertNotCalled(t, "LinkSetDown", udnLink)
	links.AssertExpectations(t)
}

func TestPrimaryUDNCleanupWaitsForReclaimedVF(t *testing.T) {
	pr, c, links := newVFDelFixture(t, types.DefaultNetworkName)
	pr.CNIConf.DeviceID = "" // The default veth request has no VF DeviceID.
	primary, err := ovsops.GetOVSInterface(c, "rep0")
	require.NoError(t, err)
	primary.ExternalIDs["pod-if-name"] = primaryUDNIfName
	primaryOps, err := c.Where(primary).Update(primary, &primary.ExternalIDs)
	require.NoError(t, err)
	_, err = ovsops.TransactAndCheck(c, primaryOps)
	require.NoError(t, err)
	release, err := ovsops.LockOVSInterfaces(context.Background(), c, "rep0")
	require.NoError(t, err, "acquire representor lock before simulating VF reuse")
	done := make(chan error, 1)
	workerDone := make(chan struct{})
	t.Cleanup(func() {
		release()
		<-workerDone
	})
	go func() {
		defer close(workerDone)
		done <- pr.deletePorts(c, []string{"rep0"}, pr.PodNamespace, pr.PodName)
	}()
	// Give cleanup an opportunity to contend for the held lock before changing
	// ownership; the final assertion verifies the fresh read after it acquires it.
	select {
	case <-done:
		t.Fatal("sandbox cleanup completed while ADD held the representor lock")
	case <-time.After(50 * time.Millisecond):
	}
	iface, err := ovsops.GetOVSInterface(c, "rep0")
	require.NoError(t, err)
	iface.ExternalIDs["sandbox"] = "new-sandbox"
	ops, err := c.Where(iface).Update(iface, &iface.ExternalIDs)
	require.NoError(t, err)
	_, err = ovsops.TransactAndCheck(c, ops)
	require.NoError(t, err)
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
	links.AssertNotCalled(t, "LinkByName", mock.Anything)
	links.AssertNotCalled(t, "LinkSetDown", mock.Anything)
}

func TestUnconfigureDefaultVFContinuesAfterLookupFailure(t *testing.T) {
	pr, c, links := newVFDelFixture(t, types.DefaultNetworkName)
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	err := (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, &vfDelSandboxListErrorClient{Client: c}, &PodInterfaceInfo{}, nil, nil)
	require.ErrorContains(t, err, "unexpected sandbox interface scan")
	require.Eventually(t, func() bool { return len(c.Cache().Table(vswitchd.PortTable).Rows()) == 0 }, time.Second, time.Millisecond)
	links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 1)
}

func TestUnconfigureVFContinuesAfterRepresentorLookupFailure(t *testing.T) {
	for _, network := range []string{types.DefaultNetworkName, "blue"} {
		t.Run(network, func(t *testing.T) {
			pr, c, links := newVFDelFixture(t, network)
			workingSriovOps := util.GetSriovnetOps()
			failure := fmt.Errorf("representor sysfs unavailable")
			sriovOps := new(utilmocks.SriovnetOps)
			sriovOps.On("GetUplinkRepresentor", pr.CNIConf.DeviceID).Return("", failure).Once()
			util.SetSriovnetOpsInst(sriovOps)
			ops := &defaultPodRequestInterfaceOps{}
			err := ops.UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil)
			require.ErrorIs(t, err, failure, "representor lookup failure must be returned for retry")
			_, err = ovsops.GetOVSPort(c, "rep0")
			require.NoError(t, err, "unresolved port must remain for retry")
			rows, err := ovsops.TransactAndCheck(c, []ovsdb.Operation{{Op: ovsdb.OperationSelect, Table: vswitchd.QoSTable}})
			require.NoError(t, err, "read QoS after the representor lookup failure")
			require.Len(t, rows[0].Rows, 1, "only the referenced QoS row should remain")
			links.AssertNotCalled(t, "LinkByName", mock.Anything)
			links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 1)
			sriovOps.AssertExpectations(t)

			util.SetSriovnetOpsInst(workingSriovOps)
			require.NoError(t, ops.UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil), "retry VF DEL after representor lookup recovers")
			require.Eventually(t, func() bool { return len(c.Cache().Table(vswitchd.PortTable).Rows()) == 0 }, time.Second, time.Millisecond, "retry must remove the VF port")
			links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 2)
		})
	}
}

func TestUnconfigureDefaultVFContinuesAfterPortFailure(t *testing.T) {
	pr, c, links := newVFDelFixture(t, types.DefaultNetworkName)
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	portOps, err := ovsops.CreateOrUpdateOVSPortOps(c, nil, "br-int", "udn-veth", &vswitchd.Port{}, &vswitchd.Interface{
		ExternalIDs: map[string]string{"sandbox": pr.SandboxID, "pod-if-name": primaryUDNIfName, types.NADExternalID: "ns/blue"},
	})
	require.NoError(t, err)
	_, err = ovsops.TransactAndCheck(c, portOps)
	require.NoError(t, err)
	links.On("LinkByName", "udn-veth").Return(nil, fmt.Errorf("host link absent")).Once()
	iface, err := ovsops.GetOVSInterface(c, "rep0")
	require.NoError(t, err)
	failure := fmt.Errorf("injected representor delete failure")
	failingClient := &sandboxPortDeleteErrorClient{Client: c, uuid: iface.UUID, err: failure}
	err = (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, failingClient, &PodInterfaceInfo{}, nil, nil)
	require.ErrorIs(t, err, failure)
	_, err = ovsops.GetOVSPort(c, "rep0")
	require.NoError(t, err, "the failed attachment remains available for retry")
	require.Eventually(t, func() bool {
		_, lookupErr := ovsops.GetOVSPort(c, "udn-veth")
		return errors.Is(lookupErr, client.ErrNotFound)
	}, time.Second, time.Millisecond)
	links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 1)
	require.NoError(t, (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil))
	require.Eventually(t, func() bool { return len(c.Cache().Table(vswitchd.PortTable).Rows()) == 0 }, time.Second, time.Millisecond)
	links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 2)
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

func TestUnconfigureDefaultVethCleansOnlyPrimaryUDN(t *testing.T) {
	require.NoError(t, config.PrepareTestConfig())
	t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig()) })
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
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
			"sandbox": sandbox, "pod-if-name": "net1", types.NADExternalID: "ns/red", "iface-id-ver": "pod-uid", "vf-netdev-name": "vf1",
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
	util.SetNetLinkOpMockInst(links)
	pr := &PodRequest{Command: CNIDel, SandboxID: sandbox, IfName: "eth0", Netns: "/proc/self/ns/net",
		netName: types.DefaultNetworkName, CNIConf: &ovncnitypes.NetConf{}}
	require.NoError(t, (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil))
	require.Eventually(t, func() bool { return len(c.Cache().Table(vswitchd.PortTable).Rows()) == 2 }, time.Second, time.Millisecond)
	_, err := ovsops.GetOVSPort(c, "other-sandbox")
	require.NoError(t, err)
	_, err = ovsops.GetOVSPort(c, "secondary-rep")
	require.NoError(t, err, "failed secondary DEL remains on its own retry path")
	links.AssertNotCalled(t, "LinkByName", "secondary-rep")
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
			require.ErrorIs(t, err, failure)
			_, err = ovsops.GetOVSPort(c, "rep0")
			require.NoError(t, err, "failed cleanup leaves the port for retry")
			rows, err := ovsops.TransactAndCheck(c, []ovsdb.Operation{{Op: ovsdb.OperationSelect, Table: vswitchd.QoSTable}})
			require.NoError(t, err)
			require.Len(t, rows[0].Rows, 1, "independent orphan QoS cleanup still runs on failure")
			links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 1)
			require.NoError(t, ops.UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil))
			require.Eventually(t, func() bool { return len(c.Cache().Table(vswitchd.PortTable).Rows()) == 0 }, time.Second, time.Millisecond)
			links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 2)
		})
	}
}

func TestUnconfigureNamespaceErrorScope(t *testing.T) {
	for _, mode := range []string{"local VF", "veth", "DPU host"} {
		t.Run(mode, func(t *testing.T) {
			pr, c, links := newVFDelFixture(t, types.DefaultNetworkName)
			pr.Netns = filepath.Join(t.TempDir(), "netns")
			// The runtime can unmount the namespace before removing its file.
			require.NoError(t, os.WriteFile(pr.Netns, nil, 0600))
			if mode == "veth" {
				pr.CNIConf.DeviceID = ""
			}
			err := (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, &PodInterfaceInfo{IsDPUHostMode: mode == "DPU host"}, nil, nil)
			if mode == "local VF" {
				require.NoError(t, err)
				links.AssertCalled(t, "LinkByName", "rep0")
				links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 1)
				require.Eventually(t, func() bool { return len(c.Cache().Table(vswitchd.PortTable).Rows()) == 0 }, time.Second, time.Millisecond)
			} else {
				require.ErrorContains(t, err, "failed to get container namespace")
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
			require.NoError(t, os.WriteFile(file, nil, 0600))
			// ENOTDIR makes Statfs fail without either namespace-absent type.
			pr.Netns = filepath.Join(file, "netns")
			failure := fmt.Errorf("injected port deletion failure")
			failingClient := &vfDelErrorClient{Client: c, err: failure}
			if stage == "delete failure" {
				failingClient.stage = "delete"
			}
			err := (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, failingClient, &PodInterfaceInfo{}, nil, nil)
			require.ErrorContains(t, err, "failed to get container namespace")
			require.ErrorContains(t, err, "failed to Statfs")
			links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 1)
			if stage == "delete failure" {
				require.ErrorIs(t, err, failure)
				_, lookupErr := ovsops.GetOVSPort(c, "rep0")
				require.NoError(t, lookupErr, "failed cleanup leaves the port for retry")
			} else {
				require.Eventually(t, func() bool { return len(c.Cache().Table(vswitchd.PortTable).Rows()) == 0 }, time.Second, time.Millisecond)
			}
			pr.Netns = filepath.Join(t.TempDir(), "gone")
			require.NoError(t, (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil))
			require.Eventually(t, func() bool { return len(c.Cache().Table(vswitchd.PortTable).Rows()) == 0 }, time.Second, time.Millisecond)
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
