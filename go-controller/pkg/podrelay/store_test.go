// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package podrelay

import (
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
)

func testPod(name string, uid types.UID, node, rv string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "demo", Name: name, UID: uid, ResourceVersion: rv},
		Spec:       corev1.PodSpec{NodeName: node},
	}
}

func snapshotStore(t *testing.T, rv string, items ...any) *podStore {
	t.Helper()
	s := newPodStore()
	if err := s.Replace(items, rv); err != nil {
		t.Fatal(err)
	}
	return s
}

func watchFrom(t *testing.T, s *podStore, rv string) chan *podChange {
	t.Helper()
	w, err := s.watch(t.Context(), rv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.unwatch(w) })
	return w
}

func readPodEvent(t *testing.T, w chan *podChange, kind watch.EventType, uid types.UID, source string) *corev1.Pod {
	t.Helper()
	select {
	case event, ok := <-w:
		if !ok || event.kind != kind {
			t.Fatalf("expected %s for %s, received %+v", kind, uid, event)
		}
		p := event.pod
		rv, projected := SourceVersion(p.ResourceVersion)
		if p.UID != uid || !projected || rv != source {
			t.Fatalf("expected UID %s at source %s, got %s at %s", uid, source, p.UID, p.ResourceVersion)
		}
		return p
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s for %s", kind, uid)
		return nil
	}
}

func TestProjectionAndWatchReplay(t *testing.T) {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "web", Namespace: "blue", UID: "first", ResourceVersion: "1",
		Annotations: map[string]string{"k8s.ovn.org/pod-networks": "blue", "other": "1"},
	}}
	s := snapshotStore(t, "1", p)
	snapshot := s.list()
	if len(snapshot.Items) != 1 || len(snapshot.Items[0].Annotations) != 1 || snapshot.Items[0].Annotations["k8s.ovn.org/pod-networks"] != "blue" {
		t.Fatalf("incorrect projection: %+v", snapshot.Items)
	}
	if rv, projected := SourceVersion(p.ResourceVersion); projected || rv != "1" {
		t.Fatalf("ordinary Pod version changed to %q, projected=%v", rv, projected)
	}
	if rv, projected := SourceVersion(snapshot.Items[0].ResourceVersion); !projected || rv != "1" {
		t.Fatalf("missing source version on listed Pod: %q", snapshot.Items[0].ResourceVersion)
	}
	noise := p.DeepCopy()
	noise.ResourceVersion = "2"
	noise.Annotations["other"] = "2"
	noise.Status.ContainerStatuses = []corev1.ContainerStatus{{RestartCount: 1}}
	s.upsert(noise)
	if got := s.list(); got.ResourceVersion != "relay.2" || got.Items[0].ResourceVersion != snapshot.Items[0].ResourceVersion {
		t.Fatal("filtered change must advance collection progress only")
	}

	// Labels change after the snapshot, before the first watch connects.
	labeled := noise.DeepCopy()
	labeled.ResourceVersion = "3"
	labeled.Labels = map[string]string{"app": "frontend"}
	s.upsert(labeled)
	w := watchFrom(t, s, snapshot.ResourceVersion)
	modified := readPodEvent(t, w, watch.Modified, "first", "3")
	if modified.Labels["app"] != "frontend" {
		t.Fatal("lost a label-only change between list and watch")
	}
	s.unwatch(w)

	other := labeled.DeepCopy()
	other.Namespace, other.UID, other.ResourceVersion = "red", "second", "4"
	s.upsert(other)
	resumed := watchFrom(t, s, modified.ResourceVersion)
	readPodEvent(t, resumed, watch.Added, "second", "4")
	deleted := labeled.DeepCopy()
	deleted.ResourceVersion = "5"
	if err := s.Delete(deleted); err != nil {
		t.Fatal(err)
	}
	readPodEvent(t, resumed, watch.Deleted, "first", "5")
	if left := s.list().Items; len(left) != 1 || left[0].UID != "second" {
		t.Fatal("delete affected the same name in another namespace")
	}
}

func TestSlowWatcherResumesOrRelists(t *testing.T) {
	s := snapshotStore(t, "1")
	start := s.list().ResourceVersion
	if _, err := s.watch(t.Context(), "10"); !apierrors.IsBadRequest(err) {
		t.Fatalf("expected plain core version to be rejected, got %v", err)
	}
	slow := watchFrom(t, s, start)

	for i := 1; i <= historyLimit+1; i++ {
		id := strconv.Itoa(i)
		s.upsert(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: id, Namespace: "test", UID: types.UID(id), ResourceVersion: strconv.Itoa(i + 1),
		}})
	}
	first := readPodEvent(t, slow, watch.Added, "1", "2")
	deadline := time.After(2 * time.Second)
	for i := 1; i <= watchBuffer; i++ {
		select {
		case _, ok := <-slow:
			if ok != (i < watchBuffer) {
				t.Fatalf("expected disconnect after %d events, got result %d with ok=%v", watchBuffer, i, ok)
			}
		case <-deadline:
			t.Fatal("lagging watch did not close")
		}
	}
	// A Pod version still in history resumes even when the full replay is
	// larger than the normal watch buffer. The older LIST version expired.
	resumed := watchFrom(t, s, first.ResourceVersion)
	readPodEvent(t, resumed, watch.Added, "2", "3")
	if _, err := s.watch(t.Context(), start); !apierrors.IsResourceExpired(err) {
		t.Fatalf("expected expired history to require relist, got %v", err)
	}
	if got := len(s.list().Items); got != historyLimit+1 {
		t.Fatalf("relist returned %d Pods", got)
	}
}

func TestSharedWatchFrame(t *testing.T) {
	store := snapshotStore(t, "1")
	rv := store.list().ResourceVersion
	first, second := watchFrom(t, store, rv), watchFrom(t, store, rv)
	store.upsert(testPod("web", "a", "node", "2"))
	replay := watchFrom(t, store, rv)

	frames := make(chan []byte, 3)
	for _, stream := range []chan *podChange{first, second, replay} {
		go func() {
			change := <-stream
			frame, err := change.frame()
			if err != nil {
				t.Errorf("encoding watch event: %v", err)
			}
			frames <- frame
		}()
	}
	var data *byte
	for range 3 {
		select {
		case frame := <-frames:
			if len(frame) == 0 || data != nil && data != &frame[0] {
				t.Fatal("live and replayed events must share the encoded frame")
			}
			data = &frame[0]
		case <-time.After(2 * time.Second):
			t.Fatal("timed out reading projected event")
		}
	}
}

func TestCrossReplicaReplay(t *testing.T) {
	old := testPod("web", "old", "other", "90")
	first := snapshotStore(t, "105", old)
	second := snapshotStore(t, "100", old)
	cursor := first.list().ResourceVersion
	w := watchFrom(t, first, cursor)
	if err := first.Bookmark("107"); err != nil {
		t.Fatal(err)
	}
	bookmark := readPodEvent(t, w, watch.Bookmark, "", "107")

	// The second replica saw the delete and recreation after the first
	// replica's last bookmark, even though it started with an older LIST.
	deleted := old.DeepCopy()
	deleted.ResourceVersion = "108"
	if err := second.Delete(deleted); err != nil {
		t.Fatal(err)
	}
	second.upsert(testPod("web", "new", "other", "115"))
	resumed := watchFrom(t, second, bookmark.ResourceVersion)
	readPodEvent(t, resumed, watch.Deleted, "old", "108")
	readPodEvent(t, resumed, watch.Added, "new", "115")
	second.upsert(testPod("api", "live", "other", "118"))
	readPodEvent(t, resumed, watch.Added, "live", "118")

	// The new snapshot no longer has "web". Without the missing delete
	// event a reader at 118 would retain that Pod indefinitely.
	if err := second.Replace(nil, "120"); err != nil {
		t.Fatal(err)
	}
	if _, open := <-resumed; open {
		t.Fatal("watch survived a gap")
	}
	if _, err := second.watch(t.Context(), "relay.118"); !apierrors.IsResourceExpired(err) {
		t.Fatalf("expected relist after lost history, got %v", err)
	}
	watchFrom(t, second, "relay.120")
}

func TestLaggingReplica(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := snapshotStore(t, "99")
		go func() {
			time.Sleep(100 * time.Millisecond)
			s.upsert(testPod("known", "previous", "other", "105"))
			s.upsert(testPod("new", "next", "other", "110"))
		}()
		w := watchFrom(t, s, "relay.105")
		readPodEvent(t, w, watch.Added, "next", "110")
		if _, err := s.watch(t.Context(), "relay.121"); !apierrors.IsResourceExpired(err) {
			t.Fatalf("expected a bounded wait on a stalled replica, got %v", err)
		}
	})
}
