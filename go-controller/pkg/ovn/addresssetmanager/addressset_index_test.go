// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package addresssetmanager

import (
	"fmt"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
)

// checkIndexMirrorsAddressSets returns an error unless m.index holds exactly what visiting every
// address set would find: the namespaces each one selected on its last reconcile, its selector
// kinds, no in-flight reconciles, and no entries for address sets that no longer exist.
func checkIndexMirrorsAddressSets(m *AddressSetManager) error {
	type expected struct {
		all, nsSelector, nodeSelector bool
		namespaces                    sets.Set[string]
	}
	want := map[string]expected{}
	for _, key := range m.addressSets.GetKeys() {
		_ = m.addressSets.DoWithLock(key, func(key string) error {
			as, found := m.addressSets.Load(key)
			if !found {
				return nil
			}
			e := expected{
				all:          as.selectedNamespaces.all,
				nsSelector:   as.namespaceSelector != nil && !as.namespaceSelector.Empty(),
				nodeSelector: as.nodeSelector != nil,
				namespaces:   sets.New[string](),
			}
			if !e.all {
				e.namespaces = as.selectedNamespaces.set.Clone()
			}
			want[key] = e
			return nil
		})
	}

	idx := m.index
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	if idx.reconciling.Len() != 0 {
		return fmt.Errorf("reconciles still in flight: %v", sets.List(idx.reconciling))
	}
	for key, e := range want {
		if idx.allNamespaces.Has(key) != e.all {
			return fmt.Errorf("%s: allNamespaces=%v, want %v", key, idx.allNamespaces.Has(key), e.all)
		}
		if idx.namespaceSelector.Has(key) != e.nsSelector {
			return fmt.Errorf("%s: namespaceSelector=%v, want %v", key, idx.namespaceSelector.Has(key), e.nsSelector)
		}
		if idx.nodeSelector.Has(key) != e.nodeSelector {
			return fmt.Errorf("%s: nodeSelector=%v, want %v", key, idx.nodeSelector.Has(key), e.nodeSelector)
		}
		if got := idx.namespacesByKey[key]; !got.Equal(e.namespaces) {
			return fmt.Errorf("%s: indexed namespaces %v, want %v", key, sets.List(got), sets.List(e.namespaces))
		}
	}
	for _, s := range []sets.Set[string]{idx.allNamespaces, idx.namespaceSelector, idx.nodeSelector} {
		for key := range s {
			if _, ok := want[key]; !ok {
				return fmt.Errorf("stale index entry for deleted address set %s", key)
			}
		}
	}
	for key, namespaces := range idx.namespacesByKey {
		if _, ok := want[key]; !ok {
			return fmt.Errorf("stale namespaces %v for deleted address set %s", sets.List(namespaces), key)
		}
	}
	// byNamespace must be the exact inverse of namespacesByKey, without empty entries
	for ns, keys := range idx.byNamespace {
		if keys.Len() == 0 {
			return fmt.Errorf("empty index entry for namespace %s", ns)
		}
		for key := range keys {
			if !idx.namespacesByKey[key].Has(ns) {
				return fmt.Errorf("namespace %s points at %s, which doesn't select it", ns, key)
			}
		}
	}
	for key, namespaces := range idx.namespacesByKey {
		for ns := range namespaces {
			if !idx.byNamespace[ns].Has(key) {
				return fmt.Errorf("%s selects namespace %s, but the namespace doesn't point back", key, ns)
			}
		}
	}
	return nil
}

var _ = ginkgo.Describe("address set event index", func() {
	var idx *addrSetIndex

	newAddrSet := func(nsSelector labels.Selector, namespace string) *podSelectorAddressSet {
		return &podSelectorAddressSet{
			namespaceSelector:  nsSelector,
			namespace:          namespace,
			selectedNamespaces: &selectedNamespaces{set: sets.New[string](), all: true},
		}
	}
	selected := func(namespaces ...string) *selectedNamespaces {
		return &selectedNamespaces{set: sets.New(namespaces...)}
	}

	ginkgo.BeforeEach(func() {
		idx = newAddrSetIndex()
	})

	ginkgo.It("treats a new address set as selecting every namespace until its first reconcile", func() {
		idx.add("as1", newAddrSet(nil, "ns1"))
		gomega.Expect(sets.List(idx.podEventCandidates("other"))).To(gomega.Equal([]string{"as1"}))
		gomega.Expect(sets.List(idx.namespaceEventCandidates("other"))).To(gomega.Equal([]string{"as1"}))

		idx.startReconcile("as1")
		idx.finishReconcile("as1", selected("ns1"))
		gomega.Expect(idx.podEventCandidates("other")).To(gomega.BeEmpty())
		gomega.Expect(sets.List(idx.podEventCandidates("ns1"))).To(gomega.Equal([]string{"as1"}))
	})

	ginkgo.It("keeps the previous namespaces when a reconcile fails", func() {
		idx.add("as1", newAddrSet(nil, "ns1"))
		idx.startReconcile("as1")
		idx.finishReconcile("as1", selected("ns1"))
		idx.startReconcile("as1")
		idx.finishReconcile("as1", nil)
		gomega.Expect(sets.List(idx.podEventCandidates("ns1"))).To(gomega.Equal([]string{"as1"}))
		gomega.Expect(idx.podEventCandidates("other")).To(gomega.BeEmpty())
	})

	ginkgo.It("removes every entry of a deleted address set", func() {
		as := newAddrSet(labels.SelectorFromSet(labels.Set{"team": "a"}), "")
		as.nodeSelector = labels.SelectorFromSet(labels.Set{"role": "worker"})
		idx.add("as1", as)
		idx.add("as2", newAddrSet(nil, "ns1"))
		idx.startReconcile("as1")
		idx.finishReconcile("as1", selected("ns1", "ns2"))
		idx.startReconcile("as2")
		idx.finishReconcile("as2", selected("ns1"))

		idx.remove("as1")
		gomega.Expect(idx.namespaceSelectorKeys()).To(gomega.BeEmpty())
		gomega.Expect(idx.nodeSelectorKeys()).To(gomega.BeEmpty())
		gomega.Expect(sets.List(idx.podEventCandidates("ns1"))).To(gomega.Equal([]string{"as2"}))
		gomega.Expect(idx.podEventCandidates("ns2")).To(gomega.BeEmpty())
	})
})
