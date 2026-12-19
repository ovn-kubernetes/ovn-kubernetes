// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package peerstate

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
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
		{"empty", nil, false},
		{"previous owner", []api.ICNodePeer{*replaced}, false},
		{"stale policy labels", []api.ICNodePeer{*stale}, false},
		{"stale extra peer", []api.ICNodePeer{*peer, *extra}, false},
		{"complete", []api.ICNodePeer{*peer}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := source{node: "local", active: func(context.Context) bool { return true },
				core: &cache.ListWatch{ListWithContextFunc: func(context.Context, metav1.ListOptions) (runtime.Object, error) {
					return &corev1.NodeList{ListMeta: metav1.ListMeta{ResourceVersion: "10"}, Items: []corev1.Node{*remote}}, nil
				}},
				peers: &cache.ListWatch{ListWithContextFunc: func(context.Context, metav1.ListOptions) (runtime.Object, error) {
					return &api.ICNodePeerList{ListMeta: metav1.ListMeta{ResourceVersion: "20"}, Items: tc.peers}, nil
				}}}
			list, err := s.list(t.Context(), metav1.ListOptions{})
			if err != nil {
				t.Fatalf("listing handoff inventory: %v", err)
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

func TestPeerListCanFallBack(t *testing.T) {
	for _, failure := range []string{"deadline", "expired lease"} {
		t.Run(failure, func(t *testing.T) {
			active := true
			s := &source{node: "local", active: func(context.Context) bool { return active }}
			s.core = &cache.ListWatch{ListWithContextFunc: func(context.Context, metav1.ListOptions) (runtime.Object, error) {
				return &corev1.NodeList{ListMeta: metav1.ListMeta{ResourceVersion: "1"}}, nil
			}}
			s.peers = &cache.ListWatch{ListWithContextFunc: func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
				if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > peerListTimeout {
					t.Fatal("missing peer pagination deadline")
				}
				if opts.Continue == "" {
					return &api.ICNodePeerList{ListMeta: metav1.ListMeta{Continue: "next"}}, nil
				}
				if failure == "deadline" {
					return nil, context.DeadlineExceeded
				}
				active = false
				return &api.ICNodePeerList{ListMeta: metav1.ListMeta{ResourceVersion: "2"}}, nil
			}}
			if _, err := s.list(t.Context(), metav1.ListOptions{}); err != nil || s.pending.coreRV != "1" || s.pending.peerRV != "" || s.retryAfter == 0 {
				t.Fatalf("failed to retain core snapshot after %s: inventory=%+v, error=%v", failure, s.pending, err)
			}
		})
	}
}

func TestDeniedPeerWatchRestoresCore(t *testing.T) {
	var peerLists int
	coreOpts := make(chan metav1.ListOptions, 2)
	s := &source{node: "local", selector: "metadata.name=local", active: func(context.Context) bool { return true }}
	s.core = &cache.ListWatch{ListWithContextFunc: func(context.Context, metav1.ListOptions) (runtime.Object, error) {
		return &corev1.NodeList{ListMeta: metav1.ListMeta{ResourceVersion: "1"}}, nil
	}, WatchFuncWithContext: func(_ context.Context, opts metav1.ListOptions) (watch.Interface, error) {
		coreOpts <- opts
		return watch.NewRaceFreeFake(), nil
	}}
	s.peers = &cache.ListWatch{ListWithContextFunc: func(context.Context, metav1.ListOptions) (runtime.Object, error) {
		peerLists++
		return &api.ICNodePeerList{ListMeta: metav1.ListMeta{ResourceVersion: "2"}}, nil
	}, WatchFuncWithContext: func(context.Context, metav1.ListOptions) (watch.Interface, error) {
		return nil, apierrors.NewForbidden(corev1.Resource("icnodepeers"), "", nil)
	}}
	open := func() watch.Interface {
		t.Helper()
		list, err := s.list(t.Context(), metav1.ListOptions{})
		if err != nil {
			t.Fatalf("listing Nodes: %v", err)
		}
		w, err := s.watch(t.Context(), metav1.ListOptions{ResourceVersion: list.(*corev1.NodeList).ResourceVersion})
		if err != nil {
			t.Fatalf("opening Node watch: %v", err)
		}
		return w
	}
	opts := func() metav1.ListOptions {
		t.Helper()
		select {
		case o := <-coreOpts:
			return o
		case <-time.After(3 * time.Second):
			t.Fatal("core watch did not open")
			return metav1.ListOptions{}
		}
	}
	w := open()
	defer w.Stop()
	if opts().FieldSelector != s.selector {
		t.Fatal("initial core watch did not select the local Node")
	}
	select {
	case e := <-w.ResultChan():
		if e.Type != watch.Error || !apierrors.IsResourceExpired(apierrors.FromObject(e.Object)) {
			t.Fatalf("expected a relist on denial, got %v", e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("peer watch denial did not trigger a relist")
	}
	w.Stop()
	w = open()
	defer w.Stop()
	if opts().FieldSelector != "" || s.retryAfter == 0 || peerLists != 1 {
		t.Fatal("peer denial did not restore a full core watch with backoff")
	}
}

// The local Node has an ICNodePeer too. A delayed delete on the peer stream
// must leave the full Node intact while remote peer changes still reach the cache.
func TestNodeStreamsKeepLocalNode(t *testing.T) {
	local := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "local", UID: "local-uid", ResourceVersion: "11", Annotations: map[string]string{"example.org/local-only": "full"}}}
	remote := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "remote", UID: "remote-uid", Labels: map[string]string{"pool": "blue"}}}
	nodes, peers := watch.NewRaceFreeFake(), watch.NewRaceFreeFake()
	s := &source{
		node: local.Name, selector: "metadata.name=local",
		pending: &inventory{coreRV: "10", peerRV: "20"},
		core: &cache.ListWatch{WatchFuncWithContext: func(_ context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			if opts.ResourceVersion != "10" || opts.FieldSelector != "metadata.name=local" {
				t.Errorf("unexpected local watch options: %+v", opts)
			}
			return nodes, nil
		}},
		peers: &cache.ListWatch{WatchFuncWithContext: func(_ context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			if opts.ResourceVersion != "20" || opts.FieldSelector != "" {
				t.Errorf("unexpected peer watch options: %+v", opts)
			}
			return peers, nil
		}},
		active: func(context.Context) bool { return true },
	}
	w, err := s.watch(t.Context(), metav1.ListOptions{ResourceVersion: "10/20"})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	next := func() *corev1.Node {
		t.Helper()
		select {
		case event := <-w.ResultChan():
			node, ok := event.Object.(*corev1.Node)
			if !ok || event.Type != watch.Modified {
				t.Fatalf("expected a Node update, got %+v", event)
			}
			return node
		case <-time.After(3 * time.Second):
			t.Fatal("no Node update")
			return nil
		}
	}
	nodes.Modify(local)
	if n := next(); n.UID != local.UID || n.Annotations["example.org/local-only"] != "full" {
		t.Fatalf("lost the full local Node: %+v", n)
	}
	deleted, changed := desired(local), desired(remote)
	deleted.ResourceVersion, changed.ResourceVersion = "21", "22"
	peers.Delete(deleted)
	peers.Modify(changed)
	if n := next(); n.UID != remote.UID || n.Labels["pool"] != "blue" {
		t.Fatalf("wrong remote update: %+v", n)
	}
}
