// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package podrelay

import (
	"context"
	"math/rand/v2"
	"sync/atomic"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
)

type podReader interface {
	List(context.Context, metav1.ListOptions) (*corev1.PodList, error)
	Watch(context.Context, metav1.ListOptions) (watch.Interface, error)
}

// NewListWatch feeds a single Pod informer. Local Pods always come directly
// from Kubernetes. Pending and remote Pods come from the cluster manager.
func NewListWatch(core, relay podReader, nodeName, mode string) cache.ListerWatcher {
	s := &source{
		core: core, relay: relay, node: nodeName, mode: mode,
		selector: fields.OneTermEqualSelector("spec.nodeName", nodeName).String(),
	}
	return cache.ToListWatcherWithWatchListSemantics(&cache.ListWatch{
		ListWithContextFunc:  s.list,
		WatchFuncWithContext: s.watch,
	}, s)
}

type source struct {
	core, relay          podReader
	node, selector, mode string
	next                 atomic.Pointer[session]
	fallback             bool
	recovered            *corev1.PodList
}

// The initial snapshot joins two lists. There is no single upstream
// sendInitialEvents bookmark that can mark it complete.
func (*source) IsWatchListSemanticsUnSupported() bool { return true }

// A reflector remembers only the last object it processed. Keep both
// independent cursors here, including advances from ignored events.
type session struct {
	localRV, relayRV, lastRV string
	pods                     map[cache.ObjectName]version
	tombstones               int
	resumed                  bool
}

type version struct {
	uid                          types.UID
	rv                           string
	local, deleted, relayDeleted bool
}

func (s *source) relayList(ctx context.Context) (*corev1.PodList, error) {
	timeout := connectTimeout
	if _, ok := s.relay.(*relaySet); ok {
		// Allow discovery plus one attempt per replica.
		timeout *= 4
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return s.relay.List(ctx, metav1.ListOptions{})
}

func (s *source) list(ctx context.Context, _ metav1.ListOptions) (runtime.Object, error) {
	s.next.Store(nil)
	if s.recovered != nil {
		remote := s.recovered
		s.recovered = nil
		s.fallback = false
		return s.join(ctx, remote)
	}
	if !s.fallback {
		remote, err := s.relayList(ctx)
		if err == nil {
			return s.join(ctx, remote)
		}
		klog.Warningf("Pod relay unavailable, reverting to cluster-wide Kubernetes Pod watch: %v", err)
	}
	s.fallback = true
	full, err := s.core.List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	s.next.Store(&session{lastRV: full.ResourceVersion})
	return full, nil
}

func (s *source) join(ctx context.Context, remote *corev1.PodList) (*corev1.PodList, error) {
	// List local Pods second. A Pod may have been bound since the relay
	// snapshot and must be indexed exactly once, with its full annotations.
	local, err := s.core.List(ctx, metav1.ListOptions{FieldSelector: s.selector})
	if err != nil {
		return nil, err
	}
	st := &session{
		localRV: local.ResourceVersion, relayRV: remote.ResourceVersion, lastRV: remote.ResourceVersion,
		pods: make(map[cache.ObjectName]version, len(remote.Items)),
	}
	result := &corev1.PodList{
		ListMeta: metav1.ListMeta{ResourceVersion: st.lastRV},
		Items:    make([]corev1.Pod, 0, len(remote.Items)),
	}
	for i := range local.Items {
		p := &local.Items[i]
		st.pods[cache.MetaObjectToName(p)] = version{uid: p.UID, rv: p.ResourceVersion, local: true}
		result.Items = append(result.Items, *p)
	}
	for i := range remote.Items {
		p := &remote.Items[i]
		key := cache.MetaObjectToName(p)
		if p.Spec.NodeName == s.node || st.pods[key].local {
			continue
		}
		rv, _ := SourceVersion(p.ResourceVersion)
		st.pods[key] = version{uid: p.UID, rv: rv}
		result.Items = append(result.Items, *p)
	}
	klog.Infof("Pod relay snapshot for %s: %d local, %d projected", s.node, len(local.Items), len(result.Items)-len(local.Items))
	s.next.Store(st)
	return result, nil
}

func (s *source) watch(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	st := s.next.Swap(nil)
	if s.fallback {
		// After the first full watch, probe the relay on each reconnect.
		// During a prolonged outage resume the core watch at its own cursor
		// without repeatedly listing every Pod on every node.
		if st == nil {
			remote, err := s.relayList(ctx)
			if err == nil {
				s.recovered = remote
				return nil, apierrors.NewResourceExpired("Pod relay recovered, refresh local Pods")
			}
			klog.V(4).Infof("Pod relay still unavailable, resuming Kubernetes Pod watch: %v", err)
		}
		seconds := int64(20 + rand.IntN(11))
		opts.TimeoutSeconds = &seconds
		return s.core.Watch(ctx, opts)
	}
	if st == nil || st.lastRV != opts.ResourceVersion {
		return nil, apierrors.NewResourceExpired("need a fresh Pod relay snapshot")
	}
	remote, err := s.relay.Watch(ctx, metav1.ListOptions{
		ResourceVersion: st.relayRV, TimeoutSeconds: opts.TimeoutSeconds, AllowWatchBookmarks: true,
	})
	if err != nil {
		if !apierrors.IsResourceExpired(err) && !apierrors.IsGone(err) {
			s.fallback = true
			klog.Warningf("Pod relay watch failed, reverting to cluster-wide Kubernetes Pod watch: %v", err)
		}
		return nil, apierrors.NewResourceExpired("Pod relay watch requires a new snapshot")
	}
	opts.ResourceVersion = st.localRV
	opts.FieldSelector = s.selector
	local, err := s.core.Watch(ctx, opts)
	if err != nil {
		remote.Stop()
		return nil, err
	}

	endpoint := "static"
	if relays, ok := s.relay.(*relaySet); ok {
		endpoint = relays.endpoint
	}
	klog.Infof("Watching local Pods from Kubernetes and remote Pods from relay on %s endpoint=%s mode=%s resumed=%t", s.node, endpoint, s.mode, st.resumed)
	st.resumed = true
	out := make(chan watch.Event)
	w := watch.NewProxyWatcher(out)
	go func() {
		defer close(out)
		defer remote.Stop()
		defer local.Stop()
		for {
			var event watch.Event
			var fromCore, ok bool
			select {
			case <-ctx.Done():
				return
			case <-w.StopChan():
				return
			case event, ok = <-local.ResultChan():
				fromCore = true
			case event, ok = <-remote.ResultChan():
				// A relay can die mid-frame. Treat a decoder failure like
				// EOF and resume from the last complete event or bookmark.
				if event.Type == watch.Error && apierrors.HasStatusCause(apierrors.FromObject(event.Object), "ClientWatchDecoding") {
					ok = false
				}
			}
			if !ok {
				s.next.Store(st)
				return
			}
			if event.Type != watch.Error {
				p := event.Object.(*corev1.Pod)
				if fromCore {
					st.localRV = p.ResourceVersion
				} else {
					st.relayRV = p.ResourceVersion
				}
				if event.Type == watch.Bookmark || !st.accept(&event, p, fromCore, s.node) {
					continue
				}
				st.lastRV = p.ResourceVersion
				klog.V(5).Infof("Pod watch %s %s local=%t", event.Type, klog.KObj(p), fromCore)
			}
			select {
			case out <- event:
			case <-w.StopChan():
				return
			case <-ctx.Done():
				return
			}
			if event.Type == watch.Error || st.tombstones >= historyLimit {
				return
			}
		}
	}()
	return w, nil
}

// accept merges binding and same-name replacement events that can arrive in
// either order. Compare only the original versions of the same Kubernetes Pod
// key. Keep a local deletion until the relay catches up so a late pending
// event cannot recreate the Pod. Relist if too many deletes are outstanding.
func (st *session) accept(event *watch.Event, p *corev1.Pod, local bool, node string) bool {
	key := cache.MetaObjectToName(p)
	old, known := st.pods[key]
	rv, _ := SourceVersion(p.ResourceVersion)
	if event.Type == watch.Deleted {
		if !known || old.uid != p.UID {
			return false
		}
		if !local && !old.local && p.Spec.NodeName == node {
			// A pending Pod was bound and deleted between the two lists,
			// or its local events are still in flight. Reconcile both lists
			// before treating any projected delete as a local Pod.
			expired := apierrors.NewResourceExpired("local Pod deleted during binding")
			*event = watch.Event{Type: watch.Error, Object: &expired.ErrStatus}
			return true
		}
		if !local && old.local {
			if old.deleted {
				delete(st.pods, key)
				st.tombstones--
			} else {
				old.relayDeleted = true
				st.pods[key] = old
			}
			return false
		}
		if local && !old.relayDeleted {
			st.pods[key] = version{uid: p.UID, rv: rv, local: true, deleted: true}
			st.tombstones++
		} else {
			delete(st.pods, key)
		}
		return true
	}
	if !local && p.Spec.NodeName == node {
		return false
	}
	if known {
		if cmp, err := resourceversion.CompareResourceVersion(rv, old.rv); err == nil && cmp <= 0 {
			return false
		}
		if old.deleted {
			st.tombstones--
		}
	}
	// Binding looks like an ADD to a field-selected watch. The pending Pod
	// already exists in the merged informer, so keep it visible throughout.
	if known && !old.deleted {
		event.Type = watch.Modified
	} else {
		event.Type = watch.Added
	}
	st.pods[key] = version{uid: p.UID, rv: rv, local: local, relayDeleted: old.uid == p.UID && old.relayDeleted}
	return true
}
