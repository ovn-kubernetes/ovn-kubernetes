// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package peerstate

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"

	peerapi "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1"
	peerclient "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1/apis/clientset/versioned"
	peertyped "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1/apis/clientset/versioned/typed/icpeer/v1alpha1"
	peerinformers "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1/apis/informers/externalversions/icpeer/v1alpha1"
)

// publishNodes runs on the cluster-manager leader. Peer changes also enqueue their
// owner so a deleted or edited projection is repaired without a Node update.
func publishNodes(ctx context.Context, nodes cache.SharedIndexInformer, client peerclient.Interface, health *publisherHealth) error {
	peers := peerinformers.NewICNodePeerInformer(client, 0, cache.Indexers{})
	resource := client.K8sV1alpha1().ICNodePeers()
	return runPublisher(ctx, nodes, peers, health, func(ctx context.Context, key string) error {
		return syncPeer(ctx, key, nodes.GetStore(), peers.GetStore(), resource)
	})
}

func runPublisher(ctx context.Context, source, peers cache.SharedIndexInformer, health *publisherHealth, reconcile func(context.Context, string) error) error {
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	defer q.ShutDown()
	enqueue := func(obj interface{}) {
		key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
		if err == nil {
			q.Add(key)
		}
	}
	nh, err := source.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: enqueue, UpdateFunc: func(_, n interface{}) { enqueue(n) }, DeleteFunc: enqueue})
	if err != nil {
		return err
	}
	defer func() {
		if err := source.RemoveEventHandler(nh); err != nil {
			klog.Errorf("Removing peer publisher source handler: %v", err)
		}
	}()
	_, err = peers.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: enqueue, UpdateFunc: func(_, n interface{}) { enqueue(n) }, DeleteFunc: enqueue})
	if err != nil {
		return err
	}
	go peers.RunWithContext(ctx)
	if !cache.WaitForCacheSync(ctx.Done(), source.HasSynced, peers.HasSynced) {
		return nil
	}
	initial := sets.New(source.GetStore().ListKeys()...)
	initial.Insert(peers.GetStore().ListKeys()...)
	for key := range initial {
		q.Add(key)
	}
	if len(initial) == 0 {
		close(health.seeded)
	}
	failed := sets.New[string]()
	stop := context.AfterFunc(ctx, q.ShutDown)
	defer stop()
	for {
		key, done := q.Get()
		if done || ctx.Err() != nil {
			return nil
		}
		writeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := reconcile(writeCtx, key)
		cancel()
		if err != nil && ctx.Err() == nil {
			klog.Errorf("Publishing peer %s: %v", key, err)
			failed.Insert(key)
			health.failed.Store(true)
			q.AddRateLimited(key)
		} else {
			failed.Delete(key)
			health.failed.Store(len(failed) != 0)
			q.Forget(key)
			if initial.Has(key) {
				initial.Delete(key)
				if len(initial) == 0 {
					close(health.seeded)
				}
			}
		}
		q.Done(key)
	}
}

func syncPeer(ctx context.Context, key string, nodes, peers cache.Store, r peertyped.ICNodePeerInterface) error {
	node, hasNode, err := nodes.GetByKey(key)
	if err != nil {
		return err
	}
	cached, hasPeer, err := peers.GetByKey(key)
	if err != nil {
		return err
	}
	if !hasNode {
		if !hasPeer {
			return nil
		}
		// A replacement Node can take the same name while this deletion is in flight.
		// Only delete the peer revision observed for the missing Node.
		old := cached.(*peerapi.ICNodePeer)
		uid, rv := old.GetUID(), old.GetResourceVersion()
		err := r.Delete(ctx, key, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}})
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	want := desired(node.(*corev1.Node))
	if !hasPeer {
		_, err = r.Create(ctx, want, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return err
	}
	old := cached.(*peerapi.ICNodePeer)
	if apiequality.Semantic.DeepEqual(old.Spec, want.Spec) && apiequality.Semantic.DeepEqual(old.GetOwnerReferences(), want.GetOwnerReferences()) {
		return nil
	}
	next := old.DeepCopy()
	next.Spec = want.Spec
	next.SetOwnerReferences(want.GetOwnerReferences())
	_, err = r.Update(ctx, next, metav1.UpdateOptions{})
	return err
}
