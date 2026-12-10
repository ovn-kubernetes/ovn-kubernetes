// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package peerstate

import (
	"context"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	api "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1"
	peerfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1/apis/clientset/versioned/fake"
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
	add := watch.Event{Type: watch.Added, Object: local}
	bind := watch.Event{Type: watch.Modified, Object: desiredPodPeer(local)}
	for _, order := range [][]watch.Event{{add, bind}, {bind, add}} {
		s := &source{node: "local", getUID: func(context.Context, types.NamespacedName) (types.UID, error) { return next.UID, nil }}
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

func TestLatePendingPeerAfterLocalDelete(t *testing.T) {
	for _, mode := range []string{"peer", "core"} {
		t.Run(mode, func(t *testing.T) {
			s := &source{node: "local", getUID: func(context.Context, types.NamespacedName) (types.UID, error) {
				t.Fatal("recent deletion required a live GET")
				return "", nil
			}}
			newInventory := func() *inventory {
				return &inventory{owners: map[types.NamespacedName]origin{}, retired: map[streamKey]types.UID{}}
			}
			inv := newInventory()
			if mode == "core" {
				inv = &inventory{}
			}
			local := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "launcher", Namespace: "games", UID: "old"}, Spec: corev1.PodSpec{NodeName: s.node}}
			deliver := func(typ watch.EventType, obj runtime.Object, peer bool, want watch.EventType) {
				t.Helper()
				got, send := inv.event(t.Context(), s, watch.Event{Type: typ, Object: obj}, peer)
				if send != (want != "") || send && got.Type != want {
					t.Fatalf("%s %T: send=%t, event=%s, want %q", typ, obj, send, got.Type, want)
				}
			}
			deliver(watch.Added, local, false, watch.Added)
			deliver(watch.Deleted, local, false, watch.Deleted)
			inv = newInventory()
			pending := local.DeepCopy()
			pending.Spec.NodeName = ""
			deliver(watch.Added, desiredPodPeer(pending), true, "")
			deliver(watch.Modified, desiredPodPeer(pending), true, "")
			deliver(watch.Modified, desiredPodPeer(local), true, "")
			deliver(watch.Deleted, desiredPodPeer(local), true, "")
			pending.UID = "replacement"
			deliver(watch.Added, desiredPodPeer(pending), true, watch.Added)
		})
	}
}

func TestEvictedLocalPodDeletion(t *testing.T) {
	first := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "deleted", Namespace: "games", UID: "old", CreationTimestamp: metav1.NewTime(time.Unix(50, 0))}}
	gets := 0
	s := &source{node: "local", getUID: func(_ context.Context, k types.NamespacedName) (types.UID, error) {
		gets++
		if k.Name == "waiting" {
			return "live", nil
		}
		return "", apierrors.NewNotFound(corev1.Resource("pods"), k.Name)
	}}
	s.deletes.remember(first)
	for i := range recentLocalPodDeletes {
		p := first.DeepCopy()
		p.UID = types.UID(fmt.Sprint(i))
		s.deletes.remember(p)
	}
	inv := &inventory{owners: map[types.NamespacedName]origin{}, retired: map[streamKey]types.UID{}}
	for _, tc := range []struct {
		name    string
		uid     types.UID
		created int64
		send    bool
		gets    int
	}{{"deleted", "old", 50, false, 1}, {"waiting", "live", 50, true, 2}, {"fresh", "new", 51, true, 2}} {
		p := first.DeepCopy()
		p.Name, p.UID, p.CreationTimestamp = tc.name, tc.uid, metav1.NewTime(time.Unix(tc.created, 0))
		e, send := inv.event(t.Context(), s, watch.Event{Type: watch.Added, Object: desiredPodPeer(p)}, true)
		if send != tc.send || (send && e.Type != watch.Added) || gets != tc.gets {
			t.Fatalf("%s: send=%t, event=%s, total GETs=%d", tc.name, send, e.Type, gets)
		}
	}
}

func TestRelistAfterRejectingScheduledPeer(t *testing.T) {
	ctx := t.Context()
	local := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "launcher", Namespace: "games", UID: "current"}, Spec: corev1.PodSpec{NodeName: "local"}}
	old := local.DeepCopy()
	old.UID, old.Spec.NodeName = "old", "remote"
	pods := fake.NewSimpleClientset(local).CoreV1().Pods(local.Namespace)
	peers := peerfake.NewSimpleClientset(desiredPodPeer(old)).K8sV1alpha1().ICPodPeers(local.Namespace)
	s := &source{node: "local", prototype: &corev1.PodList{}, core: listWatch(pods), peers: listWatch(peers), active: func(context.Context) bool { return true }}
	check := func(want types.UID) {
		t.Helper()
		list, err := s.list(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		items := list.(*corev1.PodList).Items
		if want == "" {
			if len(items) != 0 {
				t.Fatalf("stale peer returned by relist: %s", items[0].UID)
			}
		} else if len(items) != 1 || items[0].UID != want {
			t.Fatalf("expected UID %q, got %v", want, items)
		}
	}
	check(local.UID)
	if err := pods.Delete(ctx, local.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	check("")
	replacement := old.DeepCopy()
	replacement.UID = "replacement"
	if _, err := pods.Create(ctx, replacement, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := peers.Update(ctx, desiredPodPeer(replacement), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	check(replacement.UID)
}
