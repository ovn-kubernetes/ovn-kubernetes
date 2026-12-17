// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package podrelay

import (
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
)

const (
	historyLimit = 1024
	watchBuffer  = 64
)

// One revision per projected change lets a client replay just the events it
// missed. A different relay process has a different history and requires a relist.
type podStore struct {
	mu       sync.Mutex
	instance string
	revision uint64
	pods     map[cache.ObjectName]*corev1.Pod
	history  []*podChange
	watchers map[chan *podChange]struct{}

	// One encoder per relay. Readers arriving during an encode either share
	// its revision or wait together for the next snapshot.
	encodeMu                 sync.Mutex
	currentList, pendingList func() ([]byte, error)
}

func newPodStore() *podStore {
	return &podStore{
		instance: string(uuid.NewUUID()),
		pods:     make(map[cache.ObjectName]*corev1.Pod),
		watchers: make(map[chan *podChange]struct{}),
	}
}

// List versions are relay.<instance>.<sequence>. Events append the source
// Pod's resourceVersion so a worker can identify it across both watches.
func (s *podStore) version() string {
	return "relay." + s.instance + "." + strconv.FormatUint(s.revision, 10)
}

func parseVersion(rv string) (instance string, seq uint64, source string, ok bool) {
	parts := strings.SplitN(rv, ".", 4)
	if len(parts) < 3 || parts[0] != "relay" || parts[1] == "" {
		return "", 0, "", false
	}
	seq, err := strconv.ParseUint(parts[2], 10, 64)
	if err != nil {
		return "", 0, "", false
	}
	if len(parts) == 4 {
		source = parts[3]
	}
	return parts[1], seq, source, true
}

// SourceVersion returns the upstream Pod version and whether the Pod came
// from the relay. Ordinary Kubernetes resource versions pass through unchanged.
func SourceVersion(rv string) (string, bool) {
	_, _, source, ok := parseVersion(rv)
	if !ok || source == "" {
		return rv, false
	}
	return source, true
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

func (s *podStore) handlers() cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { s.upsert(obj.(*corev1.Pod)) },
		UpdateFunc: func(_, obj any) { s.upsert(obj.(*corev1.Pod)) },
		DeleteFunc: func(obj any) {
			if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tombstone.Obj
			}
			if p, ok := obj.(*corev1.Pod); ok {
				s.remove(p)
			}
		},
	}
}

func (s *podStore) remove(p *corev1.Pod) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := cache.MetaObjectToName(p)
	if old := s.pods[key]; old != nil && old.UID == p.UID {
		delete(s.pods, key)
		s.publish(watch.Deleted, old.DeepCopy(), p.ResourceVersion)
	}
}

func (s *podStore) upsert(p *corev1.Pod) {
	next := projectPod(p)
	key := cache.MetaObjectToName(p)
	s.mu.Lock()
	defer s.mu.Unlock()
	action := watch.Added
	if old := s.pods[key]; old != nil {
		if old.UID != p.UID {
			// A relist may skip the deletion. The previous UID must keep its
			// own version so its delete cannot supersede the replacement.
			source, _ := SourceVersion(old.ResourceVersion)
			s.publish(watch.Deleted, old.DeepCopy(), source)
		} else {
			next.ResourceVersion = old.ResourceVersion
			if reflect.DeepEqual(old, next) {
				return
			}
			action = watch.Modified
		}
	}
	s.pods[key] = next
	s.publish(action, next, p.ResourceVersion)
}

// A single immutable change is shared by all live watchers and the replay
// buffer. The first reader encodes it outside the store lock.
type podChange struct {
	kind  watch.EventType
	pod   *corev1.Pod
	frame func() ([]byte, error)
}

func (s *podStore) publish(action watch.EventType, p *corev1.Pod, source string) {
	s.revision++
	s.currentList = nil
	p.ResourceVersion = s.version() + "." + source
	change := &podChange{
		kind: action, pod: p,
		frame: sync.OnceValues(func() ([]byte, error) { return encodeFrame(action, *p) }),
	}
	s.history = append(s.history, change)
	if len(s.history) > historyLimit {
		s.history[0] = nil
		s.history = s.history[1:]
	}
	for ch := range s.watchers {
		select {
		case ch <- change:
		default:
			// Disconnect slow clients so they resume from their last received event.
			delete(s.watchers, ch)
			close(ch)
		}
	}
}

func (s *podStore) list() *corev1.PodList {
	s.mu.Lock()
	// Capture the revision and immutable Pod pointers together. An update
	// after this point invalidates the current batch for new readers only.
	s.currentList, s.pendingList = s.pendingList, nil
	rv := s.version()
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

// Replay and registration share the publisher lock so the first live update
// always follows the last replayed event without a gap.
func (s *podStore) watch(rv string) (chan *podChange, error) {
	instance, seq, _, ok := parseVersion(rv)
	if !ok {
		return nil, apierrors.NewBadRequest("watch requires a relay resourceVersion")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if instance != s.instance || seq > s.revision || s.revision-seq > uint64(len(s.history)) {
		return nil, apierrors.NewResourceExpired("revision outside relay history, relist")
	}
	replay := int(s.revision - seq)
	ch := make(chan *podChange, replay+watchBuffer)
	for _, change := range s.history[len(s.history)-replay:] {
		ch <- change
	}
	s.watchers[ch] = struct{}{}
	return ch, nil
}

func (s *podStore) unwatch(ch chan *podChange) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.watchers, ch)
}
