// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	discovery "k8s.io/client-go/kubernetes/typed/discovery/v1"
	"k8s.io/client-go/rest"
)

func TestRelaySnapshotsAndCounters(t *testing.T) {
	serializer, ok := runtime.SerializerInfoForMediaType(scheme.Codecs.SupportedMediaTypes(), protobuf)
	if !ok {
		t.Fatal("missing core protobuf serializer")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/metrics":
			fmt.Fprint(w, "process_start_time_seconds 1\napiserver_watch_events_sizes_sum{resource=\"pods\"} 1\n")
		case "/api/v1/pods":
			list := &corev1.PodList{
				TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"},
				ListMeta: metav1.ListMeta{ResourceVersion: "relay." + req.Host + ".7"},
				Items:    []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Namespace: "relay-resident"}}, {ObjectMeta: metav1.ObjectMeta{Namespace: "demo"}}},
			}
			if err := serializer.Serializer.Encode(list, w); err != nil {
				t.Error(err)
			}
		default:
			http.NotFound(w, req)
		}
	}))
	defer server.Close()
	client := server.Client()
	// Keep each simulated relay's Host while sending all requests to this test server.
	tr := client.Transport.(*http.Transport)
	tr.TLSClientConfig.ServerName = "127.0.0.1"
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	addrs := []string{"192.0.2.1:10443", "192.0.2.2:10443", "192.0.2.3:10443"}
	relays, err := relayResources(ctx, client, "", addrs, 1)
	if err != nil {
		t.Fatal(err)
	}
	resources := []*resource{{path: "/api/v1/pods"}}
	resources[0].bytes.Store(11)
	for i, addr := range addrs {
		r := relays[addr]
		if r.revision != "relay."+addr+".7" {
			t.Fatalf("unexpected cursor for %s: %s", addr, r.revision)
		}
		r.workers = i + 1
		r.bytes.Store(int64((i + 1) * 10))
		resources = append(resources, r)
	}
	var data bytes.Buffer
	if err := sample(ctx, client, server.URL, resources, 6, 0, "direct", "end", json.NewEncoder(&data), &relayPool{}); err != nil {
		t.Fatal(err)
	}
	var got struct{ SyntheticRelayWorkers, SyntheticRelayBytes, SyntheticResponseBytes map[string]int }
	if err := json.Unmarshal(data.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.SyntheticRelayWorkers["192.0.2.2"] != 2 || got.SyntheticRelayBytes["192.0.2.3"] != 30 ||
		got.SyntheticResponseBytes["projectedpods"] != 60 || got.SyntheticResponseBytes["/api/v1/pods"] != 11 {
		t.Fatalf("unexpected watch counters: %s", data.Bytes())
	}
}

func TestResumeFromLastCompleteEvent(t *testing.T) {
	serializer, ok := runtime.SerializerInfoForMediaType(scheme.Codecs.SupportedMediaTypes(), protobuf)
	if !ok {
		t.Fatal("missing core protobuf serializer")
	}
	pod := &corev1.Pod{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "udn-density-l2-pods-netpol-12", ResourceVersion: "relay.42"}}
	data, err := runtime.Encode(serializer.Serializer, pod)
	if err != nil {
		t.Fatal(err)
	}
	event := &metav1.WatchEvent{Type: "MODIFIED", Object: runtime.RawExtension{Raw: data}}
	frame, err := event.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	var framed bytes.Buffer
	if err = binary.Write(&framed, binary.BigEndian, uint32(len(frame))); err != nil {
		t.Fatal(err)
	}
	framed.Write(frame)
	pool := &relayPool{digests: make(map[string]string)}
	observe := pool.burstDigest("worker")
	observe(frame)
	event.Type = "ADDED"
	added, err := event.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	want := sha256.New()
	want.Write(frame)
	for range 3000 {
		observe(added)
		want.Write(added)
	}
	if pool.digests["worker"] != fmt.Sprintf("%x", want.Sum(nil)) {
		t.Fatal("missing or incorrect workload event digest")
	}
	list := &corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, ListMeta: metav1.ListMeta{ResourceVersion: "relay.43"},
		Items: []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"data": strings.Repeat("x", 65536)}}}},
	}
	snapshot, err := runtime.Encode(serializer.Serializer, list)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := streamedRevision(bytes.NewReader(snapshot[:len(snapshot)/2])); err == nil {
		t.Fatal("accepted truncated snapshot")
	}
	for _, trial := range []struct {
		name, wantRV string
		relists      int64
	}{
		{"resume", "relay.42", 0},
		{"expired", "relay.43", 1},
		{"failover", "relay.42", 0},
		{"failover-expired", "relay.43", 1},
	} {
		t.Run(trial.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			resumed := make(chan string, 1)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/apis/discovery.k8s.io/v1/namespaces/ovn-kubernetes/endpointslices" {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"apiVersion":"discovery.k8s.io/v1","kind":"EndpointSliceList","items":[{"endpoints":[{"addresses":["192.0.2.2"]}]}]}`)
					return
				}
				w.Header().Set("Content-Type", protobuf)
				rv := req.URL.Query().Get("resourceVersion")
				if req.URL.Query().Get("watch") == "" {
					w.Write(snapshot)
					return
				}
				if rv == "relay.42" && trial.relists == 1 {
					w.WriteHeader(http.StatusGone)
					return
				}
				if rv == "relay.41" {
					w.Write(framed.Bytes())
					w.Write(framed.Bytes()[:3])
					return
				}
				w.Write(framed.Bytes())
				w.(http.Flusher).Flush()
				resumed <- rv
				<-req.Context().Done()
			}))
			defer srv.Close()
			group, watchCtx := errgroup.WithContext(ctx)
			r := &resource{path: projectedPath, relayBase: srv.URL, revision: "relay.41"}
			pool := &relayPool{}
			var slices discovery.EndpointSliceInterface
			next := r
			client := srv.Client()
			if strings.HasPrefix(trial.name, "failover") {
				r.relayIP = "192.0.2.1"
				next = &resource{path: "/api/v1/pods", relayBase: "https://192.0.2.2:10443", relayIP: "192.0.2.2"}
				pool.byAddress = map[string]*resource{"192.0.2.2:10443": next}
				tr := client.Transport.(*http.Transport)
				tr.TLSClientConfig.ServerName = "127.0.0.1"
				tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
				}
				d, err := discovery.NewForConfigAndClient(&rest.Config{Host: srv.URL}, client)
				if err != nil {
					t.Fatal(err)
				}
				slices = d.EndpointSlices("ovn-kubernetes")
			}
			if err := openWatch(watchCtx, client, srv.URL, "synthetic", r, group, pool, slices); err != nil {
				t.Fatal(err)
			}
			select {
			case rv := <-resumed:
				if rv != trial.wantRV {
					t.Fatalf("resumed from %s", rv)
				}
			case <-watchCtx.Done():
				t.Fatalf("stream did not resume: %v", group.Wait())
			}
			for ctx.Err() == nil {
				pool.mu.Lock()
				complete := len(pool.recoveries) > 0 && !pool.recoveries[0].FirstFrameAt.IsZero()
				pool.mu.Unlock()
				if complete {
					break
				}
				time.Sleep(time.Millisecond)
			}
			cancel()
			if err := group.Wait(); err != nil {
				t.Fatal(err)
			}
			if len(pool.recoveries) != 1 {
				t.Fatalf("unexpected recoveries %+v", pool.recoveries)
			}
			recovery := pool.recoveries[0]
			if recovery.From != r.relayIP || recovery.To != next.relayIP ||
				recovery.LastRV != "relay.42" || recovery.WatchRV != trial.wantRV || int64(recovery.Relists) != trial.relists ||
				recovery.ConnectedAt.Before(recovery.DisconnectedAt) || recovery.FirstFrameAt.Before(recovery.ConnectedAt) ||
				recovery.RelistBytes != int64(len(snapshot))*trial.relists || next.workers != 1 || r.reconnecting != 0 {
				t.Fatalf("invalid recovery %+v", recovery)
			}
			if next.relists.Load() != trial.relists {
				t.Fatalf("observed %d relists", next.relists.Load())
			}
			if next.reopens.Load() != 1 {
				t.Errorf("observed %d reopens", next.reopens.Load())
			}
		})
	}
}

func TestWorkerNodeWatch(t *testing.T) {
	// The control has no local selectors. With peers enabled, a simulated
	// worker must keep its local streams and resume the JSON peer stream.
	control := workerResources("control")
	if len(control) != 2 || control[0].selector != "" || control[1].selector != "" {
		t.Fatal("expected cluster-wide Pod and Node watches")
	}
	combined := workerResources("direct")
	if len(combined) != 3 || combined[0].selector != "spec.nodeName" || combined[1].selector != "metadata.name" {
		t.Fatal("expected local Pod and Node watches alongside remote peers")
	}
	resumed := make(chan string, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != nodePeerPath || req.Header.Get("Accept") != "application/json" || req.URL.Query().Has("fieldSelector") {
			t.Errorf("unexpected peer request %s", req.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		w.(http.Flusher).Flush()
		rv := req.URL.Query().Get("resourceVersion")
		if rv == "1" {
			fmt.Fprint(w, `{"type":"ADDED","object":{"metadata":{"resourceVersion":"3"}}}{"type":`)
			return
		}
		resumed <- rv
		<-req.Context().Done()
	}))
	defer srv.Close()
	group, ctx := errgroup.WithContext(ctx)
	r := combined[2]
	r.revision = "1"
	if err := openWatch(ctx, srv.Client(), srv.URL, "empty", r, group, nil, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-resumed:
		if got != "3" {
			t.Errorf("resumed from %s, expected last complete peer event at 3", got)
		}
	case <-ctx.Done():
		t.Error("peer watch did not resume")
	}
	cancel()
	if err := group.Wait(); err != nil {
		t.Fatal(err)
	}
}
