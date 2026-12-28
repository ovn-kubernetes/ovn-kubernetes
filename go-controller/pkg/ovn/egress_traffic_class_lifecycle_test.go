// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	eipv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1"
	trafficv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kube"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	addressset "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/address_set"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/syncmap"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func TestSelectiveEgressReconciliation(t *testing.T) {
	for _, family := range []string{"IPv4", "IPv6", "dual-stack"} {
		for _, topology := range []string{"default", types.Layer2Topology, types.Layer3Topology} {
			t.Run(fmt.Sprintf("%s/%s", topology, family), func(t *testing.T) {
				f := newSelectiveEgressFixture(t, topology, family)
				f.testSelectionAndResolutionRetry()
				f.testProgramming()
				f.testSelectorRetry()
				f.testInvalidSelectors()
				if f.dualStack {
					f.testFamilyChange()
					return
				}
				if f.network.IsDefault() {
					f.testRemotePod()
				}
				f.testConflictRecovery()
				f.testClassUpdates()
				f.testPodIPReplacement()
				f.testStartupRepair()
				f.testGateDisableAndNetworkCleanup()
			})
		}
	}
}

// The phases share one fixture to exercise the lifecycle in the same order as the controller events.
type selectiveEgressFixture struct {
	t *testing.T
	g *gomega.WithT

	ipv6, dualStack bool
	topology        string
	family          string
	podPrefix       string
	podMask         string
	joinIP          string
	cidr            string
	l4CIDR          string
	nadKey          string

	network            util.NetInfo
	pod                *corev1.Pod
	node               *corev1.Node
	podIPs             []*net.IPNet
	mac                net.HardwareAddr
	one, two, fallback *eipv1.EgressIP
	class, peerClass   *trafficv1.TrafficClass

	router, gateway string

	nb             libovsdbclient.Client
	watchFactory   *factory.WatchFactory
	addressSets    addressset.AddressSetFactory
	portCache      *PortCache
	networkManager *networkmanager.FakeNetworkManager
	controller     *EgressIPController
}

func newSelectiveEgressFixture(t *testing.T, topologyCase, familyMode string) *selectiveEgressFixture {
	t.Helper()
	ipv6, dualStack := familyMode == "IPv6", familyMode == "dual-stack"
	topology := topologyCase
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "prepare test configuration")
	t.Cleanup(func() { _ = config.PrepareTestConfig() })
	config.IPv4Mode, config.IPv6Mode = !ipv6, ipv6 || dualStack
	config.OVNKubernetesFeature.EnableEgressIP = true
	config.OVNKubernetesFeature.EnableTrafficClass = true
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	podPrefix, podMask, primarySubnet := "10.128.0.", "/24", "20.128.0.0/16"
	externalPrefix, externalMask, joinIP, gatewayIP := "198.51.100.", "/24", "100.64.0.2/16", "198.51.100.254"
	cidr, l4CIDR, family := "203.0.113.0/24", "192.0.2.0/24", "ip4"
	if ipv6 {
		podPrefix, podMask, primarySubnet = "fd10::", "/64", "fd20::/48"
		externalPrefix, externalMask, joinIP, gatewayIP = "2001:db8:1::", "/64", "fd98::2/64", "2001:db8:1::fe"
		cidr, l4CIDR, family = "2001:db8:100::/64", "2001:db8:101::/64", "ip6"
	}
	if dualStack {
		primarySubnet += ",fd20::/48"
	}
	var ni util.NetInfo = &util.DefaultNetInfo{}
	nadKey := types.DefaultNetworkName
	if topology != "default" {
		nad := &nadapi.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Name: "blue", Namespace: "work"}, Spec: nadapi.NetworkAttachmentDefinitionSpec{Config: fmt.Sprintf(`{"cniVersion":"0.4.0","type":"ovn-k8s-cni-overlay","name":"blue","netAttachDefName":"work/blue","topology":%q,"role":"primary","subnets":%q}`, topology, primarySubnet)}}
		var err error
		ni, err = util.ParseNADInfo(nad)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "parse the primary network attachment")
		nadKey = "work/blue"
	}
	if ni.IsUserDefinedNetwork() {
		podPrefix = "20.128.0."
		if ipv6 {
			podPrefix = "fd20::"
		}
	}
	pod := ovntest.NewPodWithLabels("work", "pod", "node", podPrefix+"10", map[string]string{"app": "test"})
	ips := ovntest.MustParseIPNets(podPrefix + "10" + podMask)
	if dualStack {
		v6Pod := "fd10::10/64"
		if ni.IsUserDefinedNetwork() {
			v6Pod = "fd20::10/64"
		}
		ips = append(ips, ovntest.MustParseIPNets(v6Pod)...)
	}

	mac, _ := net.ParseMAC("0a:58:0a:80:00:0a")
	var err error
	pod.Annotations, err = util.MarshalPodAnnotation(nil, &util.PodAnnotation{IPs: ips, MAC: mac, Role: types.NetworkRolePrimary}, nadKey)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "annotate the test pod network")
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Annotations: map[string]string{
		"k8s.ovn.org/node-primary-ifaddr": fmt.Sprintf(`{%q:%q}`, map[bool]string{false: "ipv4", true: "ipv6"}[ipv6], externalPrefix+"2"+externalMask),
		util.OVNNodeHostCIDRs:             fmt.Sprintf(`[%q]`, externalPrefix+"2"+externalMask),
		"k8s.ovn.org/node-chassis-id":     "chassis",
		util.OvnNodeID:                    fmt.Sprint(types.MinNodeID),
		util.OvnNodeL3GatewayConfig:       fmt.Sprintf(`{"default":{"mode":"shared","interface-id":"node","mac-address":"0a:58:c6:33:64:02","ip-addresses":[%q],"next-hops":[%q],"node-port-enable":"true"}}`, externalPrefix+"2"+externalMask, gatewayIP),
	}}}
	if dualStack {
		node.Annotations["k8s.ovn.org/node-primary-ifaddr"] = `{"ipv4":"198.51.100.2/24","ipv6":"2001:db8:1::2/64"}`
		node.Annotations[util.OVNNodeHostCIDRs] = `["198.51.100.2/24","2001:db8:1::2/64"]`
		node.Annotations[util.OvnNodeL3GatewayConfig] = `{"default":{"mode":"shared","interface-id":"node","mac-address":"0a:58:c6:33:64:02","ip-addresses":["198.51.100.2/24","2001:db8:1::2/64"],"next-hops":["198.51.100.254","2001:db8:1::fe"],"node-port-enable":"true"}}`
	}
	one := &eipv1.EgressIP{ObjectMeta: metav1.ObjectMeta{Name: "one", Annotations: map[string]string{util.EgressIPMarkAnnotation: "50001"}}, Spec: eipv1.EgressIPSpec{TrafficSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"traffic": "one"}}}, Status: eipv1.EgressIPStatus{Items: []eipv1.EgressIPStatusItem{{Node: "node", EgressIP: externalPrefix + "10"}}}}
	two := one.DeepCopy()
	two.Name = "two"
	two.Annotations[util.EgressIPMarkAnnotation] = "50002"
	two.Spec.TrafficSelector.MatchLabels["traffic"] = "two"
	two.Status.Items[0].EgressIP = externalPrefix + "11"
	fallback := one.DeepCopy()
	fallback.Name = "fallback"
	fallback.Annotations[util.EgressIPMarkAnnotation] = "50003"
	fallback.Spec.TrafficSelector = nil
	fallback.Status.Items[0].EgressIP = externalPrefix + "12"
	class := &trafficv1.TrafficClass{ObjectMeta: metav1.ObjectMeta{Name: "one", Labels: map[string]string{"traffic": "one"}}, Spec: trafficv1.TrafficClassSpec{Matches: []trafficv1.TrafficMatch{
		{DestinationCIDR: cidr},
		{DestinationCIDR: l4CIDR, Protocols: []trafficv1.ProtocolMatch{{UDP: &trafficv1.PortProtocol{SourcePort: &trafficv1.Port{Range: &trafficv1.PortRange{Start: 16384, End: 32767}}}}}},
	}}}
	peerClass := class.DeepCopy()
	peerClass.Name = "two"
	peerClass.Labels["traffic"] = "two"
	peerClass.Spec.Matches = []trafficv1.TrafficMatch{{DestinationCIDR: l4CIDR, Protocols: []trafficv1.ProtocolMatch{{TCP: &trafficv1.PortProtocol{DestinationPort: &trafficv1.Port{Number: ptr.To[int32](22)}}}}}}
	if dualStack {
		two.Status.Items[0].EgressIP = "2001:db8:1::11"
		peerClass.Spec.Matches[0].DestinationCIDR = "2001:db8:101::/64"
		class.Spec.Matches = append(class.Spec.Matches, trafficv1.TrafficMatch{DestinationCIDR: "2001:db8:100::/64"})
	}
	clients := util.GetOVNClientset().GetOVNKubeControllerClientset()
	wf, err := factory.NewOVNKubeControllerWatchFactory(clients, "node")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the controller watch factory")
	t.Cleanup(wf.Shutdown)
	for _, eip := range []*eipv1.EgressIP{one, two, fallback} {
		g.Expect(wf.EgressIPInformer().Informer().GetStore().Add(eip)).To(gomega.Succeed(), "cache the test EgressIP")
	}
	g.Expect(wf.TrafficClassInformer().Informer().GetStore().Add(class)).To(gomega.Succeed(), "cache the test TrafficClass")
	g.Expect(wf.TrafficClassInformer().Informer().GetStore().Add(peerClass)).To(gomega.Succeed(), "cache the test TrafficClass")
	g.Expect(wf.PodCoreInformer().Informer().GetStore().Add(pod)).To(gomega.Succeed(), "cache the test pod")
	g.Expect(wf.NamespaceCoreInformer().Informer().GetStore().Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "work", Labels: map[string]string{corev1.LabelMetadataName: "work"}}})).To(gomega.Succeed(), "cache the test namespace")
	g.Expect(wf.NodeCoreInformer().Informer().GetStore().Add(node)).To(gomega.Succeed(), "cache the test node")
	router := ni.GetNetworkScopedClusterRouterName()
	gateway := ni.GetNetworkScopedGWRouterName("node")
	joinNetworks := []string{joinIP}
	if dualStack {
		joinNetworks = append(joinNetworks, "fd98::2/64")
	}
	nbData := []libovsdbtest.TestData{&nbdb.LogicalRouter{Name: gateway, UUID: "gw", Ports: []string{"rtoj"}}, &nbdb.LogicalRouterPort{UUID: "rtoj", Name: types.GWRouterToJoinSwitchPrefix + gateway, Networks: joinNetworks}}
	if router != gateway {
		nbData = append(nbData, &nbdb.LogicalRouter{Name: router, UUID: "cr"})
	}
	nb, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: nbData}, nil)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the northbound test database")
	t.Cleanup(cleanup.Cleanup)
	asf := addressset.NewOvnAddressSetFactory(nb, !ipv6, ipv6 || dualStack)
	_, err = asf.EnsureAddressSet(getEgressIPAddrSetDbIDs(EgressIPServedPodsAddrSetName, ni.GetNetworkName(), types.DefaultNetworkControllerName))
	g.Expect(err).NotTo(gomega.HaveOccurred(), "initialize the served-pod address set")
	stopPortCache := make(chan struct{})
	t.Cleanup(func() { close(stopPortCache) })
	pc := NewPortCache(stopPortCache)
	pc.add(pod, "", nadKey, ni.GetNetworkName(), "", mac, ips)
	nm := &networkmanager.FakeNetworkManager{PrimaryNetworks: map[string]util.NetInfo{"work": ni}, NADNetworks: map[string]util.NetInfo{nadKey: ni}}
	e := NewEIPController(nb, &kube.KubeOVN{EIPClient: clients.EgressIPClient}, wf, record.NewFakeRecorder(10), pc, nm, asf, nil, !ipv6, ipv6 || dualStack, "node", types.DefaultNetworkControllerName)
	t.Cleanup(e.StopNADReconciler)
	g.Expect(e.SyncNodeCache()).To(gomega.Succeed(), "populate the controller node cache")
	f := &selectiveEgressFixture{
		t: t, g: g, ipv6: ipv6, dualStack: dualStack, topology: topology,
		podPrefix: podPrefix, podMask: podMask, joinIP: joinIP, cidr: cidr, l4CIDR: l4CIDR, family: family, nadKey: nadKey,
		network: ni, pod: pod, node: node, podIPs: ips, mac: mac, router: router, gateway: gateway,
		one: one, two: two, fallback: fallback, class: class, peerClass: peerClass,
		nb: nb, watchFactory: wf, addressSets: asf, portCache: pc, networkManager: nm, controller: e,
	}
	f.restartNetwork()
	return f
}

func (f *selectiveEgressFixture) destinationSetIDs(owner string) *libovsdbops.DbObjectIDs {
	traffic, ok := f.controller.trafficMatches.Load(owner)
	f.g.Expect(ok).To(gomega.BeTrue(), "resolve the staged destination set for %s", owner)
	return getEgressIPDestNetworksAddrSetDbIDs(traffic.(egressTrafficMatches).addressSetName, f.controller.controllerName)
}

func (f *selectiveEgressFixture) restartNetwork() {
	f.t.Helper()
	f.controller.UnregisterNetwork(f.network.GetNetworkName())
	f.controller.ensureNetworkPending(f.network.GetNetworkName())
	f.g.Expect(f.controller.SyncNetworkReady(f.network.GetNetworkName())).To(gomega.Succeed(), "repair resources for the active network")
}

func (f *selectiveEgressFixture) assertGatewayMarks(expected int) {
	f.t.Helper()
	marks, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.gateway, func(p *nbdb.LogicalRouterPolicy) bool { return isEgressIPMarkPriority(p.Priority) })
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list gateway mark policies")
	if f.topology == "default" {
		f.g.Expect(marks).To(gomega.BeEmpty())
		return
	}
	f.g.Expect(marks).To(gomega.HaveLen(expected))
	for _, mark := range marks {
		f.g.Expect(mark.Match).To(gomega.ContainSubstring("pkt.mark == 0"))
		name, _ := getEIPLRPObjK8MetaData(mark.ExternalIDs)
		owner, err := f.watchFactory.GetEgressIP(name)
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the mark policy owner")
		traffic, err := f.controller.egressTrafficMatchesFor(owner)
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the mark policy owner traffic match")
		ipv6 := mark.ExternalIDs[libovsdbops.IPFamilyKey.String()] == string(getEIPIPFamily(true))
		match := traffic.match(ipv6)
		f.g.Expect(mark.Priority).To(gomega.Equal(egressIPMarkPriority(match)))
		if match == "" {
			index := slices.IndexFunc(f.podIPs, func(ip *net.IPNet) bool { return (ip.IP.To4() == nil) == ipv6 })
			f.g.Expect(index).To(gomega.BeNumerically(">=", 0), "find the pod IP for the catch-all mark family")
			f.g.Expect(mark.Match).To(gomega.Equal(fmt.Sprintf("%s.src == %s && pkt.mark == 0", ipFamilyName(ipv6), f.podIPs[index].IP)), "match only the pod source and unmarked traffic")
		} else {
			f.g.Expect(mark.Match).To(gomega.HaveSuffix(match), "keep the selective destination match")
		}
	}
}

func (f *selectiveEgressFixture) assertServedPodIPs(expected []*net.IPNet) {
	f.t.Helper()
	served, err := f.addressSets.GetAddressSet(getEgressIPAddrSetDbIDs(EgressIPServedPodsAddrSetName, f.network.GetNetworkName(), f.controller.controllerName))
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the served-pod address set")
	v4, v6 := served.GetAddresses()
	var want []string
	for _, ip := range expected {
		want = append(want, ip.IP.String())
	}
	f.g.Expect(append(v4, v6...)).To(gomega.ConsistOf(want), "served pod addresses must outlive individual owners")
}

func (f *selectiveEgressFixture) assertOwners(expected int) {
	f.t.Helper()
	policies, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool { return isEgressIPReroutePriority(p.Priority) })
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list owner reroute policies")
	f.g.Expect(policies).To(gomega.HaveLen(expected))
	for _, policy := range policies {
		name, _ := getEIPLRPObjK8MetaData(policy.ExternalIDs)
		if name == "fallback" {
			f.g.Expect(policy.Priority).To(gomega.Equal(types.EgressIPCatchAllReroutePriority))
			f.g.Expect(policy.Match).To(gomega.Equal(f.family + ".src == " + f.podIPs[0].IP.String()))
		} else {
			f.g.Expect(policy.Priority).To(gomega.Equal(types.EgressIPSelectiveReroutePriority))
			f.g.Expect(policy.Match).To(gomega.ContainSubstring(" && ("))
		}
		if f.network.IsUserDefinedNetwork() {
			f.g.Expect(policy.Options["pkt_mark"]).NotTo(gomega.BeEmpty())
		}
	}
	podKey := getPodKey(f.pod)
	state, found := f.controller.podAssignment.Load(podKey)
	f.g.Expect(found).To(gomega.BeTrue(), "find pod assignment for %s with %d owners", podKey, expected)
	f.g.Expect(state.activeEgressIPs).To(gomega.HaveLen(expected))
	f.assertGatewayMarks(expected)
	f.assertServedPodIPs(f.podIPs)
}

func (f *selectiveEgressFixture) testSelectionAndResolutionRetry() {
	// A new pod has no applied state; rejecting an owner must not create any.
	f.controller.podAssignment.Delete(getPodKey(f.pod))
	unselected := f.one.DeepCopy()
	unselected.Spec.PodSelector.MatchLabels = map[string]string{"unmatched": "pod"}
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(unselected)).To(gomega.Succeed(), "update the cached EgressIP")
	f.g.Expect(f.controller.addPodEgressIPAssignmentsWithLock(f.network, unselected, unselected.Status.Items,
		getEgressIPPktMark(unselected.Name, unselected.Annotations), f.pod, nil)).To(gomega.Succeed(), "evaluate the pod against the cached owner")
	_, hasPodState := f.controller.podAssignment.Load(getPodKey(f.pod))
	f.g.Expect(hasPodState).To(gomega.BeFalse(), "leave an unselected pod without applied state")
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(f.one)).To(gomega.Succeed(), "update the cached EgressIP")
	// A status update must recover if traffic resolution failed on the add event.
	unassigned := f.one.DeepCopy()
	unassigned.Status.Items = nil
	f.controller.trafficMatches.Delete(f.one.Name)
	f.controller.addressSetFactory = &failingTrafficAddressSets{AddressSetFactory: f.addressSets, failNew: true}
	f.g.Expect(f.controller.reconcileEgressIP(nil, unassigned)).To(gomega.MatchError(gomega.ContainSubstring("injected traffic address-set failure")))
	f.g.Expect(f.controller.reconcileEgressIP(unassigned, f.one)).To(gomega.Succeed(), "reconcile EgressIP assignments")
	traffic, err := f.controller.egressTrafficMatchesFor(f.one)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "stage traffic on the status update")
	f.g.Expect(traffic.selective()).To(gomega.BeTrue(), "restore the selective match before the next add")
	state, found := f.controller.podAssignment.Load(getPodKey(f.pod))
	f.g.Expect(found).To(gomega.BeTrue(), "restore the applied pod on the status update")
	f.g.Expect(state.activeEgressIPs).To(gomega.HaveKey(f.one.Name), "install the owner's assignment on the status update")
	f.g.Expect(f.reroutes(f.one.Name)).To(gomega.HaveLen(1), "install the owner's policy on the status update")
	f.controller.addressSetFactory = f.addressSets
	for _, owner := range []*eipv1.EgressIP{f.fallback, f.one, f.two} {
		f.g.Expect(f.controller.reconcileEgressIP(nil, owner)).To(gomega.Succeed(), "reconcile EgressIP assignments")
	}
	f.assertOwners(3)
}

func (f *selectiveEgressFixture) testProgramming() {
	// Empty namespace selectors also match namespaces with only the API-server name label.
	f.g.Expect(f.controller.deletePodEgressIPAssignmentsUsingCache(f.one.Name, f.pod, false)).To(gomega.Succeed(), "remove the cached owner pod assignments")
	f.assertOwners(2)
	f.g.Expect(f.controller.reconcileEgressIPPod(nil, f.pod)).To(gomega.Succeed(), "reconcile all owners for the pod")
	f.assertOwners(3)
	for _, owner := range []*eipv1.EgressIP{f.one, f.two} {
		as, err := f.addressSets.GetAddressSet(f.destinationSetIDs(owner.Name))
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the owner destination address set")
		v4Name, v6Name := as.GetASHashNames()
		var wantV4, wantV6 []string
		if owner.Name == f.one.Name {
			if !f.ipv6 {
				wantV4 = []string{f.cidr}
			}
			if f.ipv6 || f.dualStack {
				wantV6 = []string{"2001:db8:100::/64"}
			}
		}
		v4, v6 := as.GetAddresses()
		f.g.Expect(v4).To(gomega.ConsistOf(wantV4), "store only IPv4 CIDR-only destinations for %s", owner.Name)
		f.g.Expect(v6).To(gomega.ConsistOf(wantV6), "store only IPv6 CIDR-only destinations for %s", owner.Name)
		ownerFamily, ownerPodIP, ownerL4CIDR := f.family, f.podIPs[0].IP.String(), f.l4CIDR
		ownerIPv6 := f.ipv6 || f.dualStack && owner.Name == f.two.Name
		if f.dualStack && owner.Name == f.two.Name {
			ownerFamily, ownerPodIP, ownerL4CIDR = "ip6", f.podIPs[1].IP.String(), "2001:db8:101::/64"
		}
		asName := v4Name
		if ownerIPv6 {
			asName = v6Name
		}
		l4 := "udp && (udp.src >= 16384 && udp.src <= 32767)"
		if owner.Name == f.two.Name {
			l4 = "tcp && tcp.dst == 22"
		}
		want := fmt.Sprintf("(%s.dst == $%s || (%s.dst == %s && %s))", ownerFamily, asName, ownerFamily, ownerL4CIDR, l4)
		policies, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
			name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
			return name == owner.Name && isEgressIPReroutePriority(p.Priority)
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list owner reroute policies after reconciliation")
		f.g.Expect(policies).To(gomega.HaveLen(1))
		f.g.Expect(policies[0].Match).To(gomega.Equal(ownerFamily + ".src == " + ownerPodIP + " && " + want))
		if f.network.IsUserDefinedNetwork() && (f.topology == types.Layer3Topology || f.topology == types.Layer2Topology) {
			marks, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.gateway, func(p *nbdb.LogicalRouterPolicy) bool {
				name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
				return name == owner.Name && isEgressIPMarkPriority(p.Priority)
			})
			f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list owner gateway mark policies")
			f.g.Expect(marks).To(gomega.HaveLen(1))
			f.g.Expect(marks[0].Match).To(gomega.Equal(ownerFamily + ".src == " + ownerPodIP + " && pkt.mark == 0 && " + want))
			f.g.Expect(marks[0].Priority).To(gomega.Equal(types.EgressIPSelectiveSNATMarkPriority))
			f.g.Expect(marks[0].Options["pkt_mark"]).To(gomega.Equal(owner.Annotations[util.EgressIPMarkAnnotation]))
		}
		if f.network.IsDefault() {
			nats, err := libovsdbops.FindNATsWithPredicate(f.nb, func(n *nbdb.NAT) bool {
				name, _ := getEIPLRPObjK8MetaData(n.ExternalIDs)
				return name == owner.Name
			})
			f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list owner NAT rules")
			f.g.Expect(nats).To(gomega.HaveLen(1))
			f.g.Expect(nats[0].Match).To(gomega.Equal(want))
			f.g.Expect(nats[0].Priority).To(gomega.Equal(types.EgressIPSelectiveNATPriority))
		}
	}
	if f.network.IsDefault() {
		nats, err := libovsdbops.FindNATsWithPredicate(f.nb, func(n *nbdb.NAT) bool { return n.Type == nbdb.NATTypeSNAT })
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list cluster-default SNAT rules")
		f.g.Expect(nats).To(gomega.HaveLen(3), "find one SNAT rule per owner")
		fallback := slices.DeleteFunc(nats, func(n *nbdb.NAT) bool {
			owner, _ := getEIPLRPObjK8MetaData(n.ExternalIDs)
			return owner != f.fallback.Name
		})
		f.g.Expect(fallback).To(gomega.HaveLen(1), "find one catch-all SNAT rule")
		f.g.Expect(fallback[0].Match).To(gomega.BeEmpty(), "leave fallback SNAT unfiltered")
		f.g.Expect(fallback[0].Priority).To(gomega.BeZero(), "keep fallback below selective SNAT")
		f.g.Expect(fallback[0].ExternalIP).To(gomega.Equal(f.fallback.Status.Items[0].EgressIP), "use the assigned catch-all address")
	}
}

func (f *selectiveEgressFixture) testSelectorRetry() {
	// Pod retries can observe a selector edit before its EgressIP handler runs.
	pendingCatchAll := f.one.DeepCopy()
	pendingCatchAll.Spec.TrafficSelector = nil
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(pendingCatchAll)).To(gomega.Succeed(), "update the cached EgressIP")
	applied, _ := f.controller.podAssignment.Load(getPodKey(f.pod))
	f.g.Expect(applied.activeEgressIPs[f.one.Name].traffic.selective()).To(gomega.BeTrue(), "retain the selective snapshot until reconciliation")
	// Retire stale applied traffic even while the pod's port cache entry is unavailable.
	f.portCache.remove(f.pod, f.nadKey)
	f.g.Expect(f.controller.addPodEgressIPAssignmentsWithLock(f.network, pendingCatchAll, pendingCatchAll.Status.Items,
		getEgressIPPktMark(pendingCatchAll.Name, pendingCatchAll.Annotations), f.pod, nil)).To(gomega.Succeed(), "reconcile the new catch-all against the pod")
	f.assertOwners(2)
	f.portCache.add(f.pod, "", f.nadKey, f.network.GetNetworkName(), "", f.mac, f.podIPs)
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(f.one)).To(gomega.Succeed(), "update the cached EgressIP")
	f.g.Expect(f.controller.addPodEgressIPAssignmentsWithLock(f.network, f.one, f.one.Status.Items, getEgressIPPktMark(f.one.Name, f.one.Annotations), f.pod, nil)).To(gomega.Succeed(), "apply the owner pod assignments")
	f.assertOwners(3)
}

func (f *selectiveEgressFixture) testInvalidSelectors() {
	// Invalid legacy selectors withdraw the owner, including at startup.
	for _, selector := range []*metav1.LabelSelector{
		{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "class", Operator: "Invalid"}}}, {},
	} {
		invalid := f.one.DeepCopy()
		invalid.Spec.TrafficSelector = selector
		f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(invalid)).To(gomega.Succeed(), "update the cached EgressIP")
		f.g.Expect(f.controller.reconcileEgressIP(f.one, invalid)).To(gomega.Succeed(), "reconcile EgressIP assignments")
		f.assertOwners(2)
		f.restartNetwork()
		f.g.Expect(f.controller.reconcileTrafficClass(f.class)).To(gomega.Succeed(), "apply TrafficClass selection changes")
		as, err := f.addressSets.GetAddressSet(f.destinationSetIDs(f.one.Name))
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the destination set after resolution retry")
		v4, v6 := as.GetAddresses()
		f.g.Expect(append(v4, v6...)).To(gomega.BeEmpty())
		v4Name, v6Name := as.GetASHashNames()
		asName := v4Name
		if f.ipv6 {
			asName = v6Name
		}
		traffic, err := f.controller.egressTrafficMatchesFor(invalid)
		match := traffic.match(f.ipv6)
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the resolved owner traffic match")
		f.g.Expect(match).To(gomega.Equal(fmt.Sprintf("(%s.dst == $%s)", f.family, asName)))
		f.assertOwners(2)
		state, _ := f.controller.podAssignment.Load(getPodKey(f.pod))
		f.g.Expect(state.activeEgressIPs).NotTo(gomega.HaveKey(f.one.Name))
		f.g.Expect(state.standbyEgressIPNames.Has(f.one.Name)).To(gomega.BeFalse(), "keep invalid selective owners out of the standby set")
		policies, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(f.nb, func(p *nbdb.LogicalRouterPolicy) bool {
			name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
			return name == f.one.Name
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list policies after invalid selection")
		f.g.Expect(policies).To(gomega.BeEmpty())
		nats, err := libovsdbops.FindNATsWithPredicate(f.nb, func(n *nbdb.NAT) bool {
			name, _ := getEIPLRPObjK8MetaData(n.ExternalIDs)
			return name == f.one.Name
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list NATs after invalid selection")
		f.g.Expect(nats).To(gomega.BeEmpty())
		f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(f.one)).To(gomega.Succeed(), "update the cached EgressIP")
		f.g.Expect(f.controller.reconcileEgressIP(invalid, f.one)).To(gomega.Succeed(), "reconcile EgressIP assignments")
		f.assertOwners(3)
	}
}

func (f *selectiveEgressFixture) testFamilyChange() {
	f.restartNetwork()
	f.assertOwners(3)
	// Change the actual assignment family while both pod families are present.
	updated := f.one.DeepCopy()
	updated.Status.Items[0].EgressIP = "2001:db8:1::10"
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(updated)).To(gomega.Succeed(), "update the cached EgressIP")
	f.g.Expect(f.controller.reconcileEgressIP(f.one, updated)).To(gomega.Succeed(), "reconcile EgressIP assignments")
	policies, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
		name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
		return name == f.one.Name && isEgressIPReroutePriority(p.Priority)
	})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list policies after owner update")
	f.g.Expect(policies).To(gomega.HaveLen(1))
	f.g.Expect(policies[0].Match).To(gomega.HavePrefix("ip6.src == " + f.podIPs[1].IP.String() + " && "))
	f.assertOwners(3)
	if f.network.IsDefault() {
		// Reassign through the real EgressIP handler to a remote egress node.
		remote := f.node.DeepCopy()
		remote.Name = "remote"
		remote.Annotations["k8s.ovn.org/node-transit-switch-port-ifaddr"] = `{"ipv4":"100.88.0.3/16","ipv6":"fd97::3/64"}`
		f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(remote)).To(gomega.Succeed(), "cache the test node")
		f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "populate the controller node cache")
		moved := updated.DeepCopy()
		moved.Status.Items[0].Node = remote.Name
		f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(moved)).To(gomega.Succeed(), "update the cached EgressIP")
		f.g.Expect(f.controller.reconcileEgressIP(updated, moved)).To(gomega.Succeed(), "reconcile EgressIP assignments")
		policies, err = libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
			name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
			return name == f.one.Name && isEgressIPReroutePriority(p.Priority)
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list policies after owner reassignment")
		f.g.Expect(policies).To(gomega.HaveLen(1))
		f.g.Expect(policies[0].Nexthops).To(gomega.Equal([]string{"fd97::3"}))
		f.assertOwners(3)
	}
}

func (f *selectiveEgressFixture) testRemotePod() {
	// A remote pod needs filtered steering in the egress node's zone too.
	remote := f.node.DeepCopy()
	remote.Name = "remote-pod-node"
	remote.Annotations["k8s.ovn.org/node-transit-switch-port-ifaddr"] = `{"ipv4":"100.88.0.3/16","ipv6":"fd97::3/64"}`
	f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(remote)).To(gomega.Succeed(), "cache the test node")
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "populate the controller node cache")
	remotePod := f.pod.DeepCopy()
	remotePod.Spec.NodeName = remote.Name
	traffic, err := f.controller.egressTrafficMatchesFor(f.one)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get traffic matches before moving the pod")
	state, found := f.controller.podAssignment.Load(getPodKey(f.pod))
	f.g.Expect(found).To(gomega.BeTrue(), "read the original pod assignment")
	assignment := state.activeEgressIPs[f.one.Name]
	f.g.Expect(assignment).NotTo(gomega.BeNil(), "read the original owner's assignment")
	f.g.Expect(f.controller.deletePodEgressIPAssignment(f.network, f.one.Name, f.one.Status.Items[0], f.pod, assignment, nil)).To(gomega.Succeed(), "remove the pod assignment status")
	applied := assignment.egressStatuses
	f.g.Expect(f.controller.addPodEgressIPAssignment(f.network, f.one.Name, f.one.Status.Items[0], getEgressIPPktMark(f.one.Name, f.one.Annotations), remotePod, f.podIPs, traffic, applied)).To(gomega.Succeed(), "apply the pod assignment status")
	filtered, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
		name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
		return name == f.one.Name && p.Priority == types.EgressIPSelectiveReroutePriority
	})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list policies after moving the pod")
	f.g.Expect(filtered).To(gomega.HaveLen(1))
	f.g.Expect(filtered[0].Match).To(gomega.Equal(fmt.Sprintf("%s.src == %s && %s", f.family, f.podIPs[0].IP, traffic.match(f.ipv6))), "retain the remote pod source and selective destination match")
	f.g.Expect(filtered[0].Nexthops).To(gomega.Equal([]string{strings.Split(f.joinIP, "/")[0]}))
	f.g.Expect(f.controller.deletePodEgressIPAssignment(f.network, f.one.Name, f.one.Status.Items[0], remotePod, assignment, nil)).To(gomega.Succeed(), "remove the pod assignment status")
	f.g.Expect(f.controller.addPodEgressIPAssignment(f.network, f.one.Name, f.one.Status.Items[0], getEgressIPPktMark(f.one.Name, f.one.Annotations), f.pod, f.podIPs, traffic, applied)).To(gomega.Succeed(), "apply the pod assignment status")
}

func (f *selectiveEgressFixture) testConflictRecovery() {
	// An overlap withdraws the losing owner's whole assignment and can recover.
	originalPeer := f.peerClass.DeepCopy()
	f.peerClass = f.peerClass.DeepCopy()
	f.peerClass.Spec.Matches = append(f.peerClass.Spec.Matches, trafficv1.TrafficMatch{DestinationCIDR: f.cidr})
	f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Update(f.peerClass)).To(gomega.Succeed(), "update the cached TrafficClass")
	f.g.Expect(f.controller.reconcileTrafficClass(f.peerClass)).To(gomega.Succeed(), "apply TrafficClass selection changes")
	assertWinner := func() {
		f.assertOwners(2)
		state, _ := f.controller.podAssignment.Load(getPodKey(f.pod))
		f.g.Expect(state.activeEgressIPs).To(gomega.HaveKey(f.one.Name), "keep the oldest selective owner")
		f.g.Expect(state.activeEgressIPs).To(gomega.HaveKey(f.fallback.Name), "keep the catch-all owner")
		policies, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(f.nb, func(policy *nbdb.LogicalRouterPolicy) bool {
			owner, _ := getEIPLRPObjK8MetaData(policy.ExternalIDs)
			return owner == f.two.Name
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list policies for the losing owner")
		f.g.Expect(policies).To(gomega.BeEmpty(), "remove reroute and mark policies for the losing owner")
		nats, err := libovsdbops.FindNATsWithPredicate(f.nb, func(nat *nbdb.NAT) bool {
			owner, _ := getEIPLRPObjK8MetaData(nat.ExternalIDs)
			return owner == f.two.Name
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list NAT rows for the losing owner")
		f.g.Expect(nats).To(gomega.BeEmpty(), "remove SNAT for the losing owner")
	}
	assertWinner()
	f.restartNetwork()
	assertWinner()
	f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Update(originalPeer)).To(gomega.Succeed(), "update the cached TrafficClass")
	f.g.Expect(f.controller.reconcileTrafficClass(originalPeer)).To(gomega.Succeed(), "apply TrafficClass selection changes")
	f.assertOwners(3)
}

func (f *selectiveEgressFixture) testClassUpdates() {
	// L4 edits rebuild the owner; a peer's assignment survives.
	f.class = f.class.DeepCopy()
	f.class.Spec.Matches[1].Protocols[0].UDP.DestinationPort = &trafficv1.Port{Number: ptr.To[int32](5060)}
	f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Update(f.class)).To(gomega.Succeed(), "update the cached TrafficClass")
	f.controller.addressSetFactory = &failingTrafficAddressSets{AddressSetFactory: f.addressSets, failAdd: true}
	f.g.Expect(f.controller.reconcileTrafficClass(f.class)).To(gomega.MatchError(gomega.ContainSubstring("injected served-pod address-set failure")))
	f.g.Expect(f.controller.reconcileTrafficClass(f.class)).To(gomega.Succeed(), "apply TrafficClass selection changes")
	f.controller.addressSetFactory = f.addressSets
	f.assertOwners(3)
	policies, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
		return strings.HasPrefix(p.ExternalIDs[libovsdbops.ObjectNameKey.String()], "one_")
	})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list policies after class label change")
	f.g.Expect(policies).To(gomega.HaveLen(1))
	f.g.Expect(policies[0].Match).To(gomega.ContainSubstring("udp.dst == 5060"))
	f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Delete(f.class)).To(gomega.Succeed(), "remove the cached TrafficClass")
	f.g.Expect(f.controller.reconcileTrafficClass(f.class)).To(gomega.Succeed(), "apply TrafficClass selection changes")
	f.assertOwners(2)
	empty, err := f.addressSets.GetAddressSet(f.destinationSetIDs(f.one.Name))
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the empty destination set after class deletion")
	v4, v6 := empty.GetAddresses()
	f.g.Expect(append(v4, v6...)).To(gomega.BeEmpty())
	f.g.Expect(f.watchFactory.TrafficClassInformer().Informer().GetStore().Add(f.class)).To(gomega.Succeed(), "cache the test TrafficClass")
	f.g.Expect(f.controller.reconcileTrafficClass(f.class)).To(gomega.Succeed(), "apply TrafficClass selection changes")
	catchAll := f.one.DeepCopy()
	catchAll.Spec.TrafficSelector = nil
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(catchAll)).To(gomega.Succeed(), "update the cached EgressIP")
	f.g.Expect(f.controller.reconcileEgressIP(f.one, catchAll)).To(gomega.Succeed(), "reconcile EgressIP assignments")
	f.assertOwners(2)
	_, staged := f.controller.trafficMatches.Load(f.one.Name)
	f.g.Expect(staged).To(gomega.BeFalse(), "retire the staged match on selector removal")
	f.g.Expect(f.controller.StartNetworkReconciler()).To(gomega.Succeed(), "process cleanup after switching to catch-all")
	defer f.controller.StopNetworkReconciler()
	f.g.Eventually(func() ([]*nbdb.AddressSet, error) {
		return libovsdbops.FindAddressSetsWithPredicate(f.nb, func(as *nbdb.AddressSet) bool {
			return strings.HasPrefix(as.ExternalIDs[libovsdbops.ObjectNameKey.String()], egressIPDestinationNetworksPrefix+f.one.Name+"/")
		})
	}, 5*time.Second).Should(gomega.BeEmpty(), "remove all of the catch-all owner's obsolete destination sets")
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(f.one)).To(gomega.Succeed(), "update the cached EgressIP")
	f.g.Expect(f.controller.reconcileEgressIP(catchAll, f.one)).To(gomega.Succeed(), "reconcile EgressIP assignments")
	f.assertOwners(3)
}

func (f *selectiveEgressFixture) testPodIPReplacement() {
	var err error
	// Rebuild all owners after an IP replacement.
	oldIPs := f.podIPs
	f.pod = f.pod.DeepCopy()
	f.podIPs = ovntest.MustParseIPNets(f.podPrefix + "20" + f.podMask)
	f.pod.Annotations, err = util.MarshalPodAnnotation(nil, &util.PodAnnotation{IPs: f.podIPs, MAC: f.mac, Role: types.NetworkRolePrimary}, f.nadKey)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "annotate changed pod IPs")
	f.pod.Status.PodIP = f.podIPs[0].IP.String()
	f.pod.Status.PodIPs = []corev1.PodIP{{IP: f.pod.Status.PodIP}}
	f.g.Expect(f.watchFactory.PodCoreInformer().Informer().GetStore().Update(f.pod)).To(gomega.Succeed(), "update the cached pod")
	f.portCache.add(f.pod, "", f.nadKey, f.network.GetNetworkName(), "", f.mac, f.podIPs)
	ownersToUpdate := []*eipv1.EgressIP{f.fallback, f.one, f.two}
	for i, owner := range ownersToUpdate {
		f.g.Expect(f.controller.addPodEgressIPAssignmentsWithLock(f.network, owner, owner.Status.Items, getEgressIPPktMark(owner.Name, owner.Annotations), f.pod, nil)).To(gomega.Succeed(), "apply the owner pod assignments")
		if i < len(ownersToUpdate)-1 {
			// Peers still use the old IP until their own assignments are replaced.
			f.assertServedPodIPs(append(oldIPs, f.podIPs...))
		} else {
			f.assertServedPodIPs(f.podIPs)
		}
	}
	f.assertOwners(3)
}

func (f *selectiveEgressFixture) legacyFallbackPolicy() nbdb.LogicalRouterPolicy {
	f.t.Helper()
	policies := f.reroutes(f.fallback.Name)
	f.g.Expect(policies).To(gomega.HaveLen(1), "find the catch-all policy before migration")
	legacy := *policies[0]
	legacy.Priority = types.EgressIPLegacyReroutePriority
	legacyIDs, err := libovsdbops.NewDbObjectIDsFromExternalIDs(libovsdbops.LogicalRouterPolicyEgressIP, legacy.ExternalIDs)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "decode legacy policy ownership IDs")
	legacyIDs = legacyIDs.AddIDs(map[libovsdbops.ExternalIDKey]string{libovsdbops.PriorityKey: fmt.Sprint(types.EgressIPLegacyReroutePriority)})
	legacy.ExternalIDs = legacyIDs.GetExternalIDs()
	return legacy
}

func (f *selectiveEgressFixture) testStartupRepair() {
	// A cache restart must reconstruct each persisted owner, including legacy priority 100.
	legacy := f.legacyFallbackPolicy()
	ops, err := libovsdbops.UpdateLogicalRouterPoliciesOps(f.nb, nil, &legacy)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "stage the catch-all policy at its original priority")
	_, err = libovsdbops.TransactAndCheck(f.nb, ops)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "persist only the legacy-priority catch-all policy")
	f.g.Expect(f.reroutes(f.fallback.Name)).To(gomega.ConsistOf(gomega.HaveField("Priority", types.EgressIPLegacyReroutePriority)), "verify the startup fixture has no current catch-all row")
	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()

	// Repair must recreate a missing mark even when all remaining marks are valid.
	f.g.Expect(libovsdbops.DeleteLogicalRouterPoliciesWithPredicate(f.nb, f.gateway, func(p *nbdb.LogicalRouterPolicy) bool {
		name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
		return isEgressIPMarkPriority(p.Priority) && name == f.one.Name
	})).To(gomega.Succeed(), "remove a gateway mark to test startup repair")
	f.restartNetwork()
	f.g.Expect(f.reroutes(f.fallback.Name)).To(gomega.ConsistOf(gomega.And(
		gomega.HaveField("Priority", types.EgressIPCatchAllReroutePriority),
		gomega.HaveField("ExternalIDs", gomega.HaveKeyWithValue(libovsdbops.PriorityKey.String(), fmt.Sprint(types.EgressIPCatchAllReroutePriority))),
		gomega.HaveField("Nexthops", gomega.ConsistOf(legacy.Nexthops)),
	)), "migrate the legacy catch-all during network startup, before replay")
	f.assertOwners(3)
	f.assertGatewayMarks(3)
	cache, err := f.controller.generateCacheForEgressIP(egressIPAllNetworks)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "generate the restart repair cache")
	cache.trafficMatches, err = f.controller.syncEgressTraffic(cache.trafficSnapshot)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "stage restart traffic matches")
	// A peer's local assignment must not keep another owner's gateway mark alive.
	cache.egressIPNameToAssignedNodes[f.one.Name] = []string{"other-node"}
	cache.egressIPToAssignedNodes[f.one.Name] = map[string]string{f.one.Status.Items[0].EgressIP: "other-node"}
	f.g.Expect(f.controller.syncStaleGWMarkRules(cache, egressIPAllNetworks)).To(gomega.Succeed(), "repair stale gateway mark policies")
	f.assertGatewayMarks(2)
	matches := cache.trafficMatches
	cache, err = f.controller.generateCacheForEgressIP(egressIPAllNetworks)
	cache.trafficMatches = matches
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "regenerate the cache after clearing assignments")
	f.g.Expect(f.controller.syncStaleGWMarkRules(cache, egressIPAllNetworks)).To(gomega.Succeed(), "repair stale gateway mark policies")
	f.assertGatewayMarks(3)
	otherFamily := "2001:db8::10"
	if f.ipv6 {
		otherFamily = "198.51.100.10"
	}
	cache.egressIPToAssignedNodes[f.one.Name] = map[string]string{otherFamily: "node"}
	f.g.Expect(f.controller.syncStaleGWMarkRules(cache, egressIPAllNetworks)).To(gomega.Succeed(), "repair stale gateway mark policies")
	f.assertGatewayMarks(2)
	cache, err = f.controller.generateCacheForEgressIP(egressIPAllNetworks)
	cache.trafficMatches = matches
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "regenerate the cache after removing an owner")
	f.g.Expect(f.controller.syncStaleGWMarkRules(cache, egressIPAllNetworks)).To(gomega.Succeed(), "repair stale gateway mark policies")
	f.assertGatewayMarks(3)
}

func (f *selectiveEgressFixture) testGateDisableAndNetworkCleanup() {
	f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Delete(f.one)).To(gomega.Succeed(), "remove the cached EgressIP")
	f.g.Expect(f.controller.reconcileEgressIP(f.one, nil)).To(gomega.Succeed(), "reconcile EgressIP assignments")
	f.assertOwners(2)
	fallbackReroutes := f.reroutes(f.fallback.Name)
	f.g.Expect(fallbackReroutes).To(gomega.HaveLen(1), "capture the live catch-all reroute")
	var fallbackSNATs []*nbdb.NAT
	var fallbackMark *nbdb.LogicalRouterPolicy
	readGatewayMarks := func() []*nbdb.LogicalRouterPolicy {
		marks, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.gateway, func(p *nbdb.LogicalRouterPolicy) bool {
			return isEgressIPMarkPriority(p.Priority)
		})
		f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list the gateway marks before live replay")
		return marks
	}
	if f.network.IsDefault() {
		fallbackSNATs = f.ownerSNATs(f.fallback.Name)
		f.g.Expect(fallbackSNATs).To(gomega.HaveLen(1), "capture the live catch-all SNAT")
		f.g.Expect(f.ownerSNATs(f.two.Name)).To(gomega.HaveLen(1), "start with a live selective SNAT")
	} else {
		marks := readGatewayMarks()
		f.g.Expect(marks).To(gomega.HaveLen(2), "start with a catch-all and selective gateway mark")
		for _, mark := range marks {
			if mark.Priority == types.EgressIPCatchAllSNATMarkPriority {
				fallbackMark = mark
			}
		}
		f.g.Expect(fallbackMark).NotTo(gomega.BeNil(), "capture the live catch-all gateway mark")
	}
	// With the gate off, selective peers withdraw without becoming catch-alls.
	config.OVNKubernetesFeature.EnableTrafficClass = false
	f.restartNetwork()
	f.g.Expect(f.reroutes(f.two.Name)).To(gomega.BeEmpty(), "withdraw the selective reroute before live replay")
	f.g.Expect(f.reroutes(f.fallback.Name)).To(gomega.ConsistOf(fallbackReroutes), "preserve the catch-all reroute")
	if f.network.IsDefault() {
		f.g.Expect(f.ownerSNATs(f.two.Name)).To(gomega.BeEmpty(), "withdraw selective SNAT before live replay")
		f.g.Expect(f.ownerSNATs(f.fallback.Name)).To(gomega.ConsistOf(fallbackSNATs), "preserve catch-all SNAT")
	} else {
		f.g.Expect(readGatewayMarks()).To(gomega.ConsistOf(fallbackMark), "withdraw only the selective mark before live replay")
	}
	f.g.Expect(f.controller.addPodEgressIPAssignmentsWithLock(f.network, f.fallback, f.fallback.Status.Items, getEgressIPPktMark(f.fallback.Name, f.fallback.Annotations), f.pod, nil)).To(gomega.Succeed(), "apply the owner pod assignments")
	f.g.Expect(f.controller.addPodEgressIPAssignmentsWithLock(f.network, f.two, f.two.Status.Items, getEgressIPPktMark(f.two.Name, f.two.Annotations), f.pod, nil)).To(gomega.Succeed(), "apply the owner pod assignments")
	state, _ := f.controller.podAssignment.Load(getPodKey(f.pod))
	f.g.Expect(state.activeEgressIPs).To(gomega.HaveLen(1))
	f.g.Expect(state.standbyEgressIPNames).To(gomega.BeEmpty())
	remaining, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool { return isEgressIPReroutePriority(p.Priority) })
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list remaining catch-all policies with the gate disabled")
	f.g.Expect(remaining).To(gomega.HaveLen(1))
	f.g.Expect(remaining[0].Priority).To(gomega.Equal(types.EgressIPCatchAllReroutePriority))
	f.g.Expect(remaining[0].Match).To(gomega.Equal(f.family + ".src == " + f.podIPs[0].IP.String()))
	// Restart reconstruction must include every namespace sharing a network.
	peerPod := f.pod.DeepCopy()
	peerPod.Namespace = "peer"
	f.networkManager.PrimaryNetworks[peerPod.Namespace] = f.network
	f.g.Expect(f.watchFactory.NamespaceCoreInformer().Informer().GetStore().Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: peerPod.Namespace, Labels: map[string]string{corev1.LabelMetadataName: peerPod.Namespace}}})).To(gomega.Succeed(), "cache the test namespace")
	f.g.Expect(f.watchFactory.PodCoreInformer().Informer().GetStore().Add(peerPod)).To(gomega.Succeed(), "cache the test pod")
	f.portCache.add(peerPod, "", f.nadKey, f.network.GetNetworkName(), "", f.mac, f.podIPs)
	cache, err := f.controller.generateCacheForEgressIP(egressIPAllNetworks)
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "generate the cache across namespaces sharing a network")
	f.g.Expect(cache.egressIPNameToPods[f.fallback.Name][f.network.GetNetworkName()].egressLocalPods).To(gomega.HaveLen(2))
	// Startup repair clears shared membership when owners select no pods.
	owners, err := f.watchFactory.GetEgressIPs()
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "list owners before workload deselection")
	for _, owner := range owners {
		updated := owner.DeepCopy()
		updated.Spec.PodSelector = metav1.LabelSelector{MatchLabels: map[string]string{"missing": "pod"}}
		f.g.Expect(f.watchFactory.EgressIPInformer().Informer().GetStore().Update(updated)).To(gomega.Succeed(), "update the cached EgressIP")
	}
	f.controller.podAssignment = syncmap.NewSyncMap[*podAssignmentState]()
	f.restartNetwork()
	stale, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool { return isEgressIPReroutePriority(p.Priority) })
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "find stale policies after workload deselection")
	f.g.Expect(stale).To(gomega.BeEmpty())
	served, err := f.addressSets.GetAddressSet(getEgressIPAddrSetDbIDs(EgressIPServedPodsAddrSetName, f.network.GetNetworkName(), f.controller.controllerName))
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "get the served-pod set after workload deselection")
	servedV4, servedV6 := served.GetAddresses()
	f.g.Expect(append(servedV4, servedV6...)).To(gomega.BeEmpty())
}

type rejectIPv4RerouteInsert struct {
	libovsdbclient.Client
}

func (c rejectIPv4RerouteInsert) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	for _, op := range ops {
		if op.Op == ovsdb.OperationInsert && op.Table == nbdb.LogicalRouterPolicyTable {
			match, _ := op.Row["match"].(string)
			if strings.HasPrefix(match, "ip4.src == ") {
				return nil, fmt.Errorf("injected IPv4 reroute insert failure")
			}
		}
	}
	return c.Client.Transact(ctx, ops...)
}

func (f *selectiveEgressFixture) addIPv6Status(owner *eipv1.EgressIP) {
	f.t.Helper()
	remote := f.node.DeepCopy()
	remote.Name = "second-egress-node"
	remote.Annotations[util.OvnTransitSwitchPortAddr] = `{"ipv6":"fd97::3/64"}`
	f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(remote)).To(gomega.Succeed(), "cache the IPv6 egress node")
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "observe both egress nodes")
	owner.Status.Items = append(owner.Status.Items, eipv1.EgressIPStatusItem{Node: remote.Name, EgressIP: "2001:db8:1::12"})
}

func (e *EgressIPController) syncStaleGWMarkRules(cache egressIPCache, include egressIPNetworkFilter) error {
	ops, err := e.syncStaleGWMarkRulesOps(cache, include)
	if err != nil {
		return err
	}
	_, err = libovsdbops.TransactAndCheck(e.nbClient, ops)
	return err
}

func (f *selectiveEgressFixture) movePodToRemoteNode() *corev1.Pod {
	f.t.Helper()
	remote := f.node.DeepCopy()
	remote.Name = "remote-pod-node"
	remote.Annotations["k8s.ovn.org/node-transit-switch-port-ifaddr"] = `{"ipv4":"100.88.0.3/16","ipv6":"fd97::3/64"}`
	f.g.Expect(f.watchFactory.NodeCoreInformer().Informer().GetStore().Add(remote)).To(gomega.Succeed(), "cache the remote node")
	f.g.Expect(f.controller.SyncNodeCache()).To(gomega.Succeed(), "populate the node cache")
	pod := f.pod.DeepCopy()
	pod.Spec.NodeName = remote.Name
	f.g.Expect(f.watchFactory.PodCoreInformer().Informer().GetStore().Update(pod)).To(gomega.Succeed(), "cache the remote workload")
	return pod
}

func (f *selectiveEgressFixture) reroutes(owner string) []*nbdb.LogicalRouterPolicy {
	f.t.Helper()
	rows, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(f.nb, f.router, func(p *nbdb.LogicalRouterPolicy) bool {
		name, _ := getEIPLRPObjK8MetaData(p.ExternalIDs)
		return name == owner && isEgressIPReroutePriority(p.Priority)
	})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read reroute policies for %s", owner)
	return rows
}

func (f *selectiveEgressFixture) ownerSNATs(name string) []*nbdb.NAT {
	f.t.Helper()
	rows, err := libovsdbops.FindNATsWithPredicate(f.nb, func(n *nbdb.NAT) bool {
		owner, _ := getEIPLRPObjK8MetaData(n.ExternalIDs)
		return owner == name
	})
	f.g.Expect(err).NotTo(gomega.HaveOccurred(), "read SNAT rows for %s", name)
	return rows
}
