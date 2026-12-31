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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/onsi/gomega"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/knftables"

	ovnconfig "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	eipv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1"
	eipfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1/apis/clientset/versioned/fake"
	eipinformers "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1/apis/informers/externalversions"
	eipinformer "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1/apis/informers/externalversions/egressip/v1"
	trafficv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1"
	trafficfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1/apis/clientset/versioned/fake"
	trafficinformers "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1/apis/informers/externalversions"
	trafficinformer "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1/apis/informers/externalversions/trafficclass/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kube"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/iprulemanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/linkmanager"
	nodenft "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/nftables"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/routemanager"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/egressip"
)

type ownershipTestFixture struct {
	ipv6          bool
	controller    *Controller
	client        *fake.Clientset
	eipClient     *eipfake.Clientset
	trafficClient *trafficfake.Clientset
	core          coreinformers.Interface
	eips          eipinformer.EgressIPInformer
	classes       trafficinformer.TrafficClassInformer
	nft           *knftables.Fake
}

func newOwnershipTestFixture(t *testing.T) *ownershipTestFixture {
	t.Helper()
	return newOwnershipTestFixtureForFamily(t, false)
}

func newOwnershipTestFixtureForFamily(t *testing.T, ipv6 bool) *ownershipTestFixture {
	t.Helper()
	g := gomega.NewWithT(t)
	g.Expect(ovnconfig.PrepareTestConfig()).To(gomega.Succeed(), "prepare test configuration")
	t.Cleanup(func() { _ = ovnconfig.PrepareTestConfig() })
	ovnconfig.OVNKubernetesFeature.EnableTrafficClass = true
	clusterPrefix := "10.128.0.0/14"
	if ipv6 {
		clusterPrefix = "fd00:10:244::/48"
	}
	_, clusterCIDR, _ := net.ParseCIDR(clusterPrefix)
	ovnconfig.Default.ClusterSubnets = []ovnconfig.CIDRNetworkEntry{{CIDR: clusterCIDR}}
	f := &ownershipTestFixture{ipv6: ipv6, client: fake.NewSimpleClientset(), eipClient: eipfake.NewSimpleClientset(), trafficClient: trafficfake.NewSimpleClientset()}
	f.core = informers.NewSharedInformerFactory(f.client, 0).Core().V1()
	f.eips = eipinformers.NewSharedInformerFactory(f.eipClient, 0).K8s().V1().EgressIPs()
	f.classes = trafficinformers.NewSharedInformerFactory(f.trafficClient, 0).K8s().V1().TrafficClasses()
	f.nft = nodenft.SetFakeNFTablesHelper()
	f.controller = f.newController(t, g)
	return f
}

func (f *ownershipTestFixture) newController(t *testing.T, g gomega.Gomega) *Controller {
	t.Helper()
	c, err := NewController(&kube.Kube{KClient: f.client}, f.eips, f.classes, f.core.Nodes().Informer(), f.core.Namespaces(), f.core.Pods(),
		func(string) (util.NetInfo, error) { return &util.DefaultNetInfo{}, nil }, routemanager.NewController(), !f.ipv6, f.ipv6, node1Name, linkmanager.NewController(node1Name, !f.ipv6, f.ipv6, nil))
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the host EgressIP controller")
	t.Cleanup(func() {
		c.eIPQueue.ShutDown()
		c.podQueue.ShutDown()
		c.namespaceQueue.ShutDown()
	})
	g.Expect(c.initNFTables(context.Background())).To(gomega.Succeed(), "initialize EgressIP nftables chains")
	return c
}

// Return the first assertion failure to the caller instead of exiting the
// namespace goroutine, which would make NetNS.Do report success.
func assertInNetNS(netns ns.NetNS, run func(gomega.Gomega) error) error {
	type assertionFailure struct{ error }
	return netns.Do(func(ns.NetNS) (err error) {
		defer func() {
			if value := recover(); value != nil {
				failure, ok := value.(assertionFailure)
				if !ok {
					panic(value)
				}
				err = failure.error
			}
		}()
		return run(gomega.NewGomega(func(message string, _ ...int) {
			panic(assertionFailure{errors.New(message)})
		}))
	})
}

func TestCatchAllEventsDoNotQueueSelectivePeers(t *testing.T) {
	f := newOwnershipTestFixture(t)
	c := f.controller
	g := gomega.NewWithT(t)
	catchAll := &eipv1.EgressIP{ObjectMeta: metav1.ObjectMeta{Name: "catch-all", Generation: 1}}
	peer := &eipv1.EgressIP{ObjectMeta: metav1.ObjectMeta{Name: "peer"}, Spec: eipv1.EgressIPSpec{
		TrafficSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"class": "peer"}},
	}}
	g.Expect(f.eips.Informer().GetStore().Add(peer)).To(gomega.Succeed(), "cache an unrelated selective owner")
	updated := catchAll.DeepCopy()
	updated.Generation++
	updated.Spec.EgressIPs = []string{"192.0.2.1"}
	check := func(event func(), want ...string) {
		t.Helper()
		event()
		var queued []string
		for c.eIPQueue.Len() != 0 {
			name, _ := c.eIPQueue.Get()
			queued = append(queued, name)
			c.eIPQueue.Done(name)
		}
		g.Expect(queued).To(gomega.ConsistOf(want), "queue only affected owners")
	}
	check(func() { c.egressIPEventHandler().OnAdd(catchAll, false) }, catchAll.Name)
	selectiveAdd := catchAll.DeepCopy()
	selectiveAdd.Spec.TrafficSelector = peer.Spec.TrafficSelector.DeepCopy()
	check(func() { c.egressIPEventHandler().OnAdd(selectiveAdd, true) }, catchAll.Name)
	check(func() { c.egressIPEventHandler().OnAdd(selectiveAdd, false) }, catchAll.Name, peer.Name)
	check(func() { c.onEIPUpdate(catchAll, updated) }, catchAll.Name)
	check(func() { c.onEIPDelete(cache.DeletedFinalStateUnknown{Key: catchAll.Name, Obj: catchAll}) }, catchAll.Name)
	selective := updated.DeepCopy()
	selective.Generation++
	selective.Spec.TrafficSelector = peer.Spec.TrafficSelector.DeepCopy()
	check(func() { c.onEIPUpdate(updated, selective) }, catchAll.Name, peer.Name)
	condition := selective.DeepCopy()
	condition.Generation++
	condition.Status.Conditions = []metav1.Condition{{Type: "TrafficSelectorResolved", Status: metav1.ConditionTrue}}
	check(func() { c.egressIPEventHandler().OnUpdate(selective, condition) })
	assigned := condition.DeepCopy()
	assigned.Generation++
	assigned.Status.Items = []eipv1.EgressIPStatusItem{{Node: "node", EgressIP: "192.0.2.1"}}
	check(func() { c.egressIPEventHandler().OnUpdate(condition, assigned) }, assigned.Name)
	replaced := assigned.DeepCopy()
	replaced.UID = "replacement"
	check(func() { c.egressIPEventHandler().OnUpdate(assigned, replaced) }, assigned.Name, peer.Name)
	removed := selective.DeepCopy()
	removed.Generation++
	removed.Spec.TrafficSelector = nil
	check(func() { c.onEIPUpdate(selective, removed) }, catchAll.Name, peer.Name)
}

func (c *Controller) addOwnedRoute(owner string, route netlink.Route) error {
	return c.addOwnedRoutes(owner, newEIPConfig(), []netlink.Route{route}, false)
}

func TestConcurrentSharedHostResources(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	runBoundedHostTest(t, 15*time.Second, testConcurrentSharedHostResources)
}

func testConcurrentSharedHostResources(t *testing.T) {
	t.Helper()
	f := newOwnershipTestFixture(t)
	c := f.controller
	initial := nodeConfig{linkConfigs: []linkConfig{{linkName: "dummy1", address: []address{{cidr: "5.5.5.10/24"}}}}}
	netns, cleanup, err := setupFakeTestNode(initial)
	if err != nil {
		t.Fatalf("set up fake node: %v", err)
	}
	t.Cleanup(func() {
		if err := cleanup(); err != nil {
			t.Errorf("clean up fake node network namespace: %v", err)
		}
	})
	var route netlink.Route
	rule := iprulemanager.IPRule{Priority: rulePriority, Table: 1007, Family: netlink.FAMILY_V4, Src: netip.MustParsePrefix("10.128.0.2/32")}
	err = netns.Do(func(ns.NetNS) error {
		link, err := netlink.LinkByName("dummy1")
		if err != nil {
			return err
		}
		route = ensureAtLeastOneDefaultRoute(nil, link.Attrs().Index, false)[0]
		route.Table = util.CalculateRouteTableID(link.Attrs().Index)
		return nil
	})
	if err != nil {
		t.Fatalf("read route interface: %v", err)
	}
	const owners = 16
	runOwners := func(add bool, count int) {
		t.Helper()
		start := make(chan struct{})
		results := make(chan error, count)
		var workers sync.WaitGroup
		defer workers.Wait()
		for i := 0; i < count; i++ {
			workers.Add(1)
			go func(owner string) {
				defer workers.Done()
				<-start
				results <- netns.Do(func(ns.NetNS) error {
					if add {
						// Repeating the same add must not create another reference.
						for attempt := 0; attempt < 2; attempt++ {
							if err := c.addOwnedIPRule(owner, rule); err != nil {
								return err
							}
							if err := c.addOwnedRoute(owner, route); err != nil {
								return err
							}
						}
						return nil
					}
					if err := c.deleteOwnedIPRule(owner, rule); err != nil {
						return err
					}
					return c.deleteOwnedRoute(owner, route)
				})
			}(fmt.Sprint(i))
		}
		close(start)
		for i := 0; i < count; i++ {
			if err := <-results; err != nil {
				t.Fatalf("reconcile shared resources concurrently: %v", err)
			}
		}
	}
	check := func(present bool) {
		t.Helper()
		err := netns.Do(func(ns.NetNS) error {
			rules, err := netlink.RuleList(netlink.FAMILY_V4)
			if err != nil {
				return err
			}
			count := 0
			for _, current := range rules {
				if iprulemanager.IPRuleFromNetlinkRule(&current) == rule {
					count++
				}
			}
			want := 0
			if present {
				want = 1
			}
			if count != want {
				return fmt.Errorf("rule count %d, want %d", count, want)
			}
			routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: route.Table}, netlink.RT_FILTER_TABLE)
			if err != nil {
				return err
			}
			if len(routes) != want {
				return fmt.Errorf("route count %d, want %d", len(routes), want)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("check shared rules and routes: %v", err)
		}
	}
	runOwners(true, owners)
	check(true)
	runOwners(false, owners-1)
	check(true)
	err = netns.Do(func(ns.NetNS) error {
		if err := c.deleteOwnedIPRule(fmt.Sprint(owners-1), rule); err != nil {
			return err
		}
		return c.deleteOwnedRoute(fmt.Sprint(owners-1), route)
	})
	if err != nil {
		t.Fatalf("release final owner: %v", err)
	}
	check(false)
}

func TestOwnerSNATPublication(t *testing.T) {
	runBoundedHostTest(t, 5*time.Second, testOwnerSNATPublication)
}

func runBoundedHostTest(t *testing.T, timeout time.Duration, test func(*testing.T)) {
	t.Helper()
	// The privileged test runner invokes the compiled binary without a Go
	// timeout. Keep the fixture alive until its workers exit or the child stops.
	const child = "OVN_EGRESSIP_TEST_CHILD"
	if os.Getenv(child) == t.Name() {
		test(t)
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), timeout+10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.timeout="+timeout.String())
	cmd.Env = append(os.Environ(), child+"="+t.Name())
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run %s: %v\n%s", t.Name(), err, output)
	}
}

func testOwnerSNATPublication(t *testing.T) {
	t.Helper()
	f := newOwnershipTestFixture(t)
	c := f.controller
	states := make(map[string]*state)
	for i, owner := range []string{"one", "two"} {
		applied := newState()
		configs := generatePodConfig([]net.IP{net.ParseIP("10.128.0.2")}, &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "dummy1", Index: 7}},
			net.ParseIP(fmt.Sprintf("5.5.5.%d", 100+i)), false, []egressip.Destination{{CIDR: netip.MustParsePrefix(fmt.Sprintf("203.0.%d.0/24", 113+i))}}, true)
		for _, config := range configs.elems {
			config.snatReady = true
		}
		applied.namespacesWithPodIPConfigs["work"] = map[ktypes.NamespacedName]*podIPConfigList{{Namespace: "work", Name: "pod"}: configs}
		states[owner] = applied
	}
	publish := func(owner string, applied *state) error {
		return c.cache.DoWithLock(owner, func(string) error { return c.syncSelectiveSNAT(context.Background(), owner, applied) })
	}
	start := make(chan struct{})
	results := make(chan error, len(states))
	var publishers sync.WaitGroup
	defer publishers.Wait()
	for owner, applied := range states {
		publishers.Go(func() { <-start; results <- publish(owner, applied) })
	}
	close(start)
	var publishErr error
	for range states {
		publishErr = errors.Join(publishErr, <-results)
	}
	if publishErr != nil {
		t.Fatalf("publish concurrent SNAT owners: %v", publishErr)
	}
	check := func(one, two bool) {
		t.Helper()
		dump := f.nft.Dump()
		if strings.Contains(dump, "snat ip to 5.5.5.100") != one || strings.Contains(dump, "snat ip to 5.5.5.101") != two {
			t.Fatalf("wrong owner contributions:\n%s", dump)
		}
	}
	check(true, true)
	lastTransaction := f.nft.LastTransaction
	if err := publish("not-hosted", nil); err != nil {
		t.Fatalf("publish absent owner: %v", err)
	}
	if f.nft.LastTransaction != lastTransaction {
		t.Fatal("absent owner rewrote selective SNAT rules")
	}
	// A published contribution must not alias its owner's mutable pod configuration.
	config := states["one"].namespacesWithPodIPConfigs["work"][ktypes.NamespacedName{Namespace: "work", Name: "pod"}].elems[0]
	config.snatValue = "5.5.5.102"
	if err := publish("two", states["two"]); err != nil {
		t.Fatalf("republish peer SNAT: %v", err)
	}
	check(true, true)
	if f.nft.LastTransaction != lastTransaction {
		t.Fatal("unchanged owner rewrote selective SNAT rules")
	}
	peerConfig := states["two"].namespacesWithPodIPConfigs["work"][ktypes.NamespacedName{Namespace: "work", Name: "pod"}].elems[0]
	peerConfig.snatValue = "5.5.5.103"
	if err := publish("two", states["two"]); err != nil {
		t.Fatalf("publish changed peer SNAT: %v", err)
	}
	rules, err := f.nft.ListRules(context.Background(), selectiveSNATChain)
	g := gomega.NewWithT(t)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "list the selective SNAT rules after the peer rewrite")
	g.Expect(rules).To(gomega.ConsistOf(
		gomega.HaveField("Rule", gomega.HaveSuffix(" snat ip to 5.5.5.100")),
		gomega.HaveField("Rule", gomega.HaveSuffix(" snat ip to 5.5.5.103")),
	), "replace the old peer rule and preserve the published owner contribution")
	peerConfig.snatValue = "5.5.5.101"
	if err := publish("two", states["two"]); err != nil {
		t.Fatalf("restore peer SNAT: %v", err)
	}
	if err := publish("one", nil); err != nil {
		t.Fatalf("withdraw owner SNAT: %v", err)
	}
	check(false, true)
	// Losing the table makes publication fail. The next owner must retry the complete union.
	tx := f.nft.NewTransaction()
	tx.Delete(&knftables.Table{})
	if err := f.nft.Run(context.Background(), tx); err != nil {
		t.Fatalf("delete nftables table: %v", err)
	}
	if err := publish("one", states["one"]); err == nil {
		t.Fatal("expected publication to fail without its table")
	}
	tx = f.nft.NewTransaction()
	tx.Add(&knftables.Table{})
	if err := f.nft.Run(context.Background(), tx); err != nil {
		t.Fatalf("recreate nftables table: %v", err)
	}
	if err := c.initNFTables(context.Background()); err != nil {
		t.Fatalf("initialize nftables: %v", err)
	}
	if err := publish("two", states["two"]); err != nil {
		t.Fatalf("retry owner SNAT publication: %v", err)
	}
	if dump := f.nft.Dump(); !strings.Contains(dump, "snat ip to 5.5.5.102") || !strings.Contains(dump, "snat ip to 5.5.5.101") {
		t.Fatalf("failed contribution was not retried:\n%s", dump)
	}
}

// Deliver annotation writes to the informer without running asynchronous watch workers.
type nodeAnnotationInformer struct {
	kube.Interface
	client *fake.Clientset
	nodes  cache.Store
}

func (k *nodeAnnotationInformer) PatchNodeStatusAnnotations(ctx context.Context, oldNode, newNode *corev1.Node) error {
	if err := k.Interface.PatchNodeStatusAnnotations(ctx, oldNode, newNode); err != nil {
		return err
	}
	updated, err := k.client.CoreV1().Nodes().Get(ctx, newNode.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	return k.nodes.Update(updated)
}

// Pause after the API write and informer update, outside the fake client's lock.
// A second owner's reconciliation must finish before the first one resumes.
type pausedNodeAnnotation struct {
	*nodeAnnotationInformer
	entered, release chan struct{}
	paused           atomic.Bool
}

func (k *pausedNodeAnnotation) PatchNodeStatusAnnotations(ctx context.Context, oldNode, newNode *corev1.Node) error {
	if err := k.nodeAnnotationInformer.PatchNodeStatusAnnotations(ctx, oldNode, newNode); err != nil {
		return err
	}
	if k.paused.CompareAndSwap(false, true) {
		close(k.entered)
		<-k.release
	}
	return nil
}

func selectiveHostNodeConfig() nodeConfig {
	return nodeConfig{linkConfigs: []linkConfig{{linkName: "dummy1", address: []address{{cidr: "5.5.5.10/24"}}}}}
}

func newSelectiveHostNamespace(t *testing.T, initial nodeConfig) ns.NetNS {
	t.Helper()
	g := gomega.NewWithT(t)
	netns, cleanup, err := setupFakeTestNode(initial)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "set up the fake node network namespace")
	t.Cleanup(func() { g.Expect(cleanup()).To(gomega.Succeed(), "clean up the fake node network namespace") })
	return netns
}

func setupSelectiveHostOwners(t *testing.T) (*ownershipTestFixture, ns.NetNS, map[string]*eipv1.EgressIP, map[string]*trafficv1.TrafficClass) {
	t.Helper()
	initial := selectiveHostNodeConfig()
	netns := newSelectiveHostNamespace(t, initial)
	f, owners, classes := setupSelectiveHostOwnersInNamespace(t, netns, initial)
	return f, netns, owners, classes
}

func setupSelectiveHostOwnersInNamespace(t *testing.T, netns ns.NetNS, initial nodeConfig) (*ownershipTestFixture, map[string]*eipv1.EgressIP, map[string]*trafficv1.TrafficClass) {
	t.Helper()
	f := newOwnershipTestFixture(t)
	g := gomega.NewWithT(t)
	err := netns.Do(func(ns.NetNS) error {
		link, err := netlink.LinkByName("dummy1")
		if err != nil {
			return err
		}
		return netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Gw: net.ParseIP("5.5.5.254")})
	})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "add the fake node default route")
	node := getNodeObj(initial, false)
	g.Expect(f.core.Nodes().Informer().GetStore().Add(&node)).To(gomega.Succeed(), "cache the fake node")
	_, err = f.client.CoreV1().Nodes().Create(context.Background(), &node, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the fake node in the API")
	g.Expect(f.core.Namespaces().Informer().GetStore().Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "work"}})).To(gomega.Succeed(), "cache the test namespace")
	g.Expect(f.core.Pods().Informer().GetStore().Add(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "work"}, Spec: corev1.PodSpec{NodeName: node1Name}, Status: corev1.PodStatus{PodIP: "10.128.0.2", PodIPs: []corev1.PodIP{{IP: "10.128.0.2"}}}})).To(gomega.Succeed(), "cache the test pod")
	owners := make(map[string]*eipv1.EgressIP)
	classes := make(map[string]*trafficv1.TrafficClass)
	for i, name := range []string{"one", "two"} {
		owner := &eipv1.EgressIP{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: eipv1.EgressIPSpec{TrafficSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"class": name}}}, Status: eipv1.EgressIPStatus{Items: []eipv1.EgressIPStatusItem{{Node: node1Name, EgressIP: fmt.Sprintf("5.5.5.%d", 100+i)}}}}
		class := &trafficv1.TrafficClass{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"class": name}}, Spec: trafficv1.TrafficClassSpec{Matches: []trafficv1.TrafficMatch{{DestinationCIDR: fmt.Sprintf("203.0.%d.0/24", 113+i)}}}}
		g.Expect(f.eips.Informer().GetStore().Add(owner)).To(gomega.Succeed(), "cache the test EgressIP")
		g.Expect(f.classes.Informer().GetStore().Add(class)).To(gomega.Succeed(), "cache the test TrafficClass")
		owners[name], classes[name] = owner, class
	}
	return f, owners, classes
}

func TestConcurrentHostOwnerReconciliation(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	const netnsEnv = "OVN_EGRESSIP_TEST_NETNS"
	initial := selectiveHostNodeConfig()
	if os.Getenv(netnsEnv) == "" {
		// The parent can unmount the namespace even if the timed child cannot join its workers.
		t.Setenv(netnsEnv, newSelectiveHostNamespace(t, initial).Path())
	}
	runBoundedHostTest(t, 20*time.Second, func(t *testing.T) {
		t.Helper()
		netns, err := ns.GetNS(os.Getenv(netnsEnv))
		if err != nil {
			t.Fatalf("open the parent-owned network namespace: %v", err)
		}
		t.Cleanup(func() {
			if err := netns.Close(); err != nil {
				t.Errorf("close the child network namespace handle: %v", err)
			}
		})
		testConcurrentHostOwnerReconciliation(t, netns, initial)
	})
}

func testConcurrentHostOwnerReconciliation(t *testing.T, netns ns.NetNS, initial nodeConfig) {
	t.Helper()
	f, _, _ := setupSelectiveHostOwnersInNamespace(t, netns, initial)
	g := gomega.NewWithT(t)
	c := f.controller
	paused := &pausedNodeAnnotation{nodeAnnotationInformer: &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}, entered: make(chan struct{}), release: make(chan struct{})}
	c.kube = paused
	var workers sync.WaitGroup
	var release sync.Once
	t.Cleanup(func() {
		release.Do(func() { close(paused.release) })
		workers.Wait()
	})
	startOwner := func(name string) <-chan error {
		done := make(chan error, 1)
		workers.Add(1)
		go func() {
			defer workers.Done()
			done <- netns.Do(func(ns.NetNS) error { return c.syncEIP(context.Background(), name) })
		}()
		return done
	}
	one := startOwner("one")
	select {
	case <-paused.entered:
	case err := <-one:
		t.Fatalf("first owner did not reach its annotation write: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("first owner did not reach its annotation write")
	}
	two := startOwner("two")
	select {
	case err := <-two:
		g.Expect(err).NotTo(gomega.HaveOccurred(), "reconcile the independent second owner")
	case <-time.After(5 * time.Second):
		t.Fatal("independent owner was blocked by the first reconciliation")
	}
	g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"))
	release.Do(func() { close(paused.release) })
	g.Eventually(one, 5*time.Second).Should(gomega.Receive(gomega.Succeed()), "first owner did not finish after its annotation write resumed")
	g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.100"))
	g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"))
}

func TestSelectiveHostPeerRecoversWhenDeletionStarts(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, owners, classes := setupSelectiveHostOwners(t)
	c := f.controller
	c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	g := gomega.NewWithT(t)
	peerClass := classes["two"].DeepCopy()
	peerClass.Spec = classes["one"].Spec
	g.Expect(f.classes.Informer().GetStore().Update(peerClass)).To(gomega.Succeed(), "make both owners select the same traffic")
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "install the first owner")
		g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.Succeed(), "check the conflict before deletion")
		g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.101"), "leave the overlapping peer unprogrammed")

		deleting := owners["one"].DeepCopy()
		now := metav1.Now()
		deleting.DeletionTimestamp = &now
		deleting.Finalizers = []string{"test.example/hold"}
		g.Expect(f.eips.Informer().GetStore().Update(deleting)).To(gomega.Succeed(), "mark the first owner terminating with its object still cached")
		c.onEIPUpdate(owners["one"], deleting)
		g.Expect(c.eIPQueue.Len()).To(gomega.Equal(2), "queue the retiring owner and its peer without a generation change")
		g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.MatchError(gomega.ContainSubstring("overlapping IP rule")), "wait for the retiring owner's installed steering")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "withdraw the terminating owner's steering")
		g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.100"), "withdraw terminating SNAT before activating the peer")
		g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.Succeed(), "activate the peer while the retiring object is still cached")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.101"), "publish SNAT for the live peer")
		return nil
	})).To(gomega.Succeed(), "reconcile a finalizer-delayed EgressIP deletion")
}

func TestSelectiveHostRejectsNewPrefixMissingFromPlan(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, owners, _ := setupSelectiveHostOwners(t)
	c := f.controller
	c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	g := gomega.NewWithT(t)
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		stale, err := c.getConfigAndUpdateRefs(owners["one"], false)
		if err != nil {
			return err
		}
		link, err := netlink.LinkByName("dummy1")
		if err != nil {
			return err
		}
		_, prefix, err := net.ParseCIDR("203.0.113.0/25")
		if err != nil {
			return err
		}
		route := netlink.Route{LinkIndex: link.Attrs().Index, Dst: prefix, Gw: net.ParseIP("5.5.5.253")}
		g.Expect(netlink.RouteAdd(&route)).To(gomega.Succeed(), "advertise a more-specific route after planning")
		applied := newState()
		c.cache.Store("one", applied)
		g.Expect(c.updateEIP(context.Background(), "one", applied, stale)).To(gomega.MatchError(gomega.ContainSubstring("uplink route changed")), "reject activation from the incomplete plan")
		g.Expect(f.nft.Dump()).NotTo(gomega.ContainSubstring("snat ip to 5.5.5.100"), "leave SNAT inactive while the copied route is missing")
		rules, err := netlink.RuleListFiltered(netlink.FAMILY_V4, &netlink.Rule{Priority: ruleTrafficPriority}, netlink.RT_FILTER_PRIORITY)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "list selective steering after the rejected plan")
		g.Expect(rules).To(gomega.BeEmpty(), "roll back the selective rule before retry")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "publish from a current plan on retry")
		route.Table = util.CalculateRouteTableID(link.Attrs().Index)
		copied, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &route, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_DST)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "list the copied prefix")
		g.Expect(copied).To(gomega.HaveLen(1), "install the prefix before publishing")
		g.Expect(copied[0].Gw.Equal(route.Gw)).To(gomega.BeTrue(), "use the advertised next hop")
		g.Expect(f.nft.Dump()).To(gomega.ContainSubstring("snat ip to 5.5.5.100"), "publish SNAT once the route is copied")
		return nil
	})).To(gomega.Succeed(), "validate selective activation against the complete uplink")
}

func TestSharedHostRouteRejectsStaleUplink(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, owners, _ := setupSelectiveHostOwners(t)
	g := gomega.NewWithT(t)
	c := f.controller
	c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "claim the original gateway route")
		stale, err := c.getConfigAndUpdateRefs(owners["one"], false)
		if err != nil {
			return err
		}
		link, err := netlink.LinkByName("dummy1")
		if err != nil {
			return err
		}
		nextHop := net.ParseIP("5.5.5.253")
		g.Expect(netlink.RouteReplace(&netlink.Route{LinkIndex: link.Attrs().Index, Gw: nextHop})).To(gomega.Succeed(), "change the uplink gateway at the same metric")
		applied, found := c.cache.Load("one")
		g.Expect(found).To(gomega.BeTrue(), "retain the owner with the exact old claim")
		g.Expect(c.updateEIP(context.Background(), "one", applied, stale)).To(gomega.MatchError(gomega.ContainSubstring("uplink route changed")), "reject the stale plan even before a peer updates the claim")
		g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.Succeed(), "apply the new gateway for the peer")
		g.Expect(c.updateEIP(context.Background(), "one", applied, stale)).To(gomega.MatchError(gomega.ContainSubstring("uplink route changed")), "reject the plan after another owner adopts the new gateway")
		routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: util.CalculateRouteTableID(link.Attrs().Index)}, netlink.RT_FILTER_TABLE)
		if err != nil {
			return err
		}
		g.Expect(routes).To(gomega.ContainElement(gomega.HaveField("Gw", gomega.Equal(nextHop.To4()))), "keep the new gateway installed")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "retry from the current uplink")
		return nil
	})).To(gomega.Succeed(), "reconcile two snapshots in a real routing table")
}

func TestSharedHostRouteMetricReplacement(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	t.Run("prune before replacement", func(t *testing.T) { testSharedHostRouteMetricReplacement(t, true) })
	t.Run("prune after replacement", func(t *testing.T) { testSharedHostRouteMetricReplacement(t, false) })
}

func testSharedHostRouteMetricReplacement(t *testing.T, pruneFirst bool) {
	t.Helper()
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
		newRoute := netlink.Route{LinkIndex: link.Attrs().Index, Gw: net.ParseIP("5.5.5.253"), Priority: 300}
		for _, owner := range []string{"one", "two"} {
			g.Expect(c.syncEIP(context.Background(), owner)).To(gomega.Succeed(), "install the original route for %s", owner)
		}
		gatewayMetric := func(route netlink.Route) string {
			return fmt.Sprintf("%s metric %d", route.Gw, route.Priority)
		}
		checkGateways := func(expected ...netlink.Route) {
			routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: util.CalculateRouteTableID(link.Attrs().Index)}, netlink.RT_FILTER_TABLE)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "read the shared policy routing table")
			var actual []string
			for _, route := range routes {
				if route.Gw != nil {
					actual = append(actual, gatewayMetric(route))
				}
			}
			want := make([]string, 0, len(expected))
			for _, route := range expected {
				want = append(want, gatewayMetric(route))
			}
			g.Expect(actual).To(gomega.ConsistOf(want), "mirror the uplink gateways and metrics")
		}
		checkGateways(old)
		retire := func(name string) {
			owner, err := f.eips.Lister().Get(name)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "read the owner before deleting %s", name)
			g.Expect(f.eips.Informer().GetStore().Delete(owner)).To(gomega.Succeed(), "delete owner %s", name)
			g.Expect(c.syncEIP(context.Background(), name)).To(gomega.Succeed(), "withdraw resources for %s", name)
			g.Expect(c.routeOwners).NotTo(gomega.HaveKey(name), "release every route claim for %s", name)
		}
		if pruneFirst {
			retire("two")
		}
		g.Expect(netlink.RouteDel(&old)).To(gomega.Succeed(), "withdraw the original metric from the uplink")
		g.Expect(netlink.RouteAdd(&newRoute)).To(gomega.Succeed(), "advertise the replacement metric")
		if pruneFirst {
			g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "replace the retired uplink metric")
			checkGateways(newRoute)
		} else {
			g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.Succeed(), "replace the metric for both owners")
			checkGateways(newRoute)
			applied, found := c.cache.Load("one")
			g.Expect(found).To(gomega.BeTrue(), "load the first owner's pre-replacement snapshot")
			g.Expect(c.pruneOwnedResources("one", applied)).To(gomega.Succeed(), "prune using the earlier live snapshot")
			g.Expect(c.routeOwners["one"]).To(gomega.ContainElement(gomega.HaveField("Priority", 300)), "retain the transferred route")
			alternate := netlink.Route{LinkIndex: link.Attrs().Index, Gw: net.ParseIP("5.5.5.252"), Priority: 200}
			g.Expect(netlink.RouteAdd(&alternate)).To(gomega.Succeed(), "advertise an additional preferred metric")
			g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.Succeed(), "mirror both uplink metrics")
			g.Expect(c.pruneOwnedResources("one", applied)).To(gomega.Succeed(), "retain both metrics through stale live pruning")
			retire("two")
			checkGateways(newRoute, alternate)
		}
		retire("one")
		checkGateways()
		return nil
	})).To(gomega.Succeed(), "replace a route shared by two live owners")
}

func TestSharedHostRetainsNewPrefixForLivePeer(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, owners, classes := setupSelectiveHostOwners(t)
	c := f.controller
	c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	g := gomega.NewWithT(t)
	idle := owners["one"].DeepCopy()
	idle.Name = "idle"
	idle.Spec.TrafficSelector.MatchLabels["class"] = idle.Name
	idle.Status.Items[0].EgressIP = "5.5.5.102"
	class := classes["one"].DeepCopy()
	class.Name = idle.Name
	class.Labels["class"] = idle.Name
	class.Spec.Matches[0].DestinationCIDR = "198.51.100.0/24"
	g.Expect(f.eips.Informer().GetStore().Add(idle)).To(gomega.Succeed(), "cache a third owner on the uplink")
	g.Expect(f.classes.Informer().GetStore().Add(class)).To(gomega.Succeed(), "give the third owner disjoint traffic")
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		link, err := netlink.LinkByName("dummy1")
		if err != nil {
			return err
		}
		for _, owner := range []string{"one", "two", idle.Name} {
			g.Expect(c.syncEIP(context.Background(), owner)).To(gomega.Succeed(), "set up the shared table for %s", owner)
		}
		_, prefix, err := net.ParseCIDR("203.0.115.0/24")
		if err != nil {
			return err
		}
		advertised := netlink.Route{LinkIndex: link.Attrs().Index, Dst: prefix, Gw: net.ParseIP("5.5.5.253")}
		g.Expect(netlink.RouteAdd(&advertised)).To(gomega.Succeed(), "advertise a new prefix on the shared uplink")
		g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.Succeed(), "copy the prefix through one owner")
		g.Expect(f.eips.Informer().GetStore().Delete(owners["two"])).To(gomega.Succeed(), "retire the owner that discovered the new prefix")
		g.Expect(c.syncEIP(context.Background(), "two")).To(gomega.Succeed(), "withdraw that owner's resources")
		live, found := c.cache.Load("one")
		g.Expect(found).To(gomega.BeTrue(), "the peer's previous plan is still applied")
		g.Expect(c.pruneOwnedResources("one", live)).To(gomega.Succeed(), "prune using the peer's old plan")
		checkPrefix := func(count int) {
			copy := netlink.Route{Table: util.CalculateRouteTableID(link.Attrs().Index), Dst: prefix}
			routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &copy, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_DST)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "list the copied prefix")
			g.Expect(routes).To(gomega.HaveLen(count), "check the copied prefix after route reconciliation")
		}
		checkPrefix(1)

		g.Expect(netlink.RouteDel(&advertised)).To(gomega.Succeed(), "remove the first uplink metric")
		advertised.Priority = 100
		g.Expect(netlink.RouteAdd(&advertised)).To(gomega.Succeed(), "re-advertise the same prefix at a new metric")
		g.Expect(c.pruneOwnedResources("one", live)).To(gomega.Succeed(), "keep the copy until the new metric is installed")
		checkPrefix(1)

		g.Expect(netlink.RouteDel(&advertised)).To(gomega.Succeed(), "withdraw the prefix from the uplink")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "discard the peer's now-obsolete route claim")
		checkPrefix(0)
		g.Expect(c.routeOwners[idle.Name]).NotTo(gomega.ContainElement(gomega.WithTransform(func(route netlink.Route) bool {
			return route.Dst.String() == prefix.String()
		}, gomega.BeTrue())), "release the idle peer's claim once the prefix is withdrawn")
		return nil
	})).To(gomega.Succeed(), "retain the prefix for the live peer until uplink withdrawal")
}

func TestIPv6CatchAllIgnoresManagedAddressRoutes(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f := newOwnershipTestFixtureForFamily(t, true)
	ovnconfig.OVNKubernetesFeature.EnableTrafficClass = false
	g := gomega.NewWithT(t)
	c := f.newController(t, g)
	c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	initial := nodeConfig{linkConfigs: []linkConfig{
		{linkName: "dummy0", address: []address{{cidr: "2001:db8:2::10/64"}}},
		{linkName: "dummy1", address: []address{{cidr: "2001:db8:1::10/64"}}},
	}}
	netns, cleanup, err := setupFakeTestNode(initial)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the IPv6 uplink")
	t.Cleanup(func() { g.Expect(cleanup()).To(gomega.Succeed(), "clean up the IPv6 namespace") })
	node := getNodeObj(initial, false)
	_, err = f.client.CoreV1().Nodes().Create(context.Background(), &node, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the fake node")
	g.Expect(f.core.Nodes().Informer().GetStore().Add(&node)).To(gomega.Succeed(), "seed the node informer")
	g.Expect(f.core.Namespaces().Informer().GetStore().Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "work"}})).To(gomega.Succeed(), "seed the workload namespace")
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "work"}, Spec: corev1.PodSpec{NodeName: node1Name},
		Status: corev1.PodStatus{PodIPs: []corev1.PodIP{{IP: "fd00:10:244::2"}}}}
	g.Expect(f.core.Pods().Informer().GetStore().Add(pod)).To(gomega.Succeed(), "seed the IPv6 workload")
	owner := &eipv1.EgressIP{ObjectMeta: metav1.ObjectMeta{Name: "catch-all"},
		Status: eipv1.EgressIPStatus{Items: []eipv1.EgressIPStatusItem{{Node: node1Name, EgressIP: "2001:db8:1::100"}}}}
	g.Expect(f.eips.Informer().GetStore().Add(owner)).To(gomega.Succeed(), "seed the catch-all owner")
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		link, err := netlink.LinkByName("dummy1")
		if err != nil {
			return err
		}
		_, unmanaged, err := net.ParseCIDR("2001:db8:1::90/128")
		if err != nil {
			return err
		}
		g.Expect(netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Dst: unmanaged, Protocol: unix.RTPROT_KERNEL})).
			To(gomega.Succeed(), "advertise an unrelated host route with the same protocol")
		g.Expect(c.syncEIP(context.Background(), owner.Name)).To(gomega.Succeed(), "install the IPv6 catch-all address")
		routeCount := func(table int, dst *net.IPNet) int {
			routes, err := netlink.RouteListFiltered(netlink.FAMILY_V6, &netlink.Route{Table: table, Dst: dst}, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_DST)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "list routes for %s in table %d", dst, table)
			return len(routes)
		}
		_, managed, err := net.ParseCIDR("2001:db8:1::100/128")
		if err != nil {
			return err
		}
		g.Expect(routeCount(unix.RT_TABLE_MAIN, managed)).To(gomega.Equal(1), "confirm Linux created a managed host route on the uplink")
		g.Expect(c.syncEIP(context.Background(), owner.Name)).To(gomega.Succeed(), "reconcile the catch-all with its managed route present")
		table := util.CalculateRouteTableID(link.Attrs().Index)
		g.Expect(routeCount(table, managed)).To(gomega.BeZero(), "avoid copying the managed address route")
		g.Expect(routeCount(table, unmanaged)).To(gomega.Equal(1), "copy ordinary host routes")

		g.Expect(netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Table: table, Dst: managed, Protocol: unix.RTPROT_KERNEL})).
			To(gomega.Succeed(), "seed a managed route copied before the fix")
		oldLink, err := netlink.LinkByName("dummy0")
		if err != nil {
			return err
		}
		stale := &netlink.Addr{IPNet: managed, PreferedLft: 0, ValidLft: 3600}
		g.Expect(netlink.AddrAdd(oldLink, stale)).To(gomega.Succeed(), "leave a deprecated copy on the former uplink")
		g.Expect(f.newController(t, g).repairNode(context.Background())).To(gomega.Succeed(), "repair the catch-all table and retire the old link copy")
		for _, check := range []struct {
			link netlink.Link
			want bool
		}{{oldLink, false}, {link, true}} {
			addresses, err := netlink.AddrList(check.link, netlink.FAMILY_V6)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "list installed addresses on %s", check.link.Attrs().Name)
			found := slices.ContainsFunc(addresses, func(addr netlink.Addr) bool { return addr.IP.Equal(managed.IP) })
			g.Expect(found).To(gomega.Equal(check.want), "keep the managed address only on the selected link")
		}
		node, err := f.client.CoreV1().Nodes().Get(context.Background(), node1Name, metav1.GetOptions{})
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read the node after startup repair")
		ips, err := util.ParseNodeSecondaryHostEgressIPsAnnotation(node)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "read the persisted managed address annotation")
		g.Expect(ips.Has(managed.IP.String())).To(gomega.BeTrue(), "keep the node-wide annotation for the healthy copy")
		g.Expect(routeCount(table, managed)).To(gomega.BeZero(), "clean up the stale managed copy")
		g.Expect(routeCount(table, unmanaged)).To(gomega.Equal(1), "keep the unrelated host route")
		return nil
	})).To(gomega.Succeed(), "reconcile and repair IPv6 catch-all routes with TrafficClass disabled")
}

func TestSharedHostRouteWithdrawal(t *testing.T) {
	if ovntest.NoRoot() {
		t.Skip("requires root privileges")
	}
	f, netns, owners, _ := setupSelectiveHostOwners(t)
	c := f.controller
	g := gomega.NewWithT(t)
	c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		link, err := netlink.LinkByName("dummy1")
		if err != nil {
			return err
		}
		_, prefix, err := net.ParseCIDR("203.0.113.0/24")
		if err != nil {
			return err
		}
		specific := netlink.Route{LinkIndex: link.Attrs().Index, Dst: prefix, Gw: net.ParseIP("5.5.5.253")}
		g.Expect(netlink.RouteAdd(&specific)).To(gomega.Succeed(), "advertise a prefix in addition to the default")
		alternate := specific
		alternate.Priority = 200
		g.Expect(netlink.RouteAdd(&alternate)).To(gomega.Succeed(), "advertise another metric for the prefix")
		for _, owner := range []string{"one", "two"} {
			g.Expect(c.syncEIP(context.Background(), owner)).To(gomega.Succeed(), "copy the prefix for %s", owner)
		}
		specificClaim := func(route netlink.Route) bool { return route.Dst != nil && route.Dst.String() == prefix.String() }
		g.Expect(slices.ContainsFunc(c.routeOwners["two"], specificClaim)).To(gomega.BeTrue(), "exercise the idle peer's claim")
		stale, err := c.getConfigAndUpdateRefs(owners["two"], false)
		if err != nil {
			return err
		}
		g.Expect(netlink.RouteDel(&specific)).To(gomega.Succeed(), "withdraw the prefix without a replacement")
		g.Expect(netlink.RouteDel(&alternate)).To(gomega.Succeed(), "withdraw the alternate metric too")
		copy := specific
		copy.Table = util.CalculateRouteTableID(link.Attrs().Index)
		ops := util.GetNetLinkOps()
		util.SetNetLinkOpMockInst(&failingOwnedRoutes{NetLinkOps: ops, failDelete: &copy})
		defer util.SetNetLinkOpMockInst(ops)
		g.Expect(c.deleteWithdrawnRoute("one", copy)).To(gomega.MatchError(
			gomega.ContainSubstring("injected route delete failure")), "report the failed metric withdrawal")
		remaining, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &copy, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_DST)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "list the remaining prefix metrics")
		g.Expect(remaining).To(gomega.ConsistOf(gomega.HaveField("Priority", specific.Priority)), "remove the alternate despite the failure")
		g.Expect(c.syncEIP(context.Background(), "one")).To(gomega.Succeed(), "remove the stale copy without waiting for the peer")
		applied, ok := c.cache.Load("two")
		g.Expect(ok).To(gomega.BeTrue(), "load the owner whose plan predates the withdrawal")
		g.Expect(c.updateEIP(context.Background(), "two", applied, stale)).To(gomega.MatchError(gomega.ContainSubstring("uplink route changed")), "reject a stale plan even after all claims are gone")
		routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: util.CalculateRouteTableID(link.Attrs().Index)}, netlink.RT_FILTER_TABLE)
		if err != nil {
			return err
		}
		g.Expect(slices.ContainsFunc(routes, specificClaim)).To(gomega.BeFalse(), "let the withdrawn destination use the default route")
		g.Expect(routes).To(gomega.ContainElement(gomega.HaveField("Gw", net.ParseIP("5.5.5.254").To4())), "retain the shared default route")
		g.Expect(slices.ContainsFunc(c.routeOwners["two"], specificClaim)).To(gomega.BeFalse(), "clear the idle peer's obsolete claim")
		return nil
	})).To(gomega.Succeed(), "remove a withdrawn shared destination")
}
