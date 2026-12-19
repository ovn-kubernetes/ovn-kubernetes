// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package podrelay

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	typed "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/podrelay/peers"
)

type podFeed struct {
	typed.PodInterface
	list                *corev1.PodList
	stream              *watch.RaceFreeFakeWatcher
	listOpts, watchOpts metav1.ListOptions
	listErr, watchErr   error
}

func (f *podFeed) List(_ context.Context, opts metav1.ListOptions) (*corev1.PodList, error) {
	f.listOpts = opts
	return f.list, f.listErr
}

func (f *podFeed) Watch(_ context.Context, opts metav1.ListOptions) (watch.Interface, error) {
	f.watchOpts = opts
	f.stream = watch.NewRaceFreeFake()
	return f.stream, f.watchErr
}

func TestLocalSelectionAndWatchResume(t *testing.T) {
	store := snapshotStore(t, "12",
		testPod("local", "first", "", "10"),
		testPod("remote", "second", "other", "11"),
		testPod("gone", "third", "here", "12"),
	)
	relay := &podFeed{list: store.list()}
	local := testPod("local", "first", "here", "13")
	local.Annotations = map[string]string{"example.net/private": "keep"}
	core := &podFeed{list: &corev1.PodList{
		ListMeta: metav1.ListMeta{ResourceVersion: "14"},
		Items:    []corev1.Pod{*local},
	}}
	lw := cache.ToListerWatcherWithContext(NewListWatch(core, relay, "here", "direct"))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	obj, err := lw.ListWithContext(ctx, metav1.ListOptions{ResourceVersion: "0", Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	pods := obj.(*corev1.PodList)
	if len(pods.Items) != 2 || pods.Items[0].ResourceVersion != "13" ||
		pods.Items[0].Annotations["example.net/private"] != "keep" || pods.Items[1].Name != "remote" {
		t.Fatalf("wrong joined Pod list: %+v", pods)
	}
	w, err := lw.WatchWithContext(ctx, metav1.ListOptions{ResourceVersion: pods.ResourceVersion})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	if core.listOpts.FieldSelector != "spec.nodeName=here" || core.watchOpts.FieldSelector != core.listOpts.FieldSelector ||
		core.watchOpts.ResourceVersion != "14" || relay.watchOpts.ResourceVersion != relay.list.ResourceVersion ||
		relay.watchOpts.FieldSelector != "" || !relay.watchOpts.AllowWatchBookmarks || relay.listOpts.Limit != 0 {
		t.Fatalf("wrong selectors or cursors: core %+v / %+v, relay %+v / %+v", core.listOpts, core.watchOpts, relay.listOpts, relay.watchOpts)
	}

	// A local copy on the relay and an API bookmark must both be hidden.
	relay.stream.Modify(testPod("local", "first", "here", "relay.15"))
	relay.stream.Modify(testPod("remote", "second", "other", "relay.16"))
	select {
	case e := <-w.ResultChan():
		if e.Type != watch.Modified || e.Object.(*corev1.Pod).ResourceVersion != "relay.16" {
			t.Fatalf("expected projected remote Pod, got %+v", e)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	core.stream.Action(watch.Bookmark, testPod("", "", "", "17"))
	core.stream.Modify(testPod("local", "first", "here", "18"))
	select {
	case e := <-w.ResultChan():
		if e.Type != watch.Modified || e.Object.(*corev1.Pod).ResourceVersion != "18" {
			t.Fatalf("expected original local version, got %+v", e)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	relay.stream.Stop()
	select {
	case _, ok := <-w.ResultChan():
		if ok {
			t.Fatal("expected the merged stream to close")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	resumed, err := lw.WatchWithContext(ctx, metav1.ListOptions{ResourceVersion: "18"})
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Stop()
	if core.watchOpts.ResourceVersion != "18" || relay.watchOpts.ResourceVersion != "relay.16" {
		t.Fatalf("resumed at wrong cursors: %+v and %+v", core.watchOpts, relay.watchOpts)
	}
}

func TestBindingAndNameReuse(t *testing.T) {
	st := &session{pods: make(map[cache.ObjectName]version)}
	for _, step := range []struct {
		description string
		local       bool
		node        string
		uid         types.UID
		rv          string
		input, want watch.EventType
	}{
		{"pending", false, "", "a", "relay.1", watch.Added, watch.Added},
		{"binding on relay", false, "here", "a", "relay.2", watch.Modified, ""},
		{"local takes over", true, "here", "a", "2", watch.Added, watch.Modified},
		{"first deletion", true, "here", "a", "3", watch.Deleted, watch.Deleted},
		{"delayed pending", false, "", "a", "relay.1", watch.Added, ""},
		{"confirmed deletion", false, "here", "a", "relay.3", watch.Deleted, ""},
		{"same name", false, "other", "b", "relay.4", watch.Added, watch.Added},
		{"local replacement arrives first", true, "here", "c", "7", watch.Added, watch.Modified},
		{"stale remote delete", false, "other", "b", "relay.5", watch.Deleted, ""},
		{"late scheduling", false, "", "c", "relay.6", watch.Added, ""},
		{"relay confirms delete first", false, "here", "c", "relay.8", watch.Deleted, ""},
		{"local delete", true, "here", "c", "8", watch.Deleted, watch.Deleted},
	} {
		p := testPod("web", step.uid, step.node, step.rv)
		e := watch.Event{Type: step.input, Object: p}
		if accepted := st.accept(&e, p, step.local, "here"); accepted != (step.want != "") || accepted && e.Type != step.want {
			t.Fatalf("%s: accepted=%t event=%s, want %q", step.description, accepted, e.Type, step.want)
		}
	}
	if len(st.pods) != 0 || st.tombstones != 0 {
		t.Fatalf("unreleased keys after deletion: %+v", st)
	}
}

func TestWatchFailureFallsBackAndRecovers(t *testing.T) {
	relay := &podFeed{list: snapshotStore(t, "9").list(), watchErr: errors.New("relay offline")}
	core := &podFeed{list: &corev1.PodList{ListMeta: metav1.ListMeta{ResourceVersion: "10"}}}
	lw := cache.ToListerWatcherWithContext(NewListWatch(core, relay, "here", "direct"))
	ctx := t.Context()
	listAndWatch := func() (watch.Interface, error) {
		list, err := lw.ListWithContext(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return lw.WatchWithContext(ctx, metav1.ListOptions{ResourceVersion: list.(*corev1.PodList).ResourceVersion})
	}
	if _, err := listAndWatch(); !apierrors.IsResourceExpired(err) {
		t.Fatalf("must relist on source change: %v", err)
	}
	fallback, err := listAndWatch()
	if err != nil {
		t.Fatal(err)
	}
	if core.listOpts.FieldSelector != "" || core.watchOpts.FieldSelector != "" ||
		core.watchOpts.ResourceVersion != "10" || core.watchOpts.TimeoutSeconds == nil {
		t.Fatalf("expected a time-limited, cluster-wide watch: %+v / %+v", core.listOpts, core.watchOpts)
	}
	fallback.Stop()
	relay.listErr = errors.New("still offline")
	resumed, err := lw.WatchWithContext(ctx, metav1.ListOptions{ResourceVersion: "11"})
	if err != nil {
		t.Fatal(err)
	}
	if core.watchOpts.FieldSelector != "" || core.watchOpts.ResourceVersion != "11" {
		t.Fatalf("expected core watch resume at 11: %+v", core.watchOpts)
	}
	resumed.Stop()
	relay.listErr, relay.watchErr = nil, nil
	if _, err := lw.WatchWithContext(ctx, metav1.ListOptions{ResourceVersion: "11"}); !apierrors.IsResourceExpired(err) {
		t.Fatalf("must relist before returning to relay: %v", err)
	}
	recovered, err := listAndWatch()
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Stop()
	if core.watchOpts.FieldSelector != "spec.nodeName=here" || relay.watchOpts.ResourceVersion != relay.list.ResourceVersion {
		t.Fatalf("expected resumed relay: %+v / %+v", core.watchOpts, relay.watchOpts)
	}
}

func TestRelayFailover(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	endpoints := &discovery.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "relays", Namespace: "ovn-kubernetes",
			Labels: map[string]string{discovery.LabelServiceName: "ovn-pod-relay"}},
		AddressType: discovery.AddressTypeIPv4,
	}
	for _, ip := range []string{"10.1.0.1", "10.1.0.2", "10.1.0.3"} {
		endpoints.Endpoints = append(endpoints.Endpoints, discovery.Endpoint{Addresses: []string{ip}})
	}
	no, yes := false, true
	endpoints.Endpoints = append(endpoints.Endpoints,
		discovery.Endpoint{Addresses: []string{"10.1.0.4"}, Conditions: discovery.EndpointConditions{Ready: &no}},
		discovery.Endpoint{Addresses: []string{"10.1.0.5"}, Conditions: discovery.EndpointConditions{Terminating: &yes}})
	client := fake.NewClientset(endpoints).DiscoveryV1().EndpointSlices("ovn-kubernetes")
	addrs, err := peers.Discover(ctx, client)
	if err != nil || !slices.Equal(addrs, []string{"10.1.0.1:10443", "10.1.0.2:10443", "10.1.0.3:10443"}) {
		t.Fatalf("ready addresses %v, err %v", addrs, err)
	}
	ranked := peers.Ranked("here", addrs)
	first := &podFeed{list: snapshotStore(t, "20").list()}
	expired := apierrors.NewResourceExpired("history evicted")
	second := &podFeed{watchErr: expired}
	last := &podFeed{}
	feeds := map[string]*podFeed{ranked[0]: first, ranked[1]: second, ranked[2]: last}
	relay := &relaySet{node: "here", slices: client, connect: func(addr string) (podReader, error) {
		return feeds[addr], nil
	}}
	core := &podFeed{list: &corev1.PodList{ListMeta: metav1.ListMeta{ResourceVersion: "21"}}}
	lw := cache.ToListerWatcherWithContext(NewListWatch(core, relay, "here", "direct"))
	start := func() (watch.Interface, error) {
		list, err := lw.ListWithContext(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return lw.WatchWithContext(ctx, metav1.ListOptions{ResourceVersion: list.(*corev1.PodList).ResourceVersion})
	}
	w, err := start()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()

	// The first relay dies partway through a frame after a bookmark.
	// Only the third relay can replay the missing deletion.
	first.stream.Add(testPod("web", "uid", "other", "relay.22"))
	if got := <-w.ResultChan(); got.Type != watch.Added {
		t.Fatalf("missing initial Pod: %+v", got)
	}
	first.stream.Action(watch.Bookmark, testPod("", "", "", "relay.24"))
	offline := errors.New("offline")
	first.watchErr = offline
	first.stream.Error(apierrors.NewClientErrorReporter(500, "GET", "ClientWatchDecoding").AsObject(offline))
	if got, ok := <-w.ResultChan(); ok {
		t.Fatalf("unexpected event after disconnect: %+v", got)
	}
	resumed, err := lw.WatchWithContext(ctx, metav1.ListOptions{ResourceVersion: "relay.22"})
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Stop()
	if relay.endpoint != ranked[2] || second.watchOpts.ResourceVersion != "relay.24" || last.watchOpts.ResourceVersion != "relay.24" ||
		core.watchOpts.FieldSelector != "spec.nodeName=here" || core.watchOpts.ResourceVersion != "21" {
		t.Fatalf("wrong resume: core %+v, relay %+v", core.watchOpts, last.watchOpts)
	}
	last.stream.Delete(testPod("web", "uid", "other", "relay.25"))
	if got := <-resumed.ResultChan(); got.Type != watch.Deleted || got.Object.(*corev1.Pod).UID != "uid" {
		t.Fatalf("lost replayed deletion: %+v", got)
	}

	// The preferred relay returns before the next watch renewal.
	first.watchErr = nil
	last.stream.Stop()
	if _, ok := <-resumed.ResultChan(); ok {
		t.Fatal("watch stayed open")
	}
	recovered, err := lw.WatchWithContext(ctx, metav1.ListOptions{ResourceVersion: "relay.25"})
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Stop()
	if relay.endpoint != ranked[0] || first.watchOpts.ResourceVersion != "relay.25" {
		t.Fatal("worker did not resume on its preferred relay")
	}

	// When only a relay without history is reachable, use its snapshot.
	first.watchErr, first.listErr, last.watchErr = offline, offline, offline
	first.stream.Stop()
	if _, ok := <-recovered.ResultChan(); ok {
		t.Fatal("watch stayed open")
	}
	if _, err := lw.WatchWithContext(ctx, metav1.ListOptions{ResourceVersion: "relay.25"}); !apierrors.IsResourceExpired(err) {
		t.Fatalf("expected a fresh snapshot, got %v", err)
	}
	// The preferred replica is back, but its snapshot predates the delete.
	first.listErr = nil
	second.list = snapshotStore(t, "30").list()
	second.watchErr = nil
	fresh, err := start()
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Stop()
	if relay.endpoint != ranked[1] || second.watchOpts.ResourceVersion != "relay.30" || core.listOpts.FieldSelector != "spec.nodeName=here" {
		t.Fatal("expected a fresh relay snapshot and a local-only Kubernetes LIST")
	}
}

func TestBindingAndDeletionBetweenLists(t *testing.T) {
	pending := testPod("web", "first", "", "relay.10")
	st := &session{pods: make(map[cache.ObjectName]version)}
	add := watch.Event{Type: watch.Added, Object: pending}
	if !st.accept(&add, pending, false, "here") {
		t.Fatal("pending Pod missing from snapshot")
	}
	p := testPod("web", "first", "here", "relay.12")
	event := watch.Event{Type: watch.Deleted, Object: p}
	if !st.accept(&event, p, false, "here") || event.Type != watch.Error ||
		!apierrors.IsResourceExpired(apierrors.FromObject(event.Object)) {
		t.Fatalf("expected a relist instead of a projected local delete: %+v", event)
	}
}
