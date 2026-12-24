// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package podrelay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/streaming"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/scheme"
	restwatch "k8s.io/client-go/rest/watch"
	"k8s.io/klog/v2"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

var (
	protobuf, _ = runtime.SerializerInfoForMediaType(scheme.Codecs.SupportedMediaTypes(), runtime.ContentTypeProtobuf)
	podEncoder  = scheme.Codecs.EncoderForVersion(protobuf.Serializer, corev1.SchemeGroupVersion)
)

// Pass the Pod by value because the Kubernetes serializer temporarily sets
// TypeMeta. The store can still serve concurrent lists of the same Pod.
func encodeFrame(action watch.EventType, pod corev1.Pod) ([]byte, error) {
	var buf bytes.Buffer
	stream := protobuf.StreamSerializer
	frames := streaming.NewEncoder(stream.Framer.NewFrameWriter(&buf), stream.Serializer)
	encoder := restwatch.NewEncoder(frames, podEncoder)
	err := encoder.Encode(&watch.Event{Type: action, Object: &pod})
	return buf.Bytes(), err
}

// encodedList shares one protobuf response until the projected Pod set
// changes. Neither encoding nor writing to a client blocks watch publication.
func (s *podStore) encodedList() ([]byte, error) {
	s.mu.Lock()
	frame := s.currentList
	if frame == nil {
		if s.pendingList == nil {
			s.pendingList = sync.OnceValues(func() ([]byte, error) {
				s.encodeMu.Lock()
				defer s.encodeMu.Unlock()
				var buf bytes.Buffer
				err := podEncoder.Encode(s.list(), &buf)
				return buf.Bytes(), err
			})
		}
		frame = s.pendingList
	}
	s.mu.Unlock()
	return frame()
}

// podAPI serves the subset of the Pod API used by the relay's typed client.
// Each LIST gives a complete snapshot. WATCH resumes from a relay revision.
func podAPI(store *podStore, mode string) http.Handler {
	path := "/api/v1/pods"
	if mode == "aggregate" {
		path = relayResourcePath
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The aggregator probes group discovery before it forwards any watch.
		if mode == "aggregate" && r.Method == http.MethodGet && r.URL.Path == relayDiscoveryPath {
			w.Header().Set("Content-Type", runtime.ContentTypeJSON)
			_ = json.NewEncoder(w).Encode(metav1.APIResourceList{
				TypeMeta:     metav1.TypeMeta{Kind: "APIResourceList", APIVersion: "v1"},
				GroupVersion: relayGroupVersion,
				APIResources: []metav1.APIResource{{
					Name: "projectedpods", SingularName: "projectedpod", Kind: "Pod",
					Namespaced: true, Verbs: metav1.Verbs{"list", "watch"},
				}},
			})
			return
		}
		if r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "read only", http.StatusMethodNotAllowed)
			return
		}
		if mode == "aggregate" && !slices.Contains(r.Header.Values("X-Remote-Group"), types.OVNNodeCertOrganization) &&
			r.Header.Get("X-Remote-User") != "system:serviceaccount:ovn-kubernetes:fanout-reader" {
			http.Error(w, "expected a Pod relay reader", http.StatusForbidden)
			return
		}
		var opts metav1.ListOptions
		if err := scheme.ParameterCodec.DecodeParameters(r.URL.Query(), corev1.SchemeGroupVersion, &opts); err != nil {
			writeStatus(w, apierrors.NewBadRequest(err.Error()))
			return
		}
		if opts.LabelSelector != "" || opts.FieldSelector != "" || opts.ShardSelector != "" ||
			opts.Continue != "" || opts.ResourceVersionMatch != "" || opts.SendInitialEvents != nil {
			writeStatus(w, apierrors.NewBadRequest("only unfiltered LIST and WATCH are supported"))
			return
		}
		if !opts.Watch {
			data, err := store.encodedList()
			if err != nil {
				writeStatus(w, err)
				return
			}
			w.Header().Set("Content-Type", protobuf.MediaType)
			if _, err := w.Write(data); err != nil {
				klog.V(4).Infof("Failed to send relay Pod list: %v", err)
			}
			return
		}

		ctx := r.Context()
		if seconds := opts.TimeoutSeconds; seconds != nil && *seconds != 0 {
			if *seconds < 0 || *seconds > math.MaxInt64/int64(time.Second) {
				writeStatus(w, apierrors.NewBadRequest("invalid timeoutSeconds"))
				return
			}
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Duration(*seconds)*time.Second)
			defer cancel()
		}
		watcher, err := store.watch(ctx, opts.ResourceVersion)
		if err != nil {
			writeStatus(w, err)
			return
		}
		defer store.unwatch(watcher)

		// client-go waits for response headers before returning the watcher,
		// even if no Pod has changed since the initial snapshot.
		w.Header().Set("Content-Type", protobuf.MediaType+";stream=watch")
		controller := http.NewResponseController(w)
		if err := controller.Flush(); err != nil {
			return
		}
		for {
			select {
			case <-ctx.Done():
				return
			case change, ok := <-watcher:
				if !ok {
					return
				}
				if change.kind == watch.Bookmark && !opts.AllowWatchBookmarks {
					continue
				}
				frame, err := change.frame()
				if err != nil {
					klog.Errorf("Encoding Pod watch event for %s: %v", klog.KObj(change.pod), err)
					return
				}
				if _, err := w.Write(frame); err != nil || controller.Flush() != nil {
					return
				}
			}
		}
	})
}

// A typed Expired status lets the worker try another relay before relisting.
func writeStatus(w http.ResponseWriter, err error) {
	var apiStatus apierrors.APIStatus
	if !errors.As(err, &apiStatus) {
		apiStatus = apierrors.NewInternalError(err)
	}
	status := apiStatus.Status()
	status.TypeMeta = metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}
	w.Header().Set("Content-Type", runtime.ContentTypeJSON)
	w.WriteHeader(int(status.Code))
	_ = json.NewEncoder(w).Encode(&status)
}
