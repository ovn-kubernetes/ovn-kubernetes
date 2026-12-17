// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package podrelay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	typed "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
)

func TestPodAPIReconnect(t *testing.T) {
	for _, mode := range []string{"direct", "aggregate"} {
		t.Run(mode, func(t *testing.T) { testPodAPIReconnect(t, mode) })
	}
}

func testPodAPIReconnect(t *testing.T, mode string) {
	t.Helper()
	store := newPodStore()
	handlers := store.handlers()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "demo", Name: "web", UID: "uid-1", ResourceVersion: "10",
	}}
	handlers.AddFunc(pod)
	handler := podAPI(store, mode)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mode == "aggregate" {
			r.Header.Add("X-Remote-Group", "system:authenticated")
			r.Header.Add("X-Remote-Group", "system:ovn-nodes")
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	client, err := typed.NewForConfigAndClient(&rest.Config{
		Host: server.URL, ContentConfig: rest.ContentConfig{AcceptContentTypes: runtime.ContentTypeProtobuf},
	}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	var pods podReader = client.Pods(metav1.NamespaceAll)
	if mode == "aggregate" {
		pods, err = NewClient("", "", mode, client.RESTClient())
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	list, err := pods.List(ctx, metav1.ListOptions{})
	if err != nil || len(list.Items) != 1 || list.Items[0].UID != pod.UID {
		t.Fatalf("initial list = %v, error = %v", list, err)
	}

	// The client must receive headers before the first change, then resume
	// after an event it missed while disconnected.
	w, err := pods.Watch(ctx, metav1.ListOptions{ResourceVersion: list.ResourceVersion})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	next := pod.DeepCopy()
	next.ResourceVersion = "11"
	next.Labels = map[string]string{"role": "frontend"}
	handlers.UpdateFunc(pod, next)
	event := <-w.ResultChan()
	modified, ok := event.Object.(*corev1.Pod)
	if !ok || event.Type != watch.Modified || modified.Labels["role"] != "frontend" {
		t.Fatalf("expected label update, got %+v", event)
	}
	w.Stop()
	updated, err := pods.List(ctx, metav1.ListOptions{})
	if err != nil || len(updated.Items) != 1 || updated.Items[0].Labels["role"] != "frontend" ||
		updated.ResourceVersion == list.ResourceVersion {
		t.Fatalf("list after label change = %v, error = %v", updated, err)
	}
	handlers.DeleteFunc(next)
	reconnected, err := pods.Watch(ctx, metav1.ListOptions{ResourceVersion: modified.ResourceVersion})
	if err != nil {
		t.Fatal(err)
	}
	defer reconnected.Stop()
	event = <-reconnected.ResultChan()
	deleted, ok := event.Object.(*corev1.Pod)
	if !ok || event.Type != watch.Deleted || deleted.UID != pod.UID {
		t.Fatalf("expected replayed deletion, got %+v", event)
	}
	empty, err := pods.List(ctx, metav1.ListOptions{})
	if err != nil || len(empty.Items) != 0 || empty.ResourceVersion == updated.ResourceVersion {
		t.Fatalf("list after delete = %v, error = %v", empty, err)
	}
	foreignRV := newPodStore().list().ResourceVersion
	if _, err = pods.Watch(ctx, metav1.ListOptions{ResourceVersion: foreignRV}); !apierrors.IsResourceExpired(err) {
		t.Fatalf("expected HTTP 410 for a different relay instance, got %v", err)
	}
}

func TestPodAPIAggregatedDiscovery(t *testing.T) {
	handler := podAPI(newPodStore(), "aggregate")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, relayDiscoveryPath, nil))
	var resources metav1.APIResourceList
	if err := json.Unmarshal(w.Body.Bytes(), &resources); err != nil || resources.GroupVersion != relayGroupVersion ||
		len(resources.APIResources) != 1 || resources.APIResources[0].Name != "projectedpods" {
		t.Fatalf("invalid aggregated discovery response: %s", w.Body)
	}

	// A discovery probe does not grant the caller access to the Pod inventory.
	for user, want := range map[string]int{
		"system:kube-aggregator":                             http.StatusForbidden,
		"system:serviceaccount:ovn-kubernetes:fanout-reader": http.StatusOK,
	} {
		r := httptest.NewRequest(http.MethodGet, relayResourcePath, nil)
		r.Header.Set("X-Remote-User", user)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("LIST as %s returned %d, want %d", user, w.Code, want)
		}
	}
}

func TestPodAPIRejectsUnsupportedRequests(t *testing.T) {
	handler := podAPI(newPodStore(), "direct")
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/api/v1/nodes", http.StatusNotFound},
		{http.MethodPost, "/api/v1/pods", http.StatusMethodNotAllowed},
		{http.MethodGet, "/api/v1/pods?fieldSelector=spec.nodeName=node", http.StatusBadRequest},
		{http.MethodGet, "/api/v1/pods?labelSelector=role=backend", http.StatusBadRequest},
		{http.MethodGet, "/api/v1/pods?watch=true&sendInitialEvents=true", http.StatusBadRequest},
	} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.want {
			t.Errorf("%s %s returned %d, want %d", tc.method, tc.path, w.Code, tc.want)
		}
	}
}

func TestPodAPIWatchTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newPodStore()
		path := "/api/v1/pods?watch=true&timeoutSeconds=30&resourceVersion=" + store.list().ResourceVersion
		w := httptest.NewRecorder()
		start := time.Now()
		podAPI(store, "direct").ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK || !w.Flushed || time.Since(start) != 30*time.Second {
			t.Fatalf("watch returned %d after %s, flushed %t", w.Code, time.Since(start), w.Flushed)
		}
	})
}
