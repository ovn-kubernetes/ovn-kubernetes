// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package cni

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/ovn-kubernetes/libovsdb/client"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	ovsops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/vswitchd"
)

func TestCmdDelVFRecoversAttachmentFromOVS(t *testing.T) {
	for _, tc := range []struct {
		name, requestUID, podUID, networks string
	}{
		{"same Pod", "old-uid", "old-uid", `[{"name":"blue","interface":"net2"},{"name":"blue","interface":"net1"}]`},
		{"replacement Pod reordered NADs", "old-uid", "new-uid", `[{"name":"blue","interface":"net1"},{"name":"blue","interface":"net2"}]`},
		{"deleted Pod", "old-uid", "", ""},
		{"runtime omits UID", "", "old-uid", `[{"name":"blue","interface":"net2"},{"name":"blue","interface":"net1"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr, c, links := newVFDelFixture(t, "blue")
			pr.PodUID, pr.nadName = tc.requestUID, "ns/blue"
			config.UnprivilegedMode = true
			iface, err := ovsops.GetOVSInterface(c, "rep0")
			require.NoError(t, err, "look up the original representor")
			iface.ExternalIDs["pod-if-name"] = "net1"
			iface.ExternalIDs[types.NADExternalID] = "ns/blue/1"
			ops, err := c.Where(iface).Update(iface, &iface.ExternalIDs)
			require.NoError(t, err, "build the original attachment metadata update")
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
			require.NoError(t, err, "create the original and unrelated attachment fixtures")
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
				}}))
			}
			response, err := pr.cmdDel(&ClientSet{podLister: corev1listers.NewPodLister(indexer)}, c)
			require.NoError(t, err, "resolve the original VF attachment during DEL")
			require.Equal(t, "vf0", response.PodIFInfo.NetdevName, "recover the old attachment's original VF name")
			// The shim reconstructs the request without the server's NAD key.
			pr.nadKey = ""
			require.NoError(t, (&defaultPodRequestInterfaceOps{}).UnconfigureInterface(pr, c, response.PodIFInfo, nil, nil), "remove the original VF representor")
			require.Eventually(t, func() bool {
				_, lookupErr := ovsops.GetOVSPort(c, "rep0")
				return errors.Is(lookupErr, client.ErrNotFound)
			}, time.Second, time.Millisecond, "wait for the original VF port to be removed")
			for _, name := range []string{"sibling", "foreign", "other-network"} {
				_, err = ovsops.GetOVSPort(c, name)
				require.NoError(t, err, "unrelated attachment %s must remain", name)
				links.AssertNotCalled(t, "LinkByName", name)
			}
		})
	}
}

func TestCmdDelVethIgnoresReplacementPodNADs(t *testing.T) {
	c, pr, links := secondaryVethDelFixture(t)
	pr.PodNamespace, pr.PodName, pr.PodUID = "ns", "pod", "old-uid"
	links.On("LinkByName", "secondary-veth").Return(nil, fmt.Errorf("host link absent")).Once()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	replacement := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: pr.PodNamespace, Name: pr.PodName, UID: "new-uid",
		Annotations: map[string]string{"k8s.v1.cni.cncf.io/networks": `[{"name":"red","interface":"net1"}]`},
	}}
	require.NoError(t, indexer.Add(replacement), "add the replacement Pod to the informer cache")
	_, err := pr.cmdDel(&ClientSet{podLister: corev1listers.NewPodLister(indexer)}, c)
	require.NoError(t, err, "delete the old veth without using the replacement Pod's NADs")
	require.Eventually(t, func() bool {
		_, lookupErr := ovsops.GetOVSPort(c, "secondary-veth")
		return errors.Is(lookupErr, client.ErrNotFound)
	}, time.Second, time.Millisecond, "wait for the old secondary veth port to be removed")
	for _, name := range []string{vethDelSandbox[:15], "sibling-veth", "foreign-veth", "other-veth"} {
		_, err = ovsops.GetOVSPort(c, name)
		require.NoError(t, err, "unrelated attachment %s must remain", name)
		links.AssertNotCalled(t, "LinkByName", name)
	}
	links.AssertExpectations(t)
}
