// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package cni

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/containernetworking/cni/pkg/skel"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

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
