// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package cni

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/containernetworking/cni/pkg/skel"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	ovsops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/vswitchd"
)

func TestShimDefaultDelSweepsSandboxPorts(t *testing.T) {
	c, pr, links := secondaryVethDelFixture(t)
	defaultPort := pr.SandboxID[:15]
	const primaryPort = "primary-veth"
	ops, err := ovsops.CreateOrUpdateOVSPortOps(c, nil, "br-int", primaryPort, &vswitchd.Port{}, &vswitchd.Interface{
		ExternalIDs: map[string]string{"sandbox": pr.SandboxID, "pod-if-name": primaryUDNIfName, types.NADExternalID: "ns/udn"},
	})
	require.NoError(t, err, "build the primary UDN port")
	_, err = ovsops.TransactAndCheck(c, ops)
	require.NoError(t, err, "add the primary UDN port to br-int")
	config.UnprivilegedMode = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	pr.PodNamespace, pr.PodName, pr.IfName = "ns", "pod", "eth0"
	pr.netName, pr.nadName = types.DefaultNetworkName, types.DefaultNetworkName
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	response, err := pr.cmdDel(&ClientSet{podLister: corev1listers.NewPodLister(indexer)}, c)
	require.NoError(t, err, "build the server's default DEL response")
	body, err := json.Marshal(response)
	require.NoError(t, err, "serialize the DEL response for the shim")

	// The standalone shim starts without the node's segmentation flags.
	require.NoError(t, config.PrepareTestConfig(), "reset configuration for the shim")
	setupDELShimOVS(t, c)
	for _, name := range []string{defaultPort, primaryPort, "secondary-veth", "sibling-veth", "other-veth"} {
		links.On("LinkByName", name).Return(nil, netlink.LinkNotFoundError{}).Once()
	}
	plugin := &Plugin{doCNIFunc: func(_ string, _ interface{}) ([]byte, error) { return body, nil }}
	withCNIEnv(t, func() {
		t.Setenv("CNI_COMMAND", string(CNIDel))
		t.Setenv("CNI_CONTAINERID", pr.SandboxID)
		t.Setenv("CNI_NETNS", "")
		t.Setenv("CNI_IFNAME", "eth0")
		t.Setenv("CNI_ARGS", "K8S_POD_NAME=pod;K8S_POD_NAMESPACE=ns")
		require.NoError(t, plugin.CmdDel(&skel.CmdArgs{StdinData: []byte(`{"cniVersion":"1.1.0","name":"default","type":"ovn-k8s-cni-overlay"}`)}),
			"the shim must sweep the sandbox without the node's feature flags")
	})
	for _, name := range []string{defaultPort, primaryPort, "secondary-veth", "sibling-veth", "other-veth"} {
		_, err = ovsops.GetOVSInterfaceFromDB(context.Background(), c, name)
		require.ErrorIs(t, err, client.ErrNotFound, "port %s must be removed by shim DEL", name)
	}
	_, err = ovsops.GetOVSInterfaceFromDB(context.Background(), c, "foreign-veth")
	require.NoError(t, err, "shim DEL must preserve ports owned by another sandbox")
	links.AssertExpectations(t)
}

func TestCmdDelVFRecoversAttachmentFromOVS(t *testing.T) {
	for _, tc := range []struct {
		name, requestUID, podUID, networks string
	}{
		{"same Pod", "old-uid", "old-uid", `[{"name":"blue","interface":"net2"},{"name":"blue","interface":"net1"}]`},
		{"replacement Pod reordered NADs", "old-uid", "new-uid", `[{"name":"blue","interface":"net1"},{"name":"blue","interface":"net2"}]`},
		{"deleted Pod", "old-uid", "", ""},
		{"runtime omits UID", "", "old-uid", `[{"name":"blue","interface":"net2"},{"name":"blue","interface":"net1"}]`},
		{"replacement Pod reordered NADs without request UID", "", "new-uid", `[{"name":"blue","interface":"net1"},{"name":"blue","interface":"net2"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr, c, links := newVFDelFixture(t, "blue")
			pr.PodUID, pr.nadName = tc.requestUID, "ns/blue"
			config.UnprivilegedMode = true
			var ops []ovsdb.Operation
			var err error
			for _, port := range []struct{ name, sandbox, ifName, nad string }{
				{"sibling", pr.SandboxID, "net2", "ns/blue"},
				{"foreign", "new-sandbox", "net1", "ns/blue/1"},
				{"other-network", pr.SandboxID, "net1", "ns/red/1"},
			} {
				ops, err = ovsops.CreateOrUpdateOVSPortOps(c, ops, "br-int", port.name, &vswitchd.Port{}, &vswitchd.Interface{
					ExternalIDs: map[string]string{"sandbox": port.sandbox, "pod-if-name": port.ifName,
						types.NADExternalID: port.nad, "vf-netdev-name": "wrong-vf"},
				})
				require.NoError(t, err, "build unrelated attachment %s", port.name)
			}
			_, err = ovsops.TransactAndCheck(c, ops)
			require.NoError(t, err, "create the unrelated attachment fixtures")
			require.Eventually(t, func() bool {
				stored, lookupErr := ovsops.GetOVSInterface(c, "rep0")
				return lookupErr == nil && stored.ExternalIDs[types.NADExternalID] == "ns/blue/1" &&
					len(c.Cache().Table(vswitchd.PortTable).Rows()) == 4
			}, time.Second, time.Millisecond, "wait for attachment metadata in the OVS monitor")
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			if tc.podUID != "" {
				require.NoError(t, indexer.Add(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
					Namespace: pr.PodNamespace, Name: pr.PodName, UID: k8stypes.UID(tc.podUID),
					Annotations: map[string]string{"k8s.v1.cni.cncf.io/networks": tc.networks},
				}}), "add the Pod with UID %s to the informer cache", tc.podUID)
			}
			response, err := pr.cmdDel(&ClientSet{podLister: corev1listers.NewPodLister(indexer)}, c)
			require.NoError(t, err, "resolve the original VF attachment during DEL")
			require.Equal(t, "vf0", response.PodIFInfo.NetdevName, "recover the old attachment's original VF name")
			// The shim reconstructs the request without the server's NAD key.
			pr.nadKey = ""
			require.NoError(t, (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, response.PodIFInfo, nil, nil), "remove the original VF representor")
			requirePortRemoved(t, c, "rep0", "wait for the original VF port to be removed")
			for _, name := range []string{"sibling", "foreign", "other-network"} {
				_, err = ovsops.GetOVSPort(c, name)
				require.NoError(t, err, "unrelated attachment %s must remain", name)
				links.AssertNotCalled(t, "LinkByName", name)
			}
		})
	}
}

func TestCmdDelVethIgnoresReplacementPodNADs(t *testing.T) {
	for _, tc := range []struct{ name, requestUID string }{
		{"with request UID", "old-uid"},
		{"without request UID", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, pr, links := secondaryVethDelFixture(t)
			pr.PodNamespace, pr.PodName, pr.PodUID = "ns", "pod", tc.requestUID
			pr.Netns = ""
			pr.CNIConf.PrevResult = &current.Result{CNIVersion: "1.0.0", IPs: []*current.IPConfig{{
				Address: net.IPNet{IP: net.ParseIP("10.0.0.5"), Mask: net.CIDRMask(24, 32)},
			}}}
			links.On("ConntrackDeleteFilters", mock.Anything, mock.Anything, mock.Anything).Return(uint(0), nil).Maybe()
			links.On("LinkByName", "secondary-veth").Return(nil, fmt.Errorf("host link absent")).Once()
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
			replacement := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Namespace: pr.PodNamespace, Name: pr.PodName, UID: "new-uid",
				Annotations: map[string]string{"k8s.v1.cni.cncf.io/networks": `[{"name":"red","interface":"net1"}]`},
			}}
			require.NoError(t, indexer.Add(replacement), "add the replacement Pod to the informer cache")
			clientset := &ClientSet{podLister: corev1listers.NewPodLister(indexer)}
			_, err := pr.cmdDel(clientset, c)
			require.NoError(t, err, "delete the old veth without using the replacement Pod's NADs")
			requirePortRemoved(t, c, "secondary-veth", "wait for the old secondary veth port to be removed")
			_, err = pr.cmdDel(clientset, c)
			require.NoError(t, err, "repeat DEL after the old attachment has already been removed")
			links.AssertNumberOfCalls(t, "ConntrackDeleteFilters", 0)
			for _, name := range []string{vethDelSandbox[:15], "sibling-veth", "foreign-veth", "other-veth"} {
				_, err = ovsops.GetOVSPort(c, name)
				require.NoError(t, err, "unrelated attachment %s must remain", name)
				links.AssertNotCalled(t, "LinkByName", name)
			}
			links.AssertExpectations(t)
		})
	}
}
