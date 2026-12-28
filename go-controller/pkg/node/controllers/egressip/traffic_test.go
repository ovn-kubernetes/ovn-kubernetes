// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package egressip

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/containernetworking/plugins/pkg/testutils"
	"github.com/onsi/gomega"
	"github.com/vishvananda/netlink"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/knftables"

	ovnconfig "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	eipv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1"
	eipfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1/apis/clientset/versioned/fake"
	eipinformers "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1/apis/informers/externalversions"
	trafficv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1"
	trafficfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1/apis/clientset/versioned/fake"
	trafficinformers "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1/apis/informers/externalversions"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kube"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/iprulemanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/linkmanager"
	nodenft "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/nftables"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/routemanager"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/egressip"
)

func TestSelectiveNodeOwnerLifecycle(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	g := gomega.NewWithT(t)
	g.Expect(ovnconfig.PrepareTestConfig()).To(gomega.Succeed(), "prepare test configuration")
	t.Cleanup(func() { _ = ovnconfig.PrepareTestConfig() })
	ovnconfig.OVNKubernetesFeature.EnableTrafficClass = true
	_, clusterCIDR, _ := net.ParseCIDR("10.128.0.0/14")
	ovnconfig.Default.ClusterSubnets = []ovnconfig.CIDRNetworkEntry{{CIDR: clusterCIDR}}
	initial := nodeConfig{linkConfigs: []linkConfig{
		{linkName: "dummy1", address: []address{{cidr: "5.5.5.10/24"}}},
		{linkName: "dummy2", address: []address{{cidr: "6.6.6.10/24"}}},
	}}
	netns, cleanup, err := setupFakeTestNode(initial)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "set up the fake node network namespace")
	t.Cleanup(func() { g.Expect(cleanup()).To(gomega.Succeed(), "clean up the fake node network namespace") })
	err = assertInNetNS(netns, func(g gomega.Gomega) error {
		link, err := netlink.LinkByName("dummy1")
		if err != nil {
			return err
		}
		if err = netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Gw: net.ParseIP("5.5.5.254")}); err != nil {
			return err
		}
		secondLink, err := netlink.LinkByName("dummy2")
		if err != nil {
			return err
		}
		if err = netlink.RouteAdd(&netlink.Route{LinkIndex: secondLink.Attrs().Index, Gw: net.ParseIP("6.6.6.254"), Priority: 100}); err != nil {
			return err
		}
		node := getNodeObj(initial, false)
		client := fake.NewSimpleClientset(&node)
		core := informers.NewSharedInformerFactory(client, 0).Core().V1()
		eips := eipinformers.NewSharedInformerFactory(eipfake.NewSimpleClientset(), 0).K8s().V1().EgressIPs()
		classes := trafficinformers.NewSharedInformerFactory(trafficfake.NewSimpleClientset(), 0).K8s().V1().TrafficClasses()
		g.Expect(core.Nodes().Informer().GetStore().Add(&node)).To(gomega.Succeed(), "cache the test node")
		g.Expect(core.Namespaces().Informer().GetStore().Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "work"}})).To(gomega.Succeed(), "cache the test namespace")
		g.Expect(core.Pods().Informer().GetStore().Add(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "work"}, Spec: corev1.PodSpec{NodeName: node1Name}, Status: corev1.PodStatus{PodIP: "10.128.0.2", PodIPs: []corev1.PodIP{{IP: "10.128.0.2"}}}})).To(gomega.Succeed(), "cache the test pod")
		one := &eipv1.EgressIP{ObjectMeta: metav1.ObjectMeta{Name: "one"}, Spec: eipv1.EgressIPSpec{TrafficSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"class": "one"}}}, Status: eipv1.EgressIPStatus{Items: []eipv1.EgressIPStatusItem{{Node: node1Name, EgressIP: "5.5.5.100"}}}}
		two := one.DeepCopy()
		two.Name = "two"
		two.Spec.TrafficSelector.MatchLabels["class"] = "two"
		two.Status.Items[0].EgressIP = "5.5.5.101"
		class := &trafficv1.TrafficClass{ObjectMeta: metav1.ObjectMeta{Name: "one", Labels: map[string]string{"class": "one"}}, Spec: trafficv1.TrafficClassSpec{Matches: []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.0/24", Protocols: []trafficv1.ProtocolMatch{{UDP: &trafficv1.PortProtocol{DestinationPort: &trafficv1.Port{Number: ptr.To[int32](5060)}}}}}}}}
		peerClass := class.DeepCopy()
		peerClass.Name = "two"
		peerClass.Labels["class"] = "two"
		peerClass.Spec.Matches[0].Protocols = []trafficv1.ProtocolMatch{{TCP: &trafficv1.PortProtocol{DestinationPort: &trafficv1.Port{Number: ptr.To[int32](22)}}}}
		for _, owner := range []*eipv1.EgressIP{one, two} {
			g.Expect(eips.Informer().GetStore().Add(owner)).To(gomega.Succeed(), "cache the test EgressIP")
		}
		for _, tc := range []*trafficv1.TrafficClass{class, peerClass} {
			g.Expect(classes.Informer().GetStore().Add(tc)).To(gomega.Succeed(), "cache the test TrafficClass")
		}
		nft := nodenft.SetFakeNFTablesHelper()
		refreshNode := func() {
			t.Helper()
			updated, err := client.CoreV1().Nodes().Get(context.Background(), node1Name, metav1.GetOptions{})
			g.Expect(err).NotTo(gomega.HaveOccurred(), "get node annotations from the API")
			g.Expect(core.Nodes().Informer().GetStore().Update(updated)).To(gomega.Succeed(), "update the cached node")
		}
		newController := func() *Controller {
			refreshNode()
			// Deliver successful annotation writes to the informer, including two writes in one reconciliation.
			annotations := &nodeAnnotationInformer{Interface: &kube.Kube{KClient: client}, client: client, nodes: core.Nodes().Informer().GetStore()}
			c, err := NewController(annotations, eips, classes, core.Nodes().Informer(), core.Namespaces(), core.Pods(), func(string) (util.NetInfo, error) { return &util.DefaultNetInfo{}, nil }, routemanager.NewController(), true, false, node1Name, linkmanager.NewController(node1Name, true, false, nil))
			g.Expect(err).NotTo(gomega.HaveOccurred(), "create the host EgressIP controller")
			t.Cleanup(func() { c.eIPQueue.ShutDown(); c.podQueue.ShutDown(); c.namespaceQueue.ShutDown() })
			return c
		}
		c := newController()
		g.Expect(c.initNFTables(context.Background())).To(gomega.Succeed(), "initialize EgressIP nftables chains in the empty namespace")
		g.Expect(c.ruleManager.OwnPriority(ruleTrafficPriority)).To(gomega.Succeed(), "claim the selective rule priority for initial setup")
		g.Expect(c.ruleManager.OwnPriorityWithProtocol(rulePriority, types.OVNKProtocol)).To(gomega.Succeed(), "claim catch-all rules for initial setup")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "reconcile host resources for the owner")
		g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.Succeed(), "reconcile host resources for the owner")
		readRoutes := func(targetLink netlink.Link) []netlink.Route {
			t.Helper()
			routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: util.CalculateRouteTableID(targetLink.Attrs().Index)}, netlink.RT_FILTER_TABLE)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "list routes in the egress table")
			return routes
		}
		checkRoute := func(targetLink netlink.Link, cidr string, present bool) {
			t.Helper()
			found := false
			for _, route := range readRoutes(targetLink) {
				if (route.Dst == nil && cidr == "0.0.0.0/0") || (route.Dst != nil && route.Dst.String() == cidr) {
					found = true
				}
			}
			g.Expect(found).To(gomega.Equal(present), "route %s", cidr)
		}
		checkRoute(link, "0.0.0.0/0", true)
		g.Expect(nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.100"))
		g.Expect(nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"))
		for _, field := range []string{"namespace", "pod"} {
			invalid := one.DeepCopy()
			selector := metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: "Invalid"}}}
			if field == "namespace" {
				invalid.Spec.NamespaceSelector = selector
			} else {
				invalid.Spec.PodSelector = selector
			}
			g.Expect(eips.Informer().GetStore().Update(invalid)).To(gomega.Succeed(), "update the cached EgressIP")
			g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.Succeed(), "reconcile host resources for the owner")
			g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "reconcile host resources for the owner")
			g.Expect(nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.100"))
			g.Expect(nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"))
			g.Expect(c.repairNode(context.Background())).To(gomega.Succeed(), "repair host resources from API state")
			g.Expect(nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.100"))
			g.Expect(eips.Informer().GetStore().Update(one)).To(gomega.Succeed(), "update the cached EgressIP")
			g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "reconcile host resources for the owner")
			g.Expect(nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.100"))
		}
		checkRule := func(expected iprulemanager.IPRule, present bool) {
			t.Helper()
			rules, err := netlink.RuleList(netlink.FAMILY_V4)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "list host IP rules")
			count := 0
			for _, rule := range rules {
				if iprulemanager.IPRuleFromNetlinkRule(&rule) == expected {
					count++
				}
			}
			if present {
				g.Expect(count).To(gomega.Equal(1), "shared policy rule must survive exactly once")
			} else {
				g.Expect(count).To(gomega.BeZero(), "last owner must remove the policy rule")
			}
		}
		originalProtocols := peerClass.DeepCopy().Spec.Matches[0].Protocols
		peerClass = peerClass.DeepCopy()
		peerClass.Spec.Matches[0].Protocols = class.DeepCopy().Spec.Matches[0].Protocols
		g.Expect(classes.Informer().GetStore().Update(peerClass)).To(gomega.Succeed(), "update the cached TrafficClass")
		g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.Succeed(), "reconcile host resources for the owner")
		g.Expect(nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.101"))
		state, _ := c.cache.Load("one")
		sharedRule := state.namespacesWithPodIPConfigs["work"][getPodNamespacedName(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "work", Name: "pod"}})].elems[0].ipRule
		checkRule(sharedRule, true)
		// Resolving an overlap by changing one owner must preserve the other's rule.
		class = class.DeepCopy()
		class.Spec.Matches[0].DestinationCIDR = "203.0.114.0/24"
		g.Expect(classes.Informer().GetStore().Update(class)).To(gomega.Succeed(), "update the cached TrafficClass")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "reconcile host resources for the owner")
		g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.Succeed(), "reconcile host resources for the owner")
		checkRule(sharedRule, true)
		class = class.DeepCopy()
		class.Spec.Matches[0].DestinationCIDR = "203.0.113.0/24"
		g.Expect(classes.Informer().GetStore().Update(class)).To(gomega.Succeed(), "restore the overlapping destination")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.MatchError(gomega.ContainSubstring("overlapping IP rule")), "delay the winner while the losing rule is installed")
		g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.Succeed(), "withdraw the losing owner's rule and SNAT")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "install the winning rule after withdrawal")
		// A rejected owner recovers when its conflicting winner is deleted.
		g.Expect(eips.Informer().GetStore().Delete(one)).To(gomega.Succeed(), "remove the cached EgressIP")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "reconcile host resources for the owner")
		g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.Succeed(), "reconcile host resources for the owner")
		checkRule(sharedRule, true)
		peerClass = peerClass.DeepCopy()
		peerClass.Spec.Matches[0].Protocols = originalProtocols
		g.Expect(classes.Informer().GetStore().Update(peerClass)).To(gomega.Succeed(), "update the cached TrafficClass")
		g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.Succeed(), "reconcile host resources for the owner")
		checkRule(sharedRule, false)
		g.Expect(eips.Informer().GetStore().Add(one)).To(gomega.Succeed(), "cache the test EgressIP")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "reconcile host resources for the owner")
		// An invalid stored selector removes its old datapath without affecting peers.
		invalid := one.DeepCopy()
		invalid.Spec.TrafficSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "class", Operator: "Invalid"}}}
		g.Expect(eips.Informer().GetStore().Update(invalid)).To(gomega.Succeed(), "update the cached EgressIP")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "reconcile host resources for the owner")
		checkRule(sharedRule, false)
		g.Expect(nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.100"))
		g.Expect(nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"))
		g.Expect(c.repairNode(context.Background())).To(gomega.Succeed(), "repair host resources from API state")
		g.Expect(eips.Informer().GetStore().Update(one)).To(gomega.Succeed(), "update the cached EgressIP")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "reconcile host resources for the owner")
		class = class.DeepCopy()
		class.Spec.Matches[0].DestinationCIDR = "203.0.114.0/24"
		g.Expect(classes.Informer().GetStore().Update(class)).To(gomega.Succeed(), "update the cached TrafficClass")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "reconcile host resources for the owner")
		checkRoute(link, "0.0.0.0/0", true)
		checkRoute(link, "203.0.114.0/24", false)
		// Moving one owner must preserve the peer's old table, including across a failed API write.
		rejectPatch := true
		client.PrependReactor("patch", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
			if rejectPatch {
				rejectPatch = false
				return true, nil, errors.New("temporary annotation failure")
			}
			return false, nil, nil
		})
		one = one.DeepCopy()
		one.Status.Items[0].EgressIP = "6.6.6.100"
		g.Expect(eips.Informer().GetStore().Update(one)).To(gomega.Succeed(), "update the cached EgressIP")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.MatchError(gomega.ContainSubstring("temporary annotation failure")), "report the first move attempt failing at the annotation write")
		g.Expect(nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"))
		netlinkOps := util.GetNetLinkOps()
		defer util.SetNetLinkOpMockInst(netlinkOps)
		util.SetNetLinkOpMockInst(&failingTrafficRouteOps{NetLinkOps: netlinkOps, linkIndex: secondLink.Attrs().Index})
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.MatchError(gomega.ContainSubstring("injected interface route failure")))
		g.Expect(nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 6.6.6.100"), "leave new SNAT inactive after a failed route write")
		checkRoute(link, "5.5.5.0/24", true)
		checkRoute(secondLink, "203.0.114.0/24", false)
		g.Expect(readRoutes(secondLink)).To(gomega.HaveLen(1), "one route was installed before the injected failure")
		applied, _ := c.cache.Load("one")
		g.Expect(applied.eIPConfig.routes).NotTo(gomega.BeEmpty())
		for _, route := range applied.eIPConfig.routes {
			g.Expect(route.LinkIndex).To(gomega.Equal(secondLink.Attrs().Index))
		}
		// Deletion after a partial move must remove the routes already installed on the new link.
		g.Expect(eips.Informer().GetStore().Delete(one)).To(gomega.Succeed(), "remove the cached EgressIP")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "reconcile host resources for the owner")
		g.Expect(readRoutes(secondLink)).To(gomega.BeEmpty(), "remove every installed route from the partial move")
		checkRoute(link, "5.5.5.0/24", true)
		checkRoute(link, "0.0.0.0/0", true)
		one = one.DeepCopy()
		one.Status.Items[0].EgressIP = "5.5.5.100"
		g.Expect(eips.Informer().GetStore().Add(one)).To(gomega.Succeed(), "cache the test EgressIP")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "reconcile host resources for the owner")
		one = one.DeepCopy()
		one.Status.Items[0].EgressIP = "6.6.6.100"
		g.Expect(eips.Informer().GetStore().Update(one)).To(gomega.Succeed(), "update the cached EgressIP")
		util.SetNetLinkOpMockInst(&failingTrafficRouteOps{NetLinkOps: netlinkOps, linkIndex: secondLink.Attrs().Index})
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.MatchError(gomega.ContainSubstring("injected interface route failure")))
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "reconcile host resources for the owner")
		checkRoute(link, "5.5.5.0/24", true)
		checkRoute(link, "0.0.0.0/0", true)
		checkRoute(link, "203.0.114.0/24", false)
		checkRoute(secondLink, "0.0.0.0/0", true)
		g.Expect(nft.Dump()).To(gomega.ContainSubstring("snat ip to 6.6.6.100"))
		g.Expect(nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.100"))
		g.Expect(eips.Informer().GetStore().Delete(one)).To(gomega.Succeed(), "remove the cached EgressIP")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "reconcile host resources for the owner")
		checkRoute(link, "0.0.0.0/0", true)
		g.Expect(readRoutes(secondLink)).To(gomega.BeEmpty(), "remove the new uplink's routes after a successful move")
		g.Expect(nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 6.6.6.100"))
		g.Expect(nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"))
		updatedNode, err := client.CoreV1().Nodes().Get(context.Background(), node1Name, metav1.GetOptions{})
		g.Expect(err).NotTo(gomega.HaveOccurred(), "get node annotations before restarting the controller")
		g.Expect(core.Nodes().Informer().GetStore().Update(updatedNode)).To(gomega.Succeed(), "update the cached node")
		// Rebuild destination rules and SNAT after an offline matcher edit.
		peerClass = peerClass.DeepCopy()
		peerClass.Spec.Matches[0].Protocols[0].TCP.DestinationPort.Number = ptr.To[int32](80)
		g.Expect(classes.Informer().GetStore().Update(peerClass)).To(gomega.Succeed(), "update the cached TrafficClass")
		restarted := newController()
		selectivePorts := func() []netlink.RulePortRange {
			t.Helper()
			rules, err := netlink.RuleListFiltered(netlink.FAMILY_V4, &netlink.Rule{Priority: ruleTrafficPriority}, netlink.RT_FILTER_PRIORITY)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "list selective host rules")
			ports := make([]netlink.RulePortRange, 0, len(rules))
			for _, rule := range rules {
				g.Expect(rule.Dport).NotTo(gomega.BeNil(), "the selective rule must filter by destination port")
				ports = append(ports, *rule.Dport)
			}
			return ports
		}
		g.Expect(selectivePorts()).To(gomega.ConsistOf(netlink.RulePortRange{Start: 22, End: 22}), "leave the old rule installed until startup repair")
		g.Expect(restarted.repairNode(context.Background())).To(gomega.Succeed(), "repair host resources from API state")
		g.Expect(selectivePorts()).To(gomega.BeEmpty(), "sweep the obsolete port before the first owner event")
		g.Expect(nft.Dump()).NotTo(gomega.ContainSubstring("tcp dport 22"), "remove the obsolete SNAT in startup repair")
		g.Expect(restarted.syncEIP(context.Background(), "two")).To(gomega.Succeed(), "reconcile host resources for the owner")
		g.Expect(selectivePorts()).To(gomega.ConsistOf(netlink.RulePortRange{Start: 80, End: 80}), "install the new selective rule on the owner event")
		g.Expect(nft.Dump()).To(gomega.ContainSubstring("tcp dport 80"))
		g.Expect(nft.Dump()).NotTo(gomega.ContainSubstring("tcp dport 22"))
		// Deliver node annotation writes before the next event, as a running informer would.
		syncOwner := func(controller *Controller, name string) {
			t.Helper()
			refreshNode()
			g.Expect(controller.syncEIP(context.Background(), name)).To(gomega.Succeed(), "reconcile host resources for the owner")
		}
		// Selector transitions must switch between filtered rules and catch-all maps.
		checkSteering := func(want iprulemanager.IPRule) {
			t.Helper()
			rules, err := netlink.RuleList(netlink.FAMILY_V4)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			var installed []iprulemanager.IPRule
			for _, rule := range rules {
				if rule.Priority == rulePriority || rule.Priority == ruleTrafficPriority {
					installed = append(installed, iprulemanager.IPRuleFromNetlinkRule(&rule))
				}
			}
			g.Expect(installed).To(gomega.ConsistOf(want))
		}
		sourceRule := *getRule("10.128.0.2", util.CalculateRouteTableID(link.Attrs().Index))
		sourceRule.Family = netlink.FAMILY_V4
		filteredRule := sourceRule
		filteredRule.Priority = ruleTrafficPriority
		filteredRule.Protocol = 0
		filteredRule.Dst = netip.MustParsePrefix("203.0.113.0/24")
		filteredRule.IPProto = int(egressip.ProtocolTCP)
		filteredRule.Dport = iprulemanager.PortRange{RulePortRange: netlink.RulePortRange{Start: 80, End: 80}, Set: true}
		catchAll := two.DeepCopy()
		catchAll.Spec.TrafficSelector = nil
		g.Expect(eips.Informer().GetStore().Update(catchAll)).To(gomega.Succeed(), "update the cached EgressIP")
		syncOwner(restarted, two.Name)
		checkCatchAll := func(expected string) {
			t.Helper()
			elements, err := nft.ListElements(context.Background(), "map", types.EgressIPNFTablesMapV4)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "list catch-all SNAT map elements")
			if expected == "" {
				g.Expect(elements).To(gomega.BeEmpty())
				return
			}
			g.Expect(elements).To(gomega.HaveLen(1))
			g.Expect(elements[0].Key).To(gomega.Equal([]string{"10.128.0.2", "dummy1"}))
			g.Expect(elements[0].Value).To(gomega.Equal([]string{expected}))
		}
		checkCatchAll("5.5.5.101")
		checkSteering(sourceRule)
		g.Expect(nft.Dump()).NotTo(gomega.ContainSubstring("tcp dport 80"))
		g.Expect(eips.Informer().GetStore().Update(two)).To(gomega.Succeed(), "update the cached EgressIP")
		syncOwner(restarted, two.Name)
		checkCatchAll("")
		checkSteering(filteredRule)
		g.Expect(nft.Dump()).To(gomega.ContainSubstring("tcp dport 80"))
		// A catch-all must survive disabling TrafficClass on the next controller startup.
		fallback := catchAll.DeepCopy()
		fallback.Name = "fallback"
		fallback.Status.Items[0].EgressIP = "5.5.5.102"
		g.Expect(eips.Informer().GetStore().Add(fallback)).To(gomega.Succeed(), "cache the test EgressIP")
		syncOwner(restarted, fallback.Name)
		g.Expect(nft.Dump()).To(gomega.ContainSubstring("tcp dport 80"))
		// Leave enabled programming behind, then restart without a TrafficClass informer.
		ovnconfig.OVNKubernetesFeature.EnableTrafficClass = false
		classes = nil
		disabled := newController()
		g.Expect(selectivePorts()).To(gomega.ConsistOf(netlink.RulePortRange{Start: 80, End: 80}), "keep the selective rule until gate-off repair")
		g.Expect(nft.Dump()).To(gomega.ContainSubstring("tcp dport 80"), "keep the selective SNAT until its steering is removed")
		checkCatchAll("5.5.5.102")
		installed, err := netlink.RuleListFiltered(netlink.FAMILY_V4, &netlink.Rule{Priority: ruleTrafficPriority}, netlink.RT_FILTER_PRIORITY)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read the original selective steering")
		g.Expect(installed).To(gomega.HaveLen(1), "install one selective rule before repair")
		blocked := &failingOwnedRules{Interface: disabled.ruleManager, failSweep: true}
		disabled.ruleManager = blocked
		g.Expect(disabled.repairNode(context.Background())).To(gomega.MatchError(gomega.ContainSubstring("failed to delete stale IP rule")), "report rejected gate-off steering removal")
		retained, err := netlink.RuleListFiltered(netlink.FAMILY_V4, &netlink.Rule{Priority: ruleTrafficPriority}, netlink.RT_FILTER_PRIORITY)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read retained steering after the failure")
		g.Expect(retained).To(gomega.Equal(installed), "leave the exact selective steering installed after failure")
		g.Expect(nft.Dump()).To(gomega.ContainSubstring("tcp dport 80"), "retain SNAT while selective steering is installed")
		checkCatchAll("5.5.5.102")
		blocked.failSweep = false
		g.Expect(disabled.repairNode(context.Background())).To(gomega.Succeed(), "repair host resources from API state")
		g.Expect(selectivePorts()).To(gomega.BeEmpty(), "sweep selective rules during gate-off repair")
		g.Expect(nft.Dump()).NotTo(gomega.ContainSubstring(selectiveSNATChain), "remove selective SNAT in gate-off repair")
		checkCatchAll("5.5.5.102")
		syncOwner(disabled, two.Name)
		syncOwner(disabled, fallback.Name)
		checkCatchAll("5.5.5.102")
		g.Expect(nft.Dump()).NotTo(gomega.ContainSubstring(selectiveSNATChain))
		checkRoute(link, "0.0.0.0/0", true)
		g.Expect(selectivePorts()).To(gomega.BeEmpty(), "gate-off owner events do not recreate selective rules")
		return nil
	})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "run the selective owner lifecycle in the node namespace")
}

type failingTrafficRouteOps struct {
	util.NetLinkOps
	linkIndex    int
	replacements int
}

func (ops *failingTrafficRouteOps) RouteReplace(route *netlink.Route) error {
	if route.LinkIndex == ops.linkIndex {
		ops.replacements++
		if ops.replacements == 2 {
			return errors.New("injected interface route failure")
		}
	}
	return ops.NetLinkOps.RouteReplace(route)
}

func TestSelectiveSNATAndRules(t *testing.T) {
	before := ovnconfig.OVNKubernetesFeature.EnableTrafficClass
	t.Cleanup(func() { ovnconfig.OVNKubernetesFeature.EnableTrafficClass = before })
	ovnconfig.OVNKubernetesFeature.EnableTrafficClass = true
	link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "eth-mgmt", Index: 7}}
	dest := egressip.Destination{CIDR: netip.MustParsePrefix("192.0.2.0/24"), Protocol: egressip.ProtocolUDP,
		DestinationPort: egressip.PortRange{Start: 5060, End: 5062}, SourcePort: egressip.PortRange{Start: 16384, End: 32767}}
	peer := dest
	peer.DestinationPort = egressip.PortRange{Start: 5080, End: 5080}
	configs := generatePodConfig([]net.IP{net.ParseIP("10.128.0.2"), net.ParseIP("fd00::2")}, link, net.ParseIP("198.51.100.1"), false, []egressip.Destination{dest}, true)
	other := generatePodConfig([]net.IP{net.ParseIP("10.128.0.2")}, link, net.ParseIP("198.51.100.2"), false, []egressip.Destination{peer}, true)
	if configs.len() != 1 || other.len() != 1 {
		t.Fatal("wrong address-family filtering")
	}
	wantDport := iprulemanager.PortRange{RulePortRange: netlink.RulePortRange{Start: 5060, End: 5062}, Set: true}
	wantSport := iprulemanager.PortRange{RulePortRange: netlink.RulePortRange{Start: 16384, End: 32767}, Set: true}
	if r := configs.elems[0].ipRule; r.Priority != 6000 || r.IPProto != 17 || r.Dst != dest.CIDR || r.Dport != wantDport || r.Sport != wantSport {
		t.Fatalf("incorrect steering rule: %v", r)
	}
	fake := nodenft.SetFakeNFTablesHelper()
	c := &Controller{}
	if err := c.syncSelectiveSNATRules(context.Background(), []string{selectiveSNATRule(configs.elems[0]), selectiveSNATRule(other.elems[0])}); err != nil {
		t.Fatalf("publish selective SNAT rules: %v", err)
	}
	wantOne := `ip saddr 10.128.0.2 oifname "eth-mgmt" ip daddr 192.0.2.0/24 meta l4proto udp udp dport 5060-5062 udp sport 16384-32767 snat ip to 198.51.100.1`
	wantTwo := `ip saddr 10.128.0.2 oifname "eth-mgmt" ip daddr 192.0.2.0/24 meta l4proto udp udp dport 5080 udp sport 16384-32767 snat ip to 198.51.100.2`
	dump := fake.Dump()
	if !strings.Contains(dump, wantOne) || !strings.Contains(dump, wantTwo) {
		t.Fatalf("wrong selective SNAT rules:\n%s", dump)
	}
	if err := c.syncSelectiveSNATRules(context.Background(), []string{selectiveSNATRule(other.elems[0])}); err != nil {
		t.Fatalf("remove selective SNAT owner: %v", err)
	}
	if strings.Contains(fake.Dump(), wantOne) || !strings.Contains(fake.Dump(), wantTwo) {
		t.Fatal("removing one owner affected its peer")
	}
	if n := generatePodConfig([]net.IP{net.ParseIP("10.128.0.2")}, link, net.ParseIP("198.51.100.1"), false, nil, true).len(); n != 0 {
		t.Fatal("unresolved selector installed rules")
	}
	t.Run("IPv6 EgressIP filters IPv4 pod addresses", func(t *testing.T) {
		g := gomega.NewWithT(t)
		v6Dest := dest
		v6Dest.CIDR = netip.MustParsePrefix("2001:db8::/64")
		configs := generatePodConfig([]net.IP{net.ParseIP("10.128.0.2"), net.ParseIP("fd00::2")}, link,
			net.ParseIP("2001:db8:1::1"), true, []egressip.Destination{dest, v6Dest}, true)
		g.Expect(configs.elems).To(gomega.HaveLen(1), "exclude the IPv4 pod and destination from IPv6 steering")
		rule := configs.elems[0].ipRule
		g.Expect(rule.Family).To(gomega.Equal(netlink.FAMILY_V6), "use IPv6 policy routing")
		g.Expect(rule.Src).To(gomega.Equal(netip.MustParsePrefix("fd00::2/128")), "steer only the IPv6 pod address")
		g.Expect(rule.Dst).To(gomega.Equal(v6Dest.CIDR), "match the selected IPv6 destination")
		g.Expect(rule.IPProto).To(gomega.Equal(int(egressip.ProtocolUDP)), "preserve the selected transport protocol")
		g.Expect(rule.Dport).To(gomega.Equal(wantDport), "match the complete destination port range")
		g.Expect(rule.Sport).To(gomega.Equal(wantSport), "match the complete source port range")
		g.Expect(configs.elems[0].snatValue).To(gomega.Equal("2001:db8:1::1"), "SNAT matching IPv6 traffic to the IPv6 EgressIP")
	})
}

func TestSharedRoutesKeepGatewayAndPeers(t *testing.T) {
	c := newOwnershipTestFixture(t).controller
	_, specific, _ := net.ParseCIDR("203.0.113.0/24")
	routes := []netlink.Route{{LinkIndex: 7, Table: 1007, Gw: net.ParseIP("198.51.100.254")}, {LinkIndex: 7, Table: 1007, Dst: specific, Gw: net.ParseIP("198.51.100.253")}}
	c.recordOwnedRoute("one", routes[0])
	c.recordOwnedRoute("one", routes[1])
	c.recordOwnedRoute("two", routes[1])
	// Releasing one owner's specific route must preserve its gateway and the peer's claim.
	if err := c.deleteOwnedRoute("one", routes[1]); err != nil {
		t.Fatalf("release shared route: %v", err)
	}
	if peers := c.routeOwners["two"]; len(peers) != 1 || !containsRoute(peers, routes[1]) || containsRoute(peers, routes[0]) {
		t.Fatal("route ownership is not independent")
	}
	if own := c.routeOwners["one"]; len(own) != 1 || !containsRoute(own, routes[0]) {
		t.Fatal("releasing a shared route removed the owner's gateway")
	}
	// A partial interface move keeps the old route independently of the new table.
	movedRoute := routes[1]
	movedRoute.LinkIndex, movedRoute.Table = 8, 1008
	if containsRoute(c.routeOwners["two"], movedRoute) {
		t.Fatal("route ownership ignored the route's interface and table")
	}
	c.recordOwnedRoute("two", movedRoute)
	if peers := c.routeOwners["two"]; len(peers) != 2 || !containsRoute(peers, routes[1]) || !containsRoute(peers, movedRoute) {
		t.Fatal("an interface move lost the old route before cleanup")
	}
	// Ownership follows the route manager's normalized identity, including IPv6's default metric.
	_, prefix, _ := net.ParseCIDR("2001:db8::/64")
	v6Route := netlink.Route{LinkIndex: 7, Table: 1007, Dst: prefix}
	c.recordOwnedRoute("one", v6Route)
	v6Route.Priority = 1024
	c.recordOwnedRoute("two", v6Route)
	v6Route.Priority = 0
	netlinkOps := util.GetNetLinkOps()
	t.Cleanup(func() { util.SetNetLinkOpMockInst(netlinkOps) })
	ops := &failingOwnedRoutes{NetLinkOps: netlinkOps, failDelete: ptr.To(v6Route)}
	util.SetNetLinkOpMockInst(ops)
	if err := c.deleteOwnedRoute("one", v6Route); err != nil {
		t.Fatalf("release IPv6 route: %v", err)
	}
	g := gomega.NewWithT(t)
	g.Expect(c.routeOwners["one"]).To(gomega.ConsistOf(routes[0]), "release the owner's IPv6 claim without removing its gateway")
	v6Route.Priority = 1024
	g.Expect(c.routeOwners["two"]).To(gomega.ConsistOf(routes[1], movedRoute, v6Route), "preserve all peer claims, including the metric-1024 IPv6 route")
	g.Expect(ops.failDelete).NotTo(gomega.BeNil(), "leave the injected failure unconsumed because shared release must not call RouteDel")
}

func TestSelectiveSNATKernelSyntax(t *testing.T) {
	if ovntest.NoRoot() || os.Geteuid() != 0 {
		t.Skip("requires Linux root and network namespaces")
	}
	if _, err := exec.LookPath("nft"); err != nil {
		t.Skip("nft tool unavailable")
	}
	runBoundedHostTest(t, 15*time.Second, testSelectiveSNATKernelSyntax)
}

func testSelectiveSNATKernelSyntax(t *testing.T) {
	t.Helper()
	netns, err := testutils.NewNS()
	if err != nil {
		t.Fatalf("create network namespace: %v", err)
	}
	t.Cleanup(func() {
		if err := errors.Join(netns.Close(), testutils.UnmountNS(netns)); err != nil {
			t.Errorf("clean up network namespace: %v", err)
		}
	})
	err = netns.Do(func(ns.NetNS) error {
		nft, err := knftables.New(knftables.InetFamily, "traffic-test")
		if err != nil {
			return err
		}
		tx := nft.NewTransaction()
		tx.Add(&knftables.Table{})
		tx.Add(&knftables.Chain{Name: selectiveSNATChain, Type: knftables.PtrTo(knftables.NATType), Hook: knftables.PtrTo(knftables.PostroutingHook), Priority: knftables.PtrTo(knftables.SNATPriority)})
		for _, family := range []struct {
			src, dst, eip string
			v6            bool
		}{{"10.128.0.2", "192.0.2.0/24", "198.51.100.1", false}, {"fd00::2", "2001:db8::/32", "2001:db8:1::1", true}} {
			for _, protocol := range []egressip.Protocol{0, egressip.ProtocolTCP, egressip.ProtocolUDP, egressip.ProtocolSCTP} {
				match := egressip.Destination{CIDR: netip.MustParsePrefix(family.dst), Protocol: protocol}
				if protocol != 0 {
					match.DestinationPort = egressip.PortRange{Start: 80, End: 90}
					match.SourcePort = egressip.PortRange{Start: 5060, End: 5060}
				}
				config := &podIPConfig{trafficMatch: match, snatKey: family.src, snatValue: family.eip, ifName: "eth-mgmt", v6: family.v6}
				tx.Add(&knftables.Rule{Chain: selectiveSNATChain, Rule: selectiveSNATRule(config)})
			}
		}
		if err = nft.Run(t.Context(), tx); err != nil {
			return fmt.Errorf("kernel rejected selective SNAT: %w", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("validate selective SNAT kernel syntax: %v", err)
	}
}

func TestTrafficClassQueuesSelectivePeers(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(ovnconfig.PrepareTestConfig()).To(gomega.Succeed(), "prepare test configuration")
	t.Cleanup(func() { _ = ovnconfig.PrepareTestConfig() })
	ovnconfig.OVNKubernetesFeature.EnableTrafficClass = true
	client := fake.NewSimpleClientset()
	core := informers.NewSharedInformerFactory(client, 0).Core().V1()
	eips := eipinformers.NewSharedInformerFactory(eipfake.NewSimpleClientset(), 0).K8s().V1().EgressIPs()
	classes := trafficinformers.NewSharedInformerFactory(trafficfake.NewSimpleClientset(), 0).K8s().V1().TrafficClasses()
	for _, owner := range []*eipv1.EgressIP{
		{ObjectMeta: metav1.ObjectMeta{Name: "catch-all"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "old-selection"}, Spec: eipv1.EgressIPSpec{TrafficSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"class": "old"}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "peer"}, Spec: eipv1.EgressIPSpec{TrafficSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"class": "peer"}}}},
	} {
		g.Expect(eips.Informer().GetStore().Add(owner)).To(gomega.Succeed(), "cache the test EgressIP")
	}
	c, err := NewController(&kube.Kube{KClient: client}, eips, classes, core.Nodes().Informer(), core.Namespaces(), core.Pods(),
		func(string) (util.NetInfo, error) { return &util.DefaultNetInfo{}, nil }, routemanager.NewController(), true, false, node1Name, linkmanager.NewController(node1Name, true, false, nil))
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the host EgressIP controller")
	t.Cleanup(c.eIPQueue.ShutDown)
	t.Cleanup(c.namespaceQueue.ShutDown)
	t.Cleanup(c.podQueue.ShutDown)
	before := &trafficv1.TrafficClass{ObjectMeta: metav1.ObjectMeta{Name: "class", Labels: map[string]string{"class": "old"}}}
	c.onTrafficClassAdd(before, true)
	g.Expect(c.eIPQueue.Len()).To(gomega.BeZero(), "skip peer scanning during initial class replay")
	after := before.DeepCopy()
	after.Labels["class"] = "new"
	c.onTrafficClassUpdate(before, after)
	g.Expect(c.eIPQueue.Len()).To(gomega.Equal(2))
	queued := sets.New[string]()
	for c.eIPQueue.Len() > 0 {
		name, _ := c.eIPQueue.Get()
		queued.Insert(name)
		c.eIPQueue.Done(name)
	}
	g.Expect(sets.List(queued)).To(gomega.Equal([]string{"old-selection", "peer"}))
	c.onTrafficClassUpdate(after, after.DeepCopy())
	g.Expect(c.eIPQueue.Len()).To(gomega.BeZero())
	c.onTrafficClassAdd(after, false)
	g.Expect(c.eIPQueue.Len()).To(gomega.Equal(2), "recompute peers on a live class add")
}

func TestSelectiveHostConfigRequiresMatchingFamily(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	for _, tc := range []struct {
		name, destination, podIP string
		selective, wantConfig    bool
	}{
		{"matching family", "203.0.113.0/24", "10.128.0.2", true, true},
		{"opposite destination family", "2001:db8::/64", "10.128.0.2", true, false},
		{"opposite pod family", "203.0.113.0/24", "fd00::2", true, false},
		{"legacy opposite pod family", "", "fd00::2", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			f := newOwnershipTestFixture(t)
			initial := nodeConfig{linkConfigs: []linkConfig{{linkName: "dummy1", address: []address{{cidr: "5.5.5.10/24"}}}}}
			netns, cleanup, err := setupFakeTestNode(initial)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "set up the fake node network namespace")
			t.Cleanup(func() { g.Expect(cleanup()).To(gomega.Succeed(), "clean up the fake node network namespace") })
			node := getNodeObj(initial, false)
			g.Expect(f.core.Nodes().Informer().GetStore().Add(&node)).To(gomega.Succeed(), "cache the test node")
			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "work"}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: namespace.Name},
				Spec: corev1.PodSpec{NodeName: node1Name}, Status: corev1.PodStatus{PodIP: tc.podIP, PodIPs: []corev1.PodIP{{IP: tc.podIP}}}}
			g.Expect(f.core.Namespaces().Informer().GetStore().Add(namespace)).To(gomega.Succeed(), "cache the test namespace")
			g.Expect(f.core.Pods().Informer().GetStore().Add(pod)).To(gomega.Succeed(), "cache the test pod")
			owner := &eipv1.EgressIP{ObjectMeta: metav1.ObjectMeta{Name: "owner"},
				Status: eipv1.EgressIPStatus{Items: []eipv1.EgressIPStatusItem{{Node: node1Name, EgressIP: "5.5.5.100"}}}}
			if tc.selective {
				owner.Spec.TrafficSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"traffic": "test"}}
				class := &trafficv1.TrafficClass{ObjectMeta: metav1.ObjectMeta{Name: "traffic", Labels: map[string]string{"traffic": "test"}},
					Spec: trafficv1.TrafficClassSpec{Matches: []trafficv1.TrafficMatch{{DestinationCIDR: tc.destination}}}}
				g.Expect(f.classes.Informer().GetStore().Add(class)).To(gomega.Succeed(), "cache the test TrafficClass")
			}
			g.Expect(f.eips.Informer().GetStore().Add(owner)).To(gomega.Succeed(), "cache the test EgressIP")
			err = assertInNetNS(netns, func(g gomega.Gomega) error {
				config, namespaces, pods, assignments, err := f.controller.processEIP(owner)
				if err != nil {
					return err
				}
				if tc.wantConfig {
					g.Expect(config).NotTo(gomega.BeNil(), "generate the applicable owner configuration")
					g.Expect(assignments).To(gomega.HaveLen(1), "retain the selected namespace configuration")
				} else {
					g.Expect(config).To(gomega.BeNil(), "no owner address/routes without applicable rules")
					g.Expect(assignments).To(gomega.BeEmpty(), "do not store empty selective pod configurations")
				}
				g.Expect(namespaces.Has(namespace.Name)).To(gomega.BeTrue(), "retain namespace references for future events")
				g.Expect(pods.Has(ktypes.NamespacedName{Namespace: pod.Namespace, Name: pod.Name})).To(gomega.BeTrue(), "retain pod references for family changes")
				return nil
			})
			g.Expect(err).NotTo(gomega.HaveOccurred(), "check family eligibility in the node namespace")
		})
	}
}

func TestWildcardTrafficKeepsSNATCIDR(t *testing.T) {
	for _, tc := range []struct {
		pod, eip, cidr, low, high string
		ipv6                      bool
	}{
		{"10.128.0.2", "198.51.100.1", "0.0.0.0/0", "0.0.0.0/1", "128.0.0.0/1", false},
		{"fd00::2", "2001:db8:1::1", "::/0", "::/1", "8000::/1", true},
	} {
		t.Run(tc.cidr, func(t *testing.T) {
			g := gomega.NewWithT(t)
			wildcard := egressip.Destination{CIDR: netip.MustParsePrefix(tc.cidr), Protocol: egressip.ProtocolTCP,
				DestinationPort: egressip.PortRange{Start: 443, End: 443}}
			low, high := wildcard, wildcard
			low.CIDR, high.CIDR = netip.MustParsePrefix(tc.low), netip.MustParsePrefix(tc.high)
			destinations := hostDestinations([]egressip.Destination{wildcard, high})
			g.Expect(destinations).To(gomega.ConsistOf(low, high), "cover both halves without duplicating an explicit prefix")
			link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "dummy1", Index: 7}}
			configs := generatePodConfig([]net.IP{net.ParseIP(tc.pod)}, link, net.ParseIP(tc.eip), tc.ipv6, destinations, true)
			g.Expect(configs.elems).To(gomega.HaveLen(2))
			for _, config := range configs.elems {
				g.Expect(config.ipRule.Dst).To(gomega.Equal(config.trafficMatch.CIDR), "steer exactly the translated prefix")
				g.Expect(selectiveSNATRule(config)).To(gomega.ContainSubstring("daddr " + config.ipRule.Dst.String() + " meta l4proto tcp tcp dport 443"))
			}
		})
	}
}

func TestSelectiveHostWildcardEdit(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, _, classes := setupSelectiveHostOwners(t)
	c := f.controller
	c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	err := assertInNetNS(netns, func(g gomega.Gomega) error {
		setMatches := func(cidrs ...string) {
			class := classes["one"].DeepCopy()
			class.Spec.Matches = nil
			for _, cidr := range cidrs {
				class.Spec.Matches = append(class.Spec.Matches, trafficv1.TrafficMatch{DestinationCIDR: cidr})
			}
			g.Expect(f.classes.Informer().GetStore().Update(class)).To(gomega.Succeed(), "update selected networks")
		}
		check := func(cidrs ...string) {
			rules, err := netlink.RuleListFiltered(netlink.FAMILY_V4, &netlink.Rule{Priority: ruleTrafficPriority}, netlink.RT_FILTER_PRIORITY)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "read the installed destination rules")
			var installed []string
			for _, rule := range rules {
				installed = append(installed, rule.Dst.String())
			}
			g.Expect(installed).To(gomega.ConsistOf(cidrs), "retain exactly the selected networks in the kernel")
			g.Expect(c.ruleOwners["one"]).To(gomega.HaveLen(len(cidrs)), "retain one claim per installed rule")
			dump := f.nft.Dump()
			g.Expect(strings.Count(dump, "snat ip to 5.5.5.100")).To(gomega.Equal(len(cidrs)), "withdraw obsolete SNAT")
			for _, cidr := range cidrs {
				g.Expect(dump).To(gomega.ContainSubstring("ip daddr "+cidr+" snat ip to 5.5.5.100"), "translate the selected network")
			}
		}
		const narrow = "203.0.113.0/24"
		g.Expect(c.syncEIP(t.Context(), "one")).To(gomega.Succeed(), "install the specific prefix first")
		check(narrow)
		setMatches(narrow, "0.0.0.0/0")
		g.Expect(c.syncEIP(t.Context(), "one")).To(gomega.Succeed(), "widen an active selection")
		check(narrow, "0.0.0.0/1", "128.0.0.0/1")
		c = f.newController(t, g)
		g.Expect(c.repairNode(t.Context())).To(gomega.Succeed(), "recover both halves of the wildcard after restart")
		check(narrow, "0.0.0.0/1", "128.0.0.0/1")
		setMatches(narrow)
		err := withoutNetAdmin(func() error { return c.syncEIP(t.Context(), "one") })
		g.Expect(err).To(gomega.MatchError(errSelectiveCleanup), "retain the wildcard until both rules can be withdrawn")
		setMatches(narrow, "0.0.0.0/0", "128.0.0.0/1")
		g.Expect(c.syncEIP(t.Context(), "one")).To(gomega.Succeed(), "revert the edit with an explicit overlapping half")
		check(narrow, "0.0.0.0/1", "128.0.0.0/1")
		setMatches(narrow)
		g.Expect(c.syncEIP(t.Context(), "one")).To(gomega.Succeed(), "withdraw only the wildcard")
		check(narrow)
		return nil
	})
	gomega.NewWithT(t).Expect(err).NotTo(gomega.HaveOccurred(), "edit the destination wildcard in the host namespace")
}

func TestSelectiveHostNarrowsOverlappingMatches(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	for _, mode := range []string{"retry", "restart", "restore", "revert", "rollback"} {
		t.Run(mode, func(t *testing.T) {
			f, netns, _, classes := setupSelectiveHostOwners(t)
			c := f.controller
			c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
			https := trafficv1.ProtocolMatch{TCP: &trafficv1.PortProtocol{DestinationPort: &trafficv1.Port{Number: ptr.To[int32](443)}}}
			tcp := trafficv1.ProtocolMatch{TCP: &trafficv1.PortProtocol{}}
			err := assertInNetNS(netns, func(g gomega.Gomega) error {
				selectProtocols := func(protocols ...trafficv1.ProtocolMatch) {
					class := classes["one"].DeepCopy()
					class.Spec.Matches[0].Protocols = protocols
					g.Expect(f.classes.Informer().GetStore().Update(class)).To(gomega.Succeed(), "update selected protocols")
				}
				selectProtocols(https)
				g.Expect(c.syncEIP(t.Context(), "one")).To(gomega.Succeed(), "install TCP/443 first")
				selectProtocols(https, tcp)
				g.Expect(c.syncEIP(t.Context(), "one")).To(gomega.Succeed(), "also steer all TCP")
				selectProtocols(https)
				installed := func() []netlink.Rule {
					rules, err := netlink.RuleListFiltered(netlink.FAMILY_V4, &netlink.Rule{Priority: ruleTrafficPriority}, netlink.RT_FILTER_PRIORITY)
					g.Expect(err).NotTo(gomega.HaveOccurred(), "read selective steering")
					return rules
				}
				// Recreate the kernel state after both deletes, then deny only restoration.
				removeBoth := func() iprulemanager.IPRule {
					before := installed()
					g.Expect(before).To(gomega.HaveLen(2), "start with both TCP rules")
					for i := range before {
						g.Expect(netlink.RuleDel(&before[i])).To(gomega.Succeed(), "remove TCP rule in kernel order")
					}
					broad := iprulemanager.IPRuleFromNetlinkRule(&before[1])
					g.Expect(broad.Dport.Set).To(gomega.BeFalse(), "all TCP follows TCP/443")
					return broad
				}
				const broadSNAT = "meta l4proto tcp snat ip to 5.5.5.100"
				switch mode {
				case "restart":
					c = f.newController(t, g)
					g.Expect(c.repairNode(t.Context())).To(gomega.Succeed(), "adopt TCP/443 and remove stale TCP")
				case "retry":
					err := withoutNetAdmin(func() error { return c.syncEIP(t.Context(), "one") })
					g.Expect(err).To(gomega.MatchError(errSelectiveCleanup), "keep the claim when steering cannot be withdrawn")
				case "restore", "revert":
					removeBoth()
					err := withoutNetAdmin(func() error { return c.syncEIP(t.Context(), "one") })
					g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("restore retained IP rule")), "fail restoring TCP/443")
					if mode == "revert" {
						selectProtocols(https, tcp)
						err = withoutNetAdmin(func() error { return c.syncEIP(t.Context(), "one") })
						g.Expect(err).To(gomega.MatchError(errSelectiveCleanup), "retry until both desired rules are installed")
						g.Expect(c.syncEIP(t.Context(), "one")).To(gomega.Succeed(), "revert the selector before withdrawal completes")
						g.Expect(installed()).To(gomega.HaveLen(2), "restore both desired rules immediately")
						g.Expect(f.nft.Dump()).To(gomega.ContainSubstring(broadSNAT), "keep all-TCP SNAT")
						selectProtocols(https)
					}
				case "rollback":
					broad := removeBoth()
					applied, ok := c.cache.Load("one")
					g.Expect(ok).To(gomega.BeTrue(), "load the active owner")
					err := withoutNetAdmin(func() error {
						return c.rollbackSelectiveIPRules(t.Context(), "one", applied, []iprulemanager.IPRule{broad})
					})
					g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("restore retained IP rule")), "fail after withdrawing all-TCP SNAT")
					g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring(broadSNAT), "withdraw all-TCP SNAT before rollback")
					g.Expect(c.ruleManager.OwnPriority(ruleTrafficPriority)).To(gomega.Succeed(), "reconcile rules before the owner retries")
					repaired := installed()
					g.Expect(repaired).To(gomega.HaveLen(1), "do not reinstall steering without SNAT")
					g.Expect(repaired[0].Dport).To(gomega.Equal(netlink.NewRulePortRange(443, 443)), "repair TCP/443 during reconciliation")
				}
				if mode != "restart" {
					g.Expect(c.syncEIP(t.Context(), "one")).To(gomega.Succeed(), "finish withdrawing all TCP")
				}
				g.Expect(c.ruleOwners["one"]).To(gomega.HaveLen(1), "release only the all-TCP claim")
				rules := installed()
				g.Expect(rules).To(gomega.HaveLen(1), "keep only HTTPS steering")
				g.Expect(rules[0].Dport).To(gomega.Equal(netlink.NewRulePortRange(443, 443)), "preserve the specific rule")
				g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("tcp dport 443 snat ip to 5.5.5.100"), "retain matching SNAT")
				g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring(broadSNAT), "retire all-TCP SNAT")
				return nil
			})
			gomega.NewWithT(t).Expect(err).NotTo(gomega.HaveOccurred(), "narrow one owner's traffic in the host namespace")
		})
	}
}
