// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package podrelay

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
)

const (
	historyLimit    = 1024
	watchBuffer     = 64
	catchUpTimeout  = 2 * time.Second
	catchUpInterval = 25 * time.Millisecond
	relayPrefix     = "relay."
)

// podStore receives ordered events directly from a reflector. Informer
// callbacks can reorder changes across Pods, so they cannot establish which
// changes a worker has already seen on another replica.
type podStore struct {
	mu    sync.Mutex
	ready chan struct{}
	// A watch can resume from any Pod collection RV in [floor, latest].
	// Only projected changes consume space in history.
	floor, latest string
	pods          map[cache.ObjectName]*corev1.Pod
	history       []*podChange
	watchers      map[chan *podChange]struct{}

	// One encoder per relay. Readers arriving during an encode either share
	// its revision or wait together for the next snapshot.
	encodeMu                 sync.Mutex
	currentList, pendingList func() ([]byte, error)
}

func newPodStore() *podStore {
	return &podStore{
		ready:    make(chan struct{}),
		pods:     make(map[cache.ObjectName]*corev1.Pod),
		watchers: make(map[chan *podChange]struct{}),
	}
}

// SourceVersion distinguishes projected Pods from full Pods when merging
// watches and patching annotations. All replicas use the original Pod RV.
func SourceVersion(rv string) (string, bool) {
	return strings.CutPrefix(rv, relayPrefix)
}

// projectPod selects the fields used by remote consumers. The source resource
// version is excluded from comparison so unrelated changes produce no event.
func projectPod(p *corev1.Pod) *corev1.Pod {
	out := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: p.Name, Namespace: p.Namespace, UID: p.UID,
			CreationTimestamp: p.CreationTimestamp,
			DeletionTimestamp: p.DeletionTimestamp.DeepCopy(),
			Labels:            maps.Clone(p.Labels),
			Annotations:       make(map[string]string),
		},
		Spec: corev1.PodSpec{NodeName: p.Spec.NodeName, HostNetwork: p.Spec.HostNetwork, RuntimeClassName: p.Spec.RuntimeClassName},
		Status: corev1.PodStatus{
			Phase: p.Status.Phase, HostIP: p.Status.HostIP,
			PodIP: p.Status.PodIP, PodIPs: slices.Clone(p.Status.PodIPs),
		},
	}
	for _, c := range p.Status.Conditions {
		switch c.Type {
		case corev1.PodReady, corev1.PodInitialized, corev1.PodScheduled:
			out.Status.Conditions = append(out.Status.Conditions, corev1.PodCondition{
				Type: c.Type, Status: c.Status, LastTransitionTime: c.LastTransitionTime,
			})
		}
	}
	// Keep named ports for policy, without the container images, args or env.
	var ports []corev1.ContainerPort
	for i := range p.Spec.Containers {
		for _, port := range p.Spec.Containers[i].Ports {
			if port.Name != "" {
				ports = append(ports, corev1.ContainerPort{Name: port.Name, ContainerPort: port.ContainerPort, Protocol: port.Protocol})
			}
		}
	}
	if len(ports) > 0 {
		out.Spec.Containers = []corev1.Container{{Ports: ports}}
	}
	for k, v := range p.Annotations {
		switch k {
		case "v1.multus-cni.io/default-network", "tracing.k8s.io/traceparent", "kubevirt.io/domain",
			"kubevirt.io/allow-pod-bridge-network-live-migration", "kubevirt.io/migration-target-ready-timestamp":
			out.Annotations[k] = v
		default:
			if strings.HasPrefix(k, "k8s.ovn.org/") || strings.HasPrefix(k, "k8s.v1.cni.cncf.io/") {
				out.Annotations[k] = v
			}
		}
	}
	return out
}

// Replace starts a new interval of continuous history at the LIST version.
// A Pod missing from the new snapshot may have been deleted at any point
// during the gap. Existing readers must reconnect and check their cursors.
func (s *podStore) Replace(items []any, rv string) error {
	pods := make(map[cache.ObjectName]*corev1.Pod, len(items))
	for _, item := range items {
		p := item.(*corev1.Pod)
		projected := projectPod(p)
		projected.ResourceVersion = relayPrefix + p.ResourceVersion
		pods[cache.MetaObjectToName(p)] = projected
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.latest == "" {
		close(s.ready)
	}
	for ch := range s.watchers {
		close(ch)
		delete(s.watchers, ch)
	}
	s.pods, s.floor, s.latest = pods, rv, rv
	s.history, s.currentList = nil, nil
	return nil
}

// Resync has no work because the relay has no reconciliation handlers.
func (s *podStore) Resync() error { return nil }

// Add applies the next Pod from the ordered watch.
func (s *podStore) Add(obj any) error {
	s.upsert(obj.(*corev1.Pod))
	return nil
}

// Update filters changes outside the projection while advancing the cursor.
func (s *podStore) Update(obj any) error { return s.Add(obj) }

func (s *podStore) upsert(p *corev1.Pod) {
	next := projectPod(p)
	key := cache.MetaObjectToName(p)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.latest = p.ResourceVersion
	action := watch.Added
	if old := s.pods[key]; old != nil {
		next.ResourceVersion = old.ResourceVersion
		if reflect.DeepEqual(old, next) {
			return
		}
		action = watch.Modified
	}
	s.pods[key] = next
	s.publish(action, next)
}

// Delete uses the deletion's RV, even if the last visible update was much earlier.
func (s *podStore) Delete(obj any) error {
	p := obj.(*corev1.Pod)
	key := cache.MetaObjectToName(p)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.latest = p.ResourceVersion
	if old := s.pods[key]; old != nil && old.UID == p.UID {
		delete(s.pods, key)
		deleted := *old
		s.publish(watch.Deleted, &deleted)
	}
	return nil
}

// Bookmark advances idle clients past filtered changes without evicting history.
func (s *podStore) Bookmark(rv string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.latest = rv
	s.publish(watch.Bookmark, &corev1.Pod{})
	return nil
}

// A single immutable change is shared by all live watchers and the replay
// buffer. The first reader encodes it outside the store lock.
type podChange struct {
	rv    string
	kind  watch.EventType
	pod   *corev1.Pod
	frame func() ([]byte, error)
}

func (s *podStore) publish(action watch.EventType, p *corev1.Pod) {
	p.ResourceVersion = relayPrefix + s.latest
	change := &podChange{
		rv: s.latest, kind: action, pod: p,
		frame: sync.OnceValues(func() ([]byte, error) { return encodeFrame(action, *p) }),
	}
	if action != watch.Bookmark {
		s.currentList = nil
		s.history = append(s.history, change)
		if len(s.history) > historyLimit {
			s.floor = s.history[0].rv
			s.history[0] = nil
			s.history = s.history[1:]
		}
	}
	for ch := range s.watchers {
		select {
		case ch <- change:
		default:
			if action != watch.Bookmark {
				// Disconnect slow clients so they resume from their last received event.
				delete(s.watchers, ch)
				close(ch)
			}
		}
	}
}

func (s *podStore) list() *corev1.PodList {
	s.mu.Lock()
	// Capture the revision and immutable Pod pointers together. An update
	// after this point invalidates the current batch for new readers only.
	s.currentList, s.pendingList = s.pendingList, nil
	rv := relayPrefix + s.latest
	pods := make([]*corev1.Pod, 0, len(s.pods))
	for _, p := range s.pods {
		pods = append(pods, p)
	}
	s.mu.Unlock()

	list := &corev1.PodList{
		ListMeta: metav1.ListMeta{ResourceVersion: rv},
		Items:    make([]corev1.Pod, len(pods)),
	}
	for i, p := range pods {
		list.Items[i] = *p
	}
	return list
}

// A different replica can lag behind the worker's last event. Wait briefly
// for it to catch up before asking the worker to try another replica.
func (s *podStore) watch(ctx context.Context, rv string) (chan *podChange, error) {
	cursor, projected := SourceVersion(rv)
	if !projected {
		return nil, apierrors.NewBadRequest("watch requires a relay resourceVersion")
	}
	var ch chan *podChange
	err := wait.PollUntilContextTimeout(ctx, catchUpInterval, catchUpTimeout, true, func(context.Context) (bool, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if cmp, err := resourceversion.CompareResourceVersion(cursor, s.floor); err != nil || cmp < 0 {
			return false, apierrors.NewResourceExpired("Pod revision outside relay history")
		}
		if cmp, _ := resourceversion.CompareResourceVersion(cursor, s.latest); cmp > 0 {
			return false, nil
		}
		// Replay and registration share the publisher lock so the first
		// live update follows the last replayed event without a gap.
		start := sort.Search(len(s.history), func(i int) bool {
			cmp, _ := resourceversion.CompareResourceVersion(s.history[i].rv, cursor)
			return cmp > 0
		})
		ch = make(chan *podChange, len(s.history)-start+watchBuffer)
		for _, change := range s.history[start:] {
			ch <- change
		}
		s.watchers[ch] = struct{}{}
		return true, nil
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, apierrors.NewResourceExpired("Pod relay has not caught up")
	}
	return ch, err
}

func (s *podStore) unwatch(ch chan *podChange) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.watchers, ch)
}
