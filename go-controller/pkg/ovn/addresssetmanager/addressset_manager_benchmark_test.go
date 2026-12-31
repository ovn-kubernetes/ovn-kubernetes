// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package addresssetmanager

import (
	"context"
	"fmt"
	"testing"

	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	addressset "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/address_set"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

// These benchmarks measure how long a pod, namespace or node event takes to find the address sets it
// may affect. Before the event index, every event locked and checked every address set, and a namespace
// event also listed the namespaces matching each address set's selector, so the cost grew with the
// number of policies. With the index, it depends only on the address sets that care about the event.
//
// Time per event, linux/arm64 (Docker on an Apple silicon laptop), Go 1.26:
//
//	event            policies   scan of every address set   index lookup
//	pod              100        13.8µs                      0.38µs
//	pod              1000       114µs                       0.39µs
//	pod              5000       651µs                       0.49µs
//	namespace        100        56µs                        1.1µs
//	namespace        1000       581µs                       1.2µs
//	namespace        5000       3.80ms                      1.03µs
//	node             100        10.4µs                      0.05µs
//	node             1000       83µs                        0.06µs
//	node             5000       458µs                       0.05µs
//
// addrsets-enqueued/op is the same before and after (1 for pod and namespace events, 0 for node
// events): events still enqueue exactly the address sets they did, only finding them got cheaper.
// The index costs about 560 bytes per address set per selected namespace (about 3 MB at 5000).
//
// Run with:
//
//	go test ./pkg/ovn/addresssetmanager/ -run '^$' -bench 'Event$' -benchmem

// benchTeams is the number of distinct "team" namespace labels used by namespace-selector peers.
const benchTeams = 50

// newBenchAddressSetManager builds an AddressSetManager over numPolicies namespaces, with one
// NetworkPolicy-like user per namespace. Every 5th policy uses a namespace selector peer
// (team=t<i%benchTeams>), the rest use a peer in their own namespace, which is the common case.
// The address set reconciler is replaced with a fake so that only the cost of finding the
// affected address sets for an event is measured, not the cost of rewriting them.
func newBenchAddressSetManager(b *testing.B, numPolicies int) (*AddressSetManager, *controller.FakeController, func()) {
	b.Helper()
	// the fake address set factory asserts with gomega
	gomega.RegisterFailHandler(func(message string, _ ...int) { panic(message) })
	if err := config.PrepareTestConfig(); err != nil {
		b.Fatal(err)
	}
	config.IPv4Mode = true
	config.IPv6Mode = false

	namespaces := make([]corev1.Namespace, 0, numPolicies)
	pods := make([]corev1.Pod, 0, numPolicies)
	for i := 0; i < numPolicies; i++ {
		ns := ovntest.NewNamespace(fmt.Sprintf("ns-%d", i))
		ns.Labels = map[string]string{"team": fmt.Sprintf("t%d", i%benchTeams)}
		namespaces = append(namespaces, *ns)
		pod := ovntest.NewPod(ns.Name, "pod-0", "node1", fmt.Sprintf("10.%d.%d.%d", (i>>16)&0xff, (i>>8)&0xff, i&0xff))
		pod.Labels = map[string]string{"app": "web"}
		pods = append(pods, *pod)
	}
	clientSet := util.GetOVNClientset(
		&corev1.NamespaceList{Items: namespaces},
		&corev1.PodList{Items: pods},
	).GetOVNKubeControllerClientset()
	wf, err := factory.NewOVNKubeControllerWatchFactory(clientSet, "node1")
	if err != nil {
		b.Fatal(err)
	}
	if err = wf.Start(); err != nil {
		b.Fatal(err)
	}
	fakeNetworkManager := &networkmanager.FakeNetworkManager{NADNetworks: map[string]util.NetInfo{}}
	m := NewAddressSetManager(wf.PodCoreInformer(), wf.NamespaceInformer(), wf.NodeCoreInformer(), nil,
		fakeNetworkManager.Interface().GetNetworkNameForNADKey)
	fakeASF := addressset.NewFakeAddressSetFactory(controllerName)
	m.addressSetFactoryV4 = fakeASF
	fakeReconciler := &controller.FakeController{}
	m.addressSetReconciler = fakeReconciler

	podSel := &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}
	for i := 0; i < numPolicies; i++ {
		namespace := fmt.Sprintf("ns-%d", i)
		var nsSel *metav1.LabelSelector
		if i%5 == 0 {
			nsSel = &metav1.LabelSelector{MatchLabels: map[string]string{"team": fmt.Sprintf("t%d", i%benchTeams)}}
		}
		if _, _, _, err = m.EnsureAddressSet(podSel, nsSel, nil, namespace, fmt.Sprintf("NetworkPolicy/%s/np", namespace),
			controllerName, &util.DefaultNetInfo{}, false); err != nil {
			b.Fatal(err)
		}
	}
	return m, fakeReconciler, wf.Shutdown
}

func benchmarkEvent(b *testing.B, event func(m *AddressSetManager) error) {
	b.Helper()
	for _, n := range []int{100, 1000, 5000} {
		b.Run(fmt.Sprintf("policies=%d", n), func(b *testing.B) {
			m, fakeReconciler, cleanup := newBenchAddressSetManager(b, n)
			defer cleanup()
			fakeReconciler.Reconciles = nil
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := event(m); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(len(fakeReconciler.Reconciles))/float64(b.N), "addrsets-enqueued/op")
		})
	}
}

// BenchmarkPodEvent measures how long a pod add/update/delete takes to find the address sets it may affect.
func BenchmarkPodEvent(b *testing.B) {
	benchmarkEvent(b, func(m *AddressSetManager) error {
		return m.reconcilePod(context.Background(), "ns-0/pod-0")
	})
}

// BenchmarkNamespaceEvent measures how long a namespace label change takes to find the address sets it may affect.
func BenchmarkNamespaceEvent(b *testing.B) {
	benchmarkEvent(b, func(m *AddressSetManager) error {
		return m.reconcileNamespace(context.Background(), "ns-0")
	})
}

// BenchmarkNodeEvent measures how long a node label change takes to find the address sets it may affect.
// No address set in this fixture has a node selector, so the ideal cost is independent of their number.
func BenchmarkNodeEvent(b *testing.B) {
	benchmarkEvent(b, func(m *AddressSetManager) error {
		return m.reconcileNode(context.Background(), "node1")
	})
}
