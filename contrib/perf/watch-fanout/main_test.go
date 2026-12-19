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
	jsonEvent := []byte("{\"type\":\"MODIFIED\",\"object\":{\"metadata\":{\"resourceVersion\":\"42\"}}}\n")
	serializer, ok := runtime.SerializerInfoForMediaType(scheme.Codecs.SupportedMediaTypes(), protobuf)
	if !ok {
		t.Fatal("missing core protobuf serializer")
	}
	pod := &corev1.Pod{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}, ObjectMeta: metav1.ObjectMeta{ResourceVersion: "42"}}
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
	for _, trial := range []struct {
		accept string
		data   []byte
	}{{protobuf, framed.Bytes()}, {"application/json", jsonEvent}} {
		t.Run(trial.accept, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			resumed := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", trial.accept)
				if req.URL.Query().Get("resourceVersion") == "41" {
					w.Write(trial.data)
					w.Write(trial.data[:3])
					return
				}
				w.(http.Flusher).Flush()
				resumed <- req.URL.Query().Get("resourceVersion")
				<-req.Context().Done()
			}))
			defer srv.Close()
			group, watchCtx := errgroup.WithContext(ctx)
			r := &resource{path: "/test", accept: trial.accept, revision: "41"}
			if err := openWatch(watchCtx, srv.Client(), srv.URL, "synthetic", r, group); err != nil {
				t.Fatal(err)
			}
			select {
			case rv := <-resumed:
				if rv != "42" {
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
			if r.reopens.Load() != 1 {
				t.Errorf("observed %d reopens", r.reopens.Load())
			}
		})
	}
}
