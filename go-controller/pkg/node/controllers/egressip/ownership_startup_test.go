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
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/onsi/gomega"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/knftables"

	ovnconfig "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	eipv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1"
	egressiplisters "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1/apis/listers/egressip/v1"
	trafficv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/iprulemanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/routemanager"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/egressip"
)

func TestHostOwnerChangesAfterRepair(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, owners, classes := setupSelectiveHostOwners(t)
	g := gomega.NewWithT(t)
	c := f.controller
	c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	err := netns.Do(func(ns.NetNS) error {
		for _, name := range []string{"one", "two"} {
			if err := c.syncEIP(context.Background(), name); err != nil {
				return err
			}
		}
		return nil
	})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "install both owners before restarting")
	// Startup claims must survive one owner being deleted before its first worker pass.
	err = assertInNetNS(netns, func(g gomega.Gomega) error {
		c = f.newController(t, g)
		if err := c.ruleManager.OwnPriorityWithProtocol(rulePriority, types.OVNKProtocol); err != nil {
			return err
		}
		if err := c.repairNode(context.Background()); err != nil {
			return err
		}
		if err := f.eips.Informer().GetStore().Delete(owners["one"]); err != nil {
			return err
		}
		if err := c.syncEIP(context.Background(), "one"); err != nil {
			return err
		}
		addresses, err := netlink.AddrList(nil, netlink.FAMILY_V4)
		if err != nil {
			return err
		}
		var ips []string
		for _, address := range addresses {
			ips = append(ips, address.IP.String())
		}
		g.Expect(ips).To(gomega.ContainElement("5.5.5.101"), "preserve the peer address after startup repair")
		g.Expect(ips).NotTo(gomega.ContainElement("5.5.5.100"), "remove the deleted owner's repaired address")
		node, err := f.client.CoreV1().Nodes().Get(context.Background(), node1Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		annotated, err := util.ParseNodeSecondaryHostEgressIPsAnnotation(node)
		if err != nil {
			return err
		}
		g.Expect(annotated.UnsortedList()).To(gomega.ConsistOf("5.5.5.101"), "remove only the deleted owner's annotation")
		return nil
	})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "remove the retired owner resources after startup repair")
	g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.100"))
	g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"), "startup must preserve the healthy peer")
	g.Expect(c.ruleOwners).NotTo(gomega.HaveKey("one"), "release the retired owner's IP rule claim")
	g.Expect(c.routeOwners).NotTo(gomega.HaveKey("one"), "release the retired owner's route claim")
	// The first reconcile after a post-repair edit must remove the adopted rule.
	classes["two"] = classes["two"].DeepCopy()
	classes["two"].Spec.Matches[0].DestinationCIDR = "203.0.115.0/24"
	g.Expect(f.classes.Informer().GetStore().Update(classes["two"])).To(gomega.Succeed(), "update the cached TrafficClass")
	err = netns.Do(func(ns.NetNS) error {
		if err := c.syncEIP(context.Background(), "two"); err != nil {
			return err
		}
		rules, err := netlink.RuleList(netlink.FAMILY_V4)
		if err != nil {
			return err
		}
		var destinations []string
		for _, rule := range rules {
			if rule.Priority == ruleTrafficPriority {
				destinations = append(destinations, rule.Dst.String())
			}
		}
		if len(destinations) != 1 || destinations[0] != "203.0.115.0/24" {
			return fmt.Errorf("stale repaired rules survived: %v", destinations)
		}
		return nil
	})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "prune repaired rules after an offline class edit")
	dump := f.nft.Dump()
	g.Expect(dump).To(gomega.ContainSubstring("ip daddr 203.0.115.0/24 snat ip to 5.5.5.101"), "publish the peer's new destination")
	g.Expect(dump).NotTo(gomega.ContainSubstring("ip daddr 203.0.114.0/24 snat ip to 5.5.5.101"), "remove the peer's old destination")
}

func TestMigrateCatchAllRuleBeforeSweepingLegacyPriority(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, catchAll, _, _ := setupSelectiveSNATOwners(t)
	g := gomega.NewWithT(t)
	ovnconfig.OVNKubernetesFeature.EnableTrafficClass = false
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		readRules := func(priority int) []netlink.Rule {
			rules, err := netlink.RuleListFiltered(netlink.FAMILY_V4, &netlink.Rule{Priority: priority}, netlink.RT_FILTER_PRIORITY)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "read rules at priority %d", priority)
			return rules
		}
		modern := readRules(rulePriority)
		g.Expect(modern).To(gomega.HaveLen(1), "read the live catch-all rule")
		g.Expect(modern[0].Protocol).To(gomega.Equal(uint8(types.OVNKProtocol)))
		legacy := modern[0]
		legacy.Priority = ruleTrafficPriority
		legacy.Protocol = 0
		g.Expect(netlink.RuleAdd(&legacy)).To(gomega.Succeed(), "simulate the old controller's catch-all priority")
		g.Expect(netlink.RuleDel(&modern[0])).To(gomega.Succeed(), "leave only the legacy rule installed")
		// The old controller never reserved 6001. An administrator may already use it.
		foreign := modern[0]
		foreign.Protocol = unix.RTPROT_STATIC
		foreign.Table++
		g.Expect(netlink.RuleAdd(&foreign)).To(gomega.Succeed(), "install an unrelated rule at the new priority")

		restarted := f.newController(t, g)
		g.Expect(restarted.ruleManager.Add(iprulemanager.IPRuleFromNetlinkRule(&modern[0]))).To(gomega.Succeed(), "record a replacement from a previous attempt")
		g.Expect(netlink.RuleDel(&modern[0])).To(gomega.Succeed(), "lose the kernel replacement while its manager entry remains")
		rules := &failingOwnedRules{Interface: restarted.ruleManager, failAdd: true}
		restarted.ruleManager = rules
		ctx := context.Background()
		g.Expect(restarted.repairNode(ctx)).To(gomega.MatchError(gomega.ContainSubstring("injected rule add failure")), "fail before sweeping the old rule")
		g.Expect(readRules(ruleTrafficPriority)).To(gomega.ConsistOf(legacy), "retain the old steering when the replacement fails")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring(catchAll.Status.Items[0].EgressIP), "preserve the live catch-all SNAT")
		rules.failAdd = false
		g.Expect(restarted.repairNode(ctx)).To(gomega.Succeed(), "migrate without waiting for an EgressIP worker")
		g.Expect(readRules(rulePriority)).To(gomega.ConsistOf(modern[0], foreign), "preserve the migrated catch-all and unrelated rule")
		g.Expect(readRules(ruleTrafficPriority)).To(gomega.BeEmpty(), "sweep the retired legacy rule")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring(catchAll.Status.Items[0].EgressIP), "preserve catch-all SNAT through migration")
		stale := foreign
		stale.Protocol = types.OVNKProtocol
		g.Expect(netlink.RuleAdd(&stale)).To(gomega.Succeed(), "add a stale OVN rule matching the administrator's rule")
		g.Expect(rules.OwnPriority(ruleTrafficPriority)).To(gomega.Succeed(), "trigger the manager's periodic reconciliation")
		g.Expect(readRules(rulePriority)).To(gomega.ConsistOf(modern[0], foreign), "remove only the stale OVN rule")
		g.Expect(f.eips.Informer().GetStore().Delete(catchAll)).To(gomega.Succeed())
		g.Expect(restarted.syncEIP(ctx, catchAll.Name)).To(gomega.Succeed(), "retire the migrated owner")
		g.Expect(readRules(rulePriority)).To(gomega.ConsistOf(foreign), "leave the administrator's rule intact")
		return nil
	})).To(gomega.Succeed(), "migrate real host routing rules with TrafficClass disabled")
}

func TestDeleteCatchAllBeforeFirstReconcileAfterRepair(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, owners, _ := setupSelectiveHostOwners(t)
	g := gomega.NewWithT(t)
	catchAll := owners["one"].DeepCopy()
	catchAll.Spec.TrafficSelector = nil
	g.Expect(f.eips.Informer().GetStore().Update(catchAll)).To(gomega.Succeed(), "cache the catch-all owner")
	c := f.controller
	c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		g.Expect(c.syncEIP(context.Background(), catchAll.Name)).To(gomega.Succeed(), "install the original catch-all")
		g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.Succeed(), "install the selective peer")
		restarted := f.newController(t, g)
		g.Expect(restarted.repairNode(context.Background())).To(gomega.Succeed(), "repair the installed SNAT state")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring(catchAll.Status.Items[0].EgressIP), "confirm repair retained catch-all SNAT")
		g.Expect(f.eips.Informer().GetStore().Delete(catchAll)).To(gomega.Succeed(), "delete the catch-all before its first worker event")
		g.Expect(restarted.syncEIP(context.Background(), catchAll.Name)).To(gomega.Succeed(), "remove the retired owner's startup state")
		g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring(catchAll.Status.Items[0].EgressIP), "remove the repaired catch-all SNAT element")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"), "preserve the selective peer's SNAT")
		return nil
	})).To(gomega.Succeed(), "delete repaired state in the host network namespace")
}

type failingEgressAddress struct {
	util.NetLinkOps
	ip string
}

func (m *failingEgressAddress) AddrAdd(link netlink.Link, address *netlink.Addr) error {
	if address.IP.String() == m.ip {
		return errors.New("injected address failure")
	}
	return m.NetLinkOps.AddrAdd(link, address)
}

type orderedEIPLister struct {
	egressiplisters.EgressIPLister
	owners []*eipv1.EgressIP
}

func (l orderedEIPLister) List(labels.Selector) ([]*eipv1.EgressIP, error) {
	return l.owners, nil
}

func TestRoutesCoverDestination(t *testing.T) {
	for _, tc := range []struct {
		name   string
		dst    string
		routes []*netlink.Route
		want   bool
	}{
		{
			name: "IPv6 through the last address",
			dst:  "::/0",
			routes: []*netlink.Route{
				{Dst: ovntest.MustParseIPNet("8000::/1")},
				{Dst: ovntest.MustParseIPNet("::/1")},
				{Dst: ovntest.MustParseIPNet("2001:db8::/32")},
			},
			want: true,
		},
		{
			name: "nested prefixes leave a gap",
			dst:  "2001:db8::/64",
			routes: []*netlink.Route{
				{Dst: ovntest.MustParseIPNet("2001:db8::/65")},
				{Dst: ovntest.MustParseIPNet("2001:db8::/66")},
				{Dst: ovntest.MustParseIPNet("2001:db8:0:0:c000::/66")},
			},
		},
		{
			name: "TOS specific route cannot complete coverage",
			dst:  "203.0.113.0/24",
			routes: []*netlink.Route{
				{Dst: ovntest.MustParseIPNet("203.0.113.0/25")},
				{Dst: ovntest.MustParseIPNet("203.0.113.128/25"), Tos: 0x10},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := routesCoverDestination(tc.routes, netip.MustParsePrefix(tc.dst)); got != tc.want {
				t.Fatalf("coverage of %s = %t, want %t", tc.dst, got, tc.want)
			}
		})
	}
}

func TestSelectiveStartupSharedRouteRecovery(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	for _, tc := range []struct {
		name     string
		prefixes []string
		reverse  bool
		gap      bool
	}{
		{name: "uncovered owner first", prefixes: []string{"203.0.114.0/24"}},
		{name: "covered owner first", prefixes: []string{"203.0.114.0/24"}, reverse: true},
		{name: "two routes cover the second owner", prefixes: []string{"203.0.114.128/25", "203.0.114.0/25"}},
		{name: "gap between routes", prefixes: []string{"203.0.114.0/25", "203.0.114.192/26"}, gap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, netns, owners, _ := setupSelectiveHostOwners(t)
			c := f.controller
			c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
			restarted := f.newController(t, gomega.NewWithT(t))
			order := []*eipv1.EgressIP{owners["one"], owners["two"]}
			if tc.reverse {
				slices.Reverse(order)
			}
			restarted.eIPLister = orderedEIPLister{restarted.eIPLister, order}
			err := assertInNetNS(netns, func(g gomega.Gomega) error {
				link, err := netlink.LinkByName("dummy1")
				g.Expect(err).NotTo(gomega.HaveOccurred(), "find the shared uplink")
				gateway := net.ParseIP("5.5.5.254")
				for _, cidr := range tc.prefixes {
					route := netlink.Route{LinkIndex: link.Attrs().Index, Dst: ovntest.MustParseIPNet(cidr), Gw: gateway}
					g.Expect(netlink.RouteAdd(&route)).To(gomega.Succeed(), "add uplink route %s", cidr)
				}
				for _, owner := range order {
					g.Expect(c.syncEIP(t.Context(), owner.Name)).To(gomega.Succeed(), "install owner %s", owner.Name)
				}
				table := util.CalculateRouteTableID(link.Attrs().Index)
				sharedDefault := netlink.Route{LinkIndex: link.Attrs().Index, Table: table, Dst: defaultV4AnyCIDR, Gw: gateway}
				g.Expect(netlink.RouteDel(&sharedDefault)).To(gomega.Succeed(), "leave only the more specific routes")
				if tc.gap {
					g.Expect(restarted.repairNode(t.Context())).To(gomega.Succeed(), "repair without full coverage")
					rules, err := netlink.RuleListFiltered(netlink.FAMILY_V4, &netlink.Rule{Priority: ruleTrafficPriority}, netlink.RT_FILTER_PRIORITY)
					g.Expect(err).NotTo(gomega.HaveOccurred(), "read selective rules after repair")
					g.Expect(rules).To(gomega.BeEmpty(), "withdraw steering for both uncovered owners")
					for _, owner := range order {
						g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to "+owner.Status.Items[0].EgressIP), "withdraw SNAT for %s", owner.Name)
					}
					return nil
				}
				g.Expect(ovntest.WithoutIPRuleChanges(func() error {
					return restarted.repairNode(t.Context())
				})).To(gomega.Succeed(), "restore the shared default before sweeping either owner's rule")
				installed, err := readHostRouteIndex(sharedDefault)
				g.Expect(err).NotTo(gomega.HaveOccurred(), "read the repaired uplink table")
				g.Expect(installed.matches(sharedDefault)).To(gomega.BeTrue(), "restore the shared route before replay")
				for _, owner := range order {
					g.Expect(restarted.ruleOwners[owner.Name]).To(gomega.HaveLen(1), "retain steering for %s", owner.Name)
					g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to "+owner.Status.Items[0].EgressIP), "retain SNAT for %s", owner.Name)
				}
				return nil
			})
			gomega.NewWithT(t).Expect(err).NotTo(gomega.HaveOccurred(), "repair shared routing in the host network namespace")
		})
	}
}

func TestSelectiveStartupPreservesHealthyPeers(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	for _, tc := range []struct {
		name                 string
		ipv6, missingDefault bool
		tos                  int
	}{
		{name: "IPv4"},
		{name: "IPv4 TOS default", tos: 0x10},
		{name: "IPv4 missing copied default", missingDefault: true},
		{name: "IPv6", ipv6: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testSelectiveStartupPreservesHealthyPeers(t, tc.ipv6, tc.tos, tc.missingDefault)
		})
	}
}

func testSelectiveStartupPreservesHealthyPeers(t *testing.T, ipv6 bool, tos int, missingDefault bool) {
	t.Helper()
	f := newOwnershipTestFixtureForFamily(t, ipv6)
	g := gomega.NewWithT(t)
	family := netlink.FAMILY_V4
	linkCIDR, gateway, podIP := "5.5.5.10/24", "5.5.5.254", "10.128.0.2"
	egressAddresses := []string{"5.5.5.100", "5.5.5.101"}
	destinations := []string{"203.0.113.0/24", "203.0.114.0/24"}
	if ipv6 {
		family = netlink.FAMILY_V6
		linkCIDR, gateway, podIP = "2001:db8:1::10/64", "2001:db8:1::fe", "fd00:10:244::2"
		egressAddresses = []string{"2001:db8:1::100", "2001:db8:1::101"}
		destinations = []string{"2001:db8:100::/64", "2001:db8:101::/64"}
	}
	initial := nodeConfig{linkConfigs: []linkConfig{{linkName: "dummy1", address: []address{{cidr: linkCIDR}}}}}
	netns, cleanup, err := setupFakeTestNode(initial)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the test uplink and network namespace")
	t.Cleanup(func() { g.Expect(cleanup()).To(gomega.Succeed()) })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	node := getNodeObj(initial, false)
	_, err = f.client.CoreV1().Nodes().Create(ctx, &node, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the node hosting both EgressIPs")
	g.Expect(f.core.Nodes().Informer().GetStore().Add(&node)).To(gomega.Succeed())
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "work"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: namespace.Name}, Spec: corev1.PodSpec{NodeName: node1Name}, Status: corev1.PodStatus{PodIP: podIP, PodIPs: []corev1.PodIP{{IP: podIP}}}}
	_, err = f.client.CoreV1().Namespaces().Create(ctx, namespace, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the selected workload namespace")
	_, err = f.client.CoreV1().Pods(namespace.Name).Create(ctx, pod, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the pod selected by both EgressIPs")
	g.Expect(f.core.Namespaces().Informer().GetStore().Add(namespace)).To(gomega.Succeed())
	g.Expect(f.core.Pods().Informer().GetStore().Add(pod)).To(gomega.Succeed())
	owners := []string{"one", "two"}
	for i, name := range owners {
		owner := &eipv1.EgressIP{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: eipv1.EgressIPSpec{TrafficSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"class": name}}}, Status: eipv1.EgressIPStatus{Items: []eipv1.EgressIPStatusItem{{Node: node1Name, EgressIP: egressAddresses[i]}}}}
		class := &trafficv1.TrafficClass{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"class": name}}, Spec: trafficv1.TrafficClassSpec{Matches: []trafficv1.TrafficMatch{{DestinationCIDR: destinations[i]}}}}
		_, err = f.eipClient.K8sV1().EgressIPs().Create(ctx, owner, metav1.CreateOptions{})
		g.Expect(err).NotTo(gomega.HaveOccurred(), "create selective owner %s", name)
		_, err = f.trafficClient.K8sV1().TrafficClasses().Create(ctx, class, metav1.CreateOptions{})
		g.Expect(err).NotTo(gomega.HaveOccurred(), "create the TrafficClass for owner %s", name)
		g.Expect(f.eips.Informer().GetStore().Add(owner)).To(gomega.Succeed())
		g.Expect(f.classes.Informer().GetStore().Add(class)).To(gomega.Succeed())
	}
	f.controller.kube = &nodeAnnotationInformer{Interface: f.controller.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	var before []iprulemanager.IPRule
	err = netns.Do(func(ns.NetNS) error {
		link, err := netlink.LinkByName("dummy1")
		if err != nil {
			return err
		}
		if err := netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Gw: net.ParseIP(gateway), Tos: tos}); err != nil {
			return err
		}
		if missingDefault {
			for _, destination := range destinations {
				_, prefix, err := net.ParseCIDR(destination)
				if err != nil {
					return err
				}
				if err := netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Dst: prefix, Gw: net.ParseIP(gateway)}); err != nil {
					return err
				}
			}
		}
		for _, owner := range owners {
			if err := f.controller.syncEIP(context.Background(), owner); err != nil {
				return err
			}
		}
		rules, err := netlink.RuleListFiltered(family, &netlink.Rule{Priority: ruleTrafficPriority}, netlink.RT_FILTER_PRIORITY)
		if err != nil {
			return err
		}
		for _, rule := range rules {
			before = append(before, iprulemanager.IPRuleFromNetlinkRule(&rule))
		}
		return nil
	})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "program and read both selective rules before startup")
	g.Expect(before).To(gomega.HaveLen(2))
	informers := map[string]cache.SharedIndexInformer{
		"Node": f.core.Nodes().Informer(), "Namespace": f.core.Namespaces().Informer(), "Pod": f.core.Pods().Informer(),
		"EgressIP": f.eips.Informer(), "TrafficClass": f.classes.Informer(),
	}
	informerCtx, stopInformers := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	defer func() { stopInformers(); workers.Wait() }()
	var synced []cache.InformerSynced
	for _, informer := range informers {
		workers.Add(1)
		go func() { defer workers.Done(); informer.Run(informerCtx.Done()) }()
		synced = append(synced, informer.HasSynced)
	}
	if !cache.WaitForCacheSync(ctx.Done(), synced...) {
		var pending []string
		for name, informer := range informers {
			if !informer.HasSynced() {
				pending = append(pending, name)
			}
		}
		slices.Sort(pending)
		t.Fatalf("startup informer caches failed to sync: %v", pending)
	}
	restarted := f.newController(t, g)
	err = assertInNetNS(netns, func(g gomega.Gomega) error {
		link, err := netlink.LinkByName("dummy1")
		if err != nil {
			return err
		}
		tryStartup := func(startupCtx context.Context, controller *Controller) error {
			// Keep workers out so they cannot hide a delete/reinstall cycle.
			startupCtx, stopStartup := context.WithCancel(startupCtx)
			var startupWorkers sync.WaitGroup
			err := controller.Run(startupCtx.Done(), &startupWorkers, 0)
			stopStartup()
			startupWorkers.Wait()
			return err
		}
		failedStartup := f.newController(t, g)
		guard := &knftables.Chain{Name: types.EgressIPNFTablesSecondaryInterfaceChainName}
		tx := f.nft.NewTransaction()
		tx.Flush(guard)
		tx.Delete(guard)
		g.Expect(f.nft.Run(ctx, tx)).To(gomega.Succeed(), "simulate missing leak protection at startup")
		ops := util.GetNetLinkOps()
		failureCtx, cancelFailure := context.WithCancel(ctx)
		defer cancelFailure()
		var guardRules []*knftables.Rule
		var guardErr error
		util.SetNetLinkOpMockInst(&failingOwnedRoutes{NetLinkOps: ops, onListFailure: func() {
			guardRules, guardErr = f.nft.ListRules(ctx, guard.Name)
			cancelFailure()
		}})
		startupErr := tryStartup(failureCtx, failedStartup)
		util.SetNetLinkOpMockInst(ops)
		g.Expect(startupErr).To(gomega.MatchError(gomega.ContainSubstring("injected route inventory failure")))
		g.Expect(guardErr).NotTo(gomega.HaveOccurred(), "read leak protection when route inventory starts")
		sourceMatch := "ip saddr 10.128.0.0/14"
		if ipv6 {
			sourceMatch = "ip6 saddr fd00:10:244::/48"
		}
		g.Expect(guardRules).To(gomega.ConsistOf(gomega.HaveField("Rule", gomega.And(
			gomega.ContainSubstring("meta mark "+types.EgressIPSecondaryInterfaceMark),
			gomega.ContainSubstring(sourceMatch),
			gomega.ContainSubstring(" drop comment "),
		))), "drop marked pod traffic even when route inventory fails")
		for _, address := range egressAddresses {
			g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("to "+address), "preserve existing selective SNAT through startup failure")
		}
		oldDefault := netlink.Route{LinkIndex: link.Attrs().Index, Gw: net.ParseIP(gateway), Tos: tos}
		if missingDefault {
			copiedDefault := oldDefault
			copiedDefault.Table = util.CalculateRouteTableID(link.Attrs().Index)
			copiedDefault.Dst = defaultV4AnyCIDR
			g.Expect(netlink.RouteDel(&copiedDefault)).To(gomega.Succeed(), "withdraw only the copied default while both prefixes remain")
		}
		newDefault := oldDefault
		newDefault.Priority = 200
		g.Expect(netlink.RouteDel(&oldDefault)).To(gomega.Succeed(), "withdraw the old uplink metric")
		g.Expect(netlink.RouteAdd(&newDefault)).To(gomega.Succeed(), "advertise the new metric before restart")
		failedAdd := &failingOwnedRoutes{NetLinkOps: ops, failAdd: true}
		util.SetNetLinkOpMockInst(failedAdd)
		retryCtx, cancelRetry := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancelRetry()
		startupErr = ovntest.WithoutIPRuleChanges(func() error {
			return tryStartup(retryCtx, restarted)
		})
		util.SetNetLinkOpMockInst(ops)
		g.Expect(startupErr).NotTo(gomega.HaveOccurred(), "complete startup without replacing healthy rules after a one-shot route failure")
		g.Expect(failedAdd.failAdd).To(gomega.BeFalse(), "exercise the route replacement failure")
		rules, err := netlink.RuleListFiltered(family, &netlink.Rule{Priority: ruleTrafficPriority}, netlink.RT_FILTER_PRIORITY)
		if err != nil {
			return err
		}
		var after []iprulemanager.IPRule
		for _, rule := range rules {
			after = append(after, iprulemanager.IPRuleFromNetlinkRule(&rule))
		}
		g.Expect(after).To(gomega.ConsistOf(before), "retain both healthy owners before any worker can reinstall them")
		if missingDefault {
			restored := newDefault
			restored.Table = util.CalculateRouteTableID(link.Attrs().Index)
			restored.Dst = defaultV4AnyCIDR
			installed, err := readHostRouteIndex(restored)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "read the copied routes immediately after repair")
			g.Expect(installed.matches(restored)).To(gomega.BeTrue(), "restore the copied default without replacing steering")
		}
		for _, owner := range owners {
			applied, found := restarted.cache.Load(owner)
			g.Expect(found).To(gomega.BeTrue(), "retain the startup cache for owner %s", owner)
			entries := applied.namespacesWithPodIPConfigs["work"][ktypes.NamespacedName{Namespace: "work", Name: "pod"}].elems
			g.Expect(entries).To(gomega.HaveLen(1), "retain one pod config for owner %s", owner)
			g.Expect(entries[0].snatReady).To(gomega.BeTrue(), "retain ready SNAT for owner %s", owner)
			g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("to "+entries[0].snatValue), "retain the SNAT rule for owner %s", owner)
		}
		// Keep SNAT while the retired rule is installed. Once the rule is gone,
		// withdraw SNAT before attempting address cleanup.
		g.Expect(f.eipClient.K8sV1().EgressIPs().Delete(ctx, owners[0], metav1.DeleteOptions{})).To(gomega.Succeed())
		g.Eventually(func() ([]*eipv1.EgressIP, error) { return f.eips.Lister().List(labels.Everything()) }, "5s").Should(gomega.HaveLen(1))
		manager := restarted.ruleManager
		restarted.ruleManager = &failingOwnedRules{Interface: manager, failDelete: true}
		g.Expect(restarted.repairNode(context.Background())).To(gomega.MatchError(gomega.ContainSubstring("remove stale managed selective EgressIP rules")))
		rules, err = netlink.RuleListFiltered(family, &netlink.Rule{Priority: ruleTrafficPriority}, netlink.RT_FILTER_PRIORITY)
		if err != nil {
			return err
		}
		g.Expect(rules).To(gomega.HaveLen(2), "keep installed steering when the kernel refuses deletion")
		for _, address := range egressAddresses {
			g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("to "+address), "keep SNAT while steering to %s is still installed", address)
		}
		restarted.ruleManager = manager
		original := util.GetNetLinkOps()
		rejected := &failedAddressCleanup{NetLinkOps: original, nft: f.nft, ip: egressAddresses[0]}
		util.SetNetLinkOpMockInst(rejected)
		defer util.SetNetLinkOpMockInst(original)
		g.Expect(restarted.repairNode(context.Background())).To(gomega.MatchError(gomega.ContainSubstring("injected address cleanup failure")))
		g.Expect(rejected.snatWasActive).To(gomega.BeFalse(), "withdraw SNAT before attempting address teardown")
		g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("to " + egressAddresses[0]))
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("to "+egressAddresses[1]), "preserve the healthy peer through cleanup failure")
		rules, err = netlink.RuleListFiltered(family, &netlink.Rule{Priority: ruleTrafficPriority}, netlink.RT_FILTER_PRIORITY)
		if err != nil {
			return err
		}
		g.Expect(rules).To(gomega.HaveLen(1), "sweep the retired rule even when address cleanup fails")
		g.Expect(rules[0].Dst.String()).To(gomega.Equal(destinations[1]), "retain the healthy peer's rule")
		util.SetNetLinkOpMockInst(original)
		g.Expect(restarted.repairNode(context.Background())).To(gomega.Succeed(), "retry the retired owner's address cleanup")
		exists, err := util.LinkAddrExist(link, egressip.GetNetlinkAddress(net.ParseIP(egressAddresses[0]), link.Attrs().Index).IPNet)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read the retired address from the kernel")
		g.Expect(exists).To(gomega.BeFalse(), "remove the retired address on retry")
		return nil
	})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "repair selective state after restart")
}

func TestStartupWithdrawsTOSSpecificRoute(t *testing.T) {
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
		wildcard := netlink.Route{LinkIndex: link.Attrs().Index, Table: util.CalculateRouteTableID(link.Attrs().Index),
			Dst: defaultV4AnyCIDR, Gw: net.ParseIP("5.5.5.254"), Priority: 100}
		tagged := wildcard
		tagged.Tos = 0x10
		tagged.Gw = net.ParseIP("5.5.5.253")
		for _, route := range []netlink.Route{wildcard, tagged} {
			g.Expect(c.routeManager.Add(route)).To(gomega.Succeed(), "track independent wildcard and TOS routes")
		}
		readRoutes := func() []netlink.Route {
			routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: wildcard.Table}, netlink.RT_FILTER_TABLE)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "read the policy table")
			return routes
		}
		g.Expect(readRoutes()).To(gomega.HaveLen(2), "install both TOS variants at the same metric")
		g.Expect(c.removeStaleIPRoutes(readRoutes(), []netlink.Route{wildcard})).To(gomega.Succeed(), "sweep only the withdrawn TOS route")
		g.Expect(readRoutes()).To(gomega.ConsistOf(gomega.WithTransform(func(installed netlink.Route) bool {
			return routemanager.Matches(wildcard, installed)
		}, gomega.BeTrue())), "keep the existing wildcard route and next hop")
		return nil
	})).To(gomega.Succeed(), "verify kernel route identity across TOS variants")
}

func TestStartupRouteMetricReplacement(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f := newOwnershipTestFixture(t)
	g := gomega.NewWithT(t)
	netns, cleanup, err := setupFakeTestNode(nodeConfig{linkConfigs: []linkConfig{
		{linkName: "dummy1", address: []address{{cidr: "5.5.5.10/24"}}},
	}})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the route repair link")
	t.Cleanup(func() { g.Expect(cleanup()).To(gomega.Succeed(), "clean up the route repair namespace") })
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		link, err := netlink.LinkByName("dummy1")
		if err != nil {
			return err
		}
		stale := netlink.Route{LinkIndex: link.Attrs().Index, Dst: &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
			Gw: net.ParseIP("5.5.5.254"), Table: util.CalculateRouteTableID(link.Attrs().Index), Priority: 100}
		g.Expect(netlink.RouteAdd(&stale)).To(gomega.Succeed(), "install the old route metric")
		_, prefix, err := net.ParseCIDR("203.0.113.0/24")
		if err != nil {
			return err
		}
		independent := stale
		independent.Dst = prefix
		g.Expect(netlink.RouteAdd(&independent)).To(gomega.Succeed(), "install an unrelated stale destination")
		desired := stale
		desired.Priority = 200
		g.Expect(f.controller.routeManager.Add(desired)).To(gomega.Succeed(), "record a previously installed replacement")
		g.Expect(netlink.RouteDel(&desired)).To(gomega.Succeed(), "remove the replacement before the manager observes the deletion")
		readRoutes := func() []netlink.Route {
			routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: stale.Table}, netlink.RT_FILTER_TABLE)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "read the routing table during repair")
			return routes
		}
		installed := readRoutes()
		g.Expect(installed).To(gomega.HaveLen(2), "read both stale destinations")
		g.Expect(installed).NotTo(gomega.ContainElement(gomega.WithTransform(func(route netlink.Route) bool {
			return routemanager.Matches(desired, route)
		}, gomega.BeTrue())), "a stale metric cannot satisfy route readiness")
		ops := util.GetNetLinkOps()
		util.SetNetLinkOpMockInst(&failingOwnedRoutes{NetLinkOps: ops, failAdd: true})
		defer util.SetNetLinkOpMockInst(ops)
		g.Expect(f.controller.removeStaleIPRoutes([]netlink.Route{stale, independent}, []netlink.Route{desired})).To(gomega.MatchError(gomega.ContainSubstring("injected route add failure")), "report the failed replacement")
		matchesRoute := func(wanted netlink.Route) gomega.OmegaMatcher {
			return gomega.WithTransform(func(installed netlink.Route) bool {
				return routemanager.Matches(wanted, installed)
			}, gomega.BeTrue())
		}
		g.Expect(readRoutes()).To(gomega.ConsistOf(matchesRoute(stale)), "retain the old default and gateway while removing the unrelated prefix")
		g.Expect(f.controller.removeStaleIPRoutes([]netlink.Route{stale}, []netlink.Route{desired})).To(gomega.Succeed(), "replace the old metric during repair")
		g.Expect(readRoutes()).To(gomega.ConsistOf(matchesRoute(desired)), "retain only the default route with its new metric")
		return nil
	})).To(gomega.Succeed(), "repair a real kernel route")
}

func TestStartupKeepsSteeringOnRouteReplacementFailure(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, _, _ := setupSelectiveHostOwners(t)
	c := f.controller
	g := gomega.NewWithT(t)
	c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		link, err := netlink.LinkByName("dummy1")
		if err != nil {
			return err
		}
		old := netlink.Route{LinkIndex: link.Attrs().Index, Gw: net.ParseIP("5.5.5.254")}
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "install selective steering before restart")
		readRules := func() []netlink.Rule {
			rules, err := netlink.RuleListFiltered(netlink.FAMILY_V4, &netlink.Rule{Priority: ruleTrafficPriority}, netlink.RT_FILTER_PRIORITY)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "read the installed selective rules")
			return rules
		}
		originalRules := readRules()
		g.Expect(originalRules).To(gomega.HaveLen(1), "record the installed selective rule")
		g.Expect(netlink.RouteDel(&old)).To(gomega.Succeed(), "withdraw the default uplink metric")
		newRoute := old
		newRoute.Priority = 200
		g.Expect(netlink.RouteAdd(&newRoute)).To(gomega.Succeed(), "change only the uplink metric")
		checkPath := func(metric int) {
			g.Expect(readRules()).To(gomega.Equal(originalRules), "keep the original selective rule and its routing table")
			g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.100"), "keep selective SNAT")
			routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: util.CalculateRouteTableID(link.Attrs().Index)}, netlink.RT_FILTER_TABLE)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "read the installed policy routes")
			routes = slices.DeleteFunc(routes, func(route netlink.Route) bool {
				return route.Gw == nil || route.Dst != nil && route.Dst.String() != "0.0.0.0/0"
			})
			g.Expect(routes).To(gomega.ConsistOf(gomega.HaveField("Priority", metric)), "retain the expected uplink metric")
		}
		restarted := f.newController(t, g)
		ops := util.GetNetLinkOps()
		failed := &failingOwnedRoutes{NetLinkOps: ops, failAdd: true}
		util.SetNetLinkOpMockInst(failed)
		defer util.SetNetLinkOpMockInst(ops)
		g.Expect(restarted.repairNode(context.Background())).To(gomega.MatchError(gomega.ContainSubstring("injected route add failure")), "report failure before withdrawing working steering")
		checkPath(old.Priority)
		g.Expect(restarted.repairNode(context.Background())).To(gomega.Succeed(), "replace the old route on retry")
		checkPath(newRoute.Priority)

		_, prefix, err := net.ParseCIDR("203.0.115.0/24")
		if err != nil {
			return err
		}
		specific := netlink.Route{LinkIndex: link.Attrs().Index, Dst: prefix, Gw: old.Gw}
		g.Expect(netlink.RouteAdd(&specific)).To(gomega.Succeed(), "advertise an unrelated prefix during downtime")
		failed.failAdd = true
		g.Expect(restarted.repairNode(context.Background())).To(gomega.MatchError(gomega.ContainSubstring("injected route add failure")), "try to restore the new prefix before touching steering")
		checkPath(newRoute.Priority)
		g.Expect(restarted.repairNode(context.Background())).To(gomega.Succeed(), "restore the new prefix on retry")
		checkPath(newRoute.Priority)
		specific.Table = util.CalculateRouteTableID(link.Attrs().Index)
		copied, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &specific, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_DST)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "list the recovered prefix")
		g.Expect(copied).To(gomega.HaveLen(1), "install the newly advertised prefix")
		return nil
	})).To(gomega.Succeed(), "exercise startup metric replacement with installed steering and SNAT")
}
