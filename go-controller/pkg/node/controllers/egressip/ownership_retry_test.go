// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package egressip

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/onsi/gomega"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/util/workqueue"

	eipv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1"
	trafficv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/iprulemanager"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/egressip"
)

func TestSelectiveWithdrawalOutlivesOrdinaryRetryLimit(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, owners, classes := setupSelectiveHostOwners(t)
	c, g := f.controller, gomega.NewWithT(t)
	c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	c.eIPQueue.ShutDown()
	limiter := workqueue.NewTypedItemExponentialFailureRateLimiter[string](0, 0)
	c.eIPQueue = workqueue.NewTypedRateLimitingQueue(limiter)
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		ctx := context.Background()
		g.Expect(c.syncEIP(ctx, "one")).To(gomega.Succeed(), "install the original selective steering")
		peer := classes["two"].DeepCopy()
		peer.Spec.Matches = classes["one"].Spec.Matches
		g.Expect(f.classes.Informer().GetStore().Update(peer)).To(gomega.Succeed(), "configure a peer that needs the installed match")
		g.Expect(f.eips.Informer().GetStore().Delete(owners["one"])).To(gomega.Succeed(), "remove the original owner from the informer")
		g.Expect(c.syncEIP(ctx, "two")).To(gomega.MatchError(gomega.ContainSubstring("overlapping IP rule")), "wait for the retired owner's steering")
		rules := &failingOwnedRules{Interface: c.ruleManager, failDelete: true}
		c.ruleManager = rules
		for range maxRetries {
			limiter.When("one")
		}
		c.eIPQueue.Add("one")
		wg := &sync.WaitGroup{}
		g.Expect(c.processNextEIPWorkItem(wg)).To(gomega.BeTrue(), "attempt withdrawal after ordinary retries are exhausted")
		g.Expect(c.eIPQueue.NumRequeues("one")).To(gomega.Equal(maxRetries+1), "keep the retired owner in the retry path")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.100"), "preserve SNAT while its rule is installed")
		rules.failDelete = false
		g.Expect(c.processNextEIPWorkItem(wg)).To(gomega.BeTrue(), "retry the withdrawal once the kernel recovers")
		g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.100"), "withdraw SNAT before releasing the claim")
		g.Expect(c.eIPQueue.Len()).To(gomega.Equal(1), "wake the waiting peer after cleanup")
		g.Expect(c.processNextEIPWorkItem(wg)).To(gomega.BeTrue(), "apply the woken peer")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"), "activate the peer only after releasing the blocker")
		return nil
	})).To(gomega.Succeed(), "retry selective withdrawal in the host network namespace")
}

func TestSelectiveHostPlanRetriesWhenOwnerSnapshotChanges(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, owners, classes := setupSelectiveHostOwners(t)
	c, g := f.controller, gomega.NewWithT(t)
	updated := owners["one"].DeepCopy()
	updated.Spec.TrafficSelector = owners["two"].Spec.TrafficSelector
	updated.Status.Items[0].EgressIP = "5.5.5.103"
	g.Expect(f.eips.Informer().GetStore().Update(updated)).To(gomega.Succeed(), "publish a new selector and address after the original read")
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		_, err := c.getConfigAndUpdateRefs(owners["one"], false)
		g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("changed before resolving its host traffic")), "reject the mixed snapshot")
		desired, err := c.getConfigAndUpdateRefs(updated, false)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "plan from the current snapshot on retry")
		g.Expect(desired).NotTo(gomega.BeNil(), "resolve the current owner")
		g.Expect(desired.eIPConfig.addr.IP.String()).To(gomega.Equal("5.5.5.103"), "use the current address")
		pod := ktypes.NamespacedName{Namespace: "work", Name: "pod"}
		entries := desired.namespacesWithPodIPConfigs["work"][pod]
		g.Expect(entries).NotTo(gomega.BeNil(), "resolve the current pod's steering")
		g.Expect(entries.elems).To(gomega.ConsistOf(gomega.WithTransform(func(entry *podIPConfig) netip.Prefix {
			return entry.trafficMatch.CIDR
		}, gomega.Equal(netip.MustParsePrefix(classes["two"].Spec.Matches[0].DestinationCIDR)))), "pair the address with the current destination")
		return nil
	})).To(gomega.Succeed(), "validate the selective plan in the host network namespace")
}

func TestHostSelectivePeerWaitsForRuleWithdrawal(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, _, classes := setupSelectiveHostOwners(t)
	g := gomega.NewWithT(t)
	c := f.controller
	c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	updateCIDR := func(name, cidr string) {
		class := classes[name].DeepCopy()
		class.Spec.Matches[0].DestinationCIDR = cidr
		g.Expect(f.classes.Informer().GetStore().Update(class)).To(gomega.Succeed(), "cache the new destination for %s", name)
	}
	err := assertInNetNS(netns, func(g gomega.Gomega) error {
		updateCIDR("two", "203.0.113.128/25")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "install the wide match")
		g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.Succeed(), "process the initially rejected peer")
		updateCIDR("one", "203.0.113.0/25")
		g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.MatchError(gomega.ContainSubstring("overlapping IP rule")), "block the peer while the wide rule remains installed")
		g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.101"), "do not publish overlapping peer SNAT")

		g.Expect(c.ruleWaiters).To(gomega.HaveLen(1), "record the live waiter's dependency")
		for rule := range c.ruleWaiters {
			g.Expect(c.addOwnedIPRule("deleted-waiter", rule)).To(gomega.MatchError(gomega.ContainSubstring("overlapping IP rule")))
		}
		g.Expect(c.syncEIP(context.Background(), "deleted-waiter")).To(gomega.Succeed(), "process a deleted waiter without a cache entry")
		rules := &failingOwnedRules{Interface: c.ruleManager, failDelete: true}
		c.ruleManager = rules
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.MatchError(gomega.ContainSubstring("failed to delete IP rule")), "leave the old steering installed after a failed withdrawal")
		g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.MatchError(gomega.ContainSubstring("overlapping IP rule")), "keep the peer blocked after failed withdrawal")
		g.Expect(c.eIPQueue.Len()).To(gomega.BeZero(), "wait until the blocker has been removed before waking the peer")
		rules.failDelete = false
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "replace the wide match with the narrower rule")
		g.Expect(c.eIPQueue.Len()).To(gomega.Equal(1), "requeue the peer after withdrawing its blocker")
		owner, _ := c.eIPQueue.Get()
		defer c.eIPQueue.Done(owner)
		g.Expect(owner).To(gomega.Equal("two"), "retry the previously blocked owner")
		g.Expect(c.syncEIP(context.Background(), owner)).To(gomega.Succeed(), "install the disjoint peer match")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"), "publish the peer's SNAT once the rules are disjoint")
		return nil
	})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "reconcile a host traffic handoff in the test network namespace")
}

func TestSelectiveRollbackKeepsClaimsUntilSNATWithdrawal(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, _, _ := setupSelectiveHostOwners(t)
	g := gomega.NewWithT(t)
	c := f.controller
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "install selective steering and SNAT")
		applied, found := c.cache.Load("one")
		g.Expect(found).To(gomega.BeTrue(), "load the applied state for owner one")
		rules := c.ruleOwners["one"].UnsortedList()
		g.Expect(rules).To(gomega.HaveLen(1), "find owner one's steering rule")
		c.snatRules["invalid"] = []string{"jump missing-chain"}
		g.Expect(c.rollbackSelectiveIPRules(context.Background(), "one", applied, rules)).To(gomega.MatchError(gomega.ContainSubstring("missing-chain")))
		g.Expect(applied.rollbackRules).To(gomega.Equal(rules), "retry the SNAT withdrawal before removing steering")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.100"), "the failed transaction keeps installed SNAT")
		installed, err := netlink.RuleListFiltered(netlink.FAMILY_V4, &netlink.Rule{Priority: ruleTrafficPriority}, netlink.RT_FILTER_PRIORITY)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "list installed rules after failed withdrawal")
		g.Expect(installed).To(gomega.HaveLen(1))
		g.Expect(iprulemanager.IPRuleFromNetlinkRule(&installed[0])).To(gomega.Equal(rules[0]), "keep the exact kernel steering rule until SNAT is withdrawn")
		g.Expect(c.addOwnedIPRule("two", rules[0])).To(gomega.MatchError(gomega.ContainSubstring("overlapping IP rule")))
		delete(c.snatRules, "invalid")
		g.Expect(c.rollbackSelectiveIPRules(context.Background(), "one", applied, applied.rollbackRules)).To(gomega.Succeed())
		g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.100"))
		g.Expect(c.addOwnedIPRule("two", rules[0])).To(gomega.Succeed(), "the peer can claim the rule once SNAT is withdrawn")
		return nil
	})).To(gomega.Succeed(), "retry rollback in the test network namespace")
}

func TestSharedHostResourceRetries(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f := newOwnershipTestFixture(t)
	g := gomega.NewWithT(t)
	c := f.controller
	initial := nodeConfig{linkConfigs: []linkConfig{{linkName: "dummy1", address: []address{{cidr: "5.5.5.10/24"}}}}}
	netns, cleanup, err := setupFakeTestNode(initial)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "set up the fake node network namespace")
	t.Cleanup(func() { g.Expect(cleanup()).To(gomega.Succeed(), "clean up the fake node network namespace") })
	err = assertInNetNS(netns, func(g gomega.Gomega) error {
		rule := iprulemanager.IPRule{Priority: rulePriority, Table: 1007, Family: netlink.FAMILY_V4, Src: netip.MustParsePrefix("10.128.0.2/32")}
		invalid := rule
		invalid.Family = unix.AF_UNIX
		invalid.Src = netip.Prefix{}
		g.Expect(c.addOwnedIPRule("one", invalid)).NotTo(gomega.Succeed(), "reject an invalid rule without recording ownership")
		g.Expect(c.ruleOwners["one"].Has(invalid)).To(gomega.BeFalse(), "do not retain a claim for the rejected IP rule")
		g.Expect(c.addOwnedIPRule("one", rule)).To(gomega.Succeed(), "claim the shared IP rule")
		g.Expect(c.addOwnedIPRule("one", rule)).To(gomega.Succeed(), "claim the shared IP rule")
		g.Expect(c.addOwnedIPRule("two", rule)).To(gomega.Succeed(), "claim the shared IP rule")
		g.Expect(c.deleteOwnedIPRule("one", rule)).To(gomega.Succeed(), "release the owner IP rule claim")
		g.Expect(c.pruneOwnedResources("two", nil)).To(gomega.Succeed(), "prune obsolete owner resource claims")
		g.Expect(c.ruleOwners).To(gomega.BeEmpty())
		actualRules, err := netlink.RuleList(netlink.FAMILY_V4)
		if err != nil {
			return err
		}
		for _, actual := range actualRules {
			g.Expect(iprulemanager.IPRuleFromNetlinkRule(&actual)).NotTo(gomega.Equal(rule))
		}
		link, err := netlink.LinkByName("dummy1")
		if err != nil {
			return err
		}
		_, prefix, err := net.ParseCIDR("203.0.113.0/24")
		if err != nil {
			return err
		}
		g.Expect(netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Dst: prefix})).To(gomega.Succeed(), "advertise a route in addition to the default")
		uplink, err := generateRoutesForLink(link, false, nil)
		if err != nil {
			return err
		}
		defaultIndex := slices.IndexFunc(uplink, func(route netlink.Route) bool { return route.Dst == nil || route.Dst.String() == "0.0.0.0/0" })
		prefixIndex := slices.IndexFunc(uplink, func(route netlink.Route) bool { return route.Dst != nil && route.Dst.String() == prefix.String() })
		g.Expect(defaultIndex).To(gomega.BeNumerically(">=", 0), "find the uplink default route")
		g.Expect(prefixIndex).To(gomega.BeNumerically(">=", 0), "find the advertised route")
		route, otherRoute := uplink[defaultIndex], uplink[prefixIndex]
		original := util.GetNetLinkOps()
		defer util.SetNetLinkOpMockInst(original)
		routes := &failingOwnedRoutes{NetLinkOps: original, failAdd: true}
		util.SetNetLinkOpMockInst(routes)
		g.Expect(c.addOwnedRoute("one", route)).To(gomega.MatchError(gomega.ContainSubstring("injected route add failure")))
		g.Expect(c.routeOwners["one"]).To(gomega.BeEmpty())
		g.Expect(c.addOwnedRoute("one", route)).To(gomega.Succeed(), "claim the shared route")
		g.Expect(c.addOwnedRoute("one", route)).To(gomega.Succeed(), "claim the shared route")
		routes.failDelete = &route
		g.Expect(c.deleteOwnedRoute("one", route)).To(gomega.MatchError(gomega.ContainSubstring("injected route delete failure")))
		g.Expect(c.routeOwners["one"]).To(gomega.HaveLen(1))
		g.Expect(c.addOwnedRoute("two", route)).To(gomega.Succeed(), "claim the shared route")
		g.Expect(c.deleteOwnedRoute("one", route)).To(gomega.Succeed(), "release the owner route claim")
		g.Expect(c.pruneOwnedResources("two", nil)).To(gomega.Succeed(), "prune obsolete owner resource claims")
		g.Expect(c.routeOwners).To(gomega.BeEmpty())
		actualRoutes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: route.Table}, netlink.RT_FILTER_TABLE)
		if err != nil {
			return err
		}
		g.Expect(actualRoutes).To(gomega.BeEmpty())
		g.Expect(c.addOwnedIPRule("one", rule)).To(gomega.Succeed(), "claim the shared IP rule")
		g.Expect(c.addOwnedRoute("one", route)).To(gomega.Succeed(), "claim the shared route")
		g.Expect(c.addOwnedRoute("one", otherRoute)).To(gomega.Succeed(), "claim the shared route")
		routes.failDelete = &route
		pruneErr := c.pruneOwnedResources("one", nil)
		g.Expect(pruneErr).To(gomega.MatchError(gomega.ContainSubstring("injected route delete failure")))
		g.Expect(c.ruleOwners).To(gomega.BeEmpty())
		g.Expect(c.routeOwners["one"]).To(gomega.Equal([]netlink.Route{route}))
		actualRoutes, err = netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: route.Table}, netlink.RT_FILTER_TABLE)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read routes after the partial prune")
		g.Expect(actualRoutes).To(gomega.HaveLen(1), "retain only the default route whose deletion failed")
		g.Expect(sameRouteDestination(actualRoutes[0], route)).To(gomega.BeTrue(), "the unrelated prefix was removed")
		actualRules, err = netlink.RuleListFiltered(netlink.FAMILY_V4, &netlink.Rule{Priority: rule.Priority}, netlink.RT_FILTER_PRIORITY)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read steering rules after the partial prune")
		g.Expect(actualRules).To(gomega.BeEmpty(), "withdraw the rule despite the route deletion failure")
		g.Expect(c.pruneOwnedResources("one", nil)).To(gomega.Succeed(), "prune obsolete owner resource claims")
		g.Expect(c.ruleOwners).To(gomega.BeEmpty())
		g.Expect(c.routeOwners).To(gomega.BeEmpty())
		actualRoutes, err = netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: route.Table}, netlink.RT_FILTER_TABLE)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read routes after retrying the prune")
		g.Expect(actualRoutes).To(gomega.BeEmpty(), "remove the default route on retry")
		return nil
	})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "exercise shared resource failures and retries")
}

type failFirstStaleRuleDelete struct {
	iprulemanager.FakeControllerWithError
	deleted []iprulemanager.IPRule
}

func (m *failFirstStaleRuleDelete) Delete(rule iprulemanager.IPRule) error {
	m.deleted = append(m.deleted, rule)
	if len(m.deleted) == 1 {
		return errors.New("injected stale rule deletion failure")
	}
	return nil
}

func TestStartupAttemptsIndependentStaleRuleDeletes(t *testing.T) {
	g := gomega.NewWithT(t)
	manager := &failFirstStaleRuleDelete{}
	controller := &Controller{ruleManager: manager}
	first := iprulemanager.IPRule{Priority: ruleTrafficPriority, Table: 1001}
	second := iprulemanager.IPRule{Priority: ruleTrafficPriority, Table: 1002}
	rules := map[string]iprulemanager.IPRule{first.String(): first, second.String(): second}
	g.Expect(controller.removeStaleIPRules(sets.KeySet(rules), rules)).To(
		gomega.MatchError(gomega.ContainSubstring("injected stale rule deletion failure")))
	g.Expect(manager.deleted).To(gomega.ConsistOf(first, second), "try every stale rule despite the first failure")
}

func TestSelectiveSNATRecoversFromRejectedTransaction(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, _, selective, _ := setupSelectiveSNATOwners(t)
	g := gomega.NewWithT(t)
	c := f.controller
	ctx := context.Background()
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		checkFallback := func() {
			rules, err := netlink.RuleListFiltered(netlink.FAMILY_V4, &netlink.Rule{Priority: ruleTrafficPriority}, netlink.RT_FILTER_PRIORITY)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "list selective rules after transaction failure")
			g.Expect(rules).To(gomega.BeEmpty(), "remove selective steering")
			rules, err = netlink.RuleListFiltered(netlink.FAMILY_V4, &netlink.Rule{Priority: rulePriority}, netlink.RT_FILTER_PRIORITY)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "list catch-all rules after transaction failure")
			g.Expect(rules).To(gomega.HaveLen(1), "retain catch-all steering")
			g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("5.5.5.100"), "preserve the catch-all map")
			g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.101"))
		}
		desired, err := c.getConfigAndUpdateRefs(selective, false)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "build selective configuration for the rejected transaction")
		// Make only the new contribution invalid so rollback can publish the old chain.
		key := ktypes.NamespacedName{Namespace: "work", Name: "pod"}
		desired.namespacesWithPodIPConfigs[key.Namespace][key].elems[0].snatValue = "jump missing-chain"
		applied := newState()
		c.cache.Store(selective.Name, applied)
		g.Expect(c.updateEIP(ctx, selective.Name, applied, desired)).To(gomega.MatchError(gomega.ContainSubstring("missing-chain")))
		g.Expect(c.snatDirty).To(gomega.BeFalse(), "rollback republished the previous contribution")
		checkFallback()
		g.Expect(c.syncEIP(ctx, selective.Name)).To(gomega.Succeed(), "activate on retry")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"))

		g.Expect(f.eips.Informer().GetStore().Delete(selective)).To(gomega.Succeed())
		c.snatRules["invalid"] = []string{"jump missing-chain"}
		g.Expect(c.updateEIP(ctx, selective.Name, applied, nil)).To(gomega.MatchError(errSelectiveCleanup))
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"), "a failed transaction retains the previous chain")
		g.Expect(c.ruleOwners[selective.Name]).NotTo(gomega.BeEmpty(), "block overlapping owners until publication succeeds")
		delete(c.snatRules, "invalid")
		g.Expect(c.syncEIP(ctx, selective.Name)).To(gomega.Succeed(), "finish withdrawal on retry")
		checkFallback()
		g.Expect(c.ruleOwners).NotTo(gomega.HaveKey(selective.Name))
		return nil
	})).To(gomega.Succeed(), "recover from one rejected activation and withdrawal")
}

func TestSelectiveSNATPublishesAppliedState(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, catchAll, selective, class := setupSelectiveSNATOwners(t)
	g := gomega.NewWithT(t)
	c := f.controller
	rules := &failingOwnedRules{Interface: c.ruleManager}
	c.ruleManager = rules
	err := assertInNetNS(netns, func(g gomega.Gomega) error {
		link, err := netlink.LinkByName("dummy1")
		if err != nil {
			return err
		}
		rules.failAdd = true
		g.Expect(c.syncEIP(context.Background(), selective.Name)).To(gomega.MatchError(gomega.ContainSubstring("injected rule add failure")))
		g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.101"), "a retry entry must not activate selective SNAT")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("5.5.5.100"), "preserve catch-all SNAT")
		addresses, err := netlink.AddrList(link, netlink.FAMILY_V4)
		if err != nil {
			return err
		}
		for _, addr := range addresses {
			g.Expect(addr.IP.String()).NotTo(gomega.Equal("5.5.5.101"))
		}
		rules.failAdd = false
		// Failure after rule installation must not publish until address and routes also succeed.
		failAnnotation := true
		f.client.PrependReactor("patch", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
			if failAnnotation {
				failAnnotation = false
				return true, nil, errors.New("injected annotation failure")
			}
			return false, nil, nil
		})
		g.Expect(c.syncEIP(context.Background(), selective.Name)).To(gomega.MatchError(gomega.ContainSubstring("injected annotation failure")))
		g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.101"))
		originalOps := util.GetNetLinkOps()
		addressesRejected := &failingEgressAddress{NetLinkOps: originalOps, ip: "5.5.5.101"}
		util.SetNetLinkOpMockInst(addressesRejected)
		defer util.SetNetLinkOpMockInst(originalOps)
		g.Expect(c.syncEIP(context.Background(), selective.Name)).To(gomega.MatchError(gomega.ContainSubstring("injected address failure")))
		g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.101"))
		attempted, _ := c.cache.Load(selective.Name)
		g.Expect(attempted.eIPConfig.addr).NotTo(gomega.BeNil(), "track failed address attempts for teardown")
		g.Expect(attempted.eIPConfig.addr.IP.String()).To(gomega.Equal("5.5.5.101"), "remember failed link-manager registration for teardown")
		// A failed peer stays registered on the link while a different selective owner succeeds.
		healthy := selective.DeepCopy()
		healthy.Name = "healthy"
		healthy.Spec.TrafficSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"class": "healthy"}}
		healthy.Status.Items[0].EgressIP = "5.5.5.102"
		healthyClass := class.DeepCopy()
		healthyClass.Name = "healthy"
		healthyClass.Labels = map[string]string{"class": "healthy"}
		healthyClass.Spec.Matches[0].DestinationCIDR = "203.0.114.0/24"
		g.Expect(f.eips.Informer().GetStore().Add(healthy)).To(gomega.Succeed())
		g.Expect(f.classes.Informer().GetStore().Add(healthyClass)).To(gomega.Succeed())
		g.Expect(c.syncEIP(context.Background(), healthy.Name)).To(gomega.Succeed(), "a rejected peer address must not block healthy selective SNAT")
		g.Expect(c.syncEIP(context.Background(), catchAll.Name)).To(gomega.Succeed(), "keep the installed catch-all healthy on the same interface")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.102"))
		g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.101"))
		g.Expect(f.eips.Informer().GetStore().Delete(healthy)).To(gomega.Succeed())
		g.Expect(c.syncEIP(context.Background(), healthy.Name)).To(gomega.Succeed(), "clean up the healthy peer independently")
		g.Expect(f.eips.Informer().GetStore().Delete(selective)).To(gomega.Succeed())
		g.Expect(c.syncEIP(context.Background(), selective.Name)).To(gomega.Succeed(), "delete before retrying the rejected address")
		_, cachedAttempt := c.cache.Load(selective.Name)
		g.Expect(cachedAttempt).To(gomega.BeFalse())
		addresses, err = netlink.AddrList(link, netlink.FAMILY_V4)
		if err != nil {
			return err
		}
		for _, address := range addresses {
			g.Expect(address.IP.String()).NotTo(gomega.Equal("5.5.5.101"))
		}
		currentNode, err := f.client.CoreV1().Nodes().Get(context.Background(), node1Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		annotated, err := util.ParseNodeSecondaryHostEgressIPsAnnotation(currentNode)
		if err != nil {
			return err
		}
		g.Expect(annotated.Has("5.5.5.101")).To(gomega.BeFalse(), "remove the failed attempt's annotation")
		util.SetNetLinkOpMockInst(originalOps)
		g.Expect(f.eips.Informer().GetStore().Add(selective)).To(gomega.Succeed())
		g.Expect(c.syncEIP(context.Background(), selective.Name)).To(gomega.Succeed(), "retry the complete selective configuration")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"))
		g.Expect(f.eips.Informer().GetStore().Delete(selective)).To(gomega.Succeed())
		rules.failDelete = true
		g.Expect(c.syncEIP(context.Background(), selective.Name)).To(gomega.MatchError(gomega.ContainSubstring("failed to delete IP rule")))
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"), "retain selective SNAT while kernel steering is installed")
		// OwnPriority runs the same reconciliation as the manager's periodic pass.
		g.Expect(rules.OwnPriority(ruleTrafficPriority)).To(gomega.Succeed(), "reconcile the rule manager without independently deleting the live rule")
		active, err := netlink.RuleListFiltered(netlink.FAMILY_V4, &netlink.Rule{Priority: ruleTrafficPriority}, netlink.RT_FILTER_PRIORITY)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read selective rules after rule-manager reconciliation")
		g.Expect(active).To(gomega.HaveLen(1), "retain the selective rule until the owner retries")
		rules.failDelete = false
		g.Expect(c.syncEIP(context.Background(), selective.Name)).To(gomega.Succeed(), "retry selective teardown")
		g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.101"))
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("5.5.5.100"))
		return nil
	})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "run selective rule teardown in the test network namespace")
}

func TestSelectiveSNATStartupAdoptsOnlyAppliedState(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, _, selective, _ := setupSelectiveSNATOwners(t)
	g := gomega.NewWithT(t)
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		// Desired configuration alone must not activate SNAT during startup repair.
		restarted := f.newController(t, g)
		g.Expect(restarted.repairNode(context.Background())).To(gomega.Succeed(), "repair before the selective rule has been installed")
		g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.101"))
		g.Expect(restarted.syncEIP(context.Background(), selective.Name)).To(gomega.Succeed())
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"))
		// Repair can retain confirmed state, including deletion retry before the first event.
		currentNode, err := f.client.CoreV1().Nodes().Get(context.Background(), node1Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		g.Expect(f.core.Nodes().Informer().GetStore().Update(currentNode)).To(gomega.Succeed())
		retained := f.newController(t, g)
		g.Expect(retained.repairNode(context.Background())).To(gomega.Succeed())
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"), "retain confirmed startup state")
		retainedRules := &failingOwnedRules{Interface: retained.ruleManager, failDelete: true}
		retained.ruleManager = retainedRules
		g.Expect(f.eips.Informer().GetStore().Delete(selective)).To(gomega.Succeed(), "delete the owner retained at startup")
		g.Expect(retained.syncEIP(context.Background(), selective.Name)).To(gomega.MatchError(gomega.ContainSubstring("failed to delete IP rule")), "report the failed deletion of retained steering")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"), "keep the repaired path usable after the failed deletion")
		retainedRules.failDelete = false
		g.Expect(retained.syncEIP(context.Background(), selective.Name)).To(gomega.Succeed(), "complete teardown of the repaired owner")
		g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.101"), "remove the repaired SNAT after deleting its steering")
		return nil
	})).To(gomega.Succeed(), "repair and retire selective state in the host namespace")
}

func TestStartupContinuesIndependentAddressCleanup(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f := newOwnershipTestFixtureForFamily(t, true)
	c, g := f.controller, gomega.NewWithT(t)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node1Name}}
	_, err := f.client.CoreV1().Nodes().Create(t.Context(), node, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the node whose address annotations will be repaired")
	g.Expect(f.core.Nodes().Informer().GetStore().Add(node)).To(gomega.Succeed(), "cache the node")
	c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	netns := newSelectiveHostNamespace(t, nodeConfig{linkConfigs: []linkConfig{
		{linkName: "dummy1", address: []address{{cidr: "fd00:1::1/64"}}},
		{linkName: "dummy2", address: []address{{cidr: "fd00:2::1/64"}}},
	}})
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		addresses := map[addrLink]netlink.Addr{}
		for name, ip := range map[string]string{"dummy1": "fd00:1::10", "dummy2": "fd00:2::10"} {
			link, err := netlink.LinkByName(name)
			if err != nil {
				return err
			}
			addr := egressip.GetNetlinkAddress(net.ParseIP(ip), link.Attrs().Index)
			g.Expect(c.linkManager.EnsureAddress(*addr)).To(gomega.Succeed(), "install the retired IPv6 address on %s", name)
			g.Expect(c.addIPToAnnotation(t.Context(), ip)).To(gomega.Succeed(), "record the retired address")
			addresses[addrLink{addr.IPNet.String(), addr.LinkIndex}] = *addr
		}
		ops := util.GetNetLinkOps()
		failed := &failedAddressCleanup{NetLinkOps: ops, nft: f.nft}
		util.SetNetLinkOpMockInst(failed)
		defer util.SetNetLinkOpMockInst(ops)
		stale := sets.KeySet(addresses)
		g.Expect(c.removeStaleAddresses(t.Context(), stale, addresses, nil)).To(
			gomega.MatchError(gomega.ContainSubstring("injected address cleanup failure")), "report one failure")
		annotated, err := c.getAnnotation()
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read the remaining cleanup record")
		g.Expect(annotated.UnsortedList()).To(gomega.ConsistOf(failed.ip), "retain the annotation only for the failed deletion")
		for _, addr := range addresses {
			link, err := netlink.LinkByIndex(addr.LinkIndex)
			if err != nil {
				return err
			}
			present, err := util.LinkAddrExist(link, addr.IPNet)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "read the retired address")
			g.Expect(present).To(gomega.Equal(addr.IP.String() == failed.ip), "remove the address on the independent link")
		}
		return nil
	})).To(gomega.Succeed(), "verify independent startup address cleanup")
}

func TestHostCleanupFailureReleasesRouteClaims(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	for _, failure := range []string{"address", "annotation"} {
		t.Run(failure, func(t *testing.T) {
			checkHostCleanupFailure(t, failure)
		})
	}
}

func checkHostCleanupFailure(t *testing.T, failure string) {
	t.Helper()
	f, netns, owners, _ := setupSelectiveHostOwners(t)
	c, g := f.controller, gomega.NewWithT(t)
	c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		for _, name := range []string{"one", "two"} {
			g.Expect(c.syncEIP(t.Context(), name)).To(gomega.Succeed(), "install shared routes for %s", name)
		}
		routes := slices.Clone(c.routeOwners["two"])
		g.Expect(routes).NotTo(gomega.BeEmpty())
		applied, found := c.cache.Load("one")
		g.Expect(found).To(gomega.BeTrue())
		addr := applied.eIPConfig.addr
		link, err := netlink.LinkByIndex(addr.LinkIndex)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "find the uplink for the retiring address")
		g.Expect(f.eips.Informer().GetStore().Delete(owners["one"])).To(gomega.Succeed())
		if failure == "address" {
			ops := util.GetNetLinkOps()
			util.SetNetLinkOpMockInst(&failedAddressCleanup{NetLinkOps: ops, nft: f.nft, ip: addr.IP.String()})
			err := c.syncEIP(t.Context(), "one")
			util.SetNetLinkOpMockInst(ops)
			g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("injected address cleanup failure")))
		} else {
			fail := true
			f.client.PrependReactor("patch", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
				if fail {
					return true, nil, errors.New("injected annotation removal failure")
				}
				return false, nil, nil
			})
			g.Expect(c.syncEIP(t.Context(), "one")).To(gomega.MatchError(gomega.ContainSubstring("injected annotation removal failure")))
			fail = false
		}
		present, err := util.LinkAddrExist(link, addr.IPNet)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "check the address after the first cleanup attempt")
		g.Expect(present).To(gomega.Equal(failure == "address"), "only a failed address deletion leaves the IP installed")
		annotated, err := c.getAnnotation()
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read the annotation after the first cleanup attempt")
		g.Expect(annotated.Has(addr.IP.String())).To(gomega.BeTrue(), "retain the cleanup record for retry")
		g.Expect(c.routeOwners["one"]).To(gomega.BeEmpty(), "release claims while cleanup awaits retry")
		g.Expect(c.routeOwners["two"]).To(gomega.ConsistOf(routes), "keep the peer's claims")
		installed, err := readHostRouteIndex(routes[0])
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read shared routes after the first owner withdraws")
		for _, route := range routes {
			g.Expect(installed.matches(route)).To(gomega.BeTrue(), "keep shared route %s", route.String())
		}
		g.Expect(f.eips.Informer().GetStore().Delete(owners["two"])).To(gomega.Succeed())
		g.Expect(c.syncEIP(t.Context(), "two")).To(gomega.Succeed(), "withdraw the last user before the cleanup retry")
		installed, err = readHostRouteIndex(routes[0])
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read routes after the last owner withdraws")
		g.Expect(installed).To(gomega.BeEmpty(), "no stale claims pin the unused routes")
		g.Expect(c.syncEIP(t.Context(), "one")).To(gomega.Succeed(), "retry cleanup")
		present, err = util.LinkAddrExist(link, addr.IPNet)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "check the retired address after retry")
		g.Expect(present).To(gomega.BeFalse(), "remove the retired address on retry")
		annotated, err = c.getAnnotation()
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read the EgressIP annotation after retry")
		g.Expect(annotated).To(gomega.BeEmpty())
		return nil
	})).To(gomega.Succeed())
}

func TestHostCleanupContinuesAfterIndependentRouteFailure(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f := newOwnershipTestFixture(t)
	c, g := f.controller, gomega.NewWithT(t)
	netns := newSelectiveHostNamespace(t, selectiveHostNodeConfig())
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		link, err := netlink.LinkByName("dummy1")
		if err != nil {
			return err
		}
		applied := newState()
		for _, prefix := range []string{"203.0.113.0/24", "192.0.2.0/24"} {
			_, dst, err := net.ParseCIDR(prefix)
			if err != nil {
				return err
			}
			route := netlink.Route{LinkIndex: link.Attrs().Index, Table: util.CalculateRouteTableID(link.Attrs().Index), Dst: dst}
			g.Expect(c.routeManager.Add(route)).To(gomega.Succeed(), "install the owner's copied prefix %s", prefix)
			c.recordOwnedRoute("owner", route)
			applied.eIPConfig.routes = append(applied.eIPConfig.routes, route)
		}
		failed := applied.eIPConfig.routes[0]
		ops := util.GetNetLinkOps()
		util.SetNetLinkOpMockInst(&failingOwnedRoutes{NetLinkOps: ops, failDelete: &failed})
		defer util.SetNetLinkOpMockInst(ops)
		g.Expect(c.deleteObsoleteHostConfig(t.Context(), "owner", applied, nil)).To(
			gomega.MatchError(gomega.ContainSubstring("injected route delete failure")), "report the first prefix's failure")
		g.Expect(applied.eIPConfig.routes).To(gomega.ConsistOf(failed), "retain only the route that still needs withdrawal")
		g.Expect(c.routeOwners["owner"]).To(gomega.ConsistOf(failed), "release the other prefix's claim")
		g.Expect(c.deleteObsoleteHostConfig(t.Context(), "owner", applied, nil)).To(gomega.Succeed(), "retry the remaining prefix")
		g.Expect(applied.eIPConfig.routes).To(gomega.BeEmpty(), "finish stale route cleanup")
		return nil
	})).To(gomega.Succeed(), "withdraw independent copied routes in the kernel")
}

func TestSelectiveActivationRestoresMissingCopiedRoute(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, catchAll, selective, _ := setupSelectiveSNATOwners(t)
	c := f.controller
	g := gomega.NewWithT(t)
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		link, err := netlink.LinkByName("dummy1")
		if err != nil {
			return err
		}
		_, prefix, err := net.ParseCIDR("203.0.113.0/24")
		if err != nil {
			return err
		}
		route := netlink.Route{LinkIndex: link.Attrs().Index, Dst: prefix, Gw: net.ParseIP("5.5.5.253")}
		g.Expect(netlink.RouteAdd(&route)).To(gomega.Succeed(), "advertise a specific route alongside the default")
		g.Expect(c.syncEIP(context.Background(), catchAll.Name)).To(gomega.Succeed(), "copy the route for the catch-all")
		route.Table = util.CalculateRouteTableID(link.Attrs().Index)
		g.Expect(netlink.RouteDel(&route)).To(gomega.Succeed(), "remove the copy without updating the route manager's store")

		ops := util.GetNetLinkOps()
		util.SetNetLinkOpMockInst(&failingOwnedRoutes{NetLinkOps: ops, failAdd: true})
		defer util.SetNetLinkOpMockInst(ops)
		g.Expect(c.syncEIP(context.Background(), selective.Name)).To(gomega.MatchError(
			gomega.ContainSubstring("injected route add failure")), "detect a missing route even when it is tracked")
		g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.101"), "wait for the copied route before publishing selective SNAT")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("5.5.5.100"), "preserve the live catch-all")
		g.Expect(c.syncEIP(context.Background(), selective.Name)).To(gomega.Succeed(), "restore the missing route before activation")
		installed, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &route, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_DST)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read the restored copy")
		g.Expect(installed).To(gomega.ConsistOf(gomega.HaveField("Gw", route.Gw.To4())), "restore the specific next hop")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"), "publish selective SNAT once the route is present")
		return nil
	})).To(gomega.Succeed(), "activate a selective owner with a real policy routing table")
}

func TestSelectiveActivationFailurePreservesFallback(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f := newOwnershipTestFixture(t)
	g := gomega.NewWithT(t)
	c := f.controller
	c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	initial := nodeConfig{linkConfigs: []linkConfig{
		{linkName: "dummy1", address: []address{{cidr: "5.5.5.10/24"}}},
		{linkName: "dummy2", address: []address{{cidr: "6.6.6.10/24"}}},
		{linkName: "pod-in", address: []address{{cidr: "10.128.0.1/24"}}},
	}}
	netns, cleanup, err := setupFakeTestNode(initial)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the two-interface node")
	t.Cleanup(func() { g.Expect(cleanup()).To(gomega.Succeed(), "remove the test namespace") })
	node := getNodeObj(initial, false)
	g.Expect(f.core.Nodes().Informer().GetStore().Add(&node)).To(gomega.Succeed(), "cache the node")
	_, err = f.client.CoreV1().Nodes().Create(context.Background(), &node, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the node")
	g.Expect(f.core.Namespaces().Informer().GetStore().Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "work"}})).To(gomega.Succeed(), "cache the workload namespace")
	for i, name := range []string{"main", "peer"} {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "work", Labels: map[string]string{"app": name}}, Spec: corev1.PodSpec{NodeName: node1Name}, Status: corev1.PodStatus{PodIP: fmt.Sprintf("10.128.0.%d", 2+i), PodIPs: []corev1.PodIP{{IP: fmt.Sprintf("10.128.0.%d", 2+i)}}}}
		g.Expect(f.core.Pods().Informer().GetStore().Add(pod)).To(gomega.Succeed(), "cache pod %s", name)
	}
	for _, owner := range []struct{ name, ip, pod, cidr string }{
		{"fallback", "5.5.5.100", "main", ""},
		{"peer", "6.6.6.101", "peer", "203.0.114.0/24"},
		{"selective", "6.6.6.102", "main", "203.0.113.0/24"},
	} {
		eip := &eipv1.EgressIP{ObjectMeta: metav1.ObjectMeta{Name: owner.name}, Spec: eipv1.EgressIPSpec{PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": owner.pod}}}, Status: eipv1.EgressIPStatus{Items: []eipv1.EgressIPStatusItem{{Node: node1Name, EgressIP: owner.ip}}}}
		if owner.cidr != "" {
			eip.Spec.TrafficSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"class": owner.name}}
			class := &trafficv1.TrafficClass{ObjectMeta: metav1.ObjectMeta{Name: owner.name, Labels: map[string]string{"class": owner.name}}, Spec: trafficv1.TrafficClassSpec{Matches: []trafficv1.TrafficMatch{{DestinationCIDR: owner.cidr}}}}
			g.Expect(f.classes.Informer().GetStore().Add(class)).To(gomega.Succeed(), "cache class %s", owner.name)
		}
		g.Expect(f.eips.Informer().GetStore().Add(eip)).To(gomega.Succeed(), "cache owner %s", owner.name)
	}
	var fallbackLink, selectiveLink int
	err = netns.Do(func(ns.NetNS) error {
		if err := util.SetSysctlNet("ipv4/ip_forward", "1"); err != nil {
			return err
		}
		for i, name := range []string{"dummy1", "dummy2"} {
			link, err := netlink.LinkByName(name)
			if err != nil {
				return err
			}
			if i == 0 {
				fallbackLink = link.Attrs().Index
			} else {
				selectiveLink = link.Attrs().Index
			}
			gateway := []string{"5.5.5.254", "6.6.6.254"}[i]
			if err := netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Gw: net.ParseIP(gateway), Priority: i * 100}); err != nil {
				return err
			}
		}
		return nil
	})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "configure both external routes")
	syncOwner := func(name string) error {
		return netns.Do(func(ns.NetNS) error { return c.syncEIP(context.Background(), name) })
	}
	routeLink := func(source, destination string) (int, error) {
		var index int
		err := netns.Do(func(ns.NetNS) error {
			routes, err := netlink.RouteGetWithOptions(net.ParseIP(destination), &netlink.RouteGetOptions{SrcAddr: net.ParseIP(source), Iif: "pod-in"})
			if err != nil {
				return err
			}
			if len(routes) != 1 {
				return fmt.Errorf("route lookup returned %d routes", len(routes))
			}
			index = routes[0].LinkIndex
			return nil
		})
		return index, err
	}
	g.Expect(syncOwner("fallback")).To(gomega.Succeed(), "install the catch-all on the first interface")
	g.Expect(syncOwner("peer")).To(gomega.Succeed(), "populate the second interface's routing table with an independent owner")
	failAnnotation := true
	f.client.PrependReactor("patch", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
		if failAnnotation {
			return true, nil, errors.New("injected activation failure")
		}
		return false, nil, nil
	})
	blockedRules := &failingOwnedRules{Interface: c.ruleManager, failDelete: true}
	c.ruleManager = blockedRules
	g.Expect(syncOwner("selective")).To(gomega.MatchError(gomega.And(
		gomega.ContainSubstring("injected activation failure"),
		gomega.ContainSubstring("operation not permitted"),
	)), "report both the activation and kernel rollback failures")
	g.Expect(c.ruleOwners["selective"]).To(gomega.HaveLen(1), "retain the claim until rollback succeeds")
	failAnnotation = false
	g.Expect(syncOwner("selective")).To(gomega.MatchError(gomega.ContainSubstring("operation not permitted")), "complete rollback before retrying activation")
	g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 6.6.6.102"), "do not activate before rollback completes")
	checkCatchAllRule := func() {
		t.Helper()
		g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
			rules, err := netlink.RuleListFiltered(netlink.FAMILY_V4, &netlink.Rule{Priority: rulePriority}, netlink.RT_FILTER_PRIORITY)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "read catch-all policy routing rules")
			g.Expect(rules).To(gomega.ContainElement(gomega.WithTransform(
				func(rule netlink.Rule) iprulemanager.IPRule { return iprulemanager.IPRuleFromNetlinkRule(&rule) },
				gomega.Equal(generateIPRule(net.ParseIP("10.128.0.2"), false, fallbackLink)),
			)), "retain the catch-all rule independently of the main-table default")
			return nil
		})).To(gomega.Succeed(), "check the installed catch-all policy rule")
	}
	// The failed deletion can leave matching traffic on the second uplink.
	// Unmatched traffic must still have a working catch-all during rollback.
	checkCatchAllRule()
	unmatchedLink, err := routeLink("10.128.0.2", "198.51.100.1")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "look up unrelated traffic during blocked rollback")
	g.Expect(unmatchedLink).To(gomega.Equal(fallbackLink), "keep unrelated traffic on the catch-all")
	blockedRules.failDelete = false
	failAnnotation = true
	for range 2 {
		g.Expect(syncOwner("selective")).To(gomega.MatchError(gomega.ContainSubstring("injected activation failure")), "report the failed activation")
		index, err := routeLink("10.128.0.2", "203.0.113.1")
		g.Expect(err).NotTo(gomega.HaveOccurred(), "look up the workload route after failed activation")
		g.Expect(index).To(gomega.Equal(fallbackLink), "restore matching traffic to the catch-all after rule deletion resumes")
		checkCatchAllRule()

		g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 6.6.6.102"), "do not publish failed selective SNAT")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 6.6.6.101"), "preserve the peer on the populated interface")
	}
	failAnnotation = false
	g.Expect(syncOwner("selective")).To(gomega.Succeed(), "activate the selective owner after recovery")
	index, err := routeLink("10.128.0.2", "203.0.113.1")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "look up the recovered selective route")
	g.Expect(index).To(gomega.Equal(selectiveLink), "steer to the prepared selective interface after activation")
	g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 6.6.6.102"), "publish recovered selective SNAT")

	// Restart with routes and steering intact, but without this owner's egress address.
	err = netns.Do(func(ns.NetNS) error {
		link, err := netlink.LinkByName("dummy2")
		if err != nil {
			return err
		}
		return netlink.AddrDel(link, egressip.GetNetlinkAddress(net.ParseIP("6.6.6.102"), link.Attrs().Index))
	})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "remove only the selective owner's address before restart")
	c = f.newController(t, g)
	c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	g.Expect(netns.Do(func(ns.NetNS) error { return c.repairNode(context.Background()) })).To(gomega.Succeed(), "repair installed rules before any worker can reinstall them")
	index, err = routeLink("10.128.0.2", "203.0.113.1")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "look up traffic after missing-address startup repair")
	g.Expect(index).To(gomega.Equal(fallbackLink), "do not adopt steering whose selective SNAT cannot be retained")
	checkCatchAllRule()
	g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 6.6.6.102"), "omit SNAT for the missing address")
	g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 6.6.6.101"), "retain the ready peer's SNAT")
	originalOps := util.GetNetLinkOps()
	util.SetNetLinkOpMockInst(&failingEgressAddress{NetLinkOps: originalOps, ip: "6.6.6.102"})
	t.Cleanup(func() { util.SetNetLinkOpMockInst(originalOps) })
	g.Expect(syncOwner("selective")).To(gomega.MatchError(gomega.ContainSubstring("injected address failure")), "report persistent address rejection after startup")
	g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 6.6.6.102"), "keep SNAT inactive while address installation is rejected")
	index, err = routeLink("10.128.0.2", "203.0.113.1")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "look up traffic while address installation is rejected")
	g.Expect(index).To(gomega.Equal(fallbackLink), "keep fallback active during failed reinstallation")
	index, err = routeLink("10.128.0.3", "203.0.114.1")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "look up the healthy peer's traffic")
	g.Expect(index).To(gomega.Equal(selectiveLink), "preserve the ready peer's steering")
	util.SetNetLinkOpMockInst(originalOps)
	g.Expect(syncOwner("selective")).To(gomega.Succeed(), "reinstall steering after the address recovers")
	index, err = routeLink("10.128.0.2", "203.0.113.1")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "look up the recovered owner after restart")
	g.Expect(index).To(gomega.Equal(selectiveLink), "activate recovered selective steering")
	g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 6.6.6.102"), "publish selective SNAT before starting teardown")

	selected, err := f.eips.Lister().Get("selective")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "read the recovered owner before deletion")
	g.Expect(f.eips.Informer().GetStore().Delete(selected)).To(gomega.Succeed(), "retire the selective owner")
	rules := &failingOwnedRules{Interface: c.ruleManager, failDelete: true}
	c.ruleManager = rules
	g.Expect(syncOwner("selective")).To(gomega.MatchError(gomega.ContainSubstring("failed to delete IP rule")), "report failed steering removal")
	index, err = routeLink("10.128.0.2", "203.0.113.1")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "look up the retained path after the failed delete")
	g.Expect(index).To(gomega.Equal(selectiveLink), "the failed deletion leaves selective steering installed")
	g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 6.6.6.102"), "keep selective SNAT usable until its steering is removed")
	rules.failDelete = false
	g.Expect(syncOwner("selective")).To(gomega.Succeed(), "complete teardown on owner retry")
	index, err = routeLink("10.128.0.2", "203.0.113.1")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "look up the fallback after successful teardown")
	g.Expect(index).To(gomega.Equal(fallbackLink), "use the catch-all after withdrawal")
	checkCatchAllRule()
	g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 6.6.6.102"), "withdraw retired selective SNAT")
	elements, err := f.nft.ListElements(t.Context(), "map", types.EgressIPNFTablesMapV4)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "read catch-all SNAT after selective teardown")
	g.Expect(elements).To(gomega.ContainElement(gomega.And(
		gomega.HaveField("Key", gomega.Equal([]string{"10.128.0.2", "dummy1"})),
		gomega.HaveField("Value", gomega.Equal([]string{"5.5.5.100"})),
	)), "preserve catch-all translation after withdrawing the selective owner")
}
