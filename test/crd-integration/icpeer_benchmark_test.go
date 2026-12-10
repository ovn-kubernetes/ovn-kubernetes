// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package crdintegration

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	peerclient "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1/apis/clientset/versioned"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/peerstate"
)

type countingBody struct {
	io.ReadCloser
	bytes *atomic.Int64
}

func (b countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.bytes.Add(int64(n))
	return n, err
}

type countingTransport struct {
	http.RoundTripper
	bytes *atomic.Int64
}

func (t countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.RoundTripper.RoundTrip(r)
	if err == nil {
		resp.Body = countingBody{resp.Body, t.bytes}
	}
	return resp, err
}
func meter(cfg *rest.Config, counter *atomic.Int64) *rest.Config {
	c := rest.CopyConfig(cfg)
	c.DisableCompression = true
	c.Wrap(func(rt http.RoundTripper) http.RoundTripper { return countingTransport{rt, counter} })
	return c
}

// BenchmarkICPeerPodWatch measures API response bodies for a cluster-wide core
// reader and one remote worker observing the same launch burst. Use a fixed
// iteration count (e.g. -benchtime=3000x) to choose the number of Pods.
func BenchmarkICPeerPodWatch(b *testing.B) {
	server := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join(crdDir(), "k8s.ovn.org_icnodepeers.yaml"), filepath.Join(crdDir(), "k8s.ovn.org_icpodpeers.yaml")}}
	cfg, err := server.Start()
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		if err := server.Stop(); err != nil {
			b.Error(err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cfg.QPS = 250
	cfg.Burst = 500
	k := kubernetes.NewForConfigOrDie(cfg)
	c := peerclient.NewForConfigOrDie(cfg)
	ns := "default"
	if _, err := k.CoreV1().ServiceAccounts(ns).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default"}}, metav1.CreateOptions{}); err != nil {
		b.Fatal(err)
	}
	nodes := coreinformers.NewNodeInformer(k, 0, cache.Indexers{})
	pods := coreinformers.NewPodInformer(k, metav1.NamespaceAll, 0, cache.Indexers{})
	go nodes.RunWithContext(ctx)
	go pods.RunWithContext(ctx)
	done := make(chan error, 1)
	go func() { done <- peerstate.Publish(ctx, nodes, pods, c, k, ns) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			b.Error(err)
		}
	}()
	until := func(reason string, ready func() bool) {
		b.Helper()
		if err := wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, time.Minute, true, func(context.Context) (bool, error) { return ready(), nil }); err != nil {
			b.Fatalf("%s: %v", reason, err)
		}
	}
	until("publisher ready", func() bool {
		_, err := k.CoordinationV1().Leases(ns).Get(ctx, "ovnkube-ic-peer-publisher", metav1.GetOptions{})
		return err == nil
	})
	var fullBytes, peerBytes atomic.Int64
	coreClient := func(cfg *rest.Config) kubernetes.Interface {
		copy := rest.CopyConfig(cfg)
		copy.ContentType = "application/vnd.kubernetes.protobuf"
		return kubernetes.NewForConfigOrDie(copy)
	}
	base := coreinformers.NewPodInformer(coreClient(meter(cfg, &fullBytes)), metav1.NamespaceAll, 0, cache.Indexers{})
	measured := meter(cfg, &peerBytes)
	peers := peerstate.NewPodInformer(coreClient(measured), peerclient.NewForConfigOrDie(measured), "reader", ns, 0)
	go base.RunWithContext(ctx)
	go peers.RunWithContext(ctx)
	if !cache.WaitForCacheSync(ctx.Done(), base.HasSynced, peers.HasSynced) {
		b.Fatal(ctx.Err())
	}
	fullStart, peerStart := fullBytes.Load(), peerBytes.Load()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pod-%d", i), Annotations: map[string]string{"example.org/unrelated": strings.Repeat("x", 4096)}}, Spec: corev1.PodSpec{NodeName: "remote", Containers: []corev1.Container{{Name: "app", Image: "registry.k8s.io/pause:3.10"}}}}
		if _, err := k.CoreV1().Pods(ns).Create(ctx, p, metav1.CreateOptions{}); err != nil {
			b.Fatal(err)
		}
	}
	until("both launch inventories", func() bool { return len(peers.GetStore().ListKeys()) == b.N && len(base.GetStore().ListKeys()) == b.N })
	b.StopTimer()
	b.ReportMetric(float64(fullBytes.Load()-fullStart)/float64(b.N), "core-B/create")
	b.ReportMetric(float64(peerBytes.Load()-peerStart)/float64(b.N), "peer-B/create")
	p, ok, err := peers.GetStore().GetByKey(ns + "/pod-0")
	if err != nil || !ok || p.(*corev1.Pod).Annotations["example.org/unrelated"] != "" {
		b.Fatal("expected projected remote Pod")
	}
	fullStart, peerStart = fullBytes.Load(), peerBytes.Load()
	for i := 0; i < b.N; i++ {
		if _, err := k.CoreV1().Pods(ns).Patch(ctx, fmt.Sprintf("pod-%d", i), types.MergePatchType, []byte(`{"metadata":{"annotations":{"example.org/tick":"1"}}}`), metav1.PatchOptions{}); err != nil {
			b.Fatal(err)
		}
	}
	// A projected change after the burst acts as a publisher barrier. Include
	// this one extra update in both counters.
	if _, err := k.CoreV1().Pods(ns).Patch(ctx, "pod-0", types.MergePatchType, []byte(`{"metadata":{"labels":{"barrier":"done"}}}`), metav1.PatchOptions{}); err != nil {
		b.Fatal(err)
	}
	until("publisher barrier", func() bool {
		for _, inf := range []cache.SharedIndexInformer{base, peers} {
			p, ok, _ := inf.GetStore().GetByKey(ns + "/pod-0")
			if !ok || p.(*corev1.Pod).Labels["barrier"] != "done" {
				return false
			}
		}
		return true
	})
	b.ReportMetric(float64(fullBytes.Load()-fullStart)/float64(b.N), "core-B/noise")
	b.ReportMetric(float64(peerBytes.Load()-peerStart)/float64(b.N), "peer-B/noise")
}
