// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package egressip

import (
	"reflect"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	eipv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1"
	trafficv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1"
)

func TestPodTrafficSelectionCache(t *testing.T) {
	owner := &eipv1.EgressIP{ObjectMeta: metav1.ObjectMeta{Name: "owner"}, Spec: eipv1.EgressIPSpec{
		TrafficSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"traffic": "one"}},
		PodSelector:     metav1.LabelSelector{MatchLabels: map[string]string{"app": "client"}},
	}}
	class := &trafficv1.TrafficClass{ObjectMeta: metav1.ObjectMeta{Name: "class", Labels: map[string]string{"traffic": "one"}},
		Spec: trafficv1.TrafficClassSpec{Matches: []trafficv1.TrafficMatch{{DestinationCIDR: "192.0.2.0/24"}}}}
	owners := []*eipv1.EgressIP{owner}
	classes := []*trafficv1.TrafficClass{class}
	var cache PodTrafficSelectionCache
	initial, err := cache.Resolve(owners, classes)
	if err != nil {
		t.Fatalf("resolve initial traffic selection: %v", err)
	}
	initialDestination := requireTrafficDestination(t, initial, owner.Name)
	again, err := cache.Resolve(owners, classes)
	if err != nil {
		t.Fatalf("resolve unchanged traffic selection: %v", err)
	}
	if requireTrafficDestination(t, again, owner.Name) != initialDestination {
		t.Fatal("unchanged informer objects did not reuse resolved destinations")
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "client"}}}
	if len(again.SelectPod(pod, nil)) != 1 {
		t.Fatal("matching pod was not selected")
	}
	pod.Labels["app"] = "other"
	if len(again.SelectPod(pod, nil)) != 0 {
		t.Fatal("cached selection ignored new pod labels")
	}

	updatedOwner := owner.DeepCopy()
	updatedOwner.Spec.PodSelector.MatchLabels["app"] = "other"
	updatedNamespace := owner.DeepCopy()
	updatedNamespace.Spec.NamespaceSelector.MatchLabels = map[string]string{"env": "production"}
	updatedMatch := class.DeepCopy()
	updatedMatch.Spec.Matches[0].DestinationCIDR = "2001:db8::/64"
	updatedLabels := class.DeepCopy()
	updatedLabels.Labels["traffic"] = "other"
	invalidMatch := class.DeepCopy()
	invalidMatch.Spec.Matches[0].DestinationCIDR = "invalid"
	t.Run("failed refresh preserves snapshot", func(t *testing.T) {
		failed, err := cache.Resolve(owners, []*trafficv1.TrafficClass{invalidMatch})
		if err == nil || failed != nil {
			t.Fatalf("invalid refresh returned selection %+v, error %v", failed, err)
		}
		recovered, err := cache.Resolve(owners, classes)
		if err != nil {
			t.Fatalf("resolve original inputs after failed refresh: %v", err)
		}
		if requireTrafficDestination(t, recovered, owner.Name) != initialDestination {
			t.Fatal("failed refresh discarded the last successful cache entry")
		}
	})
	for _, tc := range []struct {
		name    string
		owners  []*eipv1.EgressIP
		classes []*trafficv1.TrafficClass
	}{
		{"owner selector update", []*eipv1.EgressIP{updatedOwner}, classes},
		{"namespace selector update", []*eipv1.EgressIP{updatedNamespace}, classes},
		{"class match update", owners, []*trafficv1.TrafficClass{updatedMatch}},
		{"class label update", owners, []*trafficv1.TrafficClass{updatedLabels}},
		{"owner deleted", nil, classes},
		{"class deleted", owners, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rowCache PodTrafficSelectionCache
			baseline, err := rowCache.Resolve(owners, classes)
			if err != nil {
				t.Fatalf("prime the original selection: %v", err)
			}
			got, gotErr := rowCache.Resolve(tc.owners, tc.classes)
			want, wantErr := ResolvePodTraffic(tc.owners, tc.classes)
			if (gotErr == nil) != (wantErr == nil) || !reflect.DeepEqual(got, want) {
				t.Fatalf("cached resolution = %+v, %v; fresh resolution = %+v, %v", got, gotErr, want, wantErr)
			}
			// A previous pod may still be programming this snapshot when inputs change.
			if got := requireTrafficDestination(t, baseline, owner.Name).CIDR.String(); got != "192.0.2.0/24" {
				t.Fatalf("updating the cache mutated an earlier snapshot: %s", got)
			}
		})
	}

	peer := owner.DeepCopy()
	peer.Name = "peer"
	otherClass := class.DeepCopy()
	otherClass.Name = "other-class"
	withPeers, err := cache.Resolve([]*eipv1.EgressIP{owner, peer}, []*trafficv1.TrafficClass{class, otherClass})
	if err != nil {
		t.Fatalf("resolve traffic selection with peers: %v", err)
	}
	peerDestination := requireTrafficDestination(t, withPeers, owner.Name)
	reordered, err := cache.Resolve([]*eipv1.EgressIP{peer, owner}, []*trafficv1.TrafficClass{otherClass, class})
	if err != nil {
		t.Fatalf("resolve reordered traffic selection: %v", err)
	}
	if requireTrafficDestination(t, reordered, owner.Name) != peerDestination {
		t.Fatal("informer list order invalidated the cache")
	}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			eips := []*eipv1.EgressIP{owner, peer}
			tcs := []*trafficv1.TrafficClass{class, otherClass}
			if i%2 == 0 {
				tcs[0] = updatedMatch
			}
			selection, err := cache.Resolve(eips, tcs)
			want, wantErr := ResolvePodTraffic(eips, tcs)
			if err != nil || wantErr != nil || !reflect.DeepEqual(selection, want) {
				t.Errorf("concurrent resolution = %+v, %v", selection, err)
			}
		})
	}
	wg.Wait()
}

func TestPodTrafficSelectionMemo(t *testing.T) {
	owners, classes := trafficBenchmarkInputs(2, 1, 1, true)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "client"}}}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"env": "production"}}}
	var cache PodTrafficSelectionCache
	var memo PodTrafficSelectionMemo
	_, selected, err := cache.ResolveForPod(owners, classes, pod, namespace, &memo)
	loser := owners[1].Name
	if err != nil || len(selected) != 2 || selected[loser] == nil {
		t.Fatalf("expected two candidates and a conflict for %s, got %v, %v", loser, selected, err)
	}
	_, repeated, err := cache.ResolveForPod([]*eipv1.EgressIP{owners[1], owners[0]}, classes, pod, namespace, &memo)
	if err != nil || repeated[loser] != selected[loser] {
		t.Fatalf("expected to reuse the conflict result after reordering owners, got %v, %v", repeated, err)
	}

	changedOwner := owners[0].DeepCopy()
	changedOwner.Spec.PodSelector.MatchLabels["app"] = "other"
	changedClass := classes[0].DeepCopy()
	changedClass.Labels["traffic"] = "other"
	changedPod := pod.DeepCopy()
	changedPod.Labels["app"] = "other"
	changedNamespace := namespace.DeepCopy()
	changedNamespace.Labels["env"] = "other"
	for _, tc := range []struct {
		name      string
		owners    []*eipv1.EgressIP
		classes   []*trafficv1.TrafficClass
		pod       *corev1.Pod
		namespace *corev1.Namespace
		eligible  []string
	}{
		{"owner selector edit", []*eipv1.EgressIP{changedOwner, owners[1]}, classes, pod, namespace, []string{loser}},
		{"class label edit", owners, []*trafficv1.TrafficClass{changedClass}, pod, namespace, nil},
		{"pod label edit", owners, classes, changedPod, namespace, nil},
		{"namespace label edit", owners, classes, pod, changedNamespace, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got, err := cache.ResolveForPod(tc.owners, tc.classes, tc.pod, tc.namespace, &memo)
			if err != nil || len(got) != len(tc.eligible) {
				t.Fatalf("expected eligible owners %v, got %v, %v", tc.eligible, got, err)
			}
			for _, name := range tc.eligible {
				if conflict, found := got[name]; !found || conflict != nil {
					t.Fatalf("owner %s should be eligible, got %v", name, got)
				}
			}
			_, selected, err := cache.ResolveForPod(owners, classes, pod, namespace, &memo)
			if err != nil || len(selected) != 2 || selected[loser] == nil {
				t.Fatalf("expected the original conflict after restoring inputs, got %v, %v", selected, err)
			}
		})
	}
}

func TestPodTrafficSelectionAcrossPods(t *testing.T) {
	owners, classes := trafficBenchmarkInputs(3, 1, 1, false)
	owners[0].Spec.PodSelector.MatchLabels["team"] = "blue"
	classes[1].Spec.Matches[0].DestinationCIDR = classes[0].Spec.Matches[0].DestinationCIDR
	first, second, third := owners[0].Name, owners[1].Name, owners[2].Name
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"env": "production"}}}
	var cache PodTrafficSelectionCache
	memo := NewPodTrafficSelectionScan()
	selectPod := func(name, team string) map[string]*TrafficConflict {
		t.Helper()
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"app": "client", "team": team}}}
		_, selected, err := cache.ResolveForPod(owners, classes, pod, ns, memo)
		if err != nil {
			t.Fatalf("select traffic for %s: %v", name, err)
		}
		return selected
	}
	blue := selectPod("one", "blue")
	if len(blue) != 3 || blue[second] == nil || blue[second].Owner != first || blue[third] != nil {
		t.Fatalf("expected only %s to lose to %s, got %v", second, first, blue)
	}
	red := selectPod("two", "red")
	if _, found := red[first]; found || len(red) != 2 || red[second] != nil || red[third] != nil {
		t.Fatalf("both red pod owners should win without %s, got %v", first, red)
	}
	if selectPod("three", "blue")[second] != blue[second] {
		t.Fatal("recomputed the same conflict for another pod in the same snapshot")
	}

	// Moving the overlap from the second owner to the third invalidates both
	// a cached conflict and a previously disjoint pair with the same names.
	classes[0] = classes[0].DeepCopy()
	classes[0].Spec.Matches[0].DestinationCIDR = classes[2].Spec.Matches[0].DestinationCIDR
	updated := selectPod("four", "blue")
	if len(updated) != 3 || updated[second] != nil || updated[third] == nil || updated[third].Owner != first {
		t.Fatalf("expected only %s to lose after the class edit, got %v", third, updated)
	}
}

func requireTrafficDestination(t *testing.T, selection PodTrafficSelection, owner string) *Destination {
	t.Helper()
	destinations := selection.DestinationsFor(owner)
	if len(destinations) == 0 {
		t.Fatalf("owner %q has no resolved destinations in selection %+v", owner, selection)
	}
	return &destinations[0]
}
