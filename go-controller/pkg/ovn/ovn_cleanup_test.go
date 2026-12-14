// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	ktypes "k8s.io/apimachinery/pkg/types"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	apbroutecontroller "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/controller/apbroute"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

var _ = ginkgo.Describe("Pod SNAT cleanup", func() {
	ginkgo.It("removes gateway routes after SNAT deletion fails and retains IPs until recovery", func() {
		gomega.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
		config.Gateway.DisableSNATMultipleGWs = true
		config.Gateway.Mode = config.GatewayModeShared
		t := newTPod("node1", "10.128.1.0/24", "10.128.1.2", "10.128.1.1",
			"completed", "10.128.1.3", "0a:58:0a:80:01:03", "namespace")
		pod := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
		setPodAnnotations(pod, t)
		pod.Status.Phase = corev1.PodSucceeded
		policy := nbdb.LogicalRouterStaticRoutePolicySrcIP
		route := &nbdb.LogicalRouterStaticRoute{UUID: "route", IPPrefix: "10.128.1.3/32", Nexthop: "192.0.2.1", Policy: &policy}
		nat := &nbdb.NAT{UUID: "nat", Type: nbdb.NATTypeSNAT, LogicalIP: "10.128.1.3", ExternalIP: "192.0.2.10"}
		routerName := types.GWRouterPrefix + t.nodeName
		data := append(getDefaultNetExpectedPodsAndSwitches([]testPod{t}, []string{t.nodeName}), route, nat,
			&nbdb.LogicalRouter{UUID: "router", Name: routerName, StaticRoutes: []string{route.UUID}, Nat: []string{nat.UUID}})
		f := NewFakeOVN(false, t.nodeName)
		node := newNode(t.nodeName, "192.0.2.10/24")
		node.Annotations["k8s.ovn.org/l3-gateway-config"] = `{"default":{"mode":"shared","interface-id":"br-ex_node1","mac-address":"0a:58:c0:00:02:0a","ip-addresses":["192.0.2.10/24"],"next-hops":["192.0.2.1"]}}`
		f.startWithDBSetup(libovsdbtest.TestSetup{NBData: data}, pod, node, ovntest.NewNamespace(t.namespace))
		ginkgo.DeferCleanup(f.shutdown)
		t.populateLogicalSwitchCache(f)
		oc := f.controller
		gomega.Expect(oc.WatchNamespaces()).To(gomega.Succeed())
		ips := ovntest.MustParseIPNets("10.128.1.3/24")
		owner := oc.podIPOwner(pod, types.DefaultNetworkName)
		gomega.Expect(oc.lsManager.AllocateIPs(t.nodeName, owner, ips)).To(gomega.Succeed())
		gomega.Expect(oc.externalGatewayRouteInfo.CreateOrLoad(ktypes.NamespacedName{Namespace: pod.Namespace, Name: pod.Name},
			func(info *apbroutecontroller.RouteInfo) error {
				info.PodExternalRoutes[t.podIP] = map[string]string{route.Nexthop: routerName}
				return nil
			})).To(gomega.Succeed())
		oc.nbClient = &podCleanupFailureClient{Client: f.nbClient, failDeleteTable: nbdb.NATTable}
		gomega.Expect(oc.deleteLogicalPort(context.Background(), pod, nil)).To(gomega.MatchError(gomega.ContainSubstring("injected NAT cleanup failure")))
		gomega.Eventually(func() ([]nbdb.LogicalRouterStaticRoute, error) {
			var routes []nbdb.LogicalRouterStaticRoute
			err := f.nbClient.List(context.Background(), &routes)
			return routes, err
		}).Should(gomega.BeEmpty(), "SNAT failure must not prevent independent route cleanup")
		gomega.Expect(oc.lsManager.OwnsIPs(t.nodeName, owner, ips)).To(gomega.BeTrue(), "failed SNAT cleanup must keep addresses reserved")

		oc.nbClient = f.nbClient
		gomega.Expect(oc.deleteLogicalPort(context.Background(), pod, nil)).To(gomega.Succeed())
		gomega.Eventually(func() ([]nbdb.NAT, error) {
			var nats []nbdb.NAT
			err := f.nbClient.List(context.Background(), &nats)
			return nats, err
		}).Should(gomega.BeEmpty())
		gomega.Expect(oc.lsManager.OwnsIPs(t.nodeName, owner, ips)).To(gomega.BeFalse(), "successful retry may finally release the addresses")
	})
})
