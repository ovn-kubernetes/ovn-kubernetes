// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package peerstate

import (
	"context"
	"fmt"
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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	watchtools "k8s.io/client-go/tools/watch"
	"k8s.io/klog/v2"
	"k8s.io/utils/lru"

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

type object interface {
	runtime.Object
	metav1.Object
}

const peerListTimeout = 30 * time.Second
const uidLookupTimeout = 3 * time.Second

type source struct {
	core, peers    *cache.ListWatch
	node, selector string
	prototype      runtime.Object
	active         func(context.Context) bool
	getUID         func(context.Context, types.NamespacedName) (types.UID, error)
	deletes        localPodDeletes
	// A denied peer watch forces one full core watch before the next cutover attempt.
	watchDenied atomic.Bool
	// A single reflector calls List and Watch in sequence. Watch takes the
	// snapshot and its two independent resume points from the preceding List.
	pending    *inventory
	retryAfter time.Duration
}

type origin struct {
	uid  types.UID
	peer bool
}

type streamKey struct {
	name types.NamespacedName
	peer bool
}

type inventory struct {
	coreRV, peerRV string
	owners         map[types.NamespacedName]origin
	retired        map[streamKey]types.UID
}

func key(o object) types.NamespacedName {
	return types.NamespacedName{Namespace: o.GetNamespace(), Name: o.GetName()}
}

func nodeFor(o object) string {
	switch v := o.(type) {
	case *corev1.Node:
		return v.Name
	case *corev1.Pod:
		return v.Spec.NodeName
	default:
		panic(fmt.Sprintf("unexpected core object %T", o))
	}
}

func projection(o object) interface{} {
	switch v := o.(type) {
	case *corev1.Node:
		return Project(v)
	case *corev1.Pod:
		return desiredPodPeer(v).Spec
	default:
		panic(fmt.Sprintf("unexpected core object %T", o))
	}
}

func decode(obj runtime.Object) (object, error) {
	switch v := obj.(type) {
	case *api.ICNodePeer:
		return asNode(v)
	case *api.ICPodPeer:
		return asPod(v)
	default:
		return nil, fmt.Errorf("unexpected peer object %T", obj)
	}
}

// NewNodeInformer uses full local Nodes and compact remote Nodes once the publisher has caught up.
func NewNodeInformer(k kubernetes.Interface, c peerclient.Interface, node, namespace string, period time.Duration) cache.SharedIndexInformer {
	nodes := k.CoreV1().Nodes()
	s := &source{
		core:  listWatch(nodes),
		peers: listWatch(c.K8sV1alpha1().ICNodePeers()),
		node:  node, selector: fields.OneTermEqualSelector("metadata.name", node).String(),
		prototype: &corev1.NodeList{},
		active:    publisherActive(k, namespace),
		getUID: func(ctx context.Context, key types.NamespacedName) (types.UID, error) {
			v, e := nodes.Get(ctx, key.Name, metav1.GetOptions{})
			if e != nil {
				return "", e
			}
			return v.UID, nil
		},
	}
	return s.informer(&corev1.Node{}, period)
}

// NewPodInformer preserves the shared Pod index while changing the remote source.
func NewPodInformer(k kubernetes.Interface, c peerclient.Interface, node, namespace string, period time.Duration) cache.SharedIndexInformer {
	pods := k.CoreV1().Pods(metav1.NamespaceAll)
	s := &source{
		core:  listWatch(pods),
		peers: listWatch(c.K8sV1alpha1().ICPodPeers(metav1.NamespaceAll)),
		node:  node, selector: fields.OneTermEqualSelector("spec.nodeName", node).String(),
		prototype: &corev1.PodList{},
		active:    publisherActive(k, namespace),
		getUID: func(ctx context.Context, key types.NamespacedName) (types.UID, error) {
			v, e := k.CoreV1().Pods(key.Namespace).Get(ctx, key.Name, metav1.GetOptions{})
			if e != nil {
				return "", e
			}
			return v.UID, nil
		},
	}
	return s.informer(&corev1.Pod{}, period)
}

func (s *source) informer(obj runtime.Object, period time.Duration) cache.SharedIndexInformer {
	return cache.NewSharedIndexInformer(&cache.ListWatch{ListWithContextFunc: s.list, WatchFuncWithContext: s.watch}, obj, period, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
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
	core := map[types.NamespacedName]object{}
	rv, err := pages(ctx, s.core, func(v runtime.Object) error { o := v.(object); core[key(o)] = o; return nil })
	if err != nil {
		return nil, err
	}
	inv := &inventory{coreRV: rv}
	if s.watchDenied.Swap(false) {
		s.retryAfter = min(5*time.Minute, max(30*time.Second, 2*s.retryAfter))
	} else if s.active(ctx) {
		probeCtx, cancel := context.WithTimeout(ctx, peerListTimeout)
		defer cancel()
		remote := map[types.NamespacedName]object{}
		peerRV, err := pages(probeCtx, s.peers, func(v runtime.Object) error {
			o, err := decode(v)
			if err != nil {
				return err
			}
			if nodeFor(o) != s.node {
				remote[key(o)] = o
			}
			return nil
		})
		if err == nil && s.covered(core, remote) && probeCtx.Err() == nil && s.active(probeCtx) {
			inv.retired = make(map[streamKey]types.UID)
			inv.peerRV = peerRV
			inv.owners = make(map[types.NamespacedName]origin, len(core))
			for k, o := range core {
				p, remoteKey := remote[k]
				if remoteKey {
					core[k] = p
				}
				inv.owners[k] = origin{o.GetUID(), remoteKey}
			}
		} else {
			// Under sustained churn the two lists can differ on every attempt.
			// Keep serving core events and space out the expensive comparisons.
			s.retryAfter = min(5*time.Minute, max(30*time.Second, 2*s.retryAfter))
			klog.V(2).Infof("Keeping the core %T watch; peer inventory is incomplete (list error: %v)", s.prototype, err)
		}
	} else {
		s.retryAfter = 0
	}
	objs := make([]runtime.Object, 0, len(core))
	for _, o := range core {
		objs = append(objs, o)
	}
	list := s.prototype.DeepCopyObject()
	if err := meta.SetList(list, objs); err != nil {
		return nil, err
	}
	m, err := meta.ListAccessor(list)
	if err != nil {
		return nil, err
	}
	m.SetResourceVersion(inv.coreRV + "/" + inv.peerRV)
	s.pending = inv
	return list, nil
}

func (s *source) covered(core, remote map[types.NamespacedName]object) bool {
	n := 0
	for k, o := range core {
		if nodeFor(o) == s.node {
			continue
		}
		n++
		p := remote[k]
		if p == nil || o.GetUID() != p.GetUID() || !equality.Semantic.DeepEqual(projection(o), projection(p)) {
			return false
		}
	}
	return len(remote) == n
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
				klog.Infof("Watching %T on %s with remote peers enabled=%t", s.prototype, s.node, peerMode)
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
			if e.Type != watch.Error {
				e, ok = inv.event(ctx, s, e, fromPeer)
				if !ok {
					continue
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

const recentLocalPodDeletes = 1024

// A local Pod can disappear before the peer watch delivers its pending state.
// Short-lived Pods might never get a peer. Bound the UID history and remember
// the newest creation time evicted so an older pending peer can be verified.
type localPodDeletes struct {
	mu             sync.Mutex
	recent         *lru.Cache
	evictedThrough *metav1.Time
}

func (h *localPodDeletes) remember(p *corev1.Pod) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.recent == nil {
		h.recent = lru.NewWithEvictionFunc(recentLocalPodDeletes, func(_ lru.Key, value interface{}) {
			created := value.(metav1.Time)
			if h.evictedThrough == nil || created.After(h.evictedThrough.Time) {
				h.evictedThrough = &created
			}
		})
	}
	h.recent.Add(p.UID, p.CreationTimestamp)
}

func (h *localPodDeletes) lookup(p *corev1.Pod) (deleted, verify bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.recent == nil {
		return false, false
	}
	_, deleted = h.recent.Get(p.UID)
	return deleted, !deleted && h.evictedThrough != nil && !p.CreationTimestamp.After(h.evictedThrough.Time)
}

// A pending launcher can bind locally while the peer stream still describes it
// as remote. Prefer the full Pod for that UID. A same-name recreation on the
// other source needs a live UID check before displacing the current owner.
func (inv *inventory) event(ctx context.Context, s *source, e watch.Event, peer bool) (watch.Event, bool) {
	if pod, ok := e.Object.(*corev1.Pod); ok && e.Type == watch.Deleted && pod.Spec.NodeName == s.node {
		s.deletes.remember(pod)
	}
	// Keep local deletion history across handoffs, including while the full core watch is active.
	if inv.owners == nil {
		return e, true
	}
	var o object
	if peer {
		var err error
		o, err = decode(e.Object)
		if err != nil {
			return expired(err.Error()), true
		}
	} else {
		o = e.Object.(object)
	}
	k := key(o)
	stream := streamKey{k, peer}
	if uid, ok := inv.retired[stream]; ok {
		if uid == o.GetUID() {
			if e.Type == watch.Deleted {
				delete(inv.retired, stream)
			}
			return watch.Event{}, false
		}
		delete(inv.retired, stream)
	}
	old, exists := inv.owners[k]
	next := origin{o.GetUID(), peer}
	if peer && nodeFor(o) == s.node {
		if !exists || !old.peer {
			return watch.Event{}, false
		}
		if old.uid != next.uid {
			return expired("local assignment replaced a remote object"), true
		}
		if e.Type != watch.Deleted {
			return watch.Event{}, false
		}
	}
	if e.Type == watch.Deleted {
		if !exists || old != next {
			return watch.Event{}, false
		}
		delete(inv.owners, k)
	} else {
		collision := exists && old.peer != peer && old.uid != next.uid
		if exists && !old.peer && peer && old.uid == next.uid {
			return watch.Event{}, false
		}
		var verifyPending bool
		if pod, ok := o.(*corev1.Pod); ok && peer && pod.Spec.NodeName == "" && (!exists || old.uid != next.uid) {
			deleted, verify := s.deletes.lookup(pod)
			if deleted {
				return watch.Event{}, false
			}
			verifyPending = verify
		}
		if collision || verifyPending {
			lookupCtx, cancel := context.WithTimeout(ctx, uidLookupTimeout)
			uid, err := s.getUID(lookupCtx, k)
			cancel()
			if err != nil && !apierrors.IsNotFound(err) {
				return expired(err.Error()), true
			}
			if uid != next.uid {
				inv.retired[stream] = next.uid
				return watch.Event{}, false
			}
			if collision {
				inv.retired[streamKey{k, old.peer}] = old.uid
			}
		}
		if exists {
			e.Type = watch.Modified
		} else {
			e.Type = watch.Added
		}
		inv.owners[k] = next
	}
	e.Object = o
	return e, true
}
