// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package egressip

import (
	"context"
	"errors"
	"net"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/onsi/gomega"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/knftables"

	eipv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1"
	trafficv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/iprulemanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/routemanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

// Failed route operations must leave ownership retryable.
type failingOwnedRoutes struct {
	util.NetLinkOps
	failAdd       bool
	failDelete    *netlink.Route
	onListFailure func()
}

func (m *failingOwnedRoutes) RouteListFiltered(family int, filter *netlink.Route, mask uint64) ([]netlink.Route, error) {
	if m.onListFailure != nil && mask == netlink.RT_FILTER_OIF|netlink.RT_FILTER_TABLE {
		m.onListFailure()
		return nil, errors.New("injected route inventory failure")
	}
	return m.NetLinkOps.RouteListFiltered(family, filter, mask)
}

func (m *failingOwnedRoutes) RouteReplace(route *netlink.Route) error {
	if m.failAdd {
		m.failAdd = false
		return errors.New("injected route add failure")
	}
	return m.NetLinkOps.RouteReplace(route)
}

func (m *failingOwnedRoutes) RouteDel(route *netlink.Route) error {
	if m.failDelete != nil && routemanager.SameKey(*route, *m.failDelete) {
		m.failDelete = nil
		return errors.New("injected route delete failure")
	}
	return m.NetLinkOps.RouteDel(route)
}

// Fail additions directly; deletions reach the real manager with kernel permissions denied.
type failingOwnedRules struct {
	iprulemanager.Interface
	failAdd, failDelete, failSweep bool
}

func (m *failingOwnedRules) Add(rule iprulemanager.IPRule) error {
	if m.failAdd {
		return errors.New("injected rule add failure")
	}
	return m.Interface.Add(rule)
}

func (m *failingOwnedRules) EnsureRules(rules ...iprulemanager.IPRule) error {
	if len(rules) > 0 && m.failAdd {
		return errors.New("injected rule add failure")
	}
	return m.Interface.EnsureRules(rules...)
}

func (m *failingOwnedRules) Delete(rule iprulemanager.IPRule) error {
	return m.deleteRule(rule, m.Interface.Delete)
}

func (m *failingOwnedRules) DeleteWithoutRetry(rule iprulemanager.IPRule) error {
	return m.deleteRule(rule, m.Interface.DeleteWithoutRetry)
}

func (m *failingOwnedRules) OwnPriority(priority int, installed ...iprulemanager.IPRule) error {
	if m.failSweep && priority == ruleTrafficPriority {
		return withoutNetAdmin(func() error { return m.Interface.OwnPriority(priority, installed...) })
	}
	return m.Interface.OwnPriority(priority, installed...)
}

func (m *failingOwnedRules) deleteRule(rule iprulemanager.IPRule, delete func(iprulemanager.IPRule) error) error {
	if m.failDelete {
		return withoutNetAdmin(func() error { return delete(rule) })
	}
	return delete(rule)
}

func withoutNetAdmin(run func() error) error {
	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var original [2]unix.CapUserData
	if err := unix.Capget(&header, &original[0]); err != nil {
		return err
	}
	denied := original
	denied[unix.CAP_NET_ADMIN/32].Effective &^= 1 << (unix.CAP_NET_ADMIN % 32)
	if err := unix.Capset(&header, &denied[0]); err != nil {
		return err
	}
	runErr := run()
	return errors.Join(runErr, unix.Capset(&header, &original[0]))
}

func setupSelectiveSNATOwners(t *testing.T) (*ownershipTestFixture, ns.NetNS, *eipv1.EgressIP, *eipv1.EgressIP, *trafficv1.TrafficClass) {
	t.Helper()
	f := newOwnershipTestFixture(t)
	g := gomega.NewWithT(t)
	c := f.controller
	c.kube = &nodeAnnotationInformer{Interface: c.kube, client: f.client, nodes: f.core.Nodes().Informer().GetStore()}
	initial := nodeConfig{linkConfigs: []linkConfig{{linkName: "dummy1", address: []address{{cidr: "5.5.5.10/24"}}}}}
	netns, cleanup, err := setupFakeTestNode(initial)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "set up the fake node network namespace")
	t.Cleanup(func() { g.Expect(cleanup()).To(gomega.Succeed()) })
	node := getNodeObj(initial, false)
	g.Expect(f.core.Nodes().Informer().GetStore().Add(&node)).To(gomega.Succeed(), "seed the node informer")
	_, err = f.client.CoreV1().Nodes().Create(context.Background(), &node, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the fake node")
	g.Expect(f.core.Namespaces().Informer().GetStore().Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "work"}})).To(gomega.Succeed(), "seed the workload namespace informer")
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "work"}, Spec: corev1.PodSpec{NodeName: node1Name}, Status: corev1.PodStatus{PodIP: "10.128.0.2", PodIPs: []corev1.PodIP{{IP: "10.128.0.2"}}}}
	g.Expect(f.core.Pods().Informer().GetStore().Add(pod)).To(gomega.Succeed(), "seed the workload pod informer")
	catchAll := &eipv1.EgressIP{ObjectMeta: metav1.ObjectMeta{Name: "catch-all"}, Status: eipv1.EgressIPStatus{Items: []eipv1.EgressIPStatusItem{{Node: node1Name, EgressIP: "5.5.5.100"}}}}
	selective := catchAll.DeepCopy()
	selective.Name = "selective"
	selective.Spec.TrafficSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"class": "selected"}}
	selective.Status.Items[0].EgressIP = "5.5.5.101"
	class := &trafficv1.TrafficClass{ObjectMeta: metav1.ObjectMeta{Name: "selected", Labels: map[string]string{"class": "selected"}}, Spec: trafficv1.TrafficClassSpec{Matches: []trafficv1.TrafficMatch{{DestinationCIDR: "203.0.113.0/24"}}}}
	g.Expect(f.eips.Informer().GetStore().Add(catchAll)).To(gomega.Succeed(), "cache the catch-all owner")
	g.Expect(f.eips.Informer().GetStore().Add(selective)).To(gomega.Succeed(), "cache the selective owner")
	g.Expect(f.classes.Informer().GetStore().Add(class)).To(gomega.Succeed(), "cache the selected TrafficClass")
	g.Expect(assertInNetNS(netns, func(g gomega.Gomega) error {
		link, err := netlink.LinkByName("dummy1")
		if err != nil {
			return err
		}
		if err := netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Gw: net.ParseIP("5.5.5.254")}); err != nil {
			return err
		}
		g.Expect(c.syncEIP(context.Background(), catchAll.Name)).To(gomega.Succeed(), "install the catch-all on the shared interface")
		return nil
	})).To(gomega.Succeed(), "set up the shared uplink and catch-all")
	return f, netns, catchAll, selective, class
}

type failedAddressCleanup struct {
	util.NetLinkOps
	nft           *knftables.Fake
	ip            string
	snatWasActive bool
}

func (m *failedAddressCleanup) AddrDel(link netlink.Link, address *netlink.Addr) error {
	if m.ip == "" {
		m.ip = address.IP.String()
	}
	if address.IP.String() == m.ip {
		m.snatWasActive = strings.Contains(m.nft.Dump(), "to "+m.ip)
		return errors.New("injected address cleanup failure")
	}
	return m.NetLinkOps.AddrDel(link, address)
}
