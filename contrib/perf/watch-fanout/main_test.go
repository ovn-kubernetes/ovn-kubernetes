// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
)

func TestResumeFromLastCompleteEvent(t *testing.T) {
	serializer, ok := runtime.SerializerInfoForMediaType(scheme.Codecs.SupportedMediaTypes(), protobuf)
	if !ok {
		t.Fatal("missing core protobuf serializer")
	}
	pod := &corev1.Pod{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}, ObjectMeta: metav1.ObjectMeta{ResourceVersion: "relay.test.2.42"}}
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
	list := &corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, ListMeta: metav1.ListMeta{ResourceVersion: "relay.test.3"}}
	snapshot, err := runtime.Encode(serializer.Serializer, list)
	if err != nil {
		t.Fatal(err)
	}
	for _, trial := range []struct {
		name, wantRV string
		relists      int64
	}{
		{"resume", "relay.test.2.42", 0},
		{"expired", "relay.test.3", 1},
	} {
		t.Run(trial.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			resumed := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", protobuf)
				rv := req.URL.Query().Get("resourceVersion")
				if req.URL.Query().Get("watch") == "" {
					w.Write(snapshot)
					return
				}
				if rv == "relay.test.2.42" && trial.relists == 1 {
					w.WriteHeader(http.StatusGone)
					return
				}
				if rv == "relay.test.1" {
					w.Write(framed.Bytes())
					w.Write(framed.Bytes()[:3])
					return
				}
				w.(http.Flusher).Flush()
				resumed <- rv
				<-req.Context().Done()
			}))
			defer srv.Close()
			group, watchCtx := errgroup.WithContext(ctx)
			r := &resource{path: projectedPath, projected: true, revision: "relay.test.1"}
			if err := openWatch(watchCtx, srv.Client(), srv.URL, "synthetic", r, group); err != nil {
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
			for r.reopens.Load() == 0 && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
			cancel()
			if err := group.Wait(); err != nil {
				t.Fatal(err)
			}
			if r.relists.Load() != trial.relists {
				t.Fatalf("observed %d relists", r.relists.Load())
			}
			if r.reopens.Load() != 1 {
				t.Errorf("observed %d reopens", r.reopens.Load())
			}
		})
	}
}
