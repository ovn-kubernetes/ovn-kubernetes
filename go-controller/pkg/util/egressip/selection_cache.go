// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package egressip

import (
	"sync"

	corev1 "k8s.io/api/core/v1"

	eipv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1"
	trafficv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1"
)

// PodTrafficSelectionCache reuses compiled selectors and resolved destinations
// across pod reconciliations. It retains only the latest informer snapshot.
// Its zero value is ready for use; callers must not copy it after first use.
type PodTrafficSelectionCache struct {
	mu       sync.Mutex
	snapshot *podTrafficSelectionSnapshot
}

type podTrafficSelectionSnapshot struct {
	owners    map[string]*eipv1.EgressIP
	classes   map[string]*trafficv1.TrafficClass
	selection PodTrafficSelection
}

// Resolve returns an immutable selection for the supplied informer objects.
// Inputs must remain immutable, as required by informer listers: an update
// replaces the object, so pointer identity detects edits and replacements.
func (c *PodTrafficSelectionCache) Resolve(eips []*eipv1.EgressIP, classes []*trafficv1.TrafficClass) (PodTrafficSelection, error) {
	snapshot, err := c.resolve(eips, classes)
	if err != nil {
		return nil, err
	}
	return snapshot.selection, nil
}

// PodTrafficSelectionMemo reuses the conflict result across owners in one pod
// reconciliation. The pod and namespace inputs must be immutable.
type PodTrafficSelectionMemo struct {
	snapshot  *podTrafficSelectionSnapshot
	pod       *corev1.Pod
	namespace *corev1.Namespace
	selected  map[string]*TrafficConflict
}

// ResolveForPod returns resolved destinations and the conflict result for the
// supplied informer objects. The result is read-only. Pass nil for a single
// owner lookup that does not need to retain the result.
func (c *PodTrafficSelectionCache) ResolveForPod(eips []*eipv1.EgressIP, classes []*trafficv1.TrafficClass,
	pod *corev1.Pod, namespace *corev1.Namespace, memo *PodTrafficSelectionMemo) (PodTrafficSelection, map[string]*TrafficConflict, error) {
	snapshot, err := c.resolve(eips, classes)
	if err != nil {
		return nil, nil, err
	}
	if memo != nil && memo.snapshot == snapshot && memo.pod == pod && memo.namespace == namespace {
		return snapshot.selection, memo.selected, nil
	}
	selected := snapshot.selection.SelectPod(pod, namespace.Labels)
	if memo != nil {
		*memo = PodTrafficSelectionMemo{
			snapshot: snapshot, pod: pod, namespace: namespace,
			selected: selected,
		}
	}
	return snapshot.selection, selected, nil
}

func (c *PodTrafficSelectionCache) resolve(eips []*eipv1.EgressIP, classes []*trafficv1.TrafficClass) (*podTrafficSelectionSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.snapshot != nil && c.snapshot.matches(eips, classes) {
		return c.snapshot, nil
	}
	selection, err := ResolvePodTraffic(eips, classes)
	if err != nil {
		return nil, err
	}
	snapshot := &podTrafficSelectionSnapshot{
		owners:    make(map[string]*eipv1.EgressIP, len(eips)),
		classes:   make(map[string]*trafficv1.TrafficClass, len(classes)),
		selection: selection,
	}
	for _, eip := range eips {
		snapshot.owners[eip.Name] = eip
	}
	for _, class := range classes {
		snapshot.classes[class.Name] = class
	}
	c.snapshot = snapshot
	return snapshot, nil
}

func (s *podTrafficSelectionSnapshot) matches(eips []*eipv1.EgressIP, classes []*trafficv1.TrafficClass) bool {
	if len(s.owners) != len(eips) || len(s.classes) != len(classes) {
		return false
	}
	for _, eip := range eips {
		if s.owners[eip.Name] != eip {
			return false
		}
	}
	for _, class := range classes {
		if s.classes[class.Name] != class {
			return false
		}
	}
	return true
}
