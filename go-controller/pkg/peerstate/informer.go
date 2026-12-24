// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package peerstate

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	equality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	watchtools "k8s.io/client-go/tools/watch"
	"k8s.io/klog/v2"

	api "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1"
	peerclient "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1/apis/clientset/versioned"
)

type client[L runtime.Object] interface {
	List(context.Context, metav1.ListOptions) (L, error)
	Watch(context.Context, metav1.ListOptions) (watch.Interface, error)
}

func listWatch[L runtime.Object](c client[L]) *cache.ListWatch {
	return &cache.ListWatch{
		ListWithContextFunc:  func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) { return c.List(ctx, opts) },
		WatchFuncWithContext: c.Watch,
	}
}

const peerListTimeout = 30 * time.Second

type source struct {
	core, peers    *cache.ListWatch
	node, selector string
	active         func(context.Context) bool
	// A denied peer watch forces one full core watch before the next cutover attempt.
	watchDenied atomic.Bool
	// A single reflector calls List and Watch in sequence. The two streams
	// resume at their own revisions from the preceding List.
	pending    *inventory
	retryAfter time.Duration
}

type inventory struct {
	coreRV, peerRV string
}

// NewNodeInformer uses full local Nodes and compact remote Nodes once the publisher has caught up.
func NewNodeInformer(k kubernetes.Interface, c peerclient.Interface, node, namespace string, period time.Duration) cache.SharedIndexInformer {
	s := &source{
		core:     listWatch(k.CoreV1().Nodes()),
		peers:    listWatch(c.K8sV1alpha1().ICNodePeers()),
		node:     node,
		selector: fields.OneTermEqualSelector("metadata.name", node).String(),
		active:   publisherActive(k, namespace),
	}
	lw := &cache.ListWatch{ListWithContextFunc: s.list, WatchFuncWithContext: s.watch}
	return cache.NewSharedIndexInformer(lw, &corev1.Node{}, period, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
}

func pages(ctx context.Context, client *cache.ListWatch, visit func(runtime.Object) error) (string, error) {
	opts := metav1.ListOptions{Limit: 500}
	for {
		page, err := client.ListWithContext(ctx, opts)
		if err != nil {
			return "", err
		}
		if err := meta.EachListItem(page, visit); err != nil {
			return "", err
		}
		m, err := meta.ListAccessor(page)
		if err != nil {
			return "", err
		}
		opts.Continue = m.GetContinue()
		if opts.Continue == "" {
			return m.GetResourceVersion(), nil
		}
	}
}

// Each handoff compares complete snapshots before Replace can generate deletes.
// A fresh heartbeat alone cannot distinguish a seeded inventory from a recreated CRD.
func (s *source) list(ctx context.Context, _ metav1.ListOptions) (runtime.Object, error) {
	s.pending = nil
	list := &corev1.NodeList{}
	rv, err := pages(ctx, s.core, func(v runtime.Object) error {
		list.Items = append(list.Items, *v.(*corev1.Node))
		return nil
	})
	if err != nil {
		return nil, err
	}
	inv := &inventory{coreRV: rv}
	if s.watchDenied.Swap(false) {
		s.retryAfter = min(5*time.Minute, max(30*time.Second, 2*s.retryAfter))
	} else if s.active(ctx) {
		probeCtx, cancel := context.WithTimeout(ctx, peerListTimeout)
		defer cancel()
		remote := make(map[string]*corev1.Node, len(list.Items))
		peerRV, err := pages(probeCtx, s.peers, func(v runtime.Object) error {
			peer := v.(*api.ICNodePeer)
			if peer.Name == s.node {
				return nil
			}
			n, err := asNode(peer)
			if err == nil {
				remote[n.Name] = n
			}
			return err
		})
		if err == nil && peerRV != "" && s.covered(list.Items, remote) && probeCtx.Err() == nil && s.active(probeCtx) {
			inv.peerRV = peerRV
			for i := range list.Items {
				if n := remote[list.Items[i].Name]; n != nil {
					list.Items[i] = *n
				}
			}
		} else {
			// During sustained Node churn the two snapshots can differ on every attempt.
			// Keep serving core events and space out the expensive comparisons.
			s.retryAfter = min(5*time.Minute, max(30*time.Second, 2*s.retryAfter))
			klog.V(2).Infof("Keeping the core Node watch because the peer inventory is incomplete (list error: %v)", err)
		}
	} else {
		s.retryAfter = 0
	}
	list.ResourceVersion = inv.coreRV + "/" + inv.peerRV
	s.pending = inv
	return list, nil
}

func (s *source) covered(nodes []corev1.Node, remote map[string]*corev1.Node) bool {
	count := 0
	for i := range nodes {
		n := &nodes[i]
		if n.Name == s.node {
			continue
		}
		count++
		p := remote[n.Name]
		if p == nil || n.UID != p.UID || !equality.Semantic.DeepEqual(Project(n), Project(p)) {
			return false
		}
	}
	return len(remote) == count
}

func expired(reason string) watch.Event {
	return watch.Event{Type: watch.Error, Object: &apierrors.NewResourceExpired(reason).ErrStatus}
}

// Retry each underlying stream from its own revision. HTTP 410 can be returned
// on open or in-stream; either requires a new pair of snapshots.
func resume(ctx context.Context, rv string, open cache.WatchFuncWithContext) (watch.Interface, error) {
	return watchtools.NewRetryWatcherWithContext(ctx, rv, &cache.ListWatch{WatchFuncWithContext: func(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
		w, err := open(ctx, o)
		if !apierrors.IsGone(err) && !apierrors.IsResourceExpired(err) && !apierrors.IsNotFound(err) {
			return w, err
		}
		ch := make(chan watch.Event, 1)
		ch <- expired(err.Error())
		close(ch)
		return watch.NewProxyWatcher(ch), nil
	}})
}

func (s *source) watch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	if opts.SendInitialEvents != nil && *opts.SendInitialEvents {
		return nil, apierrors.NewBadRequest("peer handoff requires paginated list snapshots")
	}
	inv := s.pending
	if inv == nil || opts.ResourceVersion != inv.coreRV+"/"+inv.peerRV {
		return nil, apierrors.NewResourceExpired("refresh peer inventory")
	}
	s.pending = nil
	peerMode := inv.peerRV != ""
	ctx, cancel := context.WithCancel(ctx)
	// Report the selected mode only once the API server has opened every
	// required stream. RetryWatcher itself returns before opening a connection.
	streamsNeeded := int32(1)
	if peerMode {
		streamsNeeded++
	}
	var opened atomic.Int32
	trackOpen := func(open cache.WatchFuncWithContext) cache.WatchFuncWithContext {
		report := sync.OnceFunc(func() {
			if opened.Add(1) == streamsNeeded {
				klog.Infof("Watching *v1.NodeList on %s with remote peers enabled=%t", s.node, peerMode)
			}
		})
		return func(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			stream, err := open(ctx, opts)
			if err == nil && stream != nil {
				report()
			}
			return stream, err
		}
	}
	core, err := resume(ctx, inv.coreRV, trackOpen(func(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
		if peerMode {
			o.FieldSelector = s.selector
		}
		return s.core.WatchWithContext(ctx, o)
	}))
	if err != nil {
		cancel()
		return nil, err
	}
	var remote <-chan watch.Event
	var peers watch.Interface
	if peerMode {
		peers, err = resume(ctx, inv.peerRV, trackOpen(s.peers.WatchWithContext))
		if err != nil {
			core.Stop()
			cancel()
			return nil, err
		}
		remote = peers.ResultChan()
	}
	ch := make(chan watch.Event)
	out := watch.NewProxyWatcher(ch)
	pollPeriod := 30 * time.Second
	if !peerMode {
		pollPeriod = max(pollPeriod, s.retryAfter)
	}
	pollPeriod = wait.Jitter(pollPeriod, .4)
	go func() {
		defer close(ch)
		defer cancel()
		defer core.Stop()
		if peers != nil {
			defer peers.Stop()
		}
		ticker := time.NewTicker(pollPeriod)
		defer ticker.Stop()
		for {
			var e watch.Event
			var ok bool
			var fromPeer bool
			select {
			case <-ctx.Done():
				return
			case <-out.StopChan():
				return
			case <-ticker.C:
				if s.active(ctx) == peerMode {
					continue
				}
				e = expired("publisher availability changed")
				ok = true
			case e, ok = <-core.ResultChan():
			case e, ok = <-remote:
				fromPeer = true
			}
			if !ok {
				return
			}
			if fromPeer && e.Type == watch.Error {
				err := apierrors.FromObject(e.Object)
				if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
					s.watchDenied.Store(true)
					e = expired(err.Error())
				}
			}
			if fromPeer && e.Type != watch.Error {
				// Names are immutable. Only the core stream owns the local Node,
				// including when it is deleted and recreated with a new UID.
				peer := e.Object.(*api.ICNodePeer)
				if peer.Name == s.node {
					continue
				}
				node, err := asNode(peer)
				if err != nil {
					e = expired(err.Error())
				} else {
					e.Object = node
				}
			}
			select {
			case ch <- e:
			case <-ctx.Done():
				return
			case <-out.StopChan():
				return
			}
			if e.Type == watch.Error {
				return
			}
		}
	}()
	return &cancelWatch{Interface: out, cancel: cancel}, nil
}

type cancelWatch struct {
	watch.Interface
	cancel context.CancelFunc
}

func (w *cancelWatch) Stop() {
	w.cancel()
	w.Interface.Stop()
}
