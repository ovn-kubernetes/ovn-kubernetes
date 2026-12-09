// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"testing"

	mnpapi "github.com/k8snetworkplumbingwg/multi-networkpolicy/pkg/apis/k8s.cni.cncf.io/v1beta1"
	mnplister "github.com/k8snetworkplumbingwg/multi-networkpolicy/pkg/client/listers/k8s.cni.cncf.io/v1beta1"
	dto "github.com/prometheus/client_model/go"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	toolscache "k8s.io/client-go/tools/cache"
)

// The gauge follows the informer cache through a policy's lifecycle: an update
// replaces the cached object, so it must not count the policy twice.
func TestMultiNetworkPolicyCountMetric(t *testing.T) {
	indexer := toolscache.NewIndexer(toolscache.MetaNamespaceKeyFunc,
		toolscache.Indexers{toolscache.NamespaceIndex: toolscache.MetaNamespaceIndexFunc})
	metric := newMultiNetworkPolicyCountMetric(mnplister.NewMultiNetworkPolicyLister(indexer))

	expectCount := func(step string, want float64) {
		t.Helper()
		var m dto.Metric
		if err := metric.Write(&m); err != nil {
			t.Fatalf("%s: writing the metric: %v", step, err)
		}
		if got := m.GetGauge().GetValue(); got != want {
			t.Fatalf("%s: got %v policies, want %v", step, got, want)
		}
	}
	policy := func(namespace, name string) *mnpapi.MultiNetworkPolicy {
		return &mnpapi.MultiNetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	}

	expectCount("empty cache", 0)

	first, second := policy("ns1", "deny-all"), policy("ns1", "allow-dns")
	for _, p := range []*mnpapi.MultiNetworkPolicy{first, second, policy("ns2", "deny-all")} {
		if err := indexer.Add(p); err != nil {
			t.Fatalf("adding policy %s/%s to the cache: %v", p.Namespace, p.Name, err)
		}
	}
	expectCount("three policies in two namespaces", 3)

	updated := first.DeepCopy()
	updated.Labels = map[string]string{"team": "a"}
	if err := indexer.Update(updated); err != nil {
		t.Fatalf("updating policy %s/%s in the cache: %v", updated.Namespace, updated.Name, err)
	}
	expectCount("after an update", 3)

	if err := indexer.Delete(second); err != nil {
		t.Fatalf("deleting policy %s/%s from the cache: %v", second.Namespace, second.Name, err)
	}
	expectCount("after a delete", 2)
}
