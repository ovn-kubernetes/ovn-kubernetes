// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"testing"

	nadtypes "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	frrapi "github.com/metallb/frr-k8s/api/v1beta1"
	"github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
)

// TestConcurrentRAPendingWritesRemainIndependent checks both tracker types:
// an older event cannot release a newer shared-object write, and completing
// one RA's write or deletion must preserve another RA's pending entry.
func TestConcurrentRAPendingWritesRemainIndependent(t *testing.T) {
	for _, kind := range []string{"NAD", "FRR"} {
		t.Run(kind, func(t *testing.T) {
			g := gomega.NewWithT(t)
			store := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			pending := newPendingWrites(store)
			object := func(name, version string) metav1.Object {
				metadata := metav1.ObjectMeta{Namespace: "default", Name: name, UID: ktypes.UID(name), ResourceVersion: version}
				if kind == "NAD" {
					return &nadtypes.NetworkAttachmentDefinition{ObjectMeta: metadata}
				}
				return &frrapi.FRRConfiguration{ObjectMeta: metadata}
			}
			shared, independent := object("shared", "2"), object("independent", "2")
			g.Expect(store.Add(object("shared", "1"))).To(gomega.Succeed(), "seed the shared object's older cache version")
			g.Expect(store.Add(object("independent", "1"))).To(gomega.Succeed(), "seed the independent object's older cache version")
			runConcurrentRAActions(
				func() { pending.written("first", shared) },
				func() { pending.written("other", independent) },
			)
			for _, name := range []string{"first", "other"} {
				g.Expect(pending.waiting(name)).To(gomega.BeTrue(), "RA %s must wait for its uncached write", name)
			}
			g.Expect(pending.byKey).To(gomega.Equal(map[string]pendingWrite{
				"default/shared": {ra: "first", version: "2"}, "default/independent": {ra: "other", version: "2"},
			}), "recording concurrent writes must retain both object keys")

			// 1. Resource version 2 reaches the cache. Another RA writes resource
			// version 3 while the handler processes the older event; either order
			// must preserve resource version 3 and the unrelated pending object.
			g.Expect(store.Update(shared)).To(gomega.Succeed(), "cache the first shared-object write")
			newer := object("shared", "3")
			var observedRA string
			var held, own bool
			runConcurrentRAActions(
				func() { pending.written("next", newer) },
				func() { observedRA, held, own = pending.observed(shared) },
			)
			g.Expect(observedRA).To(gomega.Or(gomega.BeEmpty(), gomega.Equal("first")), "the older event may only identify its original writer")
			g.Expect(held).To(gomega.Equal(observedRA == "first"), "only the original writer may be woken by the older event")
			g.Expect(own).To(gomega.Equal(observedRA == "first"), "the older event cannot confirm the newer writer's resource version")
			g.Expect(pending.waiting("first")).To(gomega.BeFalse(), "the first writer's resource version is already cached")
			for _, name := range []string{"next", "other"} {
				g.Expect(pending.waiting(name)).To(gomega.BeTrue(), "RA %s must remain held for its own unseen write", name)
			}
			g.Expect(pending.byKey).To(gomega.Equal(map[string]pendingWrite{
				"default/shared": {ra: "next", version: "3"}, "default/independent": {ra: "other", version: "2"},
			}), "the older event must preserve both outstanding expectations")

			// 2. Complete both writes concurrently, then perform the cache checks
			// that resumed reconciliations use to clear their held flags.
			complete := func(name string, obj metav1.Object) func() {
				return func() {
					if err := store.Update(obj); err != nil {
						t.Errorf("cache completed write for RA %s: %v", name, err)
						return
					}
					if ra, held, own := pending.observed(obj); ra != name || !held || !own {
						t.Errorf("completed write for RA %s: got owner=%q held=%t own=%t, want its held owner and exact write", name, ra, held, own)
					}
				}
			}
			runConcurrentRAActions(complete("next", newer), complete("other", independent))
			for _, name := range []string{"next", "other"} {
				g.Expect(pending.waiting(name)).To(gomega.BeFalse(), "RA %s must resume after its write reaches the cache", name)
			}
			g.Expect(pending.byKey).To(gomega.BeEmpty(), "observing both writes must remove their map entries")
			g.Expect(pending.held).To(gomega.BeEmpty(), "resumed RAs must leave no held flags")

			// 3. Delete the two objects independently. Observing the first deletion
			// must retain the second object's expectation until it also disappears.
			runConcurrentRAActions(
				func() { pending.deleted("next", newer) },
				func() { pending.deleted("other", independent) },
			)
			g.Expect(pending.waiting("next")).To(gomega.BeTrue(), "the shared object is still cached before deletion")
			g.Expect(pending.waiting("other")).To(gomega.BeTrue(), "the independent object is still cached before deletion")
			g.Expect(store.Delete(newer)).To(gomega.Succeed(), "remove only the shared object from the cache")
			observedRA, held, own = pending.deletionObserved("default/shared")
			g.Expect(observedRA).To(gomega.Equal("next"), "the deletion must identify the shared object's owner")
			g.Expect(held && own).To(gomega.BeTrue(), "the deletion must wake its held owner as an owned event")
			g.Expect(pending.waiting("next")).To(gomega.BeFalse(), "the deleted shared object must no longer hold its RA")
			g.Expect(pending.byKey).To(gomega.Equal(map[string]pendingWrite{
				"default/independent": {ra: "other", deletedUID: independent.GetUID()},
			}), "the unrelated deletion must remain pending")
			g.Expect(store.Delete(independent)).To(gomega.Succeed(), "observe the independent object's deletion")
			g.Expect(pending.waiting("other")).To(gomega.BeFalse(), "a cache recheck must complete deletion even without its handler")
			g.Expect(pending.byKey).To(gomega.BeEmpty(), "both deletions must remove their keys")
			g.Expect(pending.held).To(gomega.BeEmpty(), "both completed deletions must release their RAs")
			g.Expect(store.List()).To(gomega.BeEmpty(), "both deleted objects must be absent from the cache")
		})
	}
}
