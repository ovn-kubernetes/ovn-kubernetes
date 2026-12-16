// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package podrelay

import (
	"strconv"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
)

func testPod(name string, uid types.UID, node, rv string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "demo", Name: name, UID: uid, ResourceVersion: rv},
		Spec:       corev1.PodSpec{NodeName: node},
	}
}

func watchFrom(t *testing.T, s *podStore, rv string) chan *podChange {
	t.Helper()
	w, err := s.watch(rv)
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
	s := newPodStore()
	h := s.handlers()
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "web", Namespace: "blue", UID: "first", ResourceVersion: "1",
		Annotations: map[string]string{"k8s.ovn.org/pod-networks": "blue", "other": "1"},
	}}
	h.OnAdd(p, true)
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
	h.OnUpdate(p, noise)
	if s.list().ResourceVersion != snapshot.ResourceVersion {
		t.Fatal("unrelated Pod update advanced the projection")
	}

	// Labels change after the snapshot, before the first watch connects.
	labeled := noise.DeepCopy()
	labeled.ResourceVersion = "3"
	labeled.Labels = map[string]string{"app": "frontend"}
	h.OnUpdate(noise, labeled)
	w := watchFrom(t, s, snapshot.ResourceVersion)
	modified := readPodEvent(t, w, watch.Modified, "first", "3")
	if modified.Labels["app"] != "frontend" {
		t.Fatal("lost a label-only change between list and watch")
	}
	s.unwatch(w)

	other := labeled.DeepCopy()
	other.Namespace, other.UID, other.ResourceVersion = "red", "second", "4"
	h.OnAdd(other, false)
	resumed := watchFrom(t, s, modified.ResourceVersion)
	readPodEvent(t, resumed, watch.Added, "second", "4")
	deleted := labeled.DeepCopy()
	deleted.ResourceVersion = "5"
	h.OnDelete(deleted)
	readPodEvent(t, resumed, watch.Deleted, "first", "5")
	if left := s.list().Items; len(left) != 1 || left[0].UID != "second" {
		t.Fatal("delete affected the same name in another namespace")
	}
}

func TestReplacementPreservesSourceIdentity(t *testing.T) {
	s := newPodStore()
	h := s.handlers()
	old := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "web", Namespace: "blue", UID: "old", ResourceVersion: "10",
	}}
	h.OnAdd(old, true)
	w := watchFrom(t, s, s.list().ResourceVersion)
	replacement := old.DeepCopy()
	replacement.UID, replacement.ResourceVersion = "new", "20"
	h.OnUpdate(old, replacement)
	h.OnDelete(cache.DeletedFinalStateUnknown{Obj: old})
	readPodEvent(t, w, watch.Deleted, "old", "10")
	readPodEvent(t, w, watch.Added, "new", "20")
	if left := s.list().Items; len(left) != 1 || left[0].UID != "new" {
		t.Fatal("delayed delete removed the replacement")
	}
}

func TestSlowWatcherResumesOrRelists(t *testing.T) {
	s := newPodStore()
	start := s.list().ResourceVersion
	if _, err := s.watch("10"); !apierrors.IsBadRequest(err) {
		t.Fatalf("expected plain core version to be rejected, got %v", err)
	}
	if _, err := newPodStore().watch(start); !apierrors.IsResourceExpired(err) {
		t.Fatalf("expected a different relay to require relist, got %v", err)
	}
	slow := watchFrom(t, s, start)
	h := s.handlers()
	for i := 1; i <= historyLimit+1; i++ {
		id := strconv.Itoa(i)
		h.OnAdd(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: id, Namespace: "test", UID: types.UID(id), ResourceVersion: id,
		}}, false)
	}
	first := readPodEvent(t, slow, watch.Added, "1", "1")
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
	readPodEvent(t, resumed, watch.Added, "2", "2")
	if _, err := s.watch(start); !apierrors.IsResourceExpired(err) {
		t.Fatalf("expected expired history to require relist, got %v", err)
	}
	if got := len(s.list().Items); got != historyLimit+1 {
		t.Fatalf("relist returned %d Pods", got)
	}
}

func TestSharedWatchFrame(t *testing.T) {
	store := newPodStore()
	rv := store.list().ResourceVersion
	first, second := watchFrom(t, store, rv), watchFrom(t, store, rv)
	store.upsert(testPod("web", "a", "node", "1"))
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
