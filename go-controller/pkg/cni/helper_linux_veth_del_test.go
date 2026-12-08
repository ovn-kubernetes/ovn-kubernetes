// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package cni

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/containernetworking/cni/pkg/skel"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/ovn-kubernetes/libovsdb/client"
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

const vethDelSandbox = "sandbox-0123456789"

func secondaryVethDelFixture(t *testing.T) (client.Client, *PodRequest, *utilmocks.NetLinkOps) {
	t.Helper()
	require.NoError(t, config.PrepareTestConfig())
	t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig()) })
	data := []libovsdbtest.TestData{
		&vswitchd.OpenvSwitch{UUID: "root", Bridges: []string{"bridge"}},
		&vswitchd.Bridge{UUID: "bridge", Name: "br-int", Ports: []string{"default", "target", "sibling", "foreign", "other_network"}},
		&vswitchd.QoS{UUID: "orphan", ExternalIDs: map[string]string{"sandbox": vethDelSandbox}},
	}
	for _, port := range []struct{ id, name, sandbox, podIfName, nad string }{
		{"default", vethDelSandbox[:15], vethDelSandbox, "eth0", ""},
		{"target", "secondary-veth", vethDelSandbox, "net1", "ns/blue/1"},
		{"sibling", "sibling-veth", vethDelSandbox, "net2", "ns/blue"},
		{"foreign", "foreign-veth", "other-sandbox", "net1", "ns/blue/1"},
		{"other_network", "other-veth", vethDelSandbox, "net1", "ns/red/1"},
	} {
		data = append(data,
			&vswitchd.Port{UUID: port.id, Name: port.name, Interfaces: []string{port.id + "_iface"}},
			&vswitchd.Interface{UUID: port.id + "_iface", Name: port.name, ExternalIDs: map[string]string{
				"sandbox": port.sandbox, "pod-if-name": port.podIfName, types.NADExternalID: port.nad,
			}},
		)
	}
	c, _ := newShimOVSTestServer(t, data)
	old := util.GetNetLinkOps()
	links := new(utilmocks.NetLinkOps)
	util.SetNetLinkOpMockInst(links)
	t.Cleanup(func() { util.SetNetLinkOpMockInst(old) })
	// A runner without setns privileges fails before LinkByName; either
	// failure leaves the container index unavailable to host-side cleanup.
	links.On("LinkByName", "net1").Return(nil, fmt.Errorf("container link absent")).Maybe()
	pr := &PodRequest{Command: CNIDel, SandboxID: vethDelSandbox, IfName: "net1", Netns: "/proc/self/ns/net",
		netName: "blue", nadName: "ns/blue", CNIConf: &ovncnitypes.NetConf{}}
	return c, pr, links
}

func TestSecondaryVethDelWithoutContainerIndex(t *testing.T) {
	for _, mode := range []string{"privileged", "shim"} {
		t.Run(mode, func(t *testing.T) {
			c, pr, links := secondaryVethDelFixture(t)
			links.On("LinkByName", "secondary-veth").Return(nil, fmt.Errorf("host link absent")).Once()
			cleanup := func() error {
				return (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil)
			}
			if mode == "shim" {
				// Keep the connection alias short even with long TMPDIR/test names.
				dir, err := os.MkdirTemp("/tmp", "cni-veth-")
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
				config.OvsPaths.RunDir = dir
				require.NoError(t, os.Symlink(strings.TrimPrefix(c.CurrentEndpoint(), "unix:"), filepath.Join(dir, "db.sock")))
				body, err := json.Marshal(&Response{PodIFInfo: &PodInterfaceInfo{}})
				require.NoError(t, err)
				plugin := &Plugin{doCNIFunc: func(_ string, _ interface{}) ([]byte, error) { return body, nil }}
				cleanup = func() (delErr error) {
					withCNIEnv(t, func() {
						t.Setenv("CNI_COMMAND", string(CNIDel))
						t.Setenv("CNI_CONTAINERID", vethDelSandbox)
						t.Setenv("CNI_NETNS", "/proc/self/ns/net")
						t.Setenv("CNI_IFNAME", "net1")
						delErr = plugin.CmdDel(&skel.CmdArgs{StdinData: []byte(`{"cniVersion":"1.1.0","name":"blue","netAttachDefName":"ns/blue","topology":"layer2","type":"ovn-k8s-cni-overlay"}`)})
					})
					return
				}
			}
			require.NoError(t, cleanup())
			require.Eventually(t, func() bool {
				_, err := ovsops.GetOVSPort(c, "secondary-veth")
				return errors.Is(err, client.ErrNotFound)
			}, time.Second, time.Millisecond)
			require.NoError(t, cleanup(), "repeated DEL must be idempotent")
			for _, name := range []string{vethDelSandbox[:15], "sibling-veth", "foreign-veth", "other-veth"} {
				_, err := ovsops.GetOVSPort(c, name)
				require.NoError(t, err, "unrelated attachment %s must remain", name)
				links.AssertNotCalled(t, "LinkByName", name)
			}
			rows, err := ovsops.TransactAndCheck(c, []ovsdb.Operation{{Op: ovsdb.OperationSelect, Table: vswitchd.QoSTable}})
			require.NoError(t, err)
			require.Empty(t, rows[0].Rows, "orphaned QoS must also be removed on secondary DEL")
			links.AssertExpectations(t)
		})
	}
}

func TestSecondaryVethDelContinuesAfterAttachmentLookupFailure(t *testing.T) {
	c, pr, links := secondaryVethDelFixture(t)
	pr.Netns = filepath.Join(t.TempDir(), "gone")
	pr.CNIConf.PrevResult = &current.Result{CNIVersion: "1.0.0", IPs: []*current.IPConfig{{
		Address: net.IPNet{IP: net.ParseIP("10.0.0.5"), Mask: net.CIDRMask(24, 32)},
	}}}
	links.On("ConntrackDeleteFilters", mock.Anything, mock.Anything, mock.Anything).Return(uint(1), nil).Twice()
	ops := &defaultPodRequestInterfaceOps{}
	err := ops.UnconfigureInterface(pr, &vfDelSandboxListErrorClient{Client: c}, &PodInterfaceInfo{}, nil, nil)
	require.ErrorContains(t, err, "failed to find secondary attachment", "DEL must report the attachment lookup failure")
	require.ErrorContains(t, err, "unexpected sandbox interface scan", "DEL must preserve the underlying lookup failure")
	for _, name := range []string{vethDelSandbox[:15], "secondary-veth", "sibling-veth", "foreign-veth", "other-veth"} {
		_, err = ovsops.GetOVSPort(c, name)
		require.NoError(t, err, "lookup failure must not delete %s", name)
	}
	rows, err := ovsops.TransactAndCheck(c, []ovsdb.Operation{{Op: ovsdb.OperationSelect, Table: vswitchd.QoSTable}})
	require.NoError(t, err, "read QoS rows after the attachment lookup failure")
	require.Empty(t, rows[0].Rows, "orphaned QoS cleanup must run despite the lookup failure")
	links.AssertNotCalled(t, "LinkByName", mock.Anything)
	links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 1)

	links.On("LinkByName", "secondary-veth").Return(nil, fmt.Errorf("host link absent")).Once()
	require.NoError(t, ops.UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil), "retry secondary DEL after lookup recovers")
	require.Eventually(t, func() bool {
		_, lookupErr := ovsops.GetOVSPort(c, "secondary-veth")
		return errors.Is(lookupErr, client.ErrNotFound)
	}, time.Second, time.Millisecond, "the retry must remove the secondary port")
	links.AssertExpectations(t)
}

func TestSecondaryVethDelSkipsAmbiguousAttachment(t *testing.T) {
	c, pr, links := secondaryVethDelFixture(t)
	ops, err := ovsops.CreateOrUpdateOVSPortOps(c, nil, "br-int", "duplicate", &vswitchd.Port{}, &vswitchd.Interface{
		ExternalIDs: map[string]string{"sandbox": vethDelSandbox, "pod-if-name": "net1", types.NADExternalID: "ns/blue"},
	})
	require.NoError(t, err, "build a second interface for the same attachment")
	_, err = ovsops.TransactAndCheck(c, ops)
	require.NoError(t, err, "create the ambiguous attachment fixture")
	pr.CNIConf.PrevResult = &current.Result{CNIVersion: "1.0.0", IPs: []*current.IPConfig{{
		Address: net.IPNet{IP: net.ParseIP("10.0.0.5"), Mask: net.CIDRMask(24, 32)},
	}}}
	links.On("ConntrackDeleteFilters", mock.Anything, mock.Anything, mock.Anything).Return(uint(1), nil).Once()
	err = (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil)
	require.NoError(t, err, "skip ambiguous secondary attachment cleanup")
	for _, name := range []string{vethDelSandbox[:15], "secondary-veth", "duplicate"} {
		_, err = ovsops.GetOVSPort(c, name)
		require.NoError(t, err, "port %s must survive ambiguous lookup", name)
		links.AssertNotCalled(t, "LinkByName", name)
	}
	rows, err := ovsops.TransactAndCheck(c, []ovsdb.Operation{{Op: ovsdb.OperationSelect, Table: vswitchd.QoSTable}})
	require.NoError(t, err, "read orphan QoS after ambiguous lookup")
	require.Empty(t, rows[0].Rows, "ambiguous attachment must not skip orphan QoS cleanup")
	links.AssertExpectations(t)
}

func TestVethDelWithoutNamespace(t *testing.T) {
	for _, network := range []string{"default", "secondary"} {
		for _, namespace := range []string{"missing", "unmounted", "access failure"} {
			t.Run(network+"/"+namespace, func(t *testing.T) {
				c, pr, links := secondaryVethDelFixture(t)
				pr.Netns = filepath.Join(t.TempDir(), "netns")
				switch namespace {
				case "unmounted":
					require.NoError(t, os.WriteFile(pr.Netns, nil, 0600))
				case "access failure":
					file := filepath.Join(t.TempDir(), "file")
					require.NoError(t, os.WriteFile(file, nil, 0600))
					pr.Netns = filepath.Join(file, "netns") // Statfs fails with ENOTDIR.
				}
				target := "secondary-veth"
				if network == "default" {
					pr.netName = types.DefaultNetworkName
					pr.IfName = "eth0"
					target = vethDelSandbox[:15]
				}
				pr.CNIConf.PrevResult = &current.Result{CNIVersion: "1.0.0", IPs: []*current.IPConfig{{
					Address: net.IPNet{IP: net.ParseIP("10.0.0.5"), Mask: net.CIDRMask(24, 32)},
				}}}
				links.On("LinkByName", target).Return(nil, fmt.Errorf("host link absent")).Once()
				links.On("ConntrackDeleteFilters", mock.Anything, mock.Anything, mock.Anything).Return(uint(1), nil).Once()
				err := (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil)
				if namespace == "access failure" {
					require.ErrorContains(t, err, "failed to Statfs", "namespace access failures must be retried")
				} else {
					require.NoError(t, err, "a missing namespace must not block host cleanup")
				}
				require.Eventually(t, func() bool {
					_, lookupErr := ovsops.GetOVSPort(c, target)
					return errors.Is(lookupErr, client.ErrNotFound)
				}, time.Second, time.Millisecond, "wait for the selected attachment %s to be removed", target)
				for _, name := range []string{vethDelSandbox[:15], "secondary-veth", "sibling-veth", "foreign-veth", "other-veth"} {
					if name != target {
						_, err = ovsops.GetOVSPort(c, name)
						require.NoError(t, err, "unrelated attachment %s must remain", name)
						links.AssertNotCalled(t, "LinkByName", name)
					}
				}
				rows, err := ovsops.TransactAndCheck(c, []ovsdb.Operation{{Op: ovsdb.OperationSelect, Table: vswitchd.QoSTable}})
				require.NoError(t, err, "read QoS rows after namespace failure")
				require.Empty(t, rows[0].Rows, "orphan QoS must be removed")
				links.AssertExpectations(t)
			})
		}
	}
}
