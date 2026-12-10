// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package peerstate

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"

	api "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1"
)

func TestHandoffRequiresCompleteProjection(t *testing.T) {
	remote := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "remote", UID: "current", Labels: map[string]string{"pool": "blue"}, Annotations: map[string]string{"example.org/noise": "full"}}}
	peer := desired(remote)
	replaced := peer.DeepCopy()
	replaced.OwnerReferences[0].UID = "old"
	stale := peer.DeepCopy()
	stale.Spec.Labels["pool"] = "old"
	extra := peer.DeepCopy()
	extra.Name = "gone"
	extra.OwnerReferences[0].Name = "gone"
	for _, tc := range []struct {
		name  string
		peers []api.ICNodePeer
		ready bool
	}{
		{"empty", nil, false}, {"previous owner", []api.ICNodePeer{*replaced}, false}, {"stale policy labels", []api.ICNodePeer{*stale}, false}, {"stale extra peer", []api.ICNodePeer{*peer, *extra}, false}, {"complete", []api.ICNodePeer{*peer}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := source{node: "local", prototype: &corev1.NodeList{}, active: func(context.Context) bool { return true },
				core: &cache.ListWatch{ListWithContextFunc: func(context.Context, metav1.ListOptions) (runtime.Object, error) {
					return &corev1.NodeList{ListMeta: metav1.ListMeta{ResourceVersion: "10"}, Items: []corev1.Node{*remote}}, nil
				}},
				peers: &cache.ListWatch{ListWithContextFunc: func(context.Context, metav1.ListOptions) (runtime.Object, error) {
					return &api.ICNodePeerList{ListMeta: metav1.ListMeta{ResourceVersion: "20"}, Items: tc.peers}, nil
				}}}
			list, err := s.list(context.Background(), metav1.ListOptions{})
			if err != nil {
				t.Fatal(err)
			}
			items := list.(*corev1.NodeList).Items
			if len(items) != 1 || items[0].UID != "current" || items[0].Labels["pool"] != "blue" {
				t.Fatalf("unsafe handoff: %+v", items)
			}
			if (s.pending.peerRV != "") != tc.ready || (items[0].Annotations["example.org/noise"] == "") != tc.ready {
				t.Fatal("wrong inventory source")
			}
		})
	}
}

func TestPodBindingPreservesUID(t *testing.T) {
	pending := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "launcher", Namespace: "default", UID: "one"}}
	local := pending.DeepCopy()
	local.Spec.NodeName = "local"
	next := local.DeepCopy()
	next.UID = "two"
	s := &source{node: "local", getUID: func(context.Context, types.NamespacedName) (types.UID, error) { return next.UID, nil }}
	add := watch.Event{Type: watch.Added, Object: local}
	bind := watch.Event{Type: watch.Modified, Object: desiredPodPeer(local)}
	for _, order := range [][]watch.Event{{add, bind}, {bind, add}} {
		inv := &inventory{owners: map[types.NamespacedName]origin{}, retired: map[streamKey]types.UID{}}
		inv.event(context.Background(), s, watch.Event{Type: watch.Added, Object: desiredPodPeer(pending)}, true)
		for _, e := range order {
			isPeer := e.Type == watch.Modified
			got, send := inv.event(context.Background(), s, e, isPeer)
			if send == isPeer || send && (got.Type != watch.Modified || got.Object != local) {
				t.Fatalf("binding produced %v", got)
			}
		}
		// A replacement now lives remotely; a late local deletion must leave it visible.
		next.Spec.NodeName = "remote"
		got, send := inv.event(context.Background(), s, watch.Event{Type: watch.Modified, Object: desiredPodPeer(next)}, true)
		if !send || got.Type != watch.Modified {
			t.Fatal("lost replacement")
		}
		if _, send = inv.event(context.Background(), s, watch.Event{Type: watch.Deleted, Object: local}, false); send {
			t.Fatal("deleted new UID")
		}
	}
}
