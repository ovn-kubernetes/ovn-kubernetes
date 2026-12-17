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
	"github.com/vishvananda/netlink"

	"github.com/ovn-kubernetes/libovsdb/client"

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
	require.NoError(t, config.PrepareTestConfig(), "initialize secondary veth DEL configuration")
	t.Cleanup(func() { require.NoError(t, config.PrepareTestConfig(), "reset secondary veth DEL configuration") })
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

func setupDELShimOVS(t *testing.T, c client.Client) {
	t.Helper()
	// Keep the connection alias short even with long TMPDIR/test names.
	dir, err := os.MkdirTemp("/tmp", "cni-del-")
	require.NoError(t, err, "create a short path for the shim's OVS socket")
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir), "remove the shim's socket directory") })
	config.OvsPaths.RunDir = dir
	require.NoError(t, os.Symlink(strings.TrimPrefix(c.CurrentEndpoint(), "unix:"), filepath.Join(dir, "db.sock")), "link the test OVS socket")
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
				setupDELShimOVS(t, c)
				body, err := json.Marshal(&Response{PodIFInfo: &PodInterfaceInfo{}})
				require.NoError(t, err, "serialize the DEL response for the shim")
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
			require.NoError(t, cleanup(), "secondary DEL must succeed without the container interface index")
			requirePortRemoved(t, c, "secondary-veth", "the first DEL must remove the target secondary port")
			require.NoError(t, cleanup(), "repeated DEL must be idempotent")
			for _, name := range []string{vethDelSandbox[:15], "sibling-veth", "foreign-veth", "other-veth"} {
				_, err := ovsops.GetOVSPort(c, name)
				require.NoError(t, err, "unrelated attachment %s must remain", name)
				links.AssertNotCalled(t, "LinkByName", name)
			}
			require.Empty(t, readQoSRows(t, c, "read QoS rows after secondary DEL"), "orphaned QoS must also be removed on secondary DEL")
			links.AssertExpectations(t)
		})
	}
}

func TestDefaultDelBeforeSecondaryDel(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sweepErr error
	}{
		{name: "secondary port already removed"},
		{name: "secondary port still needs cleanup", sweepErr: errors.New("injected secondary port deletion failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, secondary, links := secondaryVethDelFixture(t)
			secondary.Netns = filepath.Join(t.TempDir(), "gone")
			defaultRequest := *secondary
			defaultRequest.netName, defaultRequest.IfName = types.DefaultNetworkName, "eth0"
			defaultRequest.nadName, defaultRequest.nadKey = types.DefaultNetworkName, types.DefaultNetworkName
			defaultPort := vethDelSandbox[:15]
			links.On("LinkByName", defaultPort).Return(nil, fmt.Errorf("default host link absent")).Once()
			targetLink := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "secondary-veth"}}
			siblingLink := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "sibling-veth"}}
			links.On("LinkByName", "secondary-veth").Return(targetLink, nil).Once()
			links.On("LinkByName", "sibling-veth").Return(siblingLink, nil).Once()
			links.On("LinkByName", "other-veth").Return(nil, netlink.LinkNotFoundError{}).Once()
			links.On("LinkDelete", targetLink).Return(nil).Once()
			links.On("LinkDelete", siblingLink).Return(nil).Once()

			var defaultClient client.Client = c
			if tc.sweepErr != nil {
				target, err := ovsops.GetOVSInterface(c, "secondary-veth")
				require.NoError(t, err, "find the secondary interface for sweep failure injection")
				defaultClient = &sandboxPortDeleteErrorClient{Client: c, uuid: target.UUID, err: tc.sweepErr}
			}
			ops := &defaultPodRequestInterfaceOps{}
			info := &PodInterfaceInfo{}
			err := ops.UnconfigureInterface(&defaultRequest, defaultClient, info, nil, nil)
			require.ErrorIs(t, err, tc.sweepErr, "default DEL must report a failed port deletion for retry")
			require.Eventually(t, func() bool {
				_, defaultErr := ovsops.GetOVSPort(c, defaultPort)
				_, siblingErr := ovsops.GetOVSPort(c, "sibling-veth")
				return errors.Is(defaultErr, client.ErrNotFound) && errors.Is(siblingErr, client.ErrNotFound)
			}, time.Second, time.Millisecond, "the default and unaffected secondary ports must be removed")
			links.AssertNotCalled(t, "LinkSetDown", mock.Anything)
			socket := strings.TrimPrefix(c.CurrentEndpoint(), "unix:")
			lockDir := filepath.Join(filepath.Dir(socket), "."+filepath.Base(socket)+".ovn-kubernetes-locks")
			require.NoDirExists(t, lockDir, "leftover veths must not create persistent lock files")
			if tc.sweepErr != nil {
				_, err = ovsops.GetOVSPort(c, "secondary-veth")
				require.NoError(t, err, "the failed sweep must leave the port and veth for retry")
				links.AssertNotCalled(t, "LinkDelete", targetLink)
				links.On("LinkByName", "secondary-veth").Return(targetLink, nil).Once()
			} else {
				requirePortRemoved(t, c, "secondary-veth", "the sweep must detach the target before secondary DEL")
			}

			require.NoError(t, ops.UnconfigureInterface(secondary, c, &PodInterfaceInfo{}, nil, nil),
				"secondary DEL must succeed regardless of whether the default sweep detached its port")
			requirePortRemoved(t, c, "secondary-veth", "the secondary port must be gone after its own DEL")
			_, err = ovsops.GetOVSPort(c, "foreign-veth")
			require.NoError(t, err, "the port from another sandbox must survive both DELs")
			links.AssertExpectations(t)
		})
	}
}

func TestVethDelPortFailure(t *testing.T) {
	for _, network := range []string{types.DefaultNetworkName, "blue"} {
		t.Run(network, func(t *testing.T) {
			c, pr, links := secondaryVethDelFixture(t)
			pr.Netns = filepath.Join(t.TempDir(), "gone")
			target := "secondary-veth"
			if network == types.DefaultNetworkName {
				pr.netName, pr.nadName, pr.IfName = network, network, "eth0"
				target = vethDelSandbox[:15]
				for _, name := range []string{"secondary-veth", "sibling-veth", "other-veth"} {
					links.On("LinkByName", name).Return(nil, netlink.LinkNotFoundError{}).Once()
				}
			}
			iface, err := ovsops.GetOVSInterface(c, target)
			require.NoError(t, err, "find %s for OVS deletion failure injection", target)
			failure := errors.New("injected OVS delete failure")
			failing := &sandboxPortDeleteErrorClient{Client: c, uuid: iface.UUID, err: failure}
			links.On("LinkByName", target).Return(nil, netlink.LinkNotFoundError{})
			ops := &defaultPodRequestInterfaceOps{}
			err = ops.UnconfigureInterface(pr, failing, &PodInterfaceInfo{}, nil, nil)
			require.ErrorIs(t, err, failure, "DEL must report the OVS deletion failure for %s", target)
			_, err = ovsops.GetOVSInterfaceFromDB(t.Context(), c, target)
			require.NoError(t, err, "the failed transaction must leave %s in OVS", target)
			require.NoError(t, ops.UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil), "repeat DEL after OVS recovers")
			_, err = ovsops.GetOVSInterfaceFromDB(t.Context(), c, target)
			require.ErrorIs(t, err, client.ErrNotFound, "repeated DEL must remove %s", target)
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
	links.On("ConntrackDeleteFilters", mock.Anything, mock.Anything, mock.Anything).Return(uint(1), nil).Maybe()
	ops := &defaultPodRequestInterfaceOps{}
	err := ops.UnconfigureInterface(pr, &vfDelSandboxListErrorClient{Client: c}, &PodInterfaceInfo{}, nil, nil)
	require.ErrorContains(t, err, "failed to find secondary attachment", "DEL must report the attachment lookup failure")
	require.ErrorContains(t, err, "unexpected sandbox interface scan", "DEL must preserve the underlying lookup failure")
	for _, name := range []string{vethDelSandbox[:15], "secondary-veth", "sibling-veth", "foreign-veth", "other-veth"} {
		_, err = ovsops.GetOVSPort(c, name)
		require.NoError(t, err, "lookup failure must not delete %s", name)
	}
	require.Empty(t, readQoSRows(t, c, "read QoS rows after the attachment lookup failure"), "orphaned QoS cleanup must run despite the lookup failure")
	links.AssertNotCalled(t, "LinkByName", mock.Anything)

	links.On("LinkByName", "secondary-veth").Return(nil, fmt.Errorf("host link absent")).Once()
	require.NoError(t, ops.UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil), "retry secondary DEL after lookup recovers")
	requirePortRemoved(t, c, "secondary-veth", "the retry must remove the secondary port")
	links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 0)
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
	require.Empty(t, readQoSRows(t, c, "read orphan QoS after ambiguous lookup"), "ambiguous attachment must not skip orphan QoS cleanup")
	links.AssertExpectations(t)
}

func TestDefaultVethDelAfterPortRemoval(t *testing.T) {
	c, pr, links := secondaryVethDelFixture(t)
	pr.netName, pr.nadName, pr.IfName = types.DefaultNetworkName, types.DefaultNetworkName, "eth0"
	pr.Netns = filepath.Join(t.TempDir(), "gone")
	pr.SandboxID = "old-sandbox-0123456789"
	name := pr.SandboxID[:types.MaxInterfaceNameLength]
	// A delayed DEL can find an unrelated veth using the old host name.
	link := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: name}}
	links.On("LinkByName", name).Return(link, nil).Maybe()
	links.On("LinkDelete", link).Return(nil).Maybe()
	err := (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil)
	require.NoError(t, err, "DEL must succeed after the OVS port is gone")
	links.AssertNotCalled(t, "LinkDelete", mock.Anything)
}

func TestVethDelWithoutNamespace(t *testing.T) {
	for _, network := range []string{"default", "secondary"} {
		for _, namespace := range []string{"missing", "unmounted", "access failure"} {
			t.Run(network+"/"+namespace, func(t *testing.T) {
				c, pr, links := secondaryVethDelFixture(t)
				pr.Netns = filepath.Join(t.TempDir(), "netns")
				switch namespace {
				case "unmounted":
					require.NoError(t, os.WriteFile(pr.Netns, nil, 0600), "create the unmounted namespace file")
				case "access failure":
					file := filepath.Join(t.TempDir(), "file")
					require.NoError(t, os.WriteFile(file, nil, 0600), "create a non-directory to trigger ENOTDIR")
					pr.Netns = filepath.Join(file, "netns") // Statfs fails with ENOTDIR.
				}
				target := "secondary-veth"
				if network == "default" {
					pr.netName = types.DefaultNetworkName
					pr.IfName = "eth0"
					target = vethDelSandbox[:15]
					for _, name := range []string{"secondary-veth", "sibling-veth", "other-veth"} {
						links.On("LinkByName", name).Return(nil, netlink.LinkNotFoundError{}).Once()
					}
				}
				pr.CNIConf.PrevResult = &current.Result{CNIVersion: "1.0.0", IPs: []*current.IPConfig{{
					Address: net.IPNet{IP: net.ParseIP("10.0.0.5"), Mask: net.CIDRMask(24, 32)},
				}}}
				links.On("LinkByName", target).Return(nil, fmt.Errorf("host link absent")).Once()
				links.On("ConntrackDeleteFilters", mock.Anything, mock.Anything, mock.Anything).Return(uint(1), nil).Maybe()
				err := (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, &PodInterfaceInfo{}, nil, nil)
				if namespace == "access failure" {
					require.ErrorContains(t, err, "failed to Statfs", "namespace access failures must be retried")
				} else {
					require.NoError(t, err, "a missing namespace must not block host cleanup")
				}
				requirePortRemoved(t, c, target, "wait for the selected attachment %s to be removed", target)
				for _, name := range []string{vethDelSandbox[:15], "secondary-veth", "sibling-veth", "foreign-veth", "other-veth"} {
					if network == "default" && name != "foreign-veth" {
						_, err = ovsops.GetOVSInterfaceFromDB(t.Context(), c, name)
						require.ErrorIs(t, err, client.ErrNotFound, "default DEL must sweep %s", name)
					} else if name != target {
						_, err = ovsops.GetOVSPort(c, name)
						require.NoError(t, err, "unrelated attachment %s must remain", name)
						links.AssertNotCalled(t, "LinkByName", name)
					}
				}
				require.Empty(t, readQoSRows(t, c, "read QoS rows after namespace failure"), "orphan QoS must be removed")
				links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 0)
				links.AssertExpectations(t)
			})
		}
	}
}
