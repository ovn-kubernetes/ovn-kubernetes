// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	egressipv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	addressset "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/address_set"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/retry"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

const egressIPReprogramTimeout = 5 * time.Second

type failEgressIPAddresses struct {
	addressset.AddressSetFactory
}

func (f failEgressIPAddresses) GetAddressSet(ids *libovsdbops.DbObjectIDs) (addressset.AddressSet, error) {
	as, err := f.AddressSetFactory.GetAddressSet(ids)
	if err != nil {
		return nil, err
	}
	return failEgressIPDeleteAddresses{as}, nil
}

type failEgressIPDeleteAddresses struct {
	addressset.AddressSet
}

func (f failEgressIPDeleteAddresses) DeleteAddresses([]string) error {
	return errors.New("injected served-pod address removal failure")
}

type egressIPReprogramFixture struct {
	ovn *FakeOVN
	pod *corev1.Pod
}

type failEgressIPNATInsert struct {
	libovsdbclient.Client
}

func (f *failEgressIPNATInsert) Transact(ctx context.Context, operations ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	for _, op := range operations {
		if op.Table == nbdb.NATTable && op.Op == ovsdb.OperationInsert {
			return nil, errors.New("injected NAT insertion failure")
		}
	}
	return f.Client.Transact(ctx, operations...)
}

func newEgressIPReprogramFixture(podNode string) *egressIPReprogramFixture {
	ginkgo.GinkgoHelper()
	f := &egressIPReprogramFixture{
		ovn: NewFakeOVN(false, "node1"),
		pod: ovntest.NewPod("namespace", "pod", podNode, "10.128.0.3 fd00::3"),
	}
	var data []libovsdbtest.TestData
	var nodes []corev1.Node
	for i, name := range []string{"node1", "node2"} {
		node := newNode(name, fmt.Sprintf("192.0.2.%d/24", i+10))
		node.Annotations["k8s.ovn.org/node-primary-ifaddr"] = fmt.Sprintf(`{"ipv4":"192.0.2.%d/24","ipv6":"2001:db8::%d/64"}`, i+10, i+10)
		node.Annotations[util.OVNNodeHostCIDRs] = fmt.Sprintf(`["192.0.2.%d/24","2001:db8::%d/64"]`, i+10, i+10)
		node.Annotations["k8s.ovn.org/node-transit-switch-port-ifaddr"] = fmt.Sprintf(`{"ipv4":"100.88.0.%d/16","ipv6":"fd97::%d/64"}`, i+2, i+2)
		node.Annotations[util.OvnNodeL3GatewayConfig] = fmt.Sprintf(`{"default":{"mode":"local","mac-address":"02:00:00:00:00:01","ip-addresses":["192.0.2.%d/24","2001:db8::%d/64"]}}`, i+10, i+10)
		nodes = append(nodes, *node)
		portName := types.GWRouterToJoinSwitchPrefix + types.GWRouterPrefix + name
		data = append(data,
			&nbdb.LogicalRouterPort{UUID: portName + "-uuid", Name: portName, Networks: []string{fmt.Sprintf("100.64.0.%d/16", i+2), fmt.Sprintf("fd98::%d/64", i+2)}},
			&nbdb.LogicalRouter{UUID: "router-" + name, Name: types.GWRouterPrefix + name, Ports: []string{portName + "-uuid"}},
		)
	}
	data = append(data, &nbdb.LogicalRouter{UUID: "cluster-router", Name: types.OVNClusterRouter})
	annotation := &util.PodAnnotation{IPs: ovntest.MustParseIPNets("10.128.0.3/24", "fd00::3/64"), MAC: ovntest.MustParseMAC("02:00:00:00:00:03")}
	var err error
	f.pod.Annotations, err = util.MarshalPodAnnotation(f.pod.Annotations, annotation, types.DefaultNetworkName)
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "annotate the initial pod addresses")
	f.ovn.startWithDBSetup(libovsdbtest.TestSetup{NBData: data}, f.pod, ovntest.NewNamespace(f.pod.Namespace), &corev1.NodeList{Items: nodes})
	ginkgo.DeferCleanup(f.ovn.shutdown)
	f.ovn.portCache.add(f.pod, podNode, types.DefaultNetworkName, types.DefaultNetworkName, "pod-port", annotation.MAC, annotation.IPs)
	_, err = f.ovn.eIPController.addressSetFactory.EnsureAddressSet(f.servedPodIDs())
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "create the served-pod address set")
	return f
}

func (f *egressIPReprogramFixture) servedPodIDs() *libovsdbops.DbObjectIDs {
	return getEgressIPAddrSetDbIDs(EgressIPServedPodsAddrSetName, types.DefaultNetworkName, f.ovn.eIPController.controllerName)
}

func (f *egressIPReprogramFixture) servedAddresses() []string {
	ginkgo.GinkgoHelper()
	as, err := f.ovn.eIPController.addressSetFactory.GetAddressSet(f.servedPodIDs())
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "read the served-pod address set")
	v4, v6 := as.GetAddresses()
	return append(v4, v6...)
}

func (f *egressIPReprogramFixture) reconcile(statuses ...egressipv1.EgressIPStatusItem) error {
	e := f.ovn.eIPController
	return e.podAssignment.DoWithLock(getPodKey(f.pod), func(string) error {
		return e.addPodEgressIPAssignments(&util.DefaultNetInfo{}, "egress-ip", statuses, util.EgressIPMark{}, f.pod)
	})
}

func (f *egressIPReprogramFixture) changePodIPs() {
	ginkgo.GinkgoHelper()
	pod := f.pod.DeepCopy()
	annotation := &util.PodAnnotation{IPs: ovntest.MustParseIPNets("10.128.0.4/24", "fd00::4/64"), MAC: ovntest.MustParseMAC("02:00:00:00:00:04")}
	var err error
	// Model the same-name replacement observed by the EgressIP controller.
	pod.Annotations, err = util.MarshalPodAnnotation(nil, annotation, types.DefaultNetworkName)
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "annotate the replacement addresses")
	pod.Status.PodIP = "10.128.0.4"
	pod.Status.PodIPs = []corev1.PodIP{{IP: "10.128.0.4"}, {IP: "fd00::4"}}
	pod.UID += "-replacement"
	pod.ResourceVersion = ""
	gomega.Expect(f.ovn.fakeClient.KubeClient.CoreV1().Pods(pod.Namespace).Delete(context.Background(), pod.Name, metav1.DeleteOptions{})).To(gomega.Succeed(), "delete the old pod")
	f.pod, err = f.ovn.fakeClient.KubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "publish the replacement pod addresses")
	gomega.Eventually(func() string {
		observed, err := f.ovn.watcher.GetPod(pod.Namespace, pod.Name)
		if err != nil {
			return ""
		}
		return observed.Annotations[types.OvnPodAnnotationName]
	}, egressIPReprogramTimeout).Should(gomega.Equal(pod.Annotations[types.OvnPodAnnotationName]))
	f.ovn.portCache.add(f.pod, pod.Spec.NodeName, types.DefaultNetworkName, types.DefaultNetworkName, "replacement-port", annotation.MAC, annotation.IPs)
}

func (f *egressIPReprogramFixture) nats() []nbdb.NAT {
	ginkgo.GinkgoHelper()
	var nats []nbdb.NAT
	gomega.Expect(f.ovn.nbClient.List(context.Background(), &nats)).To(gomega.Succeed(), "read committed NAT rules")
	return nats
}

var _ = ginkgo.Describe("EgressIP pod reprogramming", func() {
	ginkgo.BeforeEach(func() {
		gomega.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
		config.IPv4Mode, config.IPv6Mode = true, true
		config.Gateway.DisableSNATMultipleGWs = true
		config.OVNKubernetesFeature.EnableEgressIP = true
	})

	ginkgo.DescribeTable("retires both old address families while reprogramming multiple statuses", func(failAddresses bool) {
		f := newEgressIPReprogramFixture("node1")
		statuses := []egressipv1.EgressIPStatusItem{{Node: "node1", EgressIP: "192.0.2.100"}, {Node: "node2", EgressIP: "2001:db8::100"}}
		gomega.Expect(f.reconcile(statuses...)).To(gomega.Succeed(), "program the initial EgressIP assignments")
		gomega.Eventually(f.servedAddresses, egressIPReprogramTimeout).Should(gomega.ConsistOf("10.128.0.3", "fd00::3"))
		f.changePodIPs()
		if failAddresses {
			originalFactory := f.ovn.eIPController.addressSetFactory
			f.ovn.eIPController.addressSetFactory = failEgressIPAddresses{originalFactory}
			gomega.Expect(f.reconcile(statuses...)).To(gomega.MatchError(gomega.ContainSubstring("injected served-pod address removal failure")))
			state, ok := f.ovn.eIPController.podAssignment.Load(getPodKey(f.pod))
			gomega.Expect(ok).To(gomega.BeTrue(), "retain assignment state after served-address cleanup fails")
			gomega.Expect(util.StringSlice(state.podIPs)).To(gomega.ConsistOf("10.128.0.3", "fd00::3"), "retain old addresses until their cleanup succeeds")
			gomega.Eventually(f.nats, egressIPReprogramTimeout).Should(gomega.ContainElement(gomega.SatisfyAll(
				gomega.HaveField("LogicalIP", "10.128.0.4"), gomega.HaveField("ExternalIP", "192.0.2.10"),
			)), "restore fallback SNAT after the EgressIP NAT deletion committed")
			f.ovn.eIPController.addressSetFactory = originalFactory
		}
		gomega.Expect(f.reconcile(statuses...)).To(gomega.Succeed(), "complete reprogramming")
		gomega.Eventually(f.servedAddresses, egressIPReprogramTimeout).Should(gomega.ConsistOf("10.128.0.4", "fd00::4"))
		gomega.Eventually(f.nats, egressIPReprogramTimeout).Should(gomega.ConsistOf(gomega.SatisfyAll(
			gomega.HaveField("LogicalIP", "10.128.0.4"), gomega.HaveField("ExternalIP", "192.0.2.100"),
		)), "the new EgressIP NAT must replace fallback SNAT")
	},
		ginkgo.Entry("successful reprogramming", false),
		ginkgo.Entry("address-set failure after NAT deletion", true),
	)

	ginkgo.It("retains the old assignment when its NAT deletion fails", func() {
		f := newEgressIPReprogramFixture("node1")
		status := egressipv1.EgressIPStatusItem{Node: "node1", EgressIP: "192.0.2.100"}
		gomega.Expect(f.reconcile(status)).To(gomega.Succeed())
		f.changePodIPs()
		f.ovn.eIPController.nbClient = &podCleanupFailureClient{Client: f.ovn.nbClient, failDeleteTable: nbdb.NATTable}
		gomega.Expect(f.reconcile(status)).To(gomega.MatchError(gomega.ContainSubstring("injected NAT cleanup failure")))
		state, ok := f.ovn.eIPController.podAssignment.Load(getPodKey(f.pod))
		gomega.Expect(ok).To(gomega.BeTrue(), "retain assignment state after old NAT deletion fails")
		gomega.Expect(state.statusMap).To(gomega.HaveKeyWithValue(status, ""), "do not compensate a deletion that never committed")
		gomega.Expect(f.nats()).To(gomega.ConsistOf(gomega.HaveField("ExternalIP", status.EgressIP)))
		f.ovn.eIPController.nbClient = f.ovn.nbClient
		gomega.Expect(f.reconcile(status)).To(gomega.Succeed(), "retry the failed NAT transaction")
	})

	ginkgo.It("retries stale assignment cleanup before installing a moved EgressIP", func() {
		f := newEgressIPReprogramFixture("node1")
		oldStatus := egressipv1.EgressIPStatusItem{Node: "node1", EgressIP: "192.0.2.100"}
		newStatus := egressipv1.EgressIPStatusItem{Node: "node2", EgressIP: oldStatus.EgressIP}
		gomega.Expect(f.reconcile(oldStatus)).To(gomega.Succeed())
		state, ok := f.ovn.eIPController.podAssignment.Load(getPodKey(f.pod))
		gomega.Expect(ok).To(gomega.BeTrue(), "retain the initial assignment before moving its egress node")
		state.standbyEgressIPNames.Insert("standby-egress-ip")
		f.ovn.eIPController.nbClient = &podCleanupFailureClient{Client: f.ovn.nbClient, failDeleteTable: nbdb.NATTable}
		gomega.Expect(f.reconcile(newStatus)).To(gomega.MatchError(gomega.ContainSubstring("failed to delete stale EgressIP status")))
		state, ok = f.ovn.eIPController.podAssignment.Load(getPodKey(f.pod))
		gomega.Expect(ok).To(gomega.BeTrue(), "retain the old assignment after stale status deletion fails")
		gomega.Expect(state.statusMap).To(gomega.HaveKeyWithValue(oldStatus, ""))
		gomega.Expect(state.statusMap).NotTo(gomega.HaveKey(newStatus), "do not add a new next hop before removing the old one")
		f.ovn.eIPController.nbClient = f.ovn.nbClient
		gomega.Expect(f.reconcile(newStatus)).To(gomega.Succeed(), "retry stale assignment cleanup")
		state, ok = f.ovn.eIPController.podAssignment.Load(getPodKey(f.pod))
		gomega.Expect(ok).To(gomega.BeTrue(), "retain the replacement assignment after retrying stale status cleanup")
		gomega.Expect(state.statusMap).To(gomega.HaveKeyWithValue(newStatus, ""))
		gomega.Expect(state.statusMap).NotTo(gomega.HaveKey(oldStatus))
		gomega.Expect(state.egressIPName).To(gomega.Equal("egress-ip"), "a moved assignment must not promote a standby EgressIP")
		gomega.Expect(state.standbyEgressIPNames.Has("standby-egress-ip")).To(gomega.BeTrue())
	})

	ginkgo.It("retains old addresses until an unobserved egress node can be reprogrammed", func() {
		f := newEgressIPReprogramFixture("node2")
		status := egressipv1.EgressIPStatusItem{Node: "node1", EgressIP: "192.0.2.100"}
		gomega.Expect(f.reconcile(status)).To(gomega.Succeed())
		f.ovn.eIPController.nodeState.Delete(status.Node)
		f.changePodIPs()
		gomega.Expect(f.reconcile(status)).To(gomega.MatchError(gomega.ContainSubstring("awaits node reconciliation")))
		state, ok := f.ovn.eIPController.podAssignment.Load(getPodKey(f.pod))
		gomega.Expect(ok).To(gomega.BeTrue(), "retain the old addresses while the egress node is unobserved")
		gomega.Expect(util.StringSlice(state.podIPs)).To(gomega.ConsistOf("10.128.0.3", "fd00::3"), "keep the old assignment eligible for deletion on retry")
		gomega.Expect(f.ovn.eIPController.SyncNodeCache()).To(gomega.Succeed())
		gomega.Expect(f.reconcile(status)).To(gomega.Succeed(), "program the new address after the node becomes observable")
		gomega.Eventually(f.nats, egressIPReprogramTimeout).Should(gomega.ConsistOf(gomega.SatisfyAll(
			gomega.HaveField("LogicalIP", "10.128.0.4"), gomega.HaveField("ExternalIP", status.EgressIP),
		)))
	})

	ginkgo.It("retries a new assignment when the egress node has not been observed", func() {
		f := newEgressIPReprogramFixture("node2")
		status := egressipv1.EgressIPStatusItem{Node: "node1", EgressIP: "192.0.2.100"}
		f.ovn.eIPController.nodeState.Delete(status.Node)
		gomega.Expect(f.reconcile(status)).To(gomega.MatchError(gomega.ContainSubstring("awaits node reconciliation")))
		state, ok := f.ovn.eIPController.podAssignment.Load(getPodKey(f.pod))
		gomega.Expect(ok).To(gomega.BeTrue(), "retain pending assignment state for an unobserved egress node")
		gomega.Expect(state.statusMap).NotTo(gomega.HaveKey(status), "an unobserved node must not be recorded as applied")
		gomega.Expect(f.ovn.eIPController.SyncNodeCache()).To(gomega.Succeed())
		gomega.Expect(f.reconcile(status)).To(gomega.Succeed())
		gomega.Eventually(f.nats, egressIPReprogramTimeout).Should(gomega.ConsistOf(gomega.SatisfyAll(
			gomega.HaveField("LogicalIP", "10.128.0.3"), gomega.HaveField("ExternalIP", status.EgressIP),
		)))
	})

	ginkgo.It("records known remote assignments without creating local NATs", func() {
		f := newEgressIPReprogramFixture("node2")
		status := egressipv1.EgressIPStatusItem{Node: "node2", EgressIP: "192.0.2.100"}
		gomega.Expect(f.reconcile(status)).To(gomega.Succeed())
		f.changePodIPs()
		gomega.Expect(f.reconcile(status)).To(gomega.Succeed())
		state, ok := f.ovn.eIPController.podAssignment.Load(getPodKey(f.pod))
		gomega.Expect(ok).To(gomega.BeTrue(), "record known remote assignment state")
		gomega.Expect(state.statusMap).To(gomega.HaveKeyWithValue(status, ""))
		gomega.Expect(f.nats()).To(gomega.BeEmpty())
	})

	ginkgo.DescribeTable("retries local pod assignments until both nodes are observed", func(statusNode, missingNode string) {
		f := newEgressIPReprogramFixture("node1")
		status := egressipv1.EgressIPStatusItem{Node: statusNode, EgressIP: "192.0.2.100"}
		e := f.ovn.eIPController
		gomega.Expect(e.nodeState.DoWithLock(missingNode, func(string) error {
			e.nodeState.Delete(missingNode)
			return nil
		})).To(gomega.Succeed())
		gomega.Expect(f.reconcile(status)).To(gomega.MatchError(gomega.ContainSubstring("awaits node reconciliation")))
		state, ok := e.podAssignment.Load(getPodKey(f.pod))
		gomega.Expect(ok).To(gomega.BeTrue(), "retain pending local assignment state until the status node is observed")
		gomega.Expect(state.statusMap).NotTo(gomega.HaveKeyWithValue(status, ""), "missing node state must not count as applied")
		gomega.Expect(f.nats()).To(gomega.BeEmpty())
		gomega.Expect(e.SyncNodeCache()).To(gomega.Succeed())
		gomega.Expect(f.reconcile(status)).To(gomega.Succeed())
		gomega.Expect(state.statusMap).To(gomega.HaveKeyWithValue(status, ""))
		gomega.Eventually(func() ([]*nbdb.LogicalRouterPolicy, error) {
			return libovsdbops.FindLogicalRouterPoliciesWithPredicate(f.ovn.nbClient, func(policy *nbdb.LogicalRouterPolicy) bool {
				return policy.Priority == types.EgressIPReroutePriority && policy.Action == nbdb.LogicalRouterPolicyActionReroute
			})
		}, egressIPReprogramTimeout).Should(gomega.HaveLen(1), "observing both nodes must install the pod's reroute policy")
	},
		ginkgo.Entry("the pod and egress node are the same", "node1", "node1"),
		ginkgo.Entry("a different egress node is missing", "node2", "node2"),
		ginkgo.Entry("the pod node is missing but the egress node is known", "node2", "node1"),
	)

	ginkgo.It("retains failed SNAT compensation until the default NAT is restored", func() {
		f := newEgressIPReprogramFixture("node1")
		status := egressipv1.EgressIPStatusItem{Node: "node1", EgressIP: "192.0.2.100"}
		gomega.Expect(f.reconcile(status)).To(gomega.Succeed())
		f.changePodIPs()
		e := f.ovn.eIPController
		e.nbClient = &failEgressIPNATInsert{Client: f.ovn.nbClient}
		gomega.Expect(f.reconcile(status)).To(gomega.MatchError(gomega.ContainSubstring("injected NAT insertion failure")))
		state, ok := e.podAssignment.Load(getPodKey(f.pod))
		gomega.Expect(ok).To(gomega.BeTrue(), "retain assignment state after failed SNAT compensation")
		gomega.Expect(state.statusMap).To(gomega.HaveKeyWithValue(status, egressStatusStatePendingReprogramSNATRestore))
		gomega.Eventually(f.nats, egressIPReprogramTimeout).Should(gomega.BeEmpty(), "the old NAT was deleted before compensation failed")

		restore := func() error {
			return e.podAssignment.DoWithLock(getPodKey(f.pod), func(string) error {
				return e.restorePendingReprogrammedPodSNATs(&util.DefaultNetInfo{}, f.pod, state)
			})
		}
		gomega.Expect(restore()).To(gomega.MatchError(gomega.ContainSubstring("injected NAT insertion failure")))
		gomega.Expect(state.statusMap).To(gomega.HaveKeyWithValue(status, egressStatusStatePendingReprogramSNATRestore))
		e.nbClient = f.ovn.nbClient
		e.nodeState.Delete(f.pod.Spec.NodeName)
		gomega.Expect(restore()).To(gomega.MatchError(gomega.ContainSubstring("awaits node reconciliation")))
		gomega.Expect(state.statusMap).To(gomega.HaveKeyWithValue(status, egressStatusStatePendingReprogramSNATRestore),
			"an unobserved node must not make skipped compensation look successful")
		gomega.Expect(e.SyncNodeCache()).To(gomega.Succeed())
		gomega.Expect(restore()).To(gomega.Succeed())
		gomega.Eventually(f.nats, egressIPReprogramTimeout).Should(gomega.ConsistOf(gomega.SatisfyAll(
			gomega.HaveField("LogicalIP", "10.128.0.4"), gomega.HaveField("ExternalIP", "192.0.2.10"),
		)))
		gomega.Expect(state.statusMap).To(gomega.HaveKeyWithValue(status, egressStatusStatePending))
		gomega.Expect(f.reconcile(status)).To(gomega.Succeed())
		gomega.Eventually(f.nats, egressIPReprogramTimeout).Should(gomega.ConsistOf(gomega.SatisfyAll(
			gomega.HaveField("LogicalIP", "10.128.0.4"), gomega.HaveField("ExternalIP", status.EgressIP),
		)))
	})
})

var _ = ginkgo.Describe("EgressIP pod retry after port setup", func() {
	ginkgo.DescribeTable("queues only local port changes", func(node string, initial, enabled, queued bool) {
		gomega.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
		config.OVNKubernetesFeature.EnableEgressIP = enabled
		t := newTPod(node, "10.128.1.0/24", "10.128.1.2", "10.128.1.1", "pod", "10.128.1.3", "0a:58:0a:80:01:03", "namespace")
		pod := ovntest.NewPod(t.namespace, t.podName, node, t.podIP)
		setPodAnnotations(pod, t)
		f := NewFakeOVN(false, "node1")
		f.startWithDBSetup(libovsdbtest.TestSetup{NBData: getDefaultNetExpectedPodsAndSwitches([]testPod{t}, []string{node})},
			pod, newNode(node, "192.0.2.10/24"), ovntest.NewNamespace(t.namespace))
		ginkgo.DeferCleanup(f.shutdown)
		oc := f.controller
		if !enabled {
			oc.eIPC = nil
		}
		t.populateLogicalSwitchCache(f)
		gomega.Expect(oc.WatchNamespaces()).To(gomega.Succeed())
		var previous *corev1.Pod
		if !initial {
			previous = pod.DeepCopy()
			f.portCache.add(pod, node, types.DefaultNetworkName, types.DefaultNetworkName, t.portUUID, nil, ovntest.MustParseIPNets(t.podIP+"/24"))
		}
		_, err := oc.ReconcilePod(context.Background(), previous, pod, nil)
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "apply pod networking before checking the EgressIP queue")
		gomega.Expect(retry.CheckRetryObj(pod.Namespace+"/"+pod.Name, oc.retryEgressIPPods)).To(gomega.Equal(queued), "check the pod's EgressIP retry entry")
	},
		ginkgo.Entry("local setup", "node1", true, true, true),
		ginkgo.Entry("remote setup", "node2", true, true, false),
		ginkgo.Entry("unchanged local port", "node1", false, true, false),
		ginkgo.Entry("EgressIP disabled", "node1", true, false, false),
	)
})
