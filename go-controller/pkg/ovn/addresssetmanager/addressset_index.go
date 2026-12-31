// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package addresssetmanager

import (
	"sync"

	"k8s.io/apimachinery/pkg/util/sets"
)

// addrSetIndex lets pod, namespace and node events find the address sets they may affect
// without visiting every address set. With thousands of NetworkPolicies, most address sets
// select pods in a single namespace, so a pod event in that namespace only needs a handful
// of them.
//
// The index answers "which address sets might care", never "which ones do": callers still
// take the address set lock and run the exact check on the returned keys. So the index may
// hold extra keys, but it must never miss one.
//
// Events and reconciles race. Say a reconcile reads namespace labels, then a label change
// removes that namespace from the selector and its event looks up the index before the
// reconcile has stored the namespaces it read. The event would miss the address set, which
// keeps the pods of a namespace it no longer selects. So a reconcile marks its key as in
// flight before it reads any lister, and every lookup returns in-flight keys. The event then
// waits on the key lock and checks the result, as it did when it visited every address set.
//
// Every write happens while the caller holds the address set's key lock, so the entries for
// one key are never written concurrently. mu only protects the maps themselves.
type addrSetIndex struct {
	mu sync.RWMutex
	// byNamespace maps a namespace to the address sets whose last selected namespaces
	// (podSelectorAddressSet.selectedNamespaces) include it.
	byNamespace map[string]sets.Set[string]
	// namespacesByKey is the reverse of byNamespace, used to clean it up.
	namespacesByKey map[string]sets.Set[string]
	// allNamespaces holds the address sets that select every namespace: those with an empty
	// namespace selector, and new ones that were not reconciled yet.
	allNamespaces sets.Set[string]
	// namespaceSelector holds the address sets with a non-empty namespace selector. A namespace
	// label change can make them select a namespace they never selected before, so namespace
	// events must check their selector.
	namespaceSelector sets.Set[string]
	// nodeSelector holds the address sets with a node selector. Pod events for them are decided
	// by node, not by namespace.
	nodeSelector sets.Set[string]
	// reconciling holds the address sets whose reconcile has started but not finished.
	reconciling sets.Set[string]
}

func newAddrSetIndex() *addrSetIndex {
	return &addrSetIndex{
		byNamespace:       map[string]sets.Set[string]{},
		namespacesByKey:   map[string]sets.Set[string]{},
		allNamespaces:     sets.New[string](),
		namespaceSelector: sets.New[string](),
		nodeSelector:      sets.New[string](),
		reconciling:       sets.New[string](),
	}
}

// add indexes a new address set. It must run before the address set can be reconciled.
func (idx *addrSetIndex) add(key string, as *podSelectorAddressSet) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if as.namespaceSelector != nil && !as.namespaceSelector.Empty() {
		idx.namespaceSelector.Insert(key)
	}
	if as.nodeSelector != nil {
		idx.nodeSelector.Insert(key)
	}
	idx.setNamespacesLocked(key, as.selectedNamespaces)
}

// startReconcile marks key as in flight. It must run before the reconcile reads any lister.
func (idx *addrSetIndex) startReconcile(key string) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.reconciling.Insert(key)
}

// finishReconcile clears the in-flight mark and, when the reconcile succeeded, stores the namespaces
// it selected. selected is nil when the reconcile failed and the address set keeps its old namespaces.
func (idx *addrSetIndex) finishReconcile(key string, selected *selectedNamespaces) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.reconciling.Delete(key)
	if selected != nil {
		idx.setNamespacesLocked(key, selected)
	}
}

func (idx *addrSetIndex) remove(key string) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.clearNamespacesLocked(key)
	idx.allNamespaces.Delete(key)
	idx.namespaceSelector.Delete(key)
	idx.nodeSelector.Delete(key)
}

// podEventCandidates returns the address sets that a pod event in namespace may affect.
func (idx *addrSetIndex) podEventCandidates(namespace string) sets.Set[string] {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return idx.byNamespace[namespace].Union(idx.allNamespaces).Union(idx.nodeSelector).Union(idx.reconciling)
}

// namespaceEventCandidates returns the address sets that a change to namespace may affect,
// apart from those with a namespace selector, which the caller checks against the namespace labels.
func (idx *addrSetIndex) namespaceEventCandidates(namespace string) sets.Set[string] {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return idx.byNamespace[namespace].Union(idx.allNamespaces).Union(idx.reconciling)
}

// namespaceSelectorKeys returns the address sets with a non-empty namespace selector. Their selectors
// never change, so the caller may match them against namespace labels without the key lock.
func (idx *addrSetIndex) namespaceSelectorKeys() sets.Set[string] {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return idx.namespaceSelector.Clone()
}

func (idx *addrSetIndex) nodeSelectorKeys() sets.Set[string] {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return idx.nodeSelector.Clone()
}

func (idx *addrSetIndex) setNamespacesLocked(key string, selected *selectedNamespaces) {
	if selected.all {
		idx.clearNamespacesLocked(key)
		idx.allNamespaces.Insert(key)
		return
	}
	idx.allNamespaces.Delete(key)
	for ns := range idx.namespacesByKey[key] {
		if !selected.set.Has(ns) {
			idx.deleteNamespaceLocked(key, ns)
		}
	}
	for ns := range selected.set {
		idx.addNamespaceLocked(key, ns)
	}
}

func (idx *addrSetIndex) clearNamespacesLocked(key string) {
	for ns := range idx.namespacesByKey[key] {
		idx.deleteNamespaceLocked(key, ns)
	}
}

func (idx *addrSetIndex) addNamespaceLocked(key, ns string) {
	if idx.byNamespace[ns] == nil {
		idx.byNamespace[ns] = sets.New[string]()
	}
	idx.byNamespace[ns].Insert(key)
	if idx.namespacesByKey[key] == nil {
		idx.namespacesByKey[key] = sets.New[string]()
	}
	idx.namespacesByKey[key].Insert(ns)
}

func (idx *addrSetIndex) deleteNamespaceLocked(key, ns string) {
	if keys := idx.byNamespace[ns]; keys != nil {
		keys.Delete(key)
		if keys.Len() == 0 {
			delete(idx.byNamespace, ns)
		}
	}
	if namespaces := idx.namespacesByKey[key]; namespaces != nil {
		namespaces.Delete(ns)
		if namespaces.Len() == 0 {
			delete(idx.namespacesByKey, key)
		}
	}
}
