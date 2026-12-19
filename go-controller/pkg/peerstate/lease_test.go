// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package peerstate

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	peerfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1/apis/clientset/versioned/fake"
)

func TestLeaseRenewalAfterPublicationFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	k := fake.NewSimpleClientset()
	c := peerfake.NewSimpleClientset()
	var deny atomic.Bool
	attempt := make(chan struct{}, 1)
	c.PrependReactor("create", "icnodepeers", func(ktesting.Action) (bool, runtime.Object, error) {
		if !deny.Load() {
			return false, nil, nil
		}
		select {
		case attempt <- struct{}{}:
		default:
		}
		return true, nil, apierrors.NewForbidden(corev1.Resource("icnodepeers"), "remote", nil)
	})
	nodes := coreinformers.NewNodeInformer(k, 0, cache.Indexers{})
	go nodes.RunWithContext(ctx)

	const tick = 20 * time.Millisecond
	done := make(chan error, 1)
	go func() { done <- publish(ctx, nodes, c, k, "default", tick) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("stopping publisher: %v", err)
		}
	})
	leases := k.CoordinationV1().Leases("default")
	poll := func(desc string, ok func() bool) {
		t.Helper()
		if err := wait.PollUntilContextTimeout(ctx, tick, 5*time.Second, true, func(context.Context) (bool, error) { return ok(), nil }); err != nil {
			t.Fatalf("%s: %v", desc, err)
		}
	}
	active := publisherActive(k, "default")
	poll("initial publication", func() bool { return active(ctx) })
	deny.Store(true)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "remote", UID: "node-1"}}
	if _, err := k.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating source Node: %v", err)
	}
	select {
	case <-attempt:
	case <-time.After(5 * time.Second):
		t.Fatal("publisher did not attempt the denied write")
	}
	renewed := func() time.Time {
		t.Helper()
		l, err := leases.Get(ctx, leaseName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("reading availability lease: %v", err)
		}
		return l.Spec.RenewTime.Time
	}
	// Allow a renewal already in flight at the time of the first failure to finish.
	time.Sleep(2 * tick)
	last := renewed()
	time.Sleep(4 * tick)
	if !renewed().Equal(last) {
		t.Fatal("publisher renewed the lease while a Node peer was missing")
	}
	deny.Store(false)
	poll("repair and lease renewal", func() bool {
		_, err := c.K8sV1alpha1().ICNodePeers().Get(ctx, node.Name, metav1.GetOptions{})
		return err == nil && renewed().After(last)
	})
}
