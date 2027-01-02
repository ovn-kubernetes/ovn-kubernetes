// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package observability

import (
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"

	observabilityconfigv1alpha1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/observabilityconfig/v1alpha1"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The sampling sync is how an ObservabilityConfig change reaches ACLs that already exist.
var _ = Describe("Observability sampling sync", func() {
	var (
		nbClient        libovsdbclient.Client
		libovsdbCleanup *libovsdbtest.Context
		manager         *Manager
	)

	AfterEach(func() {
		if manager != nil {
			manager.stopRetryTimer()
			manager = nil
		}
		if libovsdbCleanup != nil {
			libovsdbCleanup.Cleanup()
			libovsdbCleanup = nil
		}
	})

	// netpolACL builds a network policy ACL keyed the way BaseNetworkController keys them. Each
	// needs its own identity and match, or they would all share one Sample row.
	netpolACL := func(uuid, namespace, name string) *nbdb.ACL {
		objectName := libovsdbops.BuildNamespaceNameKey(namespace, name)
		return &nbdb.ACL{
			UUID:  uuid,
			Match: "ip4.src == $" + objectName,
			ExternalIDs: map[string]string{
				libovsdbops.OwnerTypeKey.String():       libovsdbops.NetworkPolicyOwnerType,
				libovsdbops.OwnerControllerKey.String(): types.DefaultNetworkControllerName,
				libovsdbops.ObjectNameKey.String():      objectName,
				libovsdbops.PrimaryIDKey.String():       objectName,
			},
		}
	}

	// sampledACL builds an ACL of an arbitrary owner type, with its own identity and match.
	sampledACL := func(uuid, ownerType, objectName, match, ownerController string) *nbdb.ACL {
		return &nbdb.ACL{
			UUID:  uuid,
			Match: match,
			ExternalIDs: map[string]string{
				libovsdbops.OwnerTypeKey.String():       ownerType,
				libovsdbops.OwnerControllerKey.String(): ownerController,
				libovsdbops.ObjectNameKey.String():      objectName,
				libovsdbops.PrimaryIDKey.String():       objectName,
			},
		}
	}

	// portGroup attaches the ACLs to a port group, so the test DB is well formed.
	portGroup := func(acls ...*nbdb.ACL) *nbdb.PortGroup {
		pg := &nbdb.PortGroup{UUID: "pg-uuid"}
		for _, acl := range acls {
			pg.ACLs = append(pg.ACLs, acl.UUID)
		}
		return pg
	}

	// config builds an ObservabilityConfig enabling the given features at 100%, optionally
	// scoped to a set of namespaces.
	config := func(name string, collectorID int64, namespaces []string, features ...observabilityconfigv1alpha1.ObservabilityFeature) *observabilityconfigv1alpha1.ObservabilityConfig {
		featureConfigs := make([]observabilityconfigv1alpha1.FeatureConfig, 0, len(features))
		for _, f := range features {
			featureConfigs = append(featureConfigs, observabilityconfigv1alpha1.FeatureConfig{Feature: f, Probability: 100})
		}
		cfg := &observabilityconfigv1alpha1.ObservabilityConfig{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: observabilityconfigv1alpha1.ObservabilitySpec{
				CollectorID: collectorID,
				Features:    featureConfigs,
			},
		}
		if len(namespaces) > 0 {
			cfg.Spec.Filter = &observabilityconfigv1alpha1.Filter{Namespaces: namespaces}
		}
		return cfg
	}

	// retryState snapshots the retry bookkeeping. Never assert while holding retryLock: a
	// failure panics out of the It and the AfterEach would then deadlock on it.
	retryState := func() (retries int, armed bool) {
		manager.retryLock.Lock()
		defer manager.retryLock.Unlock()
		return manager.retries, manager.retryTimer != nil
	}

	// resetRetries clears what start()'s apply left behind, so a spec can assert on its own.
	resetRetries := func() {
		manager.retryLock.Lock()
		defer manager.retryLock.Unlock()
		manager.retries = 0
	}

	start := func(data []libovsdbtest.TestData, configs ...*observabilityconfigv1alpha1.ObservabilityConfig) {
		var err error
		nbClient, _, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(libovsdbtest.TestSetup{NBData: data})
		Expect(err).NotTo(HaveOccurred(), "failed to start the libovsdb test harness")
		manager = NewManager(nbClient, types.DefaultNetworkControllerName)
		Expect(manager.Init()).To(Succeed(), "failed to initialize the observability manager")
		Expect(manager.applyConfigs(configs)).To(Succeed(), "failed to apply the observability configs")
	}

	// collectorsOf returns the collectors of the Sample the named ACL points at, or nil when it
	// is not sampled. Looked up by primary ID, as the harness rewrites named UUIDs.
	collectorsOf := func(primaryID string) []string {
		acls, err := libovsdbops.FindACLsWithPredicate(nbClient, func(acl *nbdb.ACL) bool {
			return acl.ExternalIDs[libovsdbops.PrimaryIDKey.String()] == primaryID
		})
		Expect(err).NotTo(HaveOccurred(), "failed to list ACLs")
		Expect(acls).To(HaveLen(1), "expected exactly one ACL with primary ID %q", primaryID)
		if acls[0].SampleNew == nil {
			return nil
		}
		samples, err := libovsdbops.ListSamples(nbClient)
		Expect(err).NotTo(HaveOccurred(), "failed to list Samples")
		for _, sample := range samples {
			if sample.UUID == *acls[0].SampleNew {
				return sample.Collectors
			}
		}
		Fail("ACL references a Sample that does not exist")
		return nil
	}

	It("applies a namespace-scoped config only to that namespace's existing ACLs", func() {
		fooACL := netpolACL("foo-acl", "foo", "policy")
		barACL := netpolACL("bar-acl", "bar", "policy")
		pg := portGroup(fooACL, barACL)

		start([]libovsdbtest.TestData{pg, fooACL, barACL},
			config("foo-only", 7, []string{"foo"}, observabilityconfigv1alpha1.NetworkPolicy))

		collectors, err := libovsdbops.ListSampleCollectors(nbClient)
		Expect(err).NotTo(HaveOccurred(), "failed to list collectors")
		Expect(collectors).To(HaveLen(1), "one config at one probability means one collector")

		Expect(collectorsOf("foo:policy")).To(ConsistOf(collectors[0].UUID))
		Expect(collectorsOf("bar:policy")).To(BeEmpty(), "a namespace-scoped config must not sample other namespaces")
	})

	It("merges cluster-wide and namespace-scoped collectors on the same ACL", func() {
		fooACL := netpolACL("foo-acl", "foo", "policy")
		barACL := netpolACL("bar-acl", "bar", "policy")
		pg := portGroup(fooACL, barACL)

		start([]libovsdbtest.TestData{pg, fooACL, barACL},
			config("cluster", 7, nil, observabilityconfigv1alpha1.NetworkPolicy),
			config("foo-only", 8, []string{"foo"}, observabilityconfigv1alpha1.NetworkPolicy))

		collectors, err := libovsdbops.ListSampleCollectors(nbClient)
		Expect(err).NotTo(HaveOccurred(), "failed to list collectors")
		Expect(collectors).To(HaveLen(2), "two configs with distinct collector IDs means two collectors")

		Expect(collectorsOf("foo:policy")).To(HaveLen(2), "foo gets both the cluster-wide and its own collector")
		Expect(collectorsOf("bar:policy")).To(HaveLen(1), "bar gets only the cluster-wide collector")
	})

	It("covers ACLs that have no Kubernetes object of their own", func() {
		// These come from no Kubernetes object, so nothing could re-enqueue them; the sync finds
		// them through their owner type like any other sampled ACL.
		nodeACL := sampledACL("node-acl", libovsdbops.NetpolNodeOwnerType, "node1",
			"ip4.src == 10.0.0.1", types.DefaultNetworkControllerName)
		udnACL := sampledACL("udn-acl", libovsdbops.UDNIsolationOwnerType, "SecondaryPods",
			"ip4.src == 10.1.0.0/16", types.DefaultNetworkControllerName)
		pg := portGroup(nodeACL, udnACL)

		start([]libovsdbtest.TestData{pg, nodeACL, udnACL},
			config("cluster", 7, nil,
				observabilityconfigv1alpha1.NetworkPolicy, observabilityconfigv1alpha1.UDNIsolation))

		Expect(collectorsOf("node1")).NotTo(BeEmpty(), "node management-port ACLs must be sampled")
		Expect(collectorsOf("SecondaryPods")).NotTo(BeEmpty(), "UDN isolation ACLs must be sampled")
	})

	It("samples a dual-stack node's management port ACLs", func() {
		// addAllowACLFromNode builds one ACL per management port IP, so a dual-stack node has
		// two sharing a node name. Both must be sampled.
		nodeACL := func(uuid, ipFamily, mgmtIP string) *nbdb.ACL {
			return &nbdb.ACL{
				UUID:  uuid,
				Match: ipFamily + ".src==" + mgmtIP,
				ExternalIDs: map[string]string{
					libovsdbops.OwnerTypeKey.String():       libovsdbops.NetpolNodeOwnerType,
					libovsdbops.OwnerControllerKey.String(): types.DefaultNetworkControllerName,
					libovsdbops.ObjectNameKey.String():      "node1",
					libovsdbops.IpKey.String():              mgmtIP,
					libovsdbops.PrimaryIDKey.String():       "node1-" + mgmtIP,
				},
			}
		}
		v4ACL := nodeACL("node-acl-v4", "ip4", "10.244.0.2")
		v6ACL := nodeACL("node-acl-v6", "ip6", "fd00:10:244::2")

		start([]libovsdbtest.TestData{portGroup(v4ACL, v6ACL), v4ACL, v6ACL},
			config("cluster", 7, nil, observabilityconfigv1alpha1.NetworkPolicy))

		collectors, err := libovsdbops.ListSampleCollectors(nbClient)
		Expect(err).NotTo(HaveOccurred(), "failed to list collectors")
		Expect(collectors).To(HaveLen(1))

		Expect(collectorsOf("node1-10.244.0.2")).To(ConsistOf(collectors[0].UUID), "the IPv4 node ACL must be sampled")
		Expect(collectorsOf("node1-fd00:10:244::2")).To(ConsistOf(collectors[0].UUID), "the IPv6 node ACL must be sampled")
	})

	It("leaves ACLs of unsampled owner types alone", func() {
		otherACL := sampledACL("other-acl", "some-other-feature", "other",
			"ip4.src == 10.2.0.0/16", types.DefaultNetworkControllerName)
		pg := portGroup(otherACL)

		start([]libovsdbtest.TestData{pg, otherACL},
			config("cluster", 7, nil, observabilityconfigv1alpha1.NetworkPolicy))

		Expect(collectorsOf("other")).To(BeEmpty(), "an owner type with no sampled feature must not be touched")
	})

	It("leaves ACLs owned by a secondary network controller alone", func() {
		// Secondary (UDN) controllers get no manager and create their ACLs unsampled. Attaching
		// a Sample here would just be stripped on their next reconcile, and the two would fight.
		udnNetpolACL := sampledACL("udn-netpol-acl", libovsdbops.NetworkPolicyOwnerType, "foo:udn-policy",
			"ip4.src == 10.200.0.0/16", "bluenet-network-controller")
		defaultACL := netpolACL("foo-acl", "foo", "policy")
		pg := portGroup(udnNetpolACL, defaultACL)

		start([]libovsdbtest.TestData{pg, udnNetpolACL, defaultACL},
			config("cluster", 7, nil, observabilityconfigv1alpha1.NetworkPolicy))

		Expect(collectorsOf("foo:policy")).NotTo(BeEmpty(), "default network ACLs are sampled")
		Expect(collectorsOf("foo:udn-policy")).To(BeEmpty(), "secondary network ACLs must be left alone")
	})

	It("reports a pass as unchanged once the ACLs already match", func() {
		// This is the convergence signal the retry timer keys off: a second pass over an
		// already-correct DB must not report a change, otherwise the retry would never stop.
		acl := netpolACL("foo-acl", "foo", "policy")
		start([]libovsdbtest.TestData{portGroup(acl), acl},
			config("cluster", 7, nil, observabilityconfigv1alpha1.NetworkPolicy))

		manager.collectorsLock.Lock()
		changed, err := manager.syncSamplingLocked()
		manager.collectorsLock.Unlock()
		Expect(err).NotTo(HaveOccurred(), "the second sync pass must not fail")
		Expect(changed).To(BeFalse(), "a pass over an already-correct DB must report no change")
	})

	It("picks up an ACL whose write was in flight while the config changed", func() {
		// A controller resolves the sampling config while assembling its ops and transacts
		// afterwards. If sampling is enabled in between, the sync cannot see that ACL yet, so it
		// lands unsampled and only the verification pass repairs it.
		start(nil)
		// Keep the armed pass pending, so it cannot repair the ACL before the test sees it land
		// unsampled; it is then run explicitly.
		manager.retryInterval = time.Hour

		// Ops built while sampling is off carry no Sample. The ACL needs a port group in the
		// same transaction: ACL is a non-root table, so an unreferenced row is collected.
		acl := netpolACL("foo-acl", "foo", "policy")
		ops, err := libovsdbops.CreateOrUpdateACLsOps(nbClient, nil,
			manager.SamplingConfigForContext("foo", libovsdbops.NetworkPolicySample), acl)
		Expect(err).NotTo(HaveOccurred(), "failed to build the ACL ops")
		ops, err = libovsdbops.CreateOrUpdatePortGroupsOps(nbClient, ops, portGroup(acl))
		Expect(err).NotTo(HaveOccurred(), "failed to build the port group ops")

		// Sampling is enabled before those ops are transacted. There is no sampled ACL in the
		// DB at this point, so this sync has nothing to update.
		Expect(manager.applyConfigs([]*observabilityconfigv1alpha1.ObservabilityConfig{
			config("cluster", 7, nil, observabilityconfigv1alpha1.NetworkPolicy),
		})).To(Succeed(), "failed to apply the observability config")
		_, armed := retryState()
		Expect(armed).To(BeTrue(), "a config change must arm a verification pass even when its sync found nothing")

		// Only now does the in-flight write land, unsampled.
		_, err = libovsdbops.TransactAndCheck(nbClient, ops)
		Expect(err).NotTo(HaveOccurred(), "failed to transact the delayed ACL ops")
		Expect(collectorsOf("foo:policy")).To(BeEmpty(), "the delayed write must land with no Sample")

		manager.retrySync(manager.currentGeneration())

		collectors, err := libovsdbops.ListSampleCollectors(nbClient)
		Expect(err).NotTo(HaveOccurred(), "failed to list collectors")
		Expect(collectorsOf("foo:policy")).To(ConsistOf(collectors[0].UUID),
			"the verification pass must sample the late ACL")
	})

	It("keeps the in-use collectors when a retry pass refreshes the snapshot", func() {
		// Refreshing the snapshot marks every collector unused, so the pass must re-claim the
		// ones the resolution still refers to. The collector here is referenced by no ACL, the
		// ordinary state before any policy exists: a referenced one would survive a buggy pass
		// anyway, since OVSDB refuses to delete it.
		start(nil, config("cluster", 7, nil, observabilityconfigv1alpha1.NetworkPolicy))

		before, err := libovsdbops.ListSampleCollectors(nbClient)
		Expect(err).NotTo(HaveOccurred(), "failed to list collectors")
		Expect(before).To(HaveLen(1), "the config must have created a collector")

		manager.retrySync(manager.currentGeneration())

		after, err := libovsdbops.ListSampleCollectors(nbClient)
		Expect(err).NotTo(HaveOccurred(), "failed to list collectors after the retry pass")
		Expect(after).To(HaveLen(1), "a collector still referenced by the resolution must survive")
		Expect(after[0].UUID).To(Equal(before[0].UUID), "the collector must not be recreated")

		// And it must still be usable: an ACL created afterwards gets that same collector.
		acl := netpolACL("foo-acl", "foo", "policy")
		ops, err := libovsdbops.CreateOrUpdateACLsOps(nbClient, nil,
			manager.SamplingConfigForContext("foo", libovsdbops.NetworkPolicySample), acl)
		Expect(err).NotTo(HaveOccurred(), "failed to build the ACL ops")
		ops, err = libovsdbops.CreateOrUpdatePortGroupsOps(nbClient, ops, portGroup(acl))
		Expect(err).NotTo(HaveOccurred(), "failed to build the port group ops")
		_, err = libovsdbops.TransactAndCheck(nbClient, ops)
		Expect(err).NotTo(HaveOccurred(), "the resolution must not point at a deleted collector")
		Expect(collectorsOf("foo:policy")).To(ConsistOf(before[0].UUID))
	})

	It("discards a retry result that a newer config apply has superseded", func() {
		// A pass releases collectorsLock before reporting, so a config apply can land in
		// between. Acting on the older result would cancel the verification it just armed.
		start(nil, config("cluster", 7, nil, observabilityconfigv1alpha1.NetworkPolicy))
		manager.retryInterval = time.Hour // keep the armed timer pending for the assertions

		// A pass starts and captures the generation it is running for.
		staleGen := manager.currentGeneration()

		// A new config lands before that pass reports, arming its own verification pass.
		Expect(manager.applyConfigs([]*observabilityconfigv1alpha1.ObservabilityConfig{
			config("cluster", 7, nil, observabilityconfigv1alpha1.NetworkPolicy),
			config("second", 8, nil, observabilityconfigv1alpha1.EgressFirewall),
		})).To(Succeed(), "failed to apply the second observability config")
		_, armed := retryState()
		Expect(armed).To(BeTrue(), "the config apply must arm a verification pass")

		// The older pass now reports a converged result. It must not be acted on: a
		// processed stale no-op would re-count the timer while leaving it armed.
		retriesBefore, armedBefore := retryState()
		manager.scheduleRetry(staleGen, false, nil)

		retries, armed := retryState()
		Expect(retries).To(Equal(retriesBefore), "a superseded result must not count as a retry pass")
		Expect(armed).To(Equal(armedBefore), "a superseded result must not cancel the newer verification pass")
	})

	It("re-arms the retry until passes are consistently no-ops", func() {
		// A pass asks for another while it keeps changing something; the loop stops only
		// once minConsecutiveNoOps passes in a row find nothing to do.
		start(nil)
		manager.retryInterval = time.Hour // keep the armed timer pending for the assertions
		resetRetries()

		manager.scheduleRetry(manager.currentGeneration(), true, nil)
		retries, armed := retryState()
		Expect(retries).To(Equal(1), "a pass that changed something must arm a retry")
		Expect(armed).To(BeTrue(), "a retry timer must be armed")

		// A first no-op pass (no ACLs exist here) must not end the loop.
		manager.retrySync(manager.currentGeneration())
		_, armed = retryState()
		Expect(armed).To(BeTrue(), "a first no-op pass must keep a verification pass armed")

		// The confirming no-op ends the loop.
		manager.retrySync(manager.currentGeneration())
		retries, armed = retryState()
		Expect(retries).To(BeZero(), "the retry loop must stop once passes are consistently no-ops")
		Expect(armed).To(BeFalse(), "no retry must remain armed after convergence")
	})

	It("repairs an ACL write that lands after a no-op pass", func() {
		// A write built while no config applied can land after a no-op pass; the pass the
		// no-op rule keeps armed must repair it, as nothing else would.
		start(nil, config("cluster", 7, nil, observabilityconfigv1alpha1.NetworkPolicy))
		manager.retryInterval = time.Hour // keep the armed timer pending; passes are driven manually
		resetRetries()

		// The first pass finds no ACLs: a no-op, but not proof of convergence.
		manager.retrySync(manager.currentGeneration())
		_, armed := retryState()
		Expect(armed).To(BeTrue(), "a first no-op pass must keep a verification pass armed")

		// The late write: an unsampled ACL, attached to a port group so it is referenced
		// (the test server garbage-collects unreferenced rows).
		lateACL := netpolACL("late-acl", "foo", "policy")
		ops, err := libovsdbops.CreateOrUpdateACLsOps(nbClient, nil, nil, lateACL)
		Expect(err).NotTo(HaveOccurred(), "failed to build the late ACL ops")
		ops, err = libovsdbops.CreateOrUpdatePortGroupsOps(nbClient, ops, portGroup(lateACL))
		Expect(err).NotTo(HaveOccurred(), "failed to build the late ACL port group ops")
		_, err = libovsdbops.TransactAndCheck(nbClient, ops)
		Expect(err).NotTo(HaveOccurred(), "failed to create the late ACL")
		// The cache sees the insert via an async monitor notification; wait for it.
		primaryID := libovsdbops.BuildNamespaceNameKey("foo", "policy")
		Eventually(func() int {
			acls, err := libovsdbops.FindACLsWithPredicate(nbClient, func(acl *nbdb.ACL) bool {
				return acl.ExternalIDs[libovsdbops.PrimaryIDKey.String()] == primaryID
			})
			if err != nil {
				return 0
			}
			return len(acls)
		}).Should(Equal(1), "the late ACL must become visible in the cache")
		Expect(collectorsOf(primaryID)).To(BeEmpty(), "the late ACL must initially be unsampled")

		// The next armed pass must attach the configured collector.
		manager.retrySync(manager.currentGeneration())
		collectors, err := libovsdbops.ListSampleCollectors(nbClient)
		Expect(err).NotTo(HaveOccurred(), "failed to list collectors")
		Expect(collectors).To(HaveLen(1), "one config at one probability means one collector")
		Eventually(func() []string { return collectorsOf(primaryID) }).Should(ConsistOf(collectors[0].UUID),
			"the pass armed after a no-op must repair the late write")
	})

	It("runs the pass from the armed timer", func() {
		// Timer wiring only: nothing intermediate is asserted, so nothing races the callback.
		start(nil)
		manager.retryInterval = 10 * time.Millisecond
		resetRetries()

		manager.scheduleRetry(manager.currentGeneration(), true, nil)
		Eventually(func() int {
			retries, _ := retryState()
			return retries
		}, 10*time.Second).Should(BeZero(), "the armed timer must run a pass and converge")
	})

	It("gives each resolution change a fresh retry budget", func() {
		// Without a reset, a run of config changes would exhaust the budget and leave the next
		// one unverified.
		start(nil)
		manager.retryInterval = time.Hour // keep every armed timer pending
		resetRetries()

		for i := 0; i < maxSyncRetries+5; i++ {
			manager.scheduleVerification(nil)
		}

		retries, armed := retryState()
		Expect(retries).To(Equal(1), "each change must restart the budget")
		Expect(armed).To(BeTrue(), "a later change must still arm a verification pass")
	})

	It("waits for a running pass before shutting down", func() {
		// Stand in for a callback the timer has already started.
		start(nil)
		manager.retryWG.Add(1)

		release := make(chan struct{})
		// Idempotent release: the deferred release below must not double-close when the
		// explicit one at the end of the spec has already run. It must be a plain defer,
		// not DeferCleanup: ginkgo runs DeferCleanup after AfterEach nodes, so it could
		// not prevent AfterEach's stopRetryTimer from hanging on retryWG.Wait.
		closeRelease := sync.OnceFunc(func() { close(release) })
		defer closeRelease()

		go func() {
			defer GinkgoRecover()
			<-release
			manager.retryWG.Done()
		}()

		stopped := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			manager.stopRetryTimer()
			close(stopped)
		}()

		Consistently(stopped, 50*time.Millisecond).ShouldNot(BeClosed(),
			"shutdown must block while a pass is still running")
		closeRelease()
		Eventually(stopped).Should(BeClosed(), "shutdown must return once the pass finished")
	})

	It("gives up re-arming after the retry bound", func() {
		start(nil)
		manager.retryInterval = time.Hour // never actually fires during the test
		resetRetries()

		gen := manager.currentGeneration()
		for i := 1; i <= maxSyncRetries; i++ {
			manager.scheduleRetry(gen, true, nil)
			retries, _ := retryState()
			Expect(retries).To(Equal(i), "every non-converged pass must count towards the bound")
		}
		manager.scheduleRetry(gen, true, nil)
		retries, armed := retryState()
		Expect(retries).To(BeZero(), "the counter resets once the bound is exceeded")
		Expect(armed).To(BeFalse(), "no further retry is armed")
	})
})

var _ = Describe("aclSamplingUpToDate", func() {
	sampleUUID := "sample-uuid"
	acl := func(sampleRef *string) *nbdb.ACL {
		return &nbdb.ACL{SampleNew: sampleRef, SampleEst: sampleRef}
	}
	samples := func(collectors ...string) map[string]*nbdb.Sample {
		return map[string]*nbdb.Sample{sampleUUID: {
			UUID:       sampleUUID,
			Metadata:   int(libovsdbops.GetACLSampleID(acl(nil))),
			Collectors: collectors,
		}}
	}

	It("treats an unsampled ACL with no desired collectors as up to date", func() {
		Expect(aclSamplingUpToDate(acl(nil), nil, nil)).To(BeTrue())
	})

	It("detects an ACL that should no longer be sampled", func() {
		Expect(aclSamplingUpToDate(acl(&sampleUUID), nil, samples("c1"))).To(BeFalse())
	})

	It("detects an ACL that is not yet sampled but should be", func() {
		Expect(aclSamplingUpToDate(acl(nil), []string{"c1"}, nil)).To(BeFalse())
	})

	It("ignores collector ordering, since Sample.Collectors is a set", func() {
		Expect(aclSamplingUpToDate(acl(&sampleUUID), []string{"c2", "c1"}, samples("c1", "c2"))).To(BeTrue())
	})

	It("detects a changed collector set", func() {
		Expect(aclSamplingUpToDate(acl(&sampleUUID), []string{"c1", "c3"}, samples("c1", "c2"))).To(BeFalse())
	})

	It("detects a dangling Sample reference", func() {
		Expect(aclSamplingUpToDate(acl(&sampleUUID), []string{"c1"}, nil)).To(BeFalse())
	})

	It("detects a Sample whose metadata no longer matches the ACL", func() {
		stale := samples("c1")
		stale[sampleUUID].Metadata = 1234
		Expect(aclSamplingUpToDate(acl(&sampleUUID), []string{"c1"}, stale)).To(BeFalse())
	})

	It("detects SampleNew and SampleEst pointing at different Samples", func() {
		other := "other-uuid"
		mismatched := acl(&sampleUUID)
		mismatched.SampleEst = &other
		Expect(aclSamplingUpToDate(mismatched, []string{"c1"}, samples("c1"))).To(BeFalse())
	})
})
