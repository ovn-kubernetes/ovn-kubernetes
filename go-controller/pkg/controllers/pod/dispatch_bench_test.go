// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package pod

import (
	"context"
	"fmt"
	"testing"

	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

// Count calls without storing the keys or measuring the fake queue's formatting.
type countingQueue struct {
	controller.FakeController
	calls int
}

func (q *countingQueue) Reconcile(string) { q.calls++ }

func BenchmarkPodDispatch(b *testing.B) {
	for _, networks := range []int{1, 200} {
		b.Run(fmt.Sprintf("%d-UDNs", networks), func(b *testing.B) {
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			pod := newPod("ns", "pod", "uid")
			pod.Spec.NodeName = "node"
			if err := indexer.Add(pod); err != nil {
				b.Fatalf("index pod: %v", err)
			}
			queue := &countingQueue{}
			c := &Controller{
				networkManager: podNetworkManager{
					primary:  "ns/primary",
					networks: map[string]string{"ns/primary": "net-0"},
				},
				podController: queue,
				podLister:     corelisters.NewPodLister(indexer),
				networks:      map[string]*activeNetwork{types.DefaultNetworkName: {}},
			}
			for i := 0; i < networks; i++ {
				c.networks[fmt.Sprintf("net-%d", i)] = &activeNetwork{}
			}
			b.ReportAllocs()
			for b.Loop() {
				if err := c.reconcilePod(context.Background(), "ns/pod"); err != nil {
					b.Fatalf("dispatch ns/pod: %v", err)
				}
			}
			b.ReportMetric(float64(queue.calls)/float64(b.N), "keys/op")
		})
	}
}
