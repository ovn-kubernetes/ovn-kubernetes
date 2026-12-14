// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	nadapi "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/urfave/cli/v2"
	kubevirtv1 "kubevirt.io/api/core/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	utilnet "k8s.io/utils/net"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	ipallocator "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/allocator/ip"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kubevirt"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	libovsdbutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	apbroutecontroller "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/controller/apbroute"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/retry"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	ovntypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

type podCleanupFailureClient struct {
	libovsdbclient.Client
	failDeleteTable string
}

// Transact fails deletes from the selected table without disrupting other cleanup transactions.
func (c *podCleanupFailureClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	for _, op := range ops {
		if op.Op == ovsdb.OperationDelete && op.Table == c.failDeleteTable {
			return nil, fmt.Errorf("injected %s cleanup failure", c.failDeleteTable)
		}
		// OVN removes static routes when the router drops its reference.
		if c.failDeleteTable == nbdb.LogicalRouterStaticRouteTable && op.Table == nbdb.LogicalRouterTable {
			for _, mutation := range op.Mutations {
				if mutation.Column == "static_routes" && mutation.Mutator == ovsdb.MutateOperationDelete {
					return nil, fmt.Errorf("injected %s cleanup failure", c.failDeleteTable)
				}
			}
		}
	}
	return c.Client.Transact(ctx, ops...)
}

type failPodPolicyCleanupClient struct {
	libovsdbclient.Client
}

type pausePodTransactionClient struct {
	libovsdbclient.Client
	table   string
	op      string
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *pausePodTransactionClient) Transact(ctx context.Context, operations ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	for _, operation := range operations {
		if operation.Table == c.table && operation.Op != ovsdb.OperationWait && (c.op == "" || c.op == operation.Op) {
			c.once.Do(func() { close(c.started) })
			select {
			case <-c.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			break
		}
	}
	return c.Client.Transact(ctx, operations...)
}

func (c *failPodPolicyCleanupClient) Transact(ctx context.Context, operations ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	for _, operation := range operations {
		if operation.Table == nbdb.PortGroupTable {
			return nil, fmt.Errorf("injected policy cleanup failure")
		}
	}
	return c.Client.Transact(ctx, operations...)
}

func getPodAnnotations(fakeClient kubernetes.Interface, namespace, name string) string {
	pod, err := fakeClient.CoreV1().Pods(namespace).Get(context.TODO(), name, metav1.GetOptions{})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	return pod.Annotations[ovntypes.OvnPodAnnotationName]
}

func newNode(nodeName, nodeIPv4CIDR string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
			Annotations: map[string]string{
				"k8s.ovn.org/node-primary-ifaddr": fmt.Sprintf("{\"ipv4\": \"%s\", \"ipv6\": \"%s\"}", nodeIPv4CIDR, ""),
				"k8s.ovn.org/node-subnets":        fmt.Sprintf("{\"default\":\"%s\"}", v4Node1Subnet),
				util.OVNNodeHostCIDRs:             fmt.Sprintf("[\"%s\"]", nodeIPv4CIDR),
				util.OvnNodeChassisID:             chassisIDForNode(nodeName),
			},
			Labels: map[string]string{
				"k8s.ovn.org/egress-assignable": "",
			},
		},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{
					Type:   corev1.NodeReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}
}

func newNodeNotEgressableV6Only(nodeName, nodeIPv6 string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
			Annotations: map[string]string{
				"k8s.ovn.org/node-primary-ifaddr": fmt.Sprintf("{\"ipv4\": \"%s\", \"ipv6\": \"%s\"}", "", nodeIPv6),
				"k8s.ovn.org/node-subnets":        fmt.Sprintf("{\"default\":\"%s\"}", v6Node1Subnet),
				util.OVNNodeHostCIDRs:             fmt.Sprintf("[\"%s\"]", nodeIPv6),
				util.OvnNodeChassisID:             chassisIDForNode(nodeName),
			},
		},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{
					Type:   corev1.NodeReady,
					Status: corev1.ConditionTrue,
				},
			},
			Addresses: []corev1.NodeAddress{
				{
					Type:    corev1.NodeInternalIP,
					Address: nodeIPv6,
				},
			},
		},
	}
}

type testPod struct {
	portUUID      string
	nodeName      string
	nodeChassisID string
	nodeSubnet    string
	nodeMgtIP     string
	nodeGWIP      string
	podName       string
	podIP         string
	hostNetwork   bool
	podMAC        string
	namespace     string
	portName      string
	routes        []util.PodRoute
	noIfaceIdVer  bool
	networkRole   string

	udnPodInfos map[string]*udnPodInfo
}

type udnPodInfo struct {
	nodeSubnet  string
	nodeMgtIP   string
	nodeGWIP    string
	role        string
	routes      []util.PodRoute
	allportInfo map[string]portInfo
}

type portInfo struct {
	portUUID  string
	podIP     string
	podMAC    string
	portName  string
	tunnelID  int
	prefixLen int
}

func chassisIDForNode(nodeName string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(nodeName)).String()
}

func requestedChassisForPod(pod testPod) string {
	if pod.nodeChassisID != "" {
		return pod.nodeChassisID
	}
	if pod.nodeName == "" {
		return ""
	}
	return chassisIDForNode(pod.nodeName)
}

func newTPod(nodeName, nodeSubnet, nodeMgtIP, nodeGWIP, podName, podIPs, podMAC, namespace string) testPod {
	portName := util.GetLogicalPortName(namespace, podName)
	nodeChassisID := ""
	if nodeName != "" {
		nodeChassisID = chassisIDForNode(nodeName)
	}
	to := testPod{
		portUUID:      portName + "-UUID",
		nodeSubnet:    nodeSubnet,
		nodeMgtIP:     nodeMgtIP,
		nodeGWIP:      nodeGWIP,
		podIP:         podIPs,
		podMAC:        podMAC,
		portName:      portName,
		nodeName:      nodeName,
		nodeChassisID: nodeChassisID,
		podName:       podName,
		namespace:     namespace,
		udnPodInfos:   map[string]*udnPodInfo{},
		networkRole:   ovntypes.NetworkRolePrimary, // all tests here run with network-segmentation disabled by default by default
	}

	var routeSources []*net.IPNet
	for _, podIP := range strings.Split(podIPs, " ") {
		if podIP == "" {
			continue
		}

		isIPv6 := ovntest.MustParseIP(podIP).To4() == nil

		for _, subnet := range config.Default.ClusterSubnets {
			if utilnet.IsIPv6CIDR(subnet.CIDR) == isIPv6 {
				routeSources = append(routeSources, subnet.CIDR)
			}
		}
		for _, sc := range config.Kubernetes.ServiceCIDRs {
			if utilnet.IsIPv6CIDR(sc) == isIPv6 {
				routeSources = append(routeSources, sc)
			}
		}
		hairpinMasqueradeIP := config.Gateway.MasqueradeIPs.V4OVNServiceHairpinMasqueradeIP.String()
		mask := 32
		if isIPv6 {
			hairpinMasqueradeIP = config.Gateway.MasqueradeIPs.V6OVNServiceHairpinMasqueradeIP.String()
			mask = 128
		}
		routeSources = append(routeSources, ovntest.MustParseIPNet(fmt.Sprintf("%s/%d", hairpinMasqueradeIP, mask)))
		joinNet := config.Gateway.V4JoinSubnet
		if isIPv6 {
			joinNet = config.Gateway.V6JoinSubnet
		}
		routeSources = append(routeSources, ovntest.MustParseIPNet(joinNet))
	}

	var gwIPs []string
	if nodeGWIP != "" {
		gwIPs = strings.Split(nodeGWIP, " ")
	}
	var gwIPv4, gwIPv6 *net.IP
	for _, gwIP := range gwIPs {
		gwNetIP := ovntest.MustParseIP(gwIP)
		isIPv6 := gwNetIP.To4() == nil
		if isIPv6 {
			gwIPv6 = &gwNetIP
		} else {
			gwIPv4 = &gwNetIP
		}
	}
	for _, rs := range routeSources {
		isIPv6 := ovntest.MustParseIPNet(rs.String()).IP.To4() == nil
		gwIP := gwIPv4
		if isIPv6 {
			gwIP = gwIPv6
		}
		if gwIP == nil {
			continue
		}
		to.routes = append(to.routes, util.PodRoute{Dest: rs, NextHop: *gwIP})
	}

	return to
}

func (p testPod) populateControllerLogicalSwitchCache(bnc *BaseNetworkController) {
	gomega.Expect(p.nodeName).NotTo(gomega.Equal(""))
	subnets := []*net.IPNet{}
	for _, subnet := range strings.Split(p.nodeSubnet, " ") {
		subnets = append(subnets, ovntest.MustParseIPNet(subnet))
	}
	err := bnc.lsManager.AddOrUpdateSwitch(bnc.GetNetworkScopedSwitchName(p.nodeName), subnets, nil, nil)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
}

func (p testPod) populateLogicalSwitchCache(fakeOvn *FakeOVN) {
	p.populateControllerLogicalSwitchCache(&fakeOvn.controller.BaseNetworkController)
}

func (p testPod) getAnnotationsJson() string {
	type podRoute struct {
		Dest    string `json:"dest"`
		NextHop string `json:"nextHop"`
	}
	type podAnnotation struct {
		MAC      string     `json:"mac_address"`
		IP       string     `json:"ip_address,omitempty"`
		IPs      []string   `json:"ip_addresses"`
		Gateway  string     `json:"gateway_ip,omitempty"`
		Gateways []string   `json:"gateway_ips,omitempty"`
		Routes   []podRoute `json:"routes,omitempty"`
		TunnelID int        `json:"tunnel_id,omitempty"`
		Role     string     `json:"role,omitempty"`
	}

	var address string
	addresses := []string{}
	for _, podIP := range strings.Split(p.podIP, " ") {
		if utilnet.IsIPv4String(podIP) {
			podIP += "/24"
		} else if utilnet.IsIPv6String(podIP) {
			podIP += "/64"
		}
		addresses = append(addresses, podIP)
	}
	if len(addresses) == 1 {
		address = addresses[0]
	}

	var nodeGWIPs []string
	if p.nodeGWIP != "" {
		nodeGWIPs = strings.Split(p.nodeGWIP, " ")
	}
	var nodeGWIP string
	if len(nodeGWIPs) == 1 {
		nodeGWIP = nodeGWIPs[0]
	}

	var routes []podRoute
	for _, route := range p.routes {
		routes = append(routes, podRoute{Dest: route.Dest.String(), NextHop: route.NextHop.String()})
	}

	podAnnotations := map[string]podAnnotation{
		"default": {
			MAC:      p.podMAC,
			IP:       address,
			IPs:      addresses,
			Gateway:  nodeGWIP,
			Gateways: nodeGWIPs,
			Routes:   routes,
			Role:     p.networkRole,
		},
	}

	for _, portInfos := range p.udnPodInfos {
		var udnIfaceRoutes []podRoute
		for _, route := range portInfos.routes {
			udnIfaceRoutes = append(
				udnIfaceRoutes,
				podRoute{Dest: route.Dest.String(), NextHop: route.NextHop.String()},
			)
		}
		for nad, portInfo := range portInfos.allportInfo {
			ipPrefix := 24
			if ovntest.MustParseIP(p.podIP).To4() == nil {
				ipPrefix = 64
			}
			if portInfo.prefixLen != 0 {
				ipPrefix = portInfo.prefixLen
			}
			ip := fmt.Sprintf("%s/%d", portInfo.podIP, ipPrefix)
			podAnnotation := podAnnotation{
				MAC:      portInfo.podMAC,
				IP:       ip,
				IPs:      []string{ip},
				TunnelID: portInfo.tunnelID,
				Role:     portInfos.role,
				Routes:   udnIfaceRoutes,
			}
			if portInfos.nodeGWIP != "" {
				podAnnotation.Gateway = portInfos.nodeGWIP
				podAnnotation.Gateways = []string{portInfos.nodeGWIP}
			}
			podAnnotations[nad] = podAnnotation
		}
	}

	bytes, err := json.Marshal(podAnnotations)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	return string(bytes)
}

func setPodAnnotations(podObj *corev1.Pod, testPod testPod) {
	if podObj.Annotations == nil {
		podObj.Annotations = map[string]string{}
	}
	podObj.Annotations[ovntypes.OvnPodAnnotationName] = testPod.getAnnotationsJson()
}

func getDefaultNetExpectedPodsAndSwitches(pods []testPod, nodes []string) []libovsdbtest.TestData {
	return getDefaultNetExpectedDataPodsSwitchesPortGroup(pods, nodes, "")
}

func getExpectedPodsAndSwitches(netInfo util.NetInfo, pods []testPod, nodes []string, nadKey string) []libovsdbtest.TestData {
	return getExpectedDataPodsSwitchesPortGroup(netInfo, pods, nodes, "", nadKey)
}

func getDefaultNetExpectedDataPodsSwitchesPortGroup(pods []testPod, nodes []string, namespacedPortGroup string) []libovsdbtest.TestData {
	return getExpectedDataPodsSwitchesPortGroup(&util.DefaultNetInfo{}, pods, nodes, namespacedPortGroup, "")
}

func getExpectedDataPodsSwitchesPortGroup(netInfo util.NetInfo, pods []testPod, nodes []string, namespacedPortGroup string, nadKey string) []libovsdbtest.TestData {
	if !netInfo.IsDefault() && nadKey == "" {
		panic("missing NAD key for non-default network")
	}
	nodeslsps := make(map[string][]string)
	var logicalSwitchPorts []*nbdb.LogicalSwitchPort
	for _, pod := range pods {
		var portName string
		if netInfo.IsDefault() {
			portName = util.GetLogicalPortName(pod.namespace, pod.podName)
		} else {
			portName = util.GetUserDefinedNetworkLogicalPortName(pod.namespace, pod.podName, nadKey)
		}
		var lspUUID string
		if len(pod.portUUID) == 0 {
			lspUUID = portName + "-UUID"
		} else {
			lspUUID = pod.portUUID
		}
		podAddr := fmt.Sprintf("%s %s", pod.podMAC, pod.podIP)
		lsp := &nbdb.LogicalSwitchPort{
			UUID:      lspUUID,
			Name:      portName,
			Addresses: []string{podAddr},
			ExternalIDs: map[string]string{
				"pod":       "true",
				"namespace": pod.namespace,
			},
			Options: map[string]string{
				libovsdbops.RequestedChassis: requestedChassisForPod(pod),
				"iface-id-ver":               pod.podName,
			},
			PortSecurity: []string{podAddr},
		}
		if pod.noIfaceIdVer {
			delete(lsp.Options, "iface-id-ver")
		}
		if !netInfo.IsDefault() {
			lsp.ExternalIDs["k8s.ovn.org/network"] = netInfo.GetNetworkName()
			lsp.ExternalIDs["k8s.ovn.org/nad"] = nadKey
			lsp.ExternalIDs["k8s.ovn.org/topology"] = netInfo.TopologyType()
		}
		logicalSwitchPorts = append(logicalSwitchPorts, lsp)
		nodeslsps[pod.nodeName] = append(nodeslsps[pod.nodeName], lspUUID)
	}
	var logicalSwitches []*nbdb.LogicalSwitch
	for _, node := range nodes {
		logicalSwitches = append(logicalSwitches, &nbdb.LogicalSwitch{
			UUID:  netInfo.GetNetworkScopedSwitchName(node) + "-UUID",
			Name:  netInfo.GetNetworkScopedSwitchName(node),
			Ports: nodeslsps[node],
		})
	}
	data := []libovsdbtest.TestData{}
	for _, lsp := range logicalSwitchPorts {
		data = append(data, lsp)
	}
	for _, ls := range logicalSwitches {
		data = append(data, ls)
	}
	if namespacedPortGroup != "" {
		// namespace port group is created
		pgIDs := getNamespacePortGroupDbIDs(namespacedPortGroup, ovntypes.DefaultNetworkControllerName)
		pg := libovsdbutil.BuildPortGroup(pgIDs, logicalSwitchPorts, nil)
		pg.UUID = pg.Name + "-UUID"
		data = append(data, pg)
	}

	return data
}

var _ = ginkgo.Describe("OVN Pod Operations", func() {
	var (
		app       *cli.App
		fakeOvn   *FakeOVN
		initialDB libovsdbtest.TestSetup
	)

	const (
		node1Name = "node1"
		node2Name = "node2"
	)

	ginkgo.BeforeEach(func() {
		// Restore global default values before each testcase
		gomega.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
		app = cli.NewApp()
		app.Name = "test"
		app.Flags = config.Flags

		fakeOvn = NewFakeOVN(true, node1Name)
		initialDB = libovsdbtest.TestSetup{
			NBData: []libovsdbtest.TestData{
				&nbdb.LogicalSwitch{
					Name: "node1",
				},
			},
		}

	})

	ginkgo.AfterEach(func() {
		fakeOvn.shutdown()
	})

	ginkgo.Context("during execution", func() {
		startFailedMigration := func(successorIP string) (testPod, *corev1.Pod, *corev1.Pod, *corev1.Pod) {
			config.Gateway.DisableSNATMultipleGWs = true
			t := newTPod(node1Name, "10.128.1.0/24", "10.128.1.2", "10.128.1.1",
				"failed-target", "10.128.1.3", "0a:58:0a:80:01:03", "namespace1")
			failed := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
			setPodAnnotations(failed, t)
			failed.Labels = map[string]string{kubevirtv1.MigrationJobLabel: "failed-migration", kubevirtv1.VirtualMachineNameLabel: "vm1", kubevirtv1.AppLabel: "virt-launcher"}
			failed.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
			failed.Annotations[kubevirtv1.DomainAnnotation] = "vm1"
			failed.Status.Phase = corev1.PodFailed
			failed.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
			source := failed.DeepCopy()
			source.Name, source.UID = "source", "source"
			source.Spec.NodeName = node2Name
			source.Status.Phase = corev1.PodRunning
			source.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
			newer := failed.DeepCopy()
			newer.Name, newer.UID = "newer-target", "newer-target"
			newer.Status.Phase = corev1.PodRunning
			newer.CreationTimestamp = metav1.NewTime(time.Unix(3, 0))

			if successorIP == "" {
				delete(newer.Annotations, ovntypes.OvnPodAnnotationName)
			} else {
				successor := t
				successor.podIP = successorIP
				newer.Status.PodIP = successorIP
				newer.Status.PodIPs = []corev1.PodIP{{IP: successorIP}}
				setPodAnnotations(newer, successor)
			}

			nat := &nbdb.NAT{UUID: uuid.NewString(), Type: nbdb.NATTypeSNAT, LogicalIP: t.podIP, ExternalIP: "192.0.2.10"}
			router := &nbdb.LogicalRouter{UUID: uuid.NewString(), Name: ovntypes.GWRouterPrefix + node1Name, Nat: []string{nat.UUID}}
			initialDB.NBData = append(getDefaultNetExpectedPodsAndSwitches([]testPod{t}, []string{node1Name}), router, nat)
			node := newNode(node1Name, "192.0.2.10/24")
			node.Annotations[util.OvnNodeL3GatewayConfig] = `{"default":{"mode":"local","mac-address":"7e:57:f8:f0:3c:51","ip-addresses":["192.0.2.10/24"]}}`
			dns := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Namespace: config.Kubernetes.DNSServiceNamespace, Name: config.Kubernetes.DNSServiceName},
				Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.10", ClusterIPs: []string{"10.96.0.10"}},
			}
			fakeOvn.startWithDBSetup(initialDB, source, failed, newer, dns, node, ovntest.NewNamespace(t.namespace))
			t.populateLogicalSwitchCache(fakeOvn)
			oc := fakeOvn.controller
			gomega.Expect(oc.WatchNamespaces()).To(gomega.Succeed(), "start namespace reconciliation")
			return t, source, failed, newer
		}

		ginkgo.It("does not copy the old VM annotation to a replacement launcher", func() {
			_, _, _, target := startFailedMigration("")
			oc := fakeOvn.controller
			stale := target.DeepCopy()
			stale.UID = "previous"
			_, err := oc.ensurePodAnnotation(context.Background(), stale, ovntypes.DefaultNetworkName)
			gomega.Expect(err).To(gomega.MatchError(apierrors.IsNotFound, "IsNotFound"), "the previous launcher no longer exists")
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("UID")), "explain why the launcher was rejected")
			current, err := fakeOvn.fakeClient.KubeClient.CoreV1().Pods(target.Namespace).Get(context.Background(), target.Name, metav1.GetOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "read the replacement from the API")
			gomega.Expect(current.Annotations).NotTo(gomega.HaveKey(ovntypes.OvnPodAnnotationName), "the stale worker must leave the replacement alone")
			annotation, err := oc.ensurePodAnnotation(context.Background(), current, ovntypes.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "the current launcher can inherit the VM address")
			gomega.Expect(annotation.IPs).To(gomega.Equal(ovntest.MustParseIPNets("10.128.1.3/24")), "inherit the source address")
		})

		ginkgo.DescribeTable("cleans up failed target SNAT for an IP from another zone", func(reused bool, wantSNATs int) {
			_, source, failed, _ := startFailedMigration("10.128.1.4")
			oc := fakeOvn.controller
			oc.lsManager.DeleteSwitch(node1Name)
			if reused {
				store := oc.watchFactory.PodCoreInformer().Informer().GetStore()
				// The informer can still report the source with the same IP.
				other := source.DeepCopy()
				other.Name, other.UID, other.Spec.NodeName = "other", "other", node1Name
				// OVN can install SNAT before the kubelet publishes the IP.
				other.Status.PodIP, other.Status.PodIPs = "", nil
				other.Labels[kubevirtv1.VirtualMachineNameLabel] = "vm2"
				other.Annotations[kubevirtv1.DomainAnnotation] = "vm2"
				gomega.Expect(store.Add(other)).To(gomega.Succeed(), "another VM took over the IP on the target node")
			}

			gomega.Expect(oc.deleteLogicalPort(context.Background(), failed, nil)).To(gomega.Succeed(), "clean up the failed migration target")
			gomega.Eventually(func() ([]nbdb.NAT, error) {
				var nats []nbdb.NAT
				err := fakeOvn.nbClient.List(context.Background(), &nats)
				return nats, err
			}, 2*time.Second).Should(gomega.HaveLen(wantSNATs), "keep the target node's SNAT only if another VM uses the IP there")
		},
			ginkgo.Entry("keeps SNAT after another VM takes over the IP", true, 1),
			ginkgo.Entry("removes SNAT when only the source on another node uses the IP", false, 0),
		)

		ginkgo.It("retains failed target cleanup when the successor uses a different IP", func() {
			_, source, failed, newer := startFailedMigration("10.128.1.4")
			oc := fakeOvn.controller
			// Startup skips the failed target and its successor uses a different IP.
			gomega.Expect(oc.syncPods(context.Background(), []interface{}{source, failed, newer})).To(gomega.Succeed())
			ips := ovntest.MustParseIPNets("10.128.1.3/24")
			gomega.Expect(oc.lsManager.OwnsIPs(node1Name, oc.podIPOwner(failed, ovntypes.DefaultNetworkName), ips)).To(gomega.BeFalse())
			oc.nbClient = &podCleanupFailureClient{Client: fakeOvn.nbClient, failDeleteTable: nbdb.NATTable}
			gomega.Expect(oc.deleteLogicalPort(context.Background(), failed, nil)).To(gomega.MatchError(gomega.ContainSubstring("injected NAT cleanup failure")))
			gomega.Expect(oc.lsManager.AllocateIPs(node1Name, "next-owner", ips)).To(
				gomega.MatchError(ipallocator.ErrAllocatedByOther), "a failed cleanup must keep the IP reserved")
			gomega.Expect(oc.watchFactory.PodCoreInformer().Informer().GetStore().Delete(source)).To(gomega.Succeed(), "retire the last launcher using the old IP")
			oc.nbClient = fakeOvn.nbClient
			gomega.Expect(oc.deleteLogicalPort(context.Background(), failed, nil)).To(gomega.Succeed(), "retry cleanup with the temporary reservation")
			gomega.Eventually(func() ([]nbdb.NAT, error) {
				var nats []nbdb.NAT
				err := fakeOvn.nbClient.List(context.Background(), &nats)
				return nats, err
			}, 2*time.Second).Should(gomega.BeEmpty(), "a different IP does not take over the target's SNAT")
			gomega.Expect(oc.lsManager.AllocateIPs(node1Name, "next-owner", ips)).To(gomega.Succeed(), "release the orphaned IP after cleanup")
		})

		startCleanupWorker := func(oc *DefaultNetworkController, pod *corev1.Pod, release func()) (<-chan error, context.CancelFunc, func()) {
			ctx, cancel := context.WithCancel(context.Background())
			result := make(chan error, 1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				result <- oc.deleteLogicalPort(ctx, pod, nil)
			}()
			return result, cancel, func() {
				cancel()
				release()
				gomega.Eventually(done, 5*time.Second).Should(gomega.BeClosed(), "join cleanup before stopping the controller")
			}
		}

		ginkgo.DescribeTable("retries pod cleanup after cancellation", func(duringSNAT bool, operation string) {
			_, source, failed, _ := startFailedMigration("10.128.1.4")
			oc := fakeOvn.controller
			paused := &pausePodTransactionClient{Client: fakeOvn.nbClient, table: nbdb.NATTable, started: make(chan struct{}), release: make(chan struct{})}
			if duringSNAT {
				oc.nbClient = paused
			}
			key := types.NamespacedName{Namespace: failed.Namespace, Name: failed.Name}
			ips := ovntest.MustParseIPNets("10.128.1.3/24")
			err := oc.externalGatewayRouteInfo.CreateOrLoad(key, func(*apbroutecontroller.RouteInfo) error {
				done, cancel, stop := startCleanupWorker(oc, failed, func() { close(paused.release) })
				defer stop()
				if duringSNAT {
					gomega.Eventually(paused.started, 5*time.Second).Should(gomega.BeClosed(), "wait for SNAT deletion")
				} else {
					gomega.Eventually(func() bool {
						return ovntest.GoroutineHasFrames("ovn.(*DefaultNetworkController).deleteGWRoutesForPod", "LockKeyWithContext")
					}, 5*time.Second).Should(gomega.BeTrue(), "wait for the busy gateway route")
				}
				cancel()
				var cleanupErr error
				gomega.Eventually(done, 5*time.Second).Should(gomega.Receive(&cleanupErr),
					"canceled cleanup must stop while the gateway route is locked")
				gomega.Expect(cleanupErr).To(gomega.MatchError(context.Canceled))
				gomega.Expect(cleanupErr).To(gomega.MatchError(gomega.ContainSubstring(operation)),
					"keep the failed operation in the cancellation error")
				return nil
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "release the gateway route")
			gomega.Expect(oc.lsManager.AllocateIPs(node1Name, "next-owner", ips)).To(
				gomega.MatchError(ipallocator.ErrAllocatedByOther), "keep the address reserved for retry")
			oc.nbClient = fakeOvn.nbClient
			gomega.Expect(oc.deleteLogicalPort(context.Background(), failed, nil)).To(gomega.Succeed(), "finish cleanup on retry")
			gomega.Expect(oc.lsManager.OwnsIPs(node1Name, oc.podIPOwner(source, ovntypes.DefaultNetworkName), ips)).To(
				gomega.BeTrue(), "hand the temporary reservation to the source on the other node")
		},
			ginkgo.Entry("during SNAT deletion", true, "cannot delete GR SNAT"),
			ginkgo.Entry("while waiting for the gateway route", false, "cannot delete gateway routes"),
		)

		ginkgo.DescribeTable("hands off a temporary reservation when a successor appears during SNAT deletion", func(node string) {
			_, source, failed, newer := startFailedMigration("10.128.1.3")
			oc := fakeOvn.controller
			store := oc.watchFactory.PodCoreInformer().Informer().GetStore()
			gomega.Expect(store.Delete(source)).To(gomega.Succeed(), "retire the source before the successor appears")
			gomega.Expect(store.Delete(newer)).To(gomega.Succeed(), "start teardown before seeing the successor")
			newer = newer.DeepCopy()
			newer.Spec.NodeName = node
			paused := &pausePodTransactionClient{Client: fakeOvn.nbClient, table: nbdb.NATTable, started: make(chan struct{}), release: make(chan struct{})}
			oc.nbClient = paused
			resume := sync.OnceFunc(func() { close(paused.release) })
			done, _, stop := startCleanupWorker(oc, failed, resume)
			defer stop()
			gomega.Eventually(paused.started, 5*time.Second).Should(gomega.BeClosed(), "wait for the temporary IP reservation")
			gomega.Expect(store.Add(newer)).To(gomega.Succeed(), "publish the successor before old cleanup finishes")
			resume()
			gomega.Eventually(done, 5*time.Second).Should(gomega.Receive(gomega.Succeed()), "finish the failed target's cleanup")
			ips := ovntest.MustParseIPNets("10.128.1.3/24")
			gomega.Expect(oc.lsManager.OwnsIPs(node1Name, oc.podIPOwner(newer, ovntypes.DefaultNetworkName), ips)).To(
				gomega.BeTrue(), "the successor must inherit the temporary reservation before its worker runs")
		},
			ginkgo.Entry("on the same node", node1Name),
			ginkgo.Entry("on a different node", node2Name),
		)

		ginkgo.It("hands the cleanup reservation to a launcher that inherits the IP during a retry", func() {
			ctx := context.Background()
			_, _, failed, newer := startFailedMigration("")
			oc := fakeOvn.controller
			store := oc.watchFactory.PodCoreInformer().Informer().GetStore()
			gomega.Expect(store.Delete(newer)).To(gomega.Succeed(), "start cleanup before the new target arrives")
			oc.nbClient = &podCleanupFailureClient{Client: fakeOvn.nbClient, failDeleteTable: nbdb.NATTable}
			gomega.Expect(oc.deleteLogicalPort(ctx, failed, nil)).To(gomega.MatchError(gomega.ContainSubstring("injected NAT cleanup failure")))
			oc.nbClient = fakeOvn.nbClient

			gomega.Expect(store.Add(newer)).To(gomega.Succeed(), "publish the unannotated target")
			allocate := func() error {
				_, _, err := oc.allocatePodAnnotation(ctx, newer, nil, newer.Name, ovntypes.DefaultNetworkName, nil, ovntypes.NetworkRolePrimary)
				return err
			}
			gomega.Expect(allocate()).To(gomega.MatchError(ipallocator.ErrAllocatedByOther), "cleanup still holds the inherited address")
			gomega.Eventually(func() bool {
				pod, err := oc.watchFactory.GetPod(newer.Namespace, newer.Name)
				return err == nil && pod.Annotations[ovntypes.OvnPodAnnotationName] != ""
			}).Should(gomega.BeTrue(), "publish the inherited address before reserving it")

			gomega.Expect(oc.deleteLogicalPort(ctx, failed, nil)).To(gomega.Succeed(), "retry cleanup after the successor is annotated")
			ips := ovntest.MustParseIPNets("10.128.1.3/24")
			gomega.Expect(oc.lsManager.AllocateIPs(node1Name, "other-pod", ips)).To(
				gomega.MatchError(ipallocator.ErrAllocatedByOther), "the inherited IP must stay reserved between retries")
			gomega.Expect(allocate()).To(gomega.Succeed(), "the successor can use the inherited address")
		})

		ginkgo.DescribeTable("retains failed target cleanup when an unconfigured successor disappears", func(sourceGone bool) {
			_, source, failed, newer := startFailedMigration("")
			oc := fakeOvn.controller
			owner := oc.podIPOwner(failed, ovntypes.DefaultNetworkName)
			ips := ovntest.MustParseIPNets("10.128.1.3/24")
			gomega.Expect(oc.lsManager.AllocateIPs(node1Name, owner, ips)).To(gomega.Succeed(), "reserve the running VM's IP")
			gomega.Expect(oc.deleteLogicalPort(context.Background(), failed, nil)).To(gomega.MatchError(gomega.ContainSubstring("before handing off cleanup")), "keep the failed target pending while its successor has no cleanup addresses")
			gomega.Expect(oc.watchFactory.PodCoreInformer().Informer().GetStore().Delete(newer)).To(gomega.Succeed())
			gomega.Expect(oc.deleteLogicalPort(context.Background(), newer, nil)).To(gomega.Succeed(), "the unannotated successor has no port to clean")
			var nats []nbdb.NAT
			gomega.Expect(fakeOvn.nbClient.List(context.Background(), &nats)).To(gomega.Succeed())
			gomega.Expect(nats).To(gomega.HaveLen(1), "the retained failed target still owns SNAT cleanup")
			if sourceGone {
				gomega.Expect(oc.watchFactory.PodCoreInformer().Informer().GetStore().Delete(source)).To(gomega.Succeed())
				migrated := source.DeepCopy()
				migrated.Name, migrated.UID = "migrated", "migrated"
				migrated.Spec.NodeName = "node3"
				migrated.CreationTimestamp = metav1.NewTime(time.Unix(4, 0))
				gomega.Expect(oc.watchFactory.PodCoreInformer().Informer().GetStore().Add(migrated)).To(gomega.Succeed())
			}
			gomega.Expect(oc.deleteLogicalPort(context.Background(), failed, nil)).To(gomega.Succeed(), "retry retained cleanup after the unconfigured successor disappears")
			gomega.Expect(oc.lsManager.OwnsIPs(node1Name, owner, ips)).To(gomega.BeTrue(), "cleanup must preserve the VM's reservation")
			gomega.Eventually(func() ([]nbdb.NAT, error) {
				var nats []nbdb.NAT
				err := fakeOvn.nbClient.List(context.Background(), &nats)
				return nats, err
			}).Should(gomega.BeEmpty(), "remove the failed target's orphaned SNAT")
		},
			ginkgo.Entry("while the source is running", false),
			ginkgo.Entry("after the VM migrates again and the original source disappears", true),
		)

		ginkgo.It("retains failed target cleanup while the successor commits SNAT", func() {
			t, _, failed, newer := startFailedMigration("10.128.1.3")
			oc := fakeOvn.controller
			paused := &pausePodTransactionClient{Client: fakeOvn.nbClient, table: nbdb.NATTable, started: make(chan struct{}), release: make(chan struct{})}
			oc.nbClient = paused
			release := sync.OnceFunc(func() { close(paused.release) })
			var workers sync.WaitGroup
			defer func() {
				release()
				done := make(chan struct{})
				go func() { workers.Wait(); close(done) }()
				gomega.Eventually(done, 5*time.Second).Should(gomega.BeClosed())
			}()
			// Pause the newer target inside its SNAT transaction, after annotation
			// preparation has released the VM lock. Cleanup must wait on the
			// transaction's lock; the earlier annotation lock cannot mask it.
			added := make(chan error, 1)
			workers.Add(1)
			go func() {
				defer workers.Done()
				_, err := oc.addLogicalPort(context.Background(), newer)
				added <- err
			}()
			gomega.Eventually(paused.started).Should(gomega.BeClosed())
			deleted := make(chan error, 1)
			workers.Add(1)
			go func() {
				defer workers.Done()
				deleted <- oc.deleteLogicalPort(context.Background(), failed, nil)
			}()
			waitForOVNWorkerAtMutex("ovn.(*DefaultNetworkController).deleteLogicalPort", "kubevirt.WithLiveMigrationVMLock")
			gomega.Expect(deleted).NotTo(gomega.Receive(), "cleanup must wait for the SNAT transaction")
			release()
			gomega.Eventually(added).Should(gomega.Receive(gomega.Succeed()))
			gomega.Eventually(deleted).Should(gomega.Receive(gomega.Succeed()))
			gomega.Eventually(func() ([]nbdb.NAT, error) {
				var nats []nbdb.NAT
				err := fakeOvn.nbClient.List(context.Background(), &nats)
				return nats, err
			}).Should(gomega.ConsistOf(gomega.SatisfyAll(
				gomega.HaveField("LogicalIP", t.podIP), gomega.HaveField("ExternalIP", "192.0.2.10"),
			)))
			_, err := libovsdbops.GetLogicalSwitchPort(fakeOvn.nbClient,
				&nbdb.LogicalSwitchPort{Name: util.GetLogicalPortName(newer.Namespace, newer.Name)})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			_, err = libovsdbops.GetLogicalSwitchPort(fakeOvn.nbClient,
				&nbdb.LogicalSwitchPort{Name: util.GetLogicalPortName(failed.Namespace, failed.Name)})
			gomega.Expect(errors.Is(err, libovsdbclient.ErrNotFound)).To(gomega.BeTrue(), "retire only the failed launcher's port")
		})

		ginkgo.It("cancels VM port setup while waiting for ownership", func() {
			config.Gateway.DisableSNATMultipleGWs = true
			t := newTPod(node1Name, "10.128.1.0/24", "10.128.1.2", "10.128.1.1", "target", "10.128.1.3", "0a:58:0a:80:01:03", "namespace1")
			pod := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
			setPodAnnotations(pod, t)
			pod.Labels = map[string]string{kubevirtv1.VirtualMachineNameLabel: "vm1", kubevirtv1.AppLabel: "virt-launcher"}
			pod.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
			pod.Annotations[kubevirtv1.DomainAnnotation] = "vm1"
			fakeOvn.startWithDBSetup(initialDB, pod, newNode(node1Name, "192.0.2.10/24"), ovntest.NewNamespace(t.namespace))
			t.populateLogicalSwitchCache(fakeOvn)
			oc := fakeOvn.controller
			gomega.Expect(oc.WatchNamespaces()).To(gomega.Succeed())
			locked, gate := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			ctx, cancel := context.WithCancel(context.Background())
			var workers sync.WaitGroup
			defer func() {
				cancel()
				release()
				done := make(chan struct{})
				go func() { workers.Wait(); close(done) }()
				gomega.Eventually(done, 5*time.Second).Should(gomega.BeClosed(), "join canceled setup before stopping its fixtures")
			}()
			lockDone := make(chan error, 1)
			workers.Add(1)
			go func() {
				defer workers.Done()
				lockDone <- kubevirt.WithLiveMigrationVMLock(context.Background(), pod, func() error { close(locked); <-gate; return nil })
			}()
			gomega.Eventually(locked, time.Second).Should(gomega.BeClosed(), "hold the VM lock before setup")
			result := make(chan error, 1)
			workers.Add(1)
			go func() { defer workers.Done(); _, err := oc.addLogicalPort(ctx, pod); result <- err }()
			gomega.Eventually(func() bool {
				return ovntest.GoroutineHasFrames("ovn.(*DefaultNetworkController).addLogicalPort", "LockKeyWithContext")
			}, 5*time.Second).Should(gomega.BeTrue())
			cancel()
			gomega.Eventually(result, time.Second).Should(gomega.Receive(gomega.MatchError(context.Canceled)), "setup must stop while the VM lock is still held")
			release()
			gomega.Eventually(lockDone, time.Second).Should(gomega.Receive(gomega.Succeed()))
			_, err := libovsdbops.GetLogicalSwitchPort(fakeOvn.nbClient, &nbdb.LogicalSwitchPort{Name: t.portName})
			gomega.Expect(err).To(gomega.MatchError(libovsdbclient.ErrNotFound), "canceled setup must not create the port")
			var nats []nbdb.NAT
			gomega.Expect(fakeOvn.nbClient.List(context.Background(), &nats)).To(gomega.Succeed())
			gomega.Expect(nats).To(gomega.BeEmpty(), "canceled setup must not create SNAT")
		})

		ginkgo.Describe("holds VM ownership through route cleanup and IP release", func() {
			var (
				t                   testPod
				oc                  *DefaultNetworkController
				completed, newer    *corev1.Pod
				ips                 []*net.IPNet
				owner               string
				workers             sync.WaitGroup
				release             func()
				routesDone, deleted chan error
			)
			ginkgo.BeforeEach(func() {
				t = newTPod(node1Name, "10.128.1.0/24", "10.128.1.2", "10.128.1.1",
					"completed", "10.128.1.3", "0a:58:0a:80:01:03", "namespace1")
				completed = ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
				setPodAnnotations(completed, t)
				completed.Labels = map[string]string{kubevirtv1.VirtualMachineNameLabel: "vm1", kubevirtv1.AppLabel: "virt-launcher"}
				completed.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
				completed.Annotations[kubevirtv1.DomainAnnotation] = "vm1"
				completed.Status.Phase = corev1.PodSucceeded
				initialDB.NBData = getDefaultNetExpectedPodsAndSwitches([]testPod{t}, []string{node1Name})
				fakeOvn.startWithDBSetup(initialDB, completed, newNode(node1Name, "192.0.2.10/24"), ovntest.NewNamespace(t.namespace))
				t.populateLogicalSwitchCache(fakeOvn)
				oc = fakeOvn.controller
				gomega.Expect(oc.WatchNamespaces()).To(gomega.Succeed())
				ips = ovntest.MustParseIPNets("10.128.1.3/24")
				owner = oc.podIPOwner(completed, ovntypes.DefaultNetworkName)
				gomega.Expect(oc.lsManager.AllocateIPs(node1Name, owner, ips)).To(gomega.Succeed())

				routesLocked, releaseRoutes := make(chan struct{}), make(chan struct{})
				release = sync.OnceFunc(func() { close(releaseRoutes) })
				workers = sync.WaitGroup{}
				ginkgo.DeferCleanup(func() {
					release()
					done := make(chan struct{})
					go func() { workers.Wait(); close(done) }()
					gomega.Eventually(done, 5*time.Second).Should(gomega.BeClosed(), "join both workers before controller shutdown")
				})
				routesDone = make(chan error, 1)
				workers.Add(1)
				go func() {
					defer workers.Done()
					routesDone <- oc.externalGatewayRouteInfo.CreateOrLoad(types.NamespacedName{Namespace: completed.Namespace, Name: completed.Name}, func(*apbroutecontroller.RouteInfo) error {
						close(routesLocked)
						<-releaseRoutes
						return nil
					})
				}()
				gomega.Eventually(routesLocked, 5*time.Second).Should(gomega.BeClosed())
				deleted = make(chan error, 1)
				workers.Add(1)
				go func() { defer workers.Done(); deleted <- oc.deleteLogicalPort(context.Background(), completed, nil) }()
				waitForOVNWorkerAtMutex("ovn.(*DefaultNetworkController).deleteLogicalPort", "apbroute.(*ExternalGatewayRouteInfoCache).Cleanup")

				gomega.Expect(oc.lsManager.OwnsIPs(node1Name, owner, ips)).To(gomega.BeTrue(), "retain the IP until gateway route cleanup finishes")
				newer = completed.DeepCopy()
				newer.Name, newer.UID, newer.Status.Phase = "new-launcher", "new-launcher", corev1.PodRunning
			})

			finishRoutes := func() {
				ginkgo.GinkgoHelper()
				release()
				gomega.Eventually(routesDone, 5*time.Second).Should(gomega.Receive(gomega.Succeed()), "finish the route update")
			}
			publishSuccessor := func() {
				ginkgo.GinkgoHelper()
				gomega.Expect(oc.watchFactory.PodCoreInformer().Informer().GetStore().Add(newer)).To(gomega.Succeed(), "publish the successor during route cleanup")
			}

			ginkgo.It("releases the original reservation", func() {
				finishRoutes()
				gomega.Eventually(deleted, 5*time.Second).Should(gomega.Receive(gomega.Succeed()), "finish cleanup without a successor")
				gomega.Expect(oc.lsManager.OwnsIPs(node1Name, owner, ips)).To(gomega.BeFalse(), "release the original reservation")
			})

			ginkgo.DescribeTable("checks the successor address before release", func(ip string, inherited bool) {
				t.podIP = ip
				setPodAnnotations(newer, t)
				publishSuccessor()
				finishRoutes()
				gomega.Eventually(deleted, 5*time.Second).Should(gomega.Receive(gomega.Succeed()), "finish old launcher cleanup")
				gomega.Expect(oc.lsManager.OwnsIPs(node1Name, owner, ips)).To(gomega.Equal(inherited), "only inherited IPs stay reserved before successor setup")
			},
				ginkgo.Entry("keeps an inherited IP", "10.128.1.3", true),
				ginkgo.Entry("releases the previous IP when the successor uses a different IP", "10.128.1.4", false),
			)

			ginkgo.It("retries until the successor publishes its IP", func() {
				delete(newer.Annotations, ovntypes.OvnPodAnnotationName)
				publishSuccessor()
				finishRoutes()
				gomega.Eventually(deleted, 5*time.Second).Should(gomega.Receive(gomega.MatchError(gomega.ContainSubstring("waiting for network annotation"))), "retry unresolved ownership")
				gomega.Expect(oc.lsManager.OwnsIPs(node1Name, owner, ips)).To(gomega.BeTrue(), "reserve the IP until inheritance is known")

				t.podIP = "10.128.1.4"
				annotated := newer.DeepCopy()
				setPodAnnotations(annotated, t)
				gomega.Expect(oc.watchFactory.PodCoreInformer().Informer().GetStore().Update(annotated)).To(gomega.Succeed(), "publish the successor's own IP")
				gomega.Expect(oc.deleteLogicalPort(context.Background(), completed, nil)).To(gomega.Succeed(), "retry with known ownership")
				gomega.Expect(oc.lsManager.OwnsIPs(node1Name, owner, ips)).To(gomega.BeFalse(), "release the previous IP after retry")
			})

			ginkgo.It("serializes a new launcher behind cleanup", func() {
				publishSuccessor()
				allocated := make(chan error, 1)
				workers.Add(1)
				go func() {
					defer workers.Done()
					_, _, err := oc.allocatePodAnnotation(context.Background(), newer, nil, newer.Name,
						ovntypes.DefaultNetworkName, &nadapi.NetworkSelectionElement{}, ovntypes.NetworkRolePrimary)
					allocated <- err
				}()
				waitForOVNWorkerAtMutex("ovn.(*BaseNetworkController).allocatePodAnnotation", "kubevirt.WithLiveMigrationVMLock")
				gomega.Expect(allocated).NotTo(gomega.Receive(), "the successor must wait until old cleanup finishes")
				finishRoutes()
				gomega.Eventually(deleted, 5*time.Second).Should(gomega.Receive(gomega.Succeed()), "finish old launcher cleanup")
				gomega.Eventually(allocated, 5*time.Second).Should(gomega.Receive(gomega.Succeed()), "finish successor allocation")
				gomega.Expect(oc.lsManager.OwnsIPs(node1Name, owner, ips)).To(gomega.BeTrue(), "the new launcher's reservation must survive old cleanup")
			})
		})

		ginkgo.DescribeTable("reconciles UDN open ports from committed state and retries failed updates", func(ipv6 bool) {
			config.OVNKubernetesFeature.EnableMultiNetwork = true
			config.OVNKubernetesFeature.EnableNetworkSegmentation = true
			config.IPv4Mode, config.IPv6Mode = !ipv6, ipv6
			t := newTPod(node1Name, "10.128.1.0/24", "10.128.1.2", "10.128.1.1",
				"pod", "10.128.1.3", "0a:58:0a:80:01:03", "namespace1")
			primarySubnet := "100.128.0.0/16"
			if ipv6 {
				t = newTPod(node1Name, "fd00::/64", "fd00::2", "fd00::1",
					"pod", "fd00::3", "0a:58:00:00:00:03", "namespace1")
				primarySubnet = "fd01::/48"
			}
			pod := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
			setPodAnnotations(pod, t)
			pod.Annotations[util.UDNOpenPortsAnnotationName] = `[{"protocol":"tcp","port":80}]`
			fakeOvn.startWithDBSetup(initialDB, pod, ovntest.NewNamespace(t.namespace), newNode(node1Name, "192.168.126.202/24"))
			t.populateLogicalSwitchCache(fakeOvn)
			oc := fakeOvn.controller
			primaryNetwork, err := util.ParseNADInfo(ovntest.GenerateNAD("primary", "primary", pod.Namespace,
				ovntypes.Layer3Topology, primarySubnet, ovntypes.NetworkRolePrimary))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			oc.networkManager = &networkmanager.FakeNetworkManager{
				PrimaryNetworks: map[string]util.NetInfo{pod.Namespace: primaryNetwork},
				NADNetworks:     map[string]util.NetInfo{pod.Namespace + "/primary": primaryNetwork},
			}
			gomega.Expect(oc.setupUDNACLs(nil)).To(gomega.Succeed())
			_, err = oc.ReconcilePod(context.Background(), nil, pod, nil)
			gomega.Expect(err).To(gomega.Succeed())
			applied, err := oc.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(applied.udnOpenPorts).To(gomega.Equal(pod.Annotations[util.UDNOpenPortsAnnotationName]))

			ginkgo.By("avoiding open-port transactions for unchanged desired state")
			oc.nbClient = &failPodPolicyCleanupClient{Client: fakeOvn.nbClient}
			_, err = oc.ReconcilePod(context.Background(), pod, pod, nil)
			gomega.Expect(err).To(gomega.Succeed())

			ginkgo.By("retaining the committed annotation after a failed ACL update")
			pod.Annotations[util.UDNOpenPortsAnnotationName] = `[{"protocol":"udp","port":53}]`
			_, err = oc.ReconcilePod(context.Background(), pod, pod, nil)
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("injected policy cleanup failure")))
			cached, err := oc.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(cached.udnOpenPorts).To(gomega.Equal(applied.udnOpenPorts))

			ginkgo.By("retrying the same desired pod without an old/new annotation difference")
			oc.nbClient = fakeOvn.nbClient
			_, err = oc.ReconcilePod(context.Background(), pod, pod, nil)
			gomega.Expect(err).To(gomega.Succeed())
			cached, err = oc.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(cached.udnOpenPorts).To(gomega.Equal(pod.Annotations[util.UDNOpenPortsAnnotationName]))
			acls, err := libovsdbops.FindACLsWithPredicate(fakeOvn.nbClient, func(acl *nbdb.ACL) bool {
				return strings.Contains(acl.Match, "udp.dst == 53")
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(acls).NotTo(gomega.BeEmpty())

			ginkgo.By("restoring the same valid annotation after invalid input removed its ACLs")
			validAnnotation := pod.Annotations[util.UDNOpenPortsAnnotationName]
			pod.Annotations[util.UDNOpenPortsAnnotationName] = "not-valid-ports"
			oc.nbClient = &failPodPolicyCleanupClient{Client: fakeOvn.nbClient}
			_, err = oc.ReconcilePod(context.Background(), pod, pod, applied)
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("injected policy cleanup failure")))
			cached, err = oc.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(cached.udnOpenPorts).To(gomega.Equal(validAnnotation), "failed ACL removal must remain retryable")
			oc.nbClient = fakeOvn.nbClient
			_, err = oc.ReconcilePod(context.Background(), pod, pod, applied)
			gomega.Expect(err).To(gomega.Succeed(), "an update retry must finish after removing invalid open-port ACLs")
			gomega.Expect(fakeOvn.fakeRecorder.Events).To(gomega.Receive(gomega.ContainSubstring("Warning ErrorReconcilingPod")), "report the rejected annotation without retrying it")
			cached, err = oc.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(cached.udnOpenPorts).To(gomega.Equal("not-valid-ports"), "record the rejected annotation only after its ACL removal succeeds")
			acls, err = libovsdbops.FindACLsWithPredicate(fakeOvn.nbClient, func(acl *nbdb.ACL) bool {
				return strings.Contains(acl.Match, "udp.dst == 53")
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(acls).To(gomega.BeEmpty(), "invalid input must remove the previously allowed ports")
			oc.nbClient = &failPodPolicyCleanupClient{Client: fakeOvn.nbClient}
			_, err = oc.ReconcilePod(context.Background(), pod, pod, nil)
			gomega.Expect(err).To(gomega.Succeed(), "unchanged rejected input must not repeat the transaction or block other pod work")
			oc.nbClient = fakeOvn.nbClient
			pod.Annotations[util.UDNOpenPortsAnnotationName] = validAnnotation
			_, err = oc.ReconcilePod(context.Background(), pod, pod, nil)
			gomega.Expect(err).To(gomega.Succeed())
			acls, err = libovsdbops.FindACLsWithPredicate(fakeOvn.nbClient, func(acl *nbdb.ACL) bool {
				return strings.Contains(acl.Match, "udp.dst == 53")
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(acls).NotTo(gomega.BeEmpty(), "restoring the annotation must recreate the removed ACLs")

			ginkgo.By("reporting invalid input without failing an ordinary update")
			pod.Annotations[util.UDNOpenPortsAnnotationName] = "not-valid-ports"
			_, err = oc.ReconcilePod(context.Background(), pod, pod, nil)
			gomega.Expect(err).To(gomega.Succeed(), "successful fail-closed cleanup must not queue a setup retry")
			gomega.Expect(fakeOvn.fakeRecorder.Events).To(gomega.Receive(gomega.ContainSubstring("Warning ErrorReconcilingPod")), "warn about the invalid update")

			ginkgo.By("removing previously applied open ports")
			pod.Annotations[util.UDNOpenPortsAnnotationName] = validAnnotation
			_, err = oc.ReconcilePod(context.Background(), pod, pod, nil)
			gomega.Expect(err).To(gomega.Succeed())
			delete(pod.Annotations, util.UDNOpenPortsAnnotationName)
			_, err = oc.ReconcilePod(context.Background(), pod, pod, nil)
			gomega.Expect(err).To(gomega.Succeed())
			cached, err = oc.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(cached.udnOpenPorts).To(gomega.BeEmpty())
			oc.nbClient = &failPodPolicyCleanupClient{Client: fakeOvn.nbClient}
			_, err = oc.ReconcilePod(context.Background(), pod, pod, nil)
			gomega.Expect(err).To(gomega.Succeed())
		},
			ginkgo.Entry("IPv4", false),
			ginkgo.Entry("IPv6", true),
		)

		ginkgo.It("preserves a new IP owner when policy cleanup is retried", func() {
			t := newTPod(node1Name, "10.128.1.0/24", "10.128.1.2", "10.128.1.1",
				"old-pod", "10.128.1.3", "0a:58:0a:80:01:03", "namespace1")
			pod := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
			pod.UID = "old-uid"
			setPodAnnotations(pod, t)
			fakeOvn.startWithDBSetup(initialDB, pod, ovntest.NewNamespace(t.namespace), newNode(node1Name, "192.168.126.202/24"))
			t.populateLogicalSwitchCache(fakeOvn)
			_, err := fakeOvn.controller.ReconcilePod(context.Background(), nil, pod, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			state := fakeOvn.controller.GetPodState(pod)
			portInfo := state.(*lpInfo)
			np := NewNetworkPolicy(getPortNetworkPolicy("cleanup-policy", pod.Namespace, "role", "selected", 80))
			np.portGroupName = "cleanup-policy"
			np.setLocalPortsForPod(pod, map[string]string{portInfo.name: portInfo.uuid})
			fakeOvn.controller.networkPolicies.Store(np.getKey(), np)
			fakeOvn.controller.addNetworkPolicyToNamespaceIndex(np)
			gomega.Expect(libovsdbops.CreateOrUpdatePortGroups(fakeOvn.nbClient,
				&nbdb.PortGroup{Name: np.portGroupName, Ports: []string{portInfo.uuid}})).To(gomega.Succeed())

			fakeOvn.controller.nbClient = &failPodPolicyCleanupClient{Client: fakeOvn.nbClient}
			_, err = fakeOvn.controller.ReconcilePod(context.Background(), pod, nil, state)
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("injected policy cleanup failure")))
			gomega.Expect(fakeOvn.controller.lsManager.OwnsIPs(node1Name,
				fakeOvn.controller.podIPOwner(pod, ovntypes.DefaultNetworkName), portInfo.ips)).To(gomega.BeFalse())
			// A new allocation can be reserved before any new owner annotation is
			// visible in the informer. The old delete retry must not free it.
			gomega.Expect(fakeOvn.controller.lsManager.AllocateIPs(node1Name, "new-owner", portInfo.ips)).To(gomega.Succeed())
			fakeOvn.controller.nbClient = fakeOvn.nbClient
			_, err = fakeOvn.controller.ReconcilePod(context.Background(), pod, nil, state)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(fakeOvn.controller.lsManager.OwnsIPs(node1Name, "new-owner", portInfo.ips)).To(gomega.BeTrue())
		})

		ginkgo.DescribeTable("rolls back only newly reserved logical-port IPs", func(alreadyOwned bool) {
			pod := ovntest.NewPod("namespace1", "pod1", node1Name, "")
			ips := ovntest.MustParseIPNets("10.128.1.3/24")
			mac := util.IPAddrToHWAddr(ips[0].IP)
			lsp := &nbdb.LogicalSwitchPort{
				UUID: "pod-port-UUID", Name: util.GetLogicalPortName(pod.Namespace, pod.Name),
				Addresses: []string{mac.String() + " " + ips[0].IP.String()},
				Options:   map[string]string{"iface-id-ver": string(pod.UID)},
			}
			initialDB.NBData = []libovsdbtest.TestData{
				&nbdb.LogicalSwitch{Name: node1Name, Ports: []string{lsp.UUID}}, lsp,
			}
			fakeOvn.startWithDBSetup(initialDB, pod, newNode(node1Name, "192.0.2.10/24"))
			bnc := &fakeOvn.controller.BaseNetworkController
			gomega.Expect(bnc.lsManager.AddOrUpdateSwitch(node1Name, ovntest.MustParseIPNets("10.128.1.0/24"), nil, nil)).To(gomega.Succeed())
			if alreadyOwned {
				gomega.Expect(bnc.lsManager.AllocateIPs(node1Name, bnc.podIPOwner(pod, ovntypes.DefaultNetworkName), ips)).To(gomega.Succeed())
			}
			_, _, err := bnc.allocatePodAnnotation(context.Background(), pod, lsp, pod.Name, ovntypes.DefaultNetworkName,
				&nadapi.NetworkSelectionElement{MacRequest: "invalid-mac"}, ovntypes.NetworkRolePrimary)
			gomega.Expect(err).To(gomega.HaveOccurred())
			gomega.Expect(bnc.lsManager.OwnsIPs(node1Name, bnc.podIPOwner(pod, ovntypes.DefaultNetworkName), ips)).To(gomega.Equal(alreadyOwned))
			if !alreadyOwned {
				gomega.Expect(bnc.lsManager.AllocateIPs(node1Name, "test-owner", ips)).To(gomega.Succeed())
			}
		},
			ginkgo.Entry("keeps this owner's existing reservation on a later error", true),
			ginkgo.Entry("releases addresses newly reserved by the failed attempt", false),
		)

		ginkgo.DescribeTable("updates the MAC when replacing stale logical-port IPs", func(requestedMAC string) {
			config.IPv4Mode, config.IPv6Mode = true, true
			const namespace, podName = "namespace1", "pod1"
			pod := ovntest.NewPod(namespace, podName, node1Name, "")
			if requestedMAC != "" {
				pod.Annotations = map[string]string{
					util.DefNetworkAnnotation: fmt.Sprintf(`[{"name":"default","mac":%q}]`, requestedMAC),
				}
			}
			subnets := ovntest.MustParseIPNets("10.128.1.0/24", "fd00::/64")
			node := newNode(node1Name, "192.168.126.202/24")
			var err error
			node.Annotations, err = util.UpdateNodeHostSubnetAnnotation(node.Annotations, subnets, ovntypes.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			oldMAC := util.IPAddrToHWAddr(ovntest.MustParseIP("10.129.1.3"))
			lsp := &nbdb.LogicalSwitchPort{
				UUID: uuid.NewString(), Name: util.GetLogicalPortName(namespace, podName),
				Addresses: []string{oldMAC.String() + " 10.129.1.3 fd01::3"},
				Options:   map[string]string{"iface-id-ver": string(pod.UID)},
			}
			initialDB.NBData = []libovsdbtest.TestData{
				&nbdb.LogicalSwitch{Name: node1Name, Ports: []string{lsp.UUID}}, lsp,
			}
			fakeOvn.startWithDBSetup(initialDB, pod, ovntest.NewNamespace(namespace), node)
			gomega.Expect(fakeOvn.controller.lsManager.AddOrUpdateSwitch(node1Name, subnets, nil, nil)).To(gomega.Succeed())
			gomega.Expect(fakeOvn.controller.WatchNamespaces()).To(gomega.Succeed())

			ginkgo.By("reallocating IPs because the old logical port belongs to different subnets")
			_, err = fakeOvn.controller.addLogicalPort(context.Background(), pod)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			updatedPod, err := fakeOvn.fakeClient.KubeClient.CoreV1().Pods(namespace).Get(context.Background(), podName, metav1.GetOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			annotation, err := util.UnmarshalPodAnnotation(updatedPod.Annotations, ovntypes.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(annotation.IPs).To(gomega.HaveLen(2))
			for i, ip := range annotation.IPs {
				gomega.Expect(subnets[i].Contains(ip.IP)).To(gomega.BeTrue())
			}
			expectedMAC := util.IPAddrToHWAddr(annotation.IPs[0].IP)
			if requestedMAC != "" {
				expectedMAC = ovntest.MustParseMAC(requestedMAC)
			}
			gomega.Expect(annotation.MAC).To(gomega.Equal(expectedMAC))
			gomega.Expect(annotation.MAC).NotTo(gomega.Equal(oldMAC))
			addresses := expectedMAC.String() + " " + util.JoinIPNetIPs(annotation.IPs, " ")
			gomega.Eventually(func() (*nbdb.LogicalSwitchPort, error) {
				return libovsdbops.GetLogicalSwitchPort(fakeOvn.nbClient, &nbdb.LogicalSwitchPort{Name: lsp.Name})
			}).Should(gomega.SatisfyAll(
				gomega.HaveField("Addresses", gomega.ConsistOf(addresses)),
				gomega.HaveField("PortSecurity", gomega.ConsistOf(addresses)),
			))
		},
			ginkgo.Entry("derives a new MAC from the newly allocated IP", ""),
			ginkgo.Entry("preserves an explicit MAC request", "02:00:00:00:00:99"),
		)

		ginkgo.DescribeTable("stops VM setup after committing the port", func(duringDHCP bool) {
			app.Action = func(*cli.Context) error {
				t := newTPod(node1Name, "10.128.1.0/24", "10.128.1.2", "10.128.1.1",
					"virt-launcher", "10.128.1.3", "0a:58:0a:80:01:03", "namespace1")
				pod := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
				setPodAnnotations(pod, t)
				pod.Labels = map[string]string{kubevirtv1.VirtualMachineNameLabel: "vm1", kubevirtv1.AppLabel: "virt-launcher"}
				pod.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
				pod.Annotations[kubevirtv1.DomainAnnotation] = "vm1"
				dns := &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{Namespace: config.Kubernetes.DNSServiceNamespace, Name: config.Kubernetes.DNSServiceName},
					Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.10", ClusterIPs: []string{"10.96.0.10"}},
				}
				fakeOvn.startWithDBSetup(initialDB, pod, dns, ovntest.NewNamespace(t.namespace), newNode(node1Name, "192.168.126.202/24"))
				t.populateLogicalSwitchCache(fakeOvn)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				oc := fakeOvn.controller
				if duringDHCP {
					paused := &pausePodTransactionClient{Client: fakeOvn.nbClient, table: nbdb.DHCPOptionsTable, started: make(chan struct{}), release: make(chan struct{})}
					defer close(paused.release)
					oc.nbClient = paused
					done := make(chan error, 1)
					go func() { done <- oc.WatchPods(ctx) }()
					gomega.Eventually(paused.started, 5*time.Second).Should(gomega.BeClosed(), "wait for the DHCP transaction")
					cancel()
					gomega.Eventually(done, time.Second).Should(gomega.Receive(gomega.MatchError(context.Canceled)), "startup must drain the blocked DHCP transaction")
					gomega.Expect(oc.podHandlerRegistered).To(gomega.BeFalse())
				} else {
					oc.onLogicalPortCacheAdd = func(*corev1.Pod, string) { cancel() }
					_, setupErr := oc.ReconcilePod(ctx, nil, pod, nil)
					gomega.Expect(setupErr).To(gomega.MatchError(context.Canceled))
				}
				cached, err := oc.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				lsp, err := libovsdbops.GetLogicalSwitchPort(fakeOvn.nbClient, &nbdb.LogicalSwitchPort{Name: t.portName})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(lsp.UUID).To(gomega.Equal(cached.uuid))
				gomega.Expect(lsp.Dhcpv4Options).To(gomega.BeNil(), "cancellation must leave the committed port without DHCP")
				return nil
			}
			gomega.Expect(app.Run([]string{app.Name})).To(gomega.Succeed())
		},
			ginkgo.Entry("before DHCP starts", false),
			ginkgo.Entry("while startup waits for the DHCP transaction", true),
		)

		ginkgo.It("retries DHCP setup after a partially successful port rebuild", func() {
			app.Action = func(*cli.Context) error {
				t := newTPod(node1Name, "10.128.1.0/24", "10.128.1.2", "10.128.1.1",
					"virt-launcher", "10.128.1.3", "0a:58:0a:80:01:03", "namespace1")
				pod := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
				setPodAnnotations(pod, t)
				pod.Labels = map[string]string{kubevirtv1.VirtualMachineNameLabel: "vm1", kubevirtv1.AppLabel: "virt-launcher"}
				pod.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
				pod.Annotations[kubevirtv1.DomainAnnotation] = "vm1"
				dns := &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{Namespace: config.Kubernetes.DNSServiceNamespace, Name: config.Kubernetes.DNSServiceName},
					Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.10", ClusterIPs: []string{"10.96.0.10"}},
				}
				fakeOvn.startWithDBSetup(initialDB, pod, dns, ovntest.NewNamespace(t.namespace), newNode(node1Name, "192.168.126.202/24"))
				t.populateLogicalSwitchCache(fakeOvn)
				state, err := fakeOvn.controller.ReconcilePod(context.Background(), nil, pod, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				lsp, err := libovsdbops.GetLogicalSwitchPort(fakeOvn.nbClient, &nbdb.LogicalSwitchPort{Name: t.portName})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(lsp.Dhcpv4Options).NotTo(gomega.BeNil())

				// A node rebuild invalidates the port, then DHCP fails after its
				// replacement LSP has already been committed and cached.
				gomega.Expect(libovsdbops.DeleteLogicalSwitchPorts(fakeOvn.nbClient, &nbdb.LogicalSwitch{Name: node1Name}, lsp)).To(gomega.Succeed())
				fakeOvn.controller.logicalPortCache.markPodForReconcile(pod, ovntypes.DefaultNetworkName)
				gomega.Expect(fakeOvn.fakeClient.KubeClient.CoreV1().Services(dns.Namespace).Delete(context.Background(), dns.Name, metav1.DeleteOptions{})).To(gomega.Succeed())
				gomega.Eventually(func() bool {
					_, err := fakeOvn.controller.watchFactory.GetService(dns.Namespace, dns.Name)
					return apierrors.IsNotFound(err)
				}).Should(gomega.BeTrue())
				_, err = fakeOvn.controller.ReconcilePod(context.Background(), pod, pod, state)
				gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("failed configuring DHCP")))
				cached, err := fakeOvn.controller.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(cached.uuid).NotTo(gomega.Equal(lsp.UUID))

				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Services(dns.Namespace).Create(context.Background(), dns, metav1.CreateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Eventually(func() error {
					_, err := fakeOvn.controller.watchFactory.GetService(dns.Namespace, dns.Name)
					return err
				}).Should(gomega.Succeed())
				_, err = fakeOvn.controller.ReconcilePod(context.Background(), pod, pod, state)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				lsp, err = libovsdbops.GetLogicalSwitchPort(fakeOvn.nbClient, &nbdb.LogicalSwitchPort{Name: t.portName})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(lsp.Dhcpv4Options).NotTo(gomega.BeNil(), "retry must finish DHCP setup on the rebuilt port")
				return nil
			}
			gomega.Expect(app.Run([]string{app.Name})).To(gomega.Succeed())
		})

		ginkgo.DescribeTable("deletes committed port state after DHCP setup fails", func(rebuild bool) {
			t := newTPod(node1Name, "10.128.1.0/24", "10.128.1.2", "10.128.1.1",
				"virt-launcher", "10.128.1.3", "0a:58:0a:80:01:03", "namespace1")
			pod := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
			pod.Labels = map[string]string{kubevirtv1.VirtualMachineNameLabel: "vm1", kubevirtv1.AppLabel: "virt-launcher"}
			pod.Annotations = map[string]string{
				kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation: "",
				kubevirtv1.DomainAnnotation:                             "vm1",
			}
			// The watch missed the annotation written during setup.
			tombstone := pod.DeepCopy()
			initialDB.NBData = append(initialDB.NBData, &nbdb.LogicalRouter{Name: ovntypes.OVNClusterRouter})
			fakeOvn.startWithDBSetup(initialDB, pod, ovntest.NewNamespace(t.namespace), newNode(node1Name, "192.168.126.202/24"))
			t.populateLogicalSwitchCache(fakeOvn)
			oc := fakeOvn.controller

			var appliedPod *corev1.Pod
			var appliedState interface{}
			if rebuild {
				dns := &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{Namespace: config.Kubernetes.DNSServiceNamespace, Name: config.Kubernetes.DNSServiceName},
					Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.10", ClusterIPs: []string{"10.96.0.10"}},
				}
				_, err := fakeOvn.fakeClient.KubeClient.CoreV1().Services(dns.Namespace).Create(context.Background(), dns, metav1.CreateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "create DNS for the first successful setup")
				gomega.Eventually(func() error {
					_, err := oc.watchFactory.GetService(dns.Namespace, dns.Name)
					return err
				}).Should(gomega.Succeed())
				appliedState, err = oc.ReconcilePod(context.Background(), nil, pod, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "program the original port")
				appliedPod = pod
				pod, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "read the annotation written by the first setup")
				originalPort := appliedState.(*lpInfo)
				gomega.Expect(libovsdbops.DeleteLogicalSwitchPorts(fakeOvn.nbClient,
					&nbdb.LogicalSwitch{Name: node1Name}, &nbdb.LogicalSwitchPort{UUID: originalPort.uuid})).To(gomega.Succeed())
				oc.logicalPortCache.markPodForReconcile(pod, ovntypes.DefaultNetworkName)
				gomega.Expect(fakeOvn.fakeClient.KubeClient.CoreV1().Services(dns.Namespace).Delete(context.Background(), dns.Name, metav1.DeleteOptions{})).To(gomega.Succeed())
				gomega.Eventually(func() bool {
					_, err := oc.watchFactory.GetService(dns.Namespace, dns.Name)
					return apierrors.IsNotFound(err)
				}).Should(gomega.BeTrue())
			}

			ginkgo.By("failing DHCP after committing a port")
			_, err := oc.ReconcilePod(context.Background(), appliedPod, pod, appliedState)
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("failed configuring DHCP")))
			committed, err := oc.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "retain the committed port despite setup failure")
			if rebuild {
				gomega.Expect(committed.uuid).NotTo(gomega.Equal(appliedState.(*lpInfo).uuid), "the failed rebuild must have created a different port")
			}
			gomega.Expect(fakeOvn.fakeClient.KubeClient.CoreV1().Pods(pod.Namespace).Delete(context.Background(), pod.Name, metav1.DeleteOptions{})).To(gomega.Succeed())
			gomega.Eventually(func() bool {
				_, err := oc.watchFactory.GetPod(pod.Namespace, pod.Name)
				return apierrors.IsNotFound(err)
			}).Should(gomega.BeTrue())

			ginkgo.By("replaying a dependency change before the delete is processed")
			oc.logicalPortCache.markPodForReconcile(pod, ovntypes.DefaultNetworkName)

			ginkgo.By("retaining the partial setup information after a failed delete")
			oc.nbClient = &podCleanupFailureClient{Client: fakeOvn.nbClient, failDeleteTable: nbdb.LogicalSwitchPortTable}
			_, err = oc.ReconcilePod(context.Background(), tombstone, nil, appliedState)
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("injected Logical_Switch_Port cleanup failure")))
			retained, err := oc.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "retain port details for the cleanup retry")
			gomega.Expect(retained.uuid).To(gomega.Equal(committed.uuid))
			gomega.Expect(retained.expires.IsZero()).To(gomega.BeTrue(), "failed cleanup must not expire its only port snapshot")

			ginkgo.By("deleting the committed port and releasing its IPs on retry")
			oc.nbClient = fakeOvn.nbClient
			_, err = oc.ReconcilePod(context.Background(), tombstone, nil, appliedState)
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "clean up using the committed cache entry")
			gomega.Eventually(func() bool {
				_, err := libovsdbops.GetLogicalSwitchPort(fakeOvn.nbClient, &nbdb.LogicalSwitchPort{Name: committed.name})
				return errors.Is(err, libovsdbclient.ErrNotFound)
			}).Should(gomega.BeTrue(), "remove the port created by the failed setup")
			gomega.Expect(oc.lsManager.AllocateIPs(node1Name, "next-owner", committed.ips)).To(gomega.Succeed(), "release the deleted pod's IPs")
		},
			ginkgo.Entry("initial setup with no applied snapshot", false),
			ginkgo.Entry("rebuild with an older applied snapshot", true),
		)

		ginkgo.It("reconciles an existing pod", func() {
			app.Action = func(*cli.Context) error {
				// this flag will create namespaced port group
				config.OVNKubernetesFeature.EnableEgressFirewall = true
				namespaceT := *ovntest.NewNamespace("namespace1")
				// Setup an unassigned pod, perform an update later on which assigns it.
				t := newTPod(
					"",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{
							*ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP),
						},
					},
				)

				ctext, cancel := context.WithTimeout(context.Background(), config.Default.OVSDBTxnTimeout)
				defer cancel()
				lsl := []nbdb.LogicalSwitch{}
				err := fakeOvn.controller.nbClient.WhereCache(
					func(ls *nbdb.LogicalSwitch) bool {
						return ls.Name == "node1"
					}).List(ctext, &lsl)

				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(lsl).To(gomega.HaveLen(1))

				err = fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				pod, err := fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Get(context.TODO(), t.podName, metav1.GetOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				_, ok := pod.Annotations[ovntypes.OvnPodAnnotationName]
				gomega.Expect(ok).To(gomega.BeFalse())

				// Assign it and perform the update
				t.nodeName = "node1"
				t.portName = util.GetLogicalPortName(t.namespace, t.podName)
				t.populateLogicalSwitchCache(fakeOvn)

				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Update(context.TODO(),
					ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP), metav1.UpdateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				gomega.Eventually(func() string {
					return getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName)
				}, 2).Should(gomega.MatchJSON(t.getAnnotationsJson()))

				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(
					getDefaultNetExpectedDataPodsSwitchesPortGroup([]testPod{t}, []string{"node1"}, namespaceT.Name)))

				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("reconciles a new pod", func() {
			app.Action = func(*cli.Context) error {
				namespaceT := *ovntest.NewNamespace("namespace1")
				t := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{},
					},
				)

				t.populateLogicalSwitchCache(fakeOvn)
				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Get(context.TODO(), t.podName, metav1.GetOptions{})
				gomega.Expect(err).To(gomega.MatchError(apierrors.IsNotFound, "IsNotFound"))

				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Create(context.TODO(),
					ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP), metav1.CreateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				gomega.Eventually(func() string {
					return getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName)
				}, 2).Should(gomega.MatchJSON(t.getAnnotationsJson()))

				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{t}, []string{"node1"})))
				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("allows allocation after pods are completed", func() {
			app.Action = func(*cli.Context) error {
				namespaceT := *ovntest.NewNamespace("namespace1")
				t := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{},
					},
				)

				t.populateLogicalSwitchCache(fakeOvn)
				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Get(context.TODO(), t.podName, metav1.GetOptions{})
				gomega.Expect(err).To(gomega.MatchError(apierrors.IsNotFound, "IsNotFound"))

				myPod := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Create(context.TODO(),
					myPod, metav1.CreateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				gomega.Eventually(func() string {
					return getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName)
				}, 2).Should(gomega.MatchJSON(t.getAnnotationsJson()))

				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{t}, []string{"node1"})))

				ginkgo.By("Allocating all of the rest of the node subnet")
				// allocate all the rest of the IPs in the subnet
				err = fakeOvn.controller.lsManager.AllocateUntilFull("node1")
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				ginkgo.By("Creating another pod which will fail due to allocation full")
				t2 := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod2",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)

				myPod2, err := fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Create(context.TODO(),
					ovntest.NewPod(t2.namespace, t2.podName, t2.nodeName, ""), metav1.CreateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Eventually(fakeOvn.fakeRecorder.Events, 5*time.Second).Should(gomega.Receive(gomega.SatisfyAll(
					gomega.ContainSubstring(t2.podName), gomega.ContainSubstring(ipallocator.ErrFull.Error()),
				)), "the second pod must reach allocation before the first pod releases its IP")
				myPod2Key, err := retry.GetResourceKey(myPod2)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{t}, []string{"node1"})))
				ginkgo.By("Marking myPod as completed should free IP")
				myPod.Status.Phase = corev1.PodSucceeded

				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).UpdateStatus(context.TODO(),
					myPod, metav1.UpdateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// port should be gone or marked for removal in logical port cache
				gomega.Eventually(func() bool {
					info, err := fakeOvn.controller.logicalPortCache.get(myPod, ovntypes.DefaultNetworkName)
					return err != nil || !info.expires.IsZero()
				}, 2).Should(gomega.BeTrue())

				ginkgo.By("Freed IP should now allow mypod2 to come up")
				gomega.Eventually(func() string {
					fakeOvn.controller.podReconciler.ReconcileNetwork(myPod2Key, ovntypes.DefaultNetworkName)
					return getPodAnnotations(fakeOvn.fakeClient.KubeClient, t2.namespace, t2.podName)
				}, 60*time.Second, 500*time.Millisecond).Should(gomega.MatchJSON(t2.getAnnotationsJson()))
				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{t2}, []string{"node1"})))
				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("should not deallocate in-use and previously freed completed pods IP", func() {
			app.Action = func(*cli.Context) error {
				namespaceT := *ovntest.NewNamespace("namespace1")
				t := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode("node1", "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{},
					},
				)

				t.populateLogicalSwitchCache(fakeOvn)
				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Get(context.TODO(), t.podName, metav1.GetOptions{})
				gomega.Expect(err).To(gomega.MatchError(apierrors.IsNotFound, "IsNotFound"))

				myPod := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Create(context.TODO(),
					myPod, metav1.CreateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				gomega.Eventually(func() string {
					return getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName)
				}, 2).Should(gomega.MatchJSON(t.getAnnotationsJson()))

				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{t}, []string{"node1"})))

				ginkgo.By("Allocating all of the rest of the node subnet")
				// allocate all the rest of the IPs in the subnet
				err = fakeOvn.controller.lsManager.AllocateUntilFull("node1")
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				ginkgo.By("Creating another pod which will fail due to allocation full")
				t2 := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod2",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)

				myPod2, err := fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Create(context.TODO(),
					ovntest.NewPod(t2.namespace, t2.podName, t2.nodeName, ""), metav1.CreateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Eventually(fakeOvn.fakeRecorder.Events, 5*time.Second).Should(gomega.Receive(gomega.SatisfyAll(
					gomega.ContainSubstring(t2.podName), gomega.ContainSubstring(ipallocator.ErrFull.Error()),
				)), "the second pod must reach allocation before the first pod releases its IP")

				myPod2Key, err := retry.GetResourceKey(myPod2)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{t}, []string{"node1"})))
				ginkgo.By("Marking myPod as completed should free IP")
				myPod.Status.Phase = corev1.PodSucceeded

				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).UpdateStatus(context.TODO(),
					myPod, metav1.UpdateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// port should be gone or marked for removal in logical port cache
				gomega.Eventually(func() bool {
					info, err := fakeOvn.controller.logicalPortCache.get(myPod, ovntypes.DefaultNetworkName)
					return err != nil || !info.expires.IsZero()
				}, 2).Should(gomega.BeTrue())

				ginkgo.By("Freed IP should now allow mypod2 to come up")
				gomega.Eventually(func() string {
					fakeOvn.controller.podReconciler.ReconcileNetwork(myPod2Key, ovntypes.DefaultNetworkName)
					return getPodAnnotations(fakeOvn.fakeClient.KubeClient, t2.namespace, t2.podName)
				}, 60*time.Second, 500*time.Millisecond).Should(gomega.MatchJSON(t2.getAnnotationsJson()))

				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{t2}, []string{"node1"})))
				// 2nd pod should now have the IP
				myPod2, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Get(context.TODO(),
					t2.podName, metav1.GetOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				ginkgo.By("Updating the completed pod should not free the IP")
				patch := struct {
					Metadata map[string]interface{} `json:"metadata"`
				}{
					Metadata: map[string]interface{}{
						"annotations": map[string]string{"dummy": "data"},
					},
				}
				patchData, err := json.Marshal(&patch)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				// trigger update event
				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Patch(context.TODO(), myPod.Name, types.MergePatchType, patchData, metav1.PatchOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				// sleep a small amount to ensure the event was processed
				time.Sleep(time.Second)
				// try to allocate the IP and it should not work
				annotation, err := util.UnmarshalPodAnnotation(myPod2.Annotations, ovntypes.DefaultNetworkName)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.lsManager.AllocateIPs(t.nodeName, "test-owner", annotation.IPs)
				gomega.Expect(ipallocator.IsErrAllocated(err)).To(gomega.BeTrue())
				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{t2}, []string{"node1"})))

				ginkgo.By("Deleting the completed pod should not allow a third pod to take the IP")
				// now delete the completed pod
				err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Delete(context.TODO(),
					t.podName, metav1.DeleteOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// now create a 3rd pod
				t3 := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod3",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)

				myPod3, err := fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Create(context.TODO(),
					ovntest.NewPod(t3.namespace, t3.podName, t3.nodeName, t3.podIP), metav1.CreateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Eventually(func() string {
					return getPodAnnotations(fakeOvn.fakeClient.KubeClient, t3.namespace, t3.podName)
				}, 2).Should(gomega.BeEmpty())

				myPod3Key, err := retry.GetResourceKey(myPod3)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				fakeOvn.controller.podReconciler.ReconcileNetwork(myPod3Key, ovntypes.DefaultNetworkName)
				gomega.Eventually(fakeOvn.fakeRecorder.Events, 5*time.Second).Should(gomega.Receive(gomega.SatisfyAll(
					gomega.ContainSubstring(t3.podName), gomega.ContainSubstring(ipallocator.ErrFull.Error()),
				)), "the third pod must reach IP allocation and fail")
				gomega.Expect(fakeOvn.controller.lsManager.OwnsIPs(t.nodeName, fakeOvn.controller.podIPOwner(myPod2, ovntypes.DefaultNetworkName), annotation.IPs)).To(
					gomega.BeTrue(), "the second pod must still own its IP after the third pod's allocation fails")
				// TODO validate that the pods also have correct GW SNATs and route policies
				gomega.Consistently(fakeOvn.nbClient).Should(libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{t2}, []string{"node1"})))
				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("should not allocate a completed pod on start up", func() {
			app.Action = func(*cli.Context) error {
				namespaceT := *ovntest.NewNamespace("namespace1")
				t := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)
				myPod := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
				myPod.Status.Phase = corev1.PodSucceeded

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{*myPod},
					},
				)

				t.populateLogicalSwitchCache(fakeOvn)

				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				expectedData := []libovsdbtest.TestData{getDefaultNetExpectedPodsAndSwitches([]testPod{}, []string{"node1"})}
				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(expectedData...))
				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("add-style pod reconcile re-runs the add path and re-reserves pod IPs after switch IPAM rebuild", func() {
			app.Action = func(*cli.Context) error {
				namespaceT := *ovntest.NewNamespace("namespace1")
				t := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)
				pod := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
				setPodAnnotations(pod, t)

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{Items: []corev1.Namespace{namespaceT}},
					&corev1.NodeList{Items: []corev1.Node{*newNode(node1Name, "192.168.126.202/24")}},
					&corev1.PodList{Items: []corev1.Pod{*pod}},
				)
				t.populateLogicalSwitchCache(fakeOvn)
				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "start the namespace watcher before pod reconciliation")

				_, err = fakeOvn.controller.addLogicalPort(context.Background(), pod)
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "create the initial pod port and reserve its IPs")
				podIPs := ovntest.MustParseIPNets(t.podIP + "/24")
				gomega.Expect(ipallocator.IsErrAllocated(fakeOvn.controller.lsManager.AllocateIPs(t.nodeName, "test-owner", podIPs))).To(gomega.BeTrue(), "initial pod creation must reserve its IPs")

				// A node resync with unchanged subnets is a no-op and must keep
				// existing pod IP reservations.
				t.populateLogicalSwitchCache(fakeOvn)
				gomega.Expect(ipallocator.IsErrAllocated(fakeOvn.controller.lsManager.AllocateIPs(t.nodeName, "test-owner", podIPs))).To(gomega.BeTrue())

				// Simulate the switch IPAM being rebuilt from scratch, dropping
				// pod reservations.
				fakeOvn.controller.lsManager.DeleteSwitch(t.nodeName)
				t.populateLogicalSwitchCache(fakeOvn)

				// Steady-state reconcile does not re-run add and leaves the IP free.
				_, err = fakeOvn.controller.ReconcilePod(context.Background(), pod, pod, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(fakeOvn.controller.lsManager.AllocateIPs(t.nodeName, "test-owner", podIPs)).To(gomega.Succeed())
				gomega.Expect(fakeOvn.controller.lsManager.ReleaseIPs(t.nodeName, "test-owner", podIPs)).To(gomega.Succeed())

				// Add-style reconcile (no applied state) re-runs add and re-reserves the IP.
				_, err = fakeOvn.controller.ReconcilePod(context.Background(), nil, pod, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(ipallocator.IsErrAllocated(fakeOvn.controller.lsManager.AllocateIPs(t.nodeName, "test-owner", podIPs))).To(gomega.BeTrue())

				return nil
			}

			gomega.Expect(app.Run([]string{app.Name})).To(gomega.Succeed(), "run forced reconciliation after rebuilding switch IPAM")
		})

		ginkgo.DescribeTable("node pod replay restores lost network state", func(removePort bool) {
			app.Action = func(*cli.Context) error {
				namespaceT := *ovntest.NewNamespace("namespace1")
				t := newTPod(
					node1Name,
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)
				pod := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
				setPodAnnotations(pod, t)

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{Items: []corev1.Namespace{namespaceT}},
					&corev1.NodeList{Items: []corev1.Node{*newNode(node1Name, "192.168.126.202/24")}},
					&corev1.PodList{Items: []corev1.Pod{*pod}},
				)
				t.populateLogicalSwitchCache(fakeOvn)
				gomega.Expect(fakeOvn.controller.WatchNamespaces()).To(gomega.Succeed())
				gomega.Expect(fakeOvn.controller.WatchPods(context.Background())).To(gomega.Succeed())

				_, err := libovsdbops.GetLogicalSwitchPort(fakeOvn.nbClient,
					&nbdb.LogicalSwitchPort{Name: t.portName})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				if removePort {
					// Deleting a node logical switch cascades to its pod LSPs. Delete the
					// LSP directly here to model that loss while preserving the node switch
					// on which the node-add replay must recreate it.
					gomega.Expect(libovsdbops.DeleteLogicalSwitchPorts(fakeOvn.nbClient,
						&nbdb.LogicalSwitch{Name: node1Name},
						&nbdb.LogicalSwitchPort{Name: t.portName})).To(gomega.Succeed())
					_, err = libovsdbops.GetLogicalSwitchPort(fakeOvn.nbClient,
						&nbdb.LogicalSwitchPort{Name: t.portName})
					gomega.Expect(err).To(gomega.HaveOccurred())
				} else {
					fakeOvn.controller.lsManager.DeleteSwitch(node1Name)
					t.populateLogicalSwitchCache(fakeOvn)
				}
				// The stale cache is precisely why an ordinary unchanged-pod reconcile
				// used to skip the create/update path after migration.
				_, err = fakeOvn.controller.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				gomega.Expect(fakeOvn.controller.addAllPodsOnNode(node1Name)).To(gomega.BeEmpty())
				gomega.Eventually(func() error {
					_, err := libovsdbops.GetLogicalSwitchPort(fakeOvn.nbClient,
						&nbdb.LogicalSwitchPort{Name: t.portName})
					return err
				}, 5*time.Second).Should(gomega.Succeed())
				gomega.Eventually(func() bool {
					return fakeOvn.controller.lsManager.OwnsIPs(node1Name,
						fakeOvn.controller.podIPOwner(pod, ovntypes.DefaultNetworkName), ovntest.MustParseIPNets("10.128.1.3/24"))
				}, 5*time.Second).Should(gomega.BeTrue(), "node replay must restore the pod reservation even if its port survived")
				return nil
			}

			gomega.Expect(app.Run([]string{app.Name})).To(gomega.Succeed())
		},
			ginkgo.Entry("logical port removed", true),
			ginkgo.Entry("allocator rebuilt with port retained", false),
		)

		ginkgo.It("correctly retries a failure while adding a pod", func() {
			app.Action = func(*cli.Context) error {
				namespace1 := *ovntest.NewNamespace("namespace1")
				podTest := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespace1.Name,
				)
				pod := ovntest.NewPod(podTest.namespace, podTest.podName, podTest.nodeName, podTest.podIP)

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespace1,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{*pod},
					},
				)

				podTest.populateLogicalSwitchCache(fakeOvn)
				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Eventually(fakeOvn.controller.nbClient).Should(
					libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{}, []string{"node1"})...))

				// inject transient problem, nbdb is down
				fakeOvn.controller.nbClient.Close()
				gomega.Eventually(func() bool {
					return fakeOvn.controller.nbClient.Connected()
				}).Should(gomega.BeFalse())
				// trigger pod add which will fail with "context deadline exceeded: while awaiting reconnection"
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Observe the failed attempt before restoring NBDB.
				gomega.Eventually(fakeOvn.fakeRecorder.Events, config.Default.OVSDBTxnTimeout+time.Second).Should(
					gomega.Receive(gomega.ContainSubstring("ErrorAddingResource")))

				connCtx, cancel := context.WithTimeout(context.Background(), config.Default.OVSDBTxnTimeout)

				defer cancel()
				resetNBClient(connCtx, fakeOvn.controller.nbClient)

				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(podTest.namespace).Get(context.TODO(), podTest.podName, metav1.GetOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Eventually(fakeOvn.controller.nbClient).Should(
					libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{podTest}, []string{"node1"})...))
				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("correctly retries a failure while deleting a pod", func() {
			app.Action = func(*cli.Context) error {
				namespace1 := *ovntest.NewNamespace("namespace1")
				podTest := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespace1.Name,
				)
				pod := ovntest.NewPod(podTest.namespace, podTest.podName, podTest.nodeName, podTest.podIP)
				expectedData := []libovsdbtest.TestData{getDefaultNetExpectedPodsAndSwitches([]testPod{podTest}, []string{"node1"})}
				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespace1,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{*pod},
					},
				)

				podTest.populateLogicalSwitchCache(fakeOvn)
				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(podTest.namespace).Get(context.TODO(), podTest.podName, metav1.GetOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(expectedData...))

				// inject transient problem, nbdb is down
				fakeOvn.controller.nbClient.Close()
				gomega.Eventually(func() bool {
					return fakeOvn.controller.nbClient.Connected()
				}).Should(gomega.BeFalse())
				// trigger pod delete which will fail with "context deadline exceeded: while awaiting reconnection"
				err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(pod.Namespace).Delete(context.TODO(), pod.Name, *metav1.NewDeleteOptions(0))
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Observe the failed attempt before restoring NBDB.
				gomega.Eventually(fakeOvn.fakeRecorder.Events, config.Default.OVSDBTxnTimeout+time.Second).Should(
					gomega.Receive(gomega.ContainSubstring("ErrorDeletingResource")))

				connCtx, cancel := context.WithTimeout(context.Background(), config.Default.OVSDBTxnTimeout)

				defer cancel()
				resetNBClient(connCtx, fakeOvn.controller.nbClient)

				gomega.Eventually(fakeOvn.controller.nbClient).Should(
					libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{}, []string{"node1"})...))
				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("preserves the IP inherited while remote VM cleanup waits for the VM lock", func() {
			config.IPv4Mode, config.IPv6Mode = true, true
			pod := ovntest.NewPod("namespace1", "source", node2Name, "10.128.1.3 fd00::3")
			pod.Status.Phase = corev1.PodSucceeded
			pod.Labels = map[string]string{kubevirtv1.AppLabel: "virt-launcher", kubevirtv1.VirtualMachineNameLabel: "vm1"}
			pod.Annotations = map[string]string{
				kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation: "",
				kubevirtv1.DomainAnnotation:                             "vm1",
			}
			fakeOvn.startWithDBSetup(initialDB, pod)
			oc := fakeOvn.controller
			ips := ovntest.MustParseIPNets("10.128.1.3/24", "fd00::3/64")
			owner := oc.podIPOwner(pod, ovntypes.DefaultNetworkName)
			gomega.Expect(oc.lsManager.AddOrUpdateSwitch(node1Name, ovntest.MustParseIPNets("10.128.1.0/24", "fd00::/64"), nil, nil)).To(gomega.Succeed(), "add the local VM subnet")
			done := make(chan error, 1)
			err := kubevirt.WithLiveMigrationVMLock(context.Background(), pod, func() error {
				go func() { done <- oc.removeRemoteZonePod(context.Background(), pod) }()
				waitForOVNWorkerAtMutex("ovn.(*DefaultNetworkController).removeRemoteZonePod", "kubevirt.WithLiveMigrationVMLock")
				launcher := pod.DeepCopy()
				launcher.Name, launcher.UID, launcher.Status.Phase = "target", "target", corev1.PodRunning
				launcher.Status.PodIPs = launcher.Status.PodIPs[:1]
				launcher.Annotations[ovntypes.OvnPodAnnotationName] = `{"default":{"ip_addresses":["10.128.1.3/24"],"mac_address":"0a:58:0a:80:01:03"}}`
				gomega.Expect(oc.watchFactory.PodCoreInformer().Informer().GetStore().Add(launcher)).To(gomega.Succeed(), "publish the live launcher")
				return oc.lsManager.AllocateIPs(node1Name, owner, ips)
			})
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "reserve the inherited IP")
			gomega.Eventually(done, 5*time.Second).Should(gomega.Receive(gomega.Succeed()), "finish remote cleanup")
			gomega.Expect(oc.lsManager.OwnsIPs(node1Name, owner, ips[:1])).To(gomega.BeTrue(), "the active VM still owns its IPv4 address")
			gomega.Expect(oc.lsManager.OwnsIPs(node1Name, owner, ips[1:])).To(gomega.BeFalse(), "release the unused IPv6 address")

			launcher, err := oc.watchFactory.GetPod(pod.Namespace, "target")
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "look up the last launcher")
			gomega.Expect(oc.watchFactory.PodCoreInformer().Informer().GetStore().Delete(launcher)).To(gomega.Succeed(), "remove the last launcher")
			gomega.Expect(oc.removeRemoteZonePod(context.Background(), pod)).To(gomega.Succeed(), "clean up the completed VM")
			gomega.Expect(oc.lsManager.OwnsIPs(node1Name, owner, ips[:1])).To(gomega.BeFalse(), "release IPv4 after the last launcher exits")
		})

		ginkgo.It("retains failed target IPs until its remote route is removed", func() {
			config.IPv4Mode, config.IPv6Mode = true, true
			failed := ovntest.NewPod("namespace1", "failed", node2Name, "10.128.1.3 fd00::3")
			failed.Status.Phase = corev1.PodFailed
			failed.Labels = map[string]string{kubevirtv1.AppLabel: "virt-launcher", kubevirtv1.MigrationJobLabel: "migration"}
			failed.Annotations = map[string]string{
				kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation: "",
				kubevirtv1.DomainAnnotation:                             "vm1",
			}
			source := ovntest.NewPod(failed.Namespace, "source", node1Name, "10.128.1.3")
			source.Labels = map[string]string{kubevirtv1.AppLabel: "virt-launcher"}
			source.Annotations = map[string]string{
				kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation: "",
				kubevirtv1.DomainAnnotation:                             "vm1",
				ovntypes.OvnPodAnnotationName:                           `{"default":{"ip_addresses":["10.128.1.3/24"],"mac_address":"0a:58:0a:80:01:03"}}`,
			}
			route := &nbdb.LogicalRouterStaticRoute{
				UUID: uuid.NewString(), IPPrefix: "fd00::3/128", Nexthop: "fd01::2",
				ExternalIDs: map[string]string{
					string(libovsdbops.ObjectNameKey): failed.Namespace + "/vm1",
					kubevirt.OvnZoneExternalIDKey:     kubevirt.OvnRemoteZone,
					ovntypes.NodeExternalID:           node2Name,
				},
			}
			router := &nbdb.LogicalRouter{Name: ovntypes.OVNClusterRouter, StaticRoutes: []string{route.UUID}}
			initialDB.NBData = append(initialDB.NBData, router, route)
			fakeOvn.startWithDBSetup(initialDB, failed, source)
			oc := fakeOvn.controller
			ips := ovntest.MustParseIPNets("10.128.1.3/24", "fd00::3/64")
			owner := oc.podIPOwner(failed, ovntypes.DefaultNetworkName)
			gomega.Expect(oc.lsManager.AddOrUpdateSwitch(node1Name,
				ovntest.MustParseIPNets("10.128.1.0/24", "fd00::/64"), nil, nil)).To(gomega.Succeed(), "add the source subnets")
			gomega.Expect(oc.lsManager.AllocateIPs(node1Name, owner, ips)).To(gomega.Succeed(), "reserve the VM addresses")

			oc.nbClient = &podCleanupFailureClient{Client: fakeOvn.nbClient, failDeleteTable: nbdb.LogicalRouterStaticRouteTable}
			err := oc.removePod(context.Background(), failed, nil)
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("injected Logical_Router_Static_Route cleanup failure")))
			gomega.Expect(oc.lsManager.OwnsIPs(node1Name, owner, ips)).To(gomega.BeTrue(), "keep IPv6 reserved while its route points to the failed target")

			oc.nbClient = fakeOvn.nbClient
			gomega.Expect(oc.removePod(context.Background(), failed, nil)).To(gomega.Succeed(), "retry after route deletion recovers")
			gomega.Eventually(func(g gomega.Gomega) {
				current, err := libovsdbops.GetLogicalRouter(fakeOvn.nbClient, &nbdb.LogicalRouter{Name: ovntypes.OVNClusterRouter})
				g.Expect(err).NotTo(gomega.HaveOccurred(), "read the cluster router after retrying target cleanup")
				g.Expect(current.StaticRoutes).NotTo(gomega.ContainElement(route.UUID), "detach the failed target's IPv6 route")
			}, 2*time.Second).Should(gomega.Succeed(), "wait for the cluster router to drop the failed target's route")
			gomega.Expect(oc.lsManager.OwnsIPs(node1Name, owner, ips[:1])).To(gomega.BeTrue(), "the source still uses IPv4")
			gomega.Expect(oc.lsManager.AllocateIPs(node1Name, "next-owner", ips[1:])).To(gomega.Succeed(), "IPv6 can be reused after route deletion")
		})

		ginkgo.DescribeTable("retains pod IPs until KubeVirt cleanup succeeds", func(local bool, failDeleteTable string) {
			const namespace, podName, vmName = "namespace1", "vm-pod", "vm1"
			config.IPv4Mode, config.IPv6Mode = true, true
			podNode := node1Name
			if !local {
				podNode = node2Name
			}
			pod := ovntest.NewPod(namespace, podName, podNode, "10.128.1.3 fd00::3")
			pod.UID = "vm-pod-uid"
			pod.Status.Phase = corev1.PodSucceeded
			pod.Labels = map[string]string{
				kubevirtv1.AppLabel:                "virt-launcher",
				kubevirtv1.VirtualMachineNameLabel: vmName,
			}
			ips := ovntest.MustParseIPNets("10.128.1.3/24", "fd00::3/64")
			mac := ovntest.MustParseMAC("0a:58:0a:80:01:03")
			var err error
			pod.Annotations, err = util.MarshalPodAnnotation(map[string]string{
				kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation: "",
				kubevirtv1.DomainAnnotation:                             vmName,
			}, &util.PodAnnotation{IPs: ips, MAC: mac}, ovntypes.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			externalIDs := map[string]string{
				string(libovsdbops.ObjectNameKey): namespace + "/" + vmName,
				kubevirt.OvnZoneExternalIDKey:     kubevirt.OvnLocalZone,
			}
			dhcpv4 := &nbdb.DHCPOptions{UUID: uuid.NewString(), Cidr: "10.128.1.0/24", ExternalIDs: externalIDs}
			dhcpv6 := &nbdb.DHCPOptions{UUID: uuid.NewString(), Cidr: "fd00::/64", ExternalIDs: externalIDs}
			route := &nbdb.LogicalRouterStaticRoute{
				UUID: uuid.NewString(), IPPrefix: "10.128.1.3/32", Nexthop: "100.64.0.2", ExternalIDs: externalIDs,
			}
			policy := &nbdb.LogicalRouterPolicy{
				UUID: uuid.NewString(), Priority: ovntypes.EgressSVCReroutePriority,
				Match: "ip4.src == 10.128.1.3", Action: nbdb.LogicalRouterPolicyActionReroute,
				Nexthops: []string{"100.64.0.2"}, ExternalIDs: externalIDs,
			}
			router := &nbdb.LogicalRouter{
				UUID: uuid.NewString(), Name: ovntypes.OVNClusterRouter,
				StaticRoutes: []string{route.UUID}, Policies: []string{policy.UUID},
			}
			logicalSwitch := &nbdb.LogicalSwitch{UUID: uuid.NewString(), Name: node1Name}
			lsp := &nbdb.LogicalSwitchPort{
				UUID: uuid.NewString(), Name: util.GetLogicalPortName(namespace, podName),
				Addresses:     []string{"0a:58:0a:80:01:03 10.128.1.3 fd00::3"},
				Dhcpv4Options: &dhcpv4.UUID, Dhcpv6Options: &dhcpv6.UUID,
			}
			initialDB.NBData = []libovsdbtest.TestData{logicalSwitch, router, route, policy, dhcpv4, dhcpv6}
			if local {
				logicalSwitch.Ports = []string{lsp.UUID}
				initialDB.NBData = append(initialDB.NBData, lsp)
			}
			fakeOvn.startWithDBSetup(initialDB, pod)
			oc := fakeOvn.controller
			gomega.Expect(oc.lsManager.AddOrUpdateSwitch(node1Name,
				ovntest.MustParseIPNets("10.128.1.0/24", "fd00::/64"), nil, nil)).To(gomega.Succeed())
			gomega.Expect(oc.lsManager.AllocateIPs(node1Name, oc.podIPOwner(pod, ovntypes.DefaultNetworkName), ips)).To(gomega.Succeed())
			var portInfo *lpInfo
			if local {
				portInfo = oc.logicalPortCache.add(pod, node1Name, ovntypes.DefaultNetworkName, ovntypes.DefaultNetworkName, lsp.UUID, mac, ips)
			}

			ginkgo.By("failing VM cleanup without disrupting ordinary pod teardown transactions")
			oc.nbClient = &podCleanupFailureClient{Client: fakeOvn.nbClient, failDeleteTable: failDeleteTable}
			err = oc.removePod(context.Background(), pod, portInfo)
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("injected " + failDeleteTable + " cleanup failure")))
			for _, ip := range ips {
				gomega.Expect(ipallocator.IsErrAllocated(oc.lsManager.AllocateIPs(node1Name, "test-owner", []*net.IPNet{ip}))).To(
					gomega.BeTrue(), "VM cleanup failure must leave %s reserved", ip)
			}

			expectedRouter := *router
			expectedRouter.StaticRoutes = nil
			expectedAfterFailure := []libovsdbtest.TestData{logicalSwitch, &expectedRouter}
			expectedLSP := *lsp
			expectedRouter.Policies = nil
			if failDeleteTable == nbdb.DHCPOptionsTable {
				expectedAfterFailure = append(expectedAfterFailure, dhcpv4, dhcpv6)
			} else {
				expectedLSP.Dhcpv4Options, expectedLSP.Dhcpv6Options = nil, nil
				if failDeleteTable == nbdb.LogicalRouterStaticRouteTable {
					expectedRouter.StaticRoutes = router.StaticRoutes
					expectedAfterFailure = append(expectedAfterFailure, route)
				} else {
					expectedRouter.Policies = router.Policies
					expectedAfterFailure = append(expectedAfterFailure, policy)
				}
			}
			if local {
				expectedAfterFailure = append(expectedAfterFailure, &expectedLSP)
			}
			gomega.Eventually(fakeOvn.nbClient, 5*time.Second).Should(libovsdbtest.HaveData(expectedAfterFailure...), "only the failed cleanup should remain")

			ginkgo.By("retrying partial VM cleanup before releasing the pod's IPs")
			oc.nbClient = fakeOvn.nbClient
			_, err = oc.ReconcilePod(context.Background(), pod, nil, portInfo)
			gomega.Expect(err).To(gomega.Succeed())
			gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(
				&nbdb.LogicalSwitch{UUID: logicalSwitch.UUID, Name: node1Name},
				&nbdb.LogicalRouter{UUID: router.UUID, Name: ovntypes.OVNClusterRouter},
			))
			gomega.Expect(oc.lsManager.AllocateIPs(node1Name, "test-owner", ips)).To(gomega.Succeed(), "successful cleanup must release both IPs")
		},
			ginkgo.Entry("local pod, DHCP cleanup failure", true, nbdb.DHCPOptionsTable),
			ginkgo.Entry("local pod, routing cleanup failure after DHCP deletion", true, nbdb.LogicalRouterPolicyTable),
			ginkgo.Entry("local pod, policy cleanup survives route failure", true, nbdb.LogicalRouterStaticRouteTable),
			ginkgo.Entry("remote pod, DHCP cleanup failure", false, nbdb.DHCPOptionsTable),
			ginkgo.Entry("remote pod, routing cleanup failure after DHCP deletion", false, nbdb.LogicalRouterPolicyTable),
		)

		ginkgo.It("correctly remove a LSP from a pod that has stale nodeName annotation", func() {
			app.Action = func(*cli.Context) error {
				namespace1 := *ovntest.NewNamespace("namespace1")
				podTest := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespace1.Name,
				)
				pod := ovntest.NewPod(podTest.namespace, podTest.podName, podTest.nodeName, podTest.podIP)
				expectedData := []libovsdbtest.TestData{getDefaultNetExpectedPodsAndSwitches([]testPod{podTest}, []string{"node1"})}
				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespace1,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{*pod},
					},
				)

				podTest.populateLogicalSwitchCache(fakeOvn)
				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(expectedData...))

				// Get pod from api with its metadata filled in
				pod, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(podTest.namespace).Get(context.TODO(), podTest.podName, metav1.GetOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Fudge nodename from pod's spec, to ensure it is not used by deleteLogicalPort
				pod.Spec.NodeName = "this_is_the_wrong_nodeName"

				// Deleting port from a pod that has no portInfo and the wrong nodeName should still be okay!
				err = fakeOvn.controller.deleteLogicalPort(context.Background(), pod, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// OVN db should be empty now
				gomega.Eventually(fakeOvn.controller.nbClient).Should(
					libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{}, []string{"node1"})...))

				// Once again, get pod from api with its metadata filled in
				pod, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(podTest.namespace).Get(context.TODO(), podTest.podName, metav1.GetOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				gomega.Expect(fakeOvn.controller.deleteLogicalPort(context.Background(), pod, nil)).To(gomega.Succeed(), "Deleting port that no longer exists should be okay")

				err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(pod.Namespace).Delete(context.TODO(), pod.Name, *metav1.NewDeleteOptions(0))
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Remove Logical Switch created on behalf of node and make sure deleteLogicalPort will not fail
				err = libovsdbops.DeleteLogicalSwitch(fakeOvn.controller.nbClient, pod.Spec.NodeName)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(fakeOvn.controller.deleteLogicalPort(context.Background(), pod, nil)).To(gomega.Succeed(), "Deleting port from switch that no longer exists should be okay")

				// Delete cache from lsManager and make sure deleteLogicalPort will not fail
				fakeOvn.controller.lsManager.DeleteSwitch(pod.Spec.NodeName)
				gomega.Expect(fakeOvn.controller.deleteLogicalPort(context.Background(), pod, nil)).To(gomega.Succeed(), "Deleting port from node that no longer exists should be okay")

				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("remove a LSP from a pod that has no OVN annotations", func() {
			app.Action = func(*cli.Context) error {
				namespaceT := *ovntest.NewNamespace("namespace1")
				t := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)
				pod := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{
							*pod,
						},
					},
				)
				annotations := getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName)
				gomega.Expect(annotations).To(gomega.Equal(""))

				// Deleting port from a pod that has no annotations should be okay
				err := fakeOvn.controller.deleteLogicalPort(context.Background(), pod, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("reconciles a deleted pod", func() {
			app.Action = func(*cli.Context) error {

				namespaceT := *ovntest.NewNamespace("namespace1")
				// Setup an assigned pod
				t := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{
							*ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP),
						},
					},
				)
				t.populateLogicalSwitchCache(fakeOvn)

				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				gomega.Eventually(func() string {
					return getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName)
				}, 2).Should(gomega.MatchJSON(t.getAnnotationsJson()))

				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{t}, []string{"node1"})))

				err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Delete(context.TODO(), t.podName, *metav1.NewDeleteOptions(0))
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Get(context.TODO(), t.podName, metav1.GetOptions{})
				gomega.Expect(err).To(gomega.MatchError(apierrors.IsNotFound, "IsNotFound"))

				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{}, []string{"node1"})))
				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("retries a failed pod Add on Update", func() {
			app.Action = func(*cli.Context) error {

				namespaceT := *ovntest.NewNamespace("namespace1")
				// Setup an unassigned pod, perform an update later on which assigns it.
				t := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{
							*ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP),
						},
					},
				)
				t.populateLogicalSwitchCache(fakeOvn)

				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// allow pod retry from update annotation to fail
				time.Sleep(2 * time.Second)

				patch := struct {
					Metadata map[string]interface{} `json:"metadata"`
				}{
					Metadata: map[string]interface{}{
						"annotations": map[string]string{"dummy": "data"},
					},
				}
				patchData, err := json.Marshal(&patch)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				// trigger update event
				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Patch(context.TODO(), t.podName, types.MergePatchType, patchData, metav1.PatchOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Eventually(func() string {
					return getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName)
				}, 2).Should(gomega.MatchJSON(t.getAnnotationsJson()))
				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{t}, []string{"node1"})))
				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("pod Add should succeed even when namespace doesn't yet exist", func() {
			app.Action = func(*cli.Context) error {

				namespaceT := ovntest.NewNamespace("namespace1")
				t := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)
				podJSON := t.getAnnotationsJson()

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
				)
				t.populateLogicalSwitchCache(fakeOvn)
				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Add pod before namespace; pod will be annotated
				// but namespace address set will not exist
				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Create(context.TODO(), ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP), metav1.CreateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Eventually(func() string { return getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName) }, 2).Should(gomega.MatchJSON(podJSON))

				// Add Pod logical port should succeed even without namespace
				gomega.Expect(getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName)).Should(gomega.MatchJSON(podJSON))

				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{t}, []string{"node1"})))

				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("pod Add should retry until namespace handling creates the port group", func() {
			app.Action = func(*cli.Context) error {
				config.OVNKubernetesFeature.EnableEgressFirewall = true

				namespaceT := ovntest.NewNamespace("namespace1")
				t := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{Items: []corev1.Namespace{*namespaceT}},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
				)
				t.populateLogicalSwitchCache(fakeOvn)
				// Delay the namespace handler, not namespace creation in Kubernetes.
				err := fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Create(context.TODO(), ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP), metav1.CreateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				gomega.Eventually(func() string {
					return getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName)
				}, 2).Should(gomega.MatchJSON(t.getAnnotationsJson()))
				gomega.Eventually(fakeOvn.fakeRecorder.Events).Should(
					gomega.Receive(gomega.ContainSubstring("failed to add pod port")))
				_, err = libovsdbops.GetPortGroup(fakeOvn.nbClient,
					&nbdb.PortGroup{Name: fakeOvn.controller.getNamespacePortGroupName(t.namespace)})
				gomega.Expect(err).To(gomega.HaveOccurred())

				gomega.Expect(fakeOvn.controller.WatchNamespaces()).To(gomega.Succeed())
				gomega.Eventually(func() error {
					_, err := libovsdbops.GetPortGroup(fakeOvn.nbClient,
						&nbdb.PortGroup{Name: fakeOvn.controller.getNamespacePortGroupName(t.namespace)})
					return err
				}).Should(gomega.Succeed())
				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(
					getDefaultNetExpectedDataPodsSwitchesPortGroup([]testPod{t}, []string{"node1"}, namespaceT.Name)))

				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("pod Delete should remove namespace port group membership", func() {
			app.Action = func(*cli.Context) error {
				config.OVNKubernetesFeature.EnableEgressFirewall = true

				namespaceT := *ovntest.NewNamespace("namespace1")
				t := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
				)
				t.populateLogicalSwitchCache(fakeOvn)
				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Create(context.TODO(), ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP), metav1.CreateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(
					getDefaultNetExpectedDataPodsSwitchesPortGroup([]testPod{t}, []string{"node1"}, namespaceT.Name)))

				err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Delete(context.TODO(), t.podName, *metav1.NewDeleteOptions(0))
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(
					getDefaultNetExpectedDataPodsSwitchesPortGroup(nil, []string{"node1"}, namespaceT.Name)))

				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("pod Delete should tolerate a missing namespace port group", func() {
			app.Action = func(*cli.Context) error {
				config.OVNKubernetesFeature.EnableEgressFirewall = true
				fakeOvn.startWithDBSetup(initialDB)

				ops, err := fakeOvn.controller.deletePodFromNamespace("unmanaged-namespace", fakeUUID)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(ops).To(gomega.BeEmpty())
				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("pod Update should re-ensure logical port when cache entry is expiring", func() {
			app.Action = func(*cli.Context) error {
				namespaceT := *ovntest.NewNamespace("namespace1")
				t := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
				)
				t.populateLogicalSwitchCache(fakeOvn)
				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "start the namespace watcher for cache-expiry reconciliation")
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "start the pod watcher for cache-expiry reconciliation")

				pod, err := fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Create(context.TODO(), ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP), metav1.CreateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "create the pod whose port cache will expire")
				gomega.Eventually(func() string {
					return getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName)
				}, 2*time.Second).Should(gomega.MatchJSON(t.getAnnotationsJson()), "wait for the initial pod network annotation before expiring the port cache")
				gomega.Eventually(fakeOvn.nbClient, 2*time.Second).Should(libovsdbtest.HaveData(
					getDefaultNetExpectedPodsAndSwitches([]testPod{t}, []string{"node1"})), "wait for the initial logical port and switch state before expiring the cache")

				gomega.Eventually(func() error {
					_, err := fakeOvn.controller.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
					return err
				}, 2*time.Second).Should(gomega.Succeed(), "wait for cache publication after the NBDB transaction")
				fakeOvn.controller.logicalPortCache.remove(pod, ovntypes.DefaultNetworkName, ovntypes.DefaultNetworkName)
				gomega.Eventually(func() bool {
					info, err := fakeOvn.controller.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
					return err == nil && !info.expires.IsZero()
				}, 2*time.Second).Should(gomega.BeTrue(), "removing the port cache entry must schedule it for expiration")

				pod, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Get(context.TODO(), t.podName, metav1.GetOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "get the pod before triggering reconciliation")
				pod.Labels["level-driven-reconcile"] = "true"
				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Update(context.TODO(), pod, metav1.UpdateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "update the pod labels to trigger reconciliation")

				gomega.Eventually(func() bool {
					info, err := fakeOvn.controller.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
					return err == nil && info.expires.IsZero()
				}, 2*time.Second).Should(gomega.BeTrue(), "pod reconciliation must restore the cache entry without an expiration deadline")
				gomega.Eventually(fakeOvn.nbClient, 2*time.Second).Should(libovsdbtest.HaveData(
					getDefaultNetExpectedPodsAndSwitches([]testPod{t}, []string{"node1"})), "restoring an expired cache entry must preserve the logical port and switch state")

				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "run the cache-expiry reconciliation scenario")
		})

		ginkgo.It("pod Add should create namespace port group membership when multicast needs namespace port groups", func() {
			app.Action = func(*cli.Context) error {
				config.EnableMulticast = true

				namespaceT := ovntest.NewNamespace("namespace1")
				t := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{Items: []corev1.Namespace{*namespaceT}},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
				)
				t.populateLogicalSwitchCache(fakeOvn)
				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Create(context.TODO(), ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP), metav1.CreateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Eventually(func() string {
					return getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName)
				}, 2).Should(gomega.MatchJSON(t.getAnnotationsJson()))

				pgIDs := getNamespacePortGroupDbIDs(namespaceT.Name, ovntypes.DefaultNetworkControllerName)
				namespacePortGroup := libovsdbutil.BuildPortGroup(
					pgIDs,
					[]*nbdb.LogicalSwitchPort{{UUID: t.portUUID}},
					nil,
				)
				gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveDataSubset(namespacePortGroup))

				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})
	})

	ginkgo.Context("on startup", func() {

		ginkgo.DescribeTable("preserves the current owner's SNAT when cleaning up a completed pod after restart", func(completedOwner, failedTarget bool) {
			config.IPv4Mode, config.IPv6Mode = true, true
			config.Gateway.DisableSNATMultipleGWs = true
			const namespace = "namespace1"
			ips := ovntest.MustParseIPNets("10.128.1.3/24", "fd00::3/64")
			annotation := &util.PodAnnotation{
				IPs: ips, MAC: util.IPAddrToHWAddr(ips[0].IP), Role: ovntypes.NetworkRolePrimary,
			}
			stale := ovntest.NewPod(namespace, "old-pod", node1Name, ips[0].IP.String())
			stale.Status.Phase = corev1.PodSucceeded
			stale.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodInitialized, LastTransitionTime: metav1.NewTime(time.Unix(100, 0))}}
			var err error
			stale.Annotations, err = util.MarshalPodAnnotation(stale.Annotations, annotation, ovntypes.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			if failedTarget {
				stale.Status.Phase = corev1.PodFailed
				stale.Labels = map[string]string{kubevirtv1.MigrationJobLabel: "failed-migration", kubevirtv1.VirtualMachineNameLabel: "vm1", kubevirtv1.AppLabel: "virt-launcher"}
				stale.Annotations[kubevirtv1.AllowPodBridgeNetworkLiveMigrationAnnotation] = ""
				stale.Annotations[kubevirtv1.DomainAnnotation] = "vm1"
			}
			owner := ovntest.NewPod(namespace, "owner", node1Name, ips[0].IP.String())
			owner.Status.Phase = corev1.PodRunning
			if completedOwner {
				owner.Status.Phase = corev1.PodSucceeded
			}
			owner.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodInitialized, LastTransitionTime: metav1.NewTime(time.Unix(200, 0))}}
			owner.Annotations, err = util.MarshalPodAnnotation(owner.Annotations, annotation, ovntypes.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			// The old pod's cleanup finished before restart; only the new owner's
			// port and SNATs remain, but both pods still carry the reused IPs.
			lsp := &nbdb.LogicalSwitchPort{
				UUID: uuid.NewString(), Name: util.GetLogicalPortName(namespace, owner.Name),
				Addresses:   []string{annotation.MAC.String() + " 10.128.1.3 fd00::3"},
				ExternalIDs: map[string]string{"pod": "true"},
			}
			logicalSwitch := &nbdb.LogicalSwitch{UUID: uuid.NewString(), Name: node1Name, Ports: []string{lsp.UUID}}
			nat4 := &nbdb.NAT{UUID: uuid.NewString(), Type: nbdb.NATTypeSNAT, LogicalIP: "10.128.1.3", ExternalIP: "192.0.2.10"}
			nat6 := &nbdb.NAT{UUID: uuid.NewString(), Type: nbdb.NATTypeSNAT, LogicalIP: "fd00::3", ExternalIP: "2001:db8::10"}
			router := &nbdb.LogicalRouter{
				UUID: uuid.NewString(), Name: ovntypes.GWRouterPrefix + node1Name, Nat: []string{nat4.UUID, nat6.UUID},
			}
			initialDB.NBData = []libovsdbtest.TestData{logicalSwitch, lsp, router, nat4, nat6}
			fakeOvn.startWithDBSetup(initialDB, stale, owner, ovntest.NewNamespace(namespace), newNode(node1Name, "192.0.2.10/24"))
			oc := fakeOvn.controller
			gomega.Expect(oc.lsManager.AddOrUpdateSwitch(node1Name,
				ovntest.MustParseIPNets("10.128.1.0/24", "fd00::/64"), nil, nil)).To(gomega.Succeed())

			ginkgo.By("restoring ownership from the startup snapshot")
			gomega.Expect(oc.syncPods(context.Background(), []interface{}{stale, owner})).To(gomega.Succeed())
			gomega.Expect(oc.lsManager.OwnsIPs(node1Name, oc.podIPOwner(owner, ovntypes.DefaultNetworkName), ips)).To(gomega.BeTrue())
			ginkgo.By("processing the old completed pod again without changing the new owner's networking")
			gomega.Expect(oc.removePod(context.Background(), stale, nil)).To(gomega.Succeed())
			gomega.Consistently(fakeOvn.nbClient, time.Second).Should(libovsdbtest.HaveData(initialDB.NBData...))
			gomega.Expect(oc.lsManager.OwnsIPs(node1Name, oc.podIPOwner(owner, ovntypes.DefaultNetworkName), ips)).To(gomega.BeTrue())

			ginkgo.By("removing the owner's SNATs and reservation when its own cleanup runs")
			gomega.Expect(oc.removePod(context.Background(), owner, nil)).To(gomega.Succeed())
			gomega.Eventually(fakeOvn.nbClient).Should(libovsdbtest.HaveData(
				&nbdb.LogicalSwitch{UUID: logicalSwitch.UUID, Name: node1Name},
				&nbdb.LogicalRouter{UUID: router.UUID, Name: router.Name},
			))
			gomega.Expect(oc.lsManager.AllocateIPs(node1Name, "next-owner", ips)).To(gomega.Succeed())
		},
			ginkgo.Entry("running owner", false, false),
			ginkgo.Entry("completed owner awaiting cleanup", true, false),
			ginkgo.Entry("running owner after a failed migration", false, true),
		)

		ginkgo.It("reconciles a new pod", func() {
			app.Action = func(*cli.Context) error {

				namespaceT := *ovntest.NewNamespace("namespace1")
				t := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{
							*ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP),
						},
					},
				)
				t.populateLogicalSwitchCache(fakeOvn)
				// pod exists, networks annotations don't
				pod, err := fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Get(context.TODO(), t.podName, metav1.GetOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				_, ok := pod.Annotations[ovntypes.OvnPodAnnotationName]
				gomega.Expect(ok).To(gomega.BeFalse())

				err = fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// check that after start networks annotations and nbdb will be updated
				gomega.Eventually(func() string {
					return getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName)
				}, 2).Should(gomega.MatchJSON(t.getAnnotationsJson()))

				gomega.Eventually(fakeOvn.nbClient).Should(
					libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{t}, []string{"node1"})))
				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("reconciles an existing pod without an existing logical switch port", func() {
			app.Action = func(*cli.Context) error {

				namespaceT := *ovntest.NewNamespace("namespace1")
				t := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)
				pod := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
				setPodAnnotations(pod, t)
				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{
							*pod,
						},
					},
				)
				t.populateLogicalSwitchCache(fakeOvn)
				// pod annotations exist, lsp doesn't
				annotations := getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName)
				gomega.Expect(annotations).To(gomega.MatchJSON(t.getAnnotationsJson()))

				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// check nbdb data is added
				gomega.Eventually(fakeOvn.nbClient).Should(
					libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{t}, []string{"node1"})))
				// check that the pod annotations are preserved
				// makes sense only when handling is finished, therefore check after nbdb is updated
				annotations = getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName)
				gomega.Expect(annotations).To(gomega.MatchJSON(t.getAnnotationsJson()))

				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("reconciles an existing logical switch port without an existing pod", func() {
			app.Action = func(*cli.Context) error {
				namespaceT := *ovntest.NewNamespace("namespace1")
				// create ovsdb with no pod
				initialDB = libovsdbtest.TestSetup{
					NBData: []libovsdbtest.TestData{
						&nbdb.LogicalSwitchPort{
							UUID:      "namespace1_non-existing-pod-UUID",
							Name:      "namespace1_non-existing-pod",
							Addresses: []string{"0a:58:0a:80:02:03", "10.128.2.3"},
							ExternalIDs: map[string]string{
								"pod": "true",
							},
						},
						&nbdb.LogicalSwitch{
							UUID:  "ls-uuid",
							Name:  "node1",
							Ports: []string{"namespace1_non-existing-pod-UUID"},
						},
					},
				}

				testNode := corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "node1",
						Annotations: map[string]string{},
					},
				}

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							testNode,
						},
					},
					// no pods
					&corev1.PodList{
						Items: []corev1.Pod{},
					},
				)

				err := fakeOvn.controller.lsManager.AddOrUpdateSwitch(testNode.Name, []*net.IPNet{ovntest.MustParseIPNet(v4Node1Subnet)}, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// expect stale logical switch port removed and stale logical switch port removed from logical switch
				expectData := []libovsdbtest.TestData{
					&nbdb.LogicalSwitch{
						UUID:  "ls-uuid",
						Name:  "node1",
						Ports: []string{},
					},
				}

				gomega.Eventually(fakeOvn.nbClient).Should(
					libovsdbtest.HaveData(expectData))

				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

		})

		ginkgo.It("reconciles an existing pod with an existing logical switch port", func() {
			app.Action = func(*cli.Context) error {
				namespaceT := *ovntest.NewNamespace("namespace1")
				// use 3 pods for different test options
				t1 := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod1",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)
				t2 := newTPod(
					"node2",
					"10.128.2.0/24",
					"10.128.2.2",
					"10.128.2.1",
					"myPod2",
					"10.128.2.3",
					"0a:58:0a:80:02:03",
					namespaceT.Name,
				)
				t3 := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod3",
					"10.128.1.4",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)
				// add an outdated hybrid route for pod 3 to the hybrid overlay IF addr on the node
				t3Route := util.PodRoute{}
				_, t3Route.Dest, _ = net.ParseCIDR("10.132.0.0/14")
				_, nodeSubnet, _ := net.ParseCIDR(t3.nodeSubnet)
				t3Route.NextHop = util.GetNodeHybridOverlayIfAddr(nodeSubnet).IP
				t3.routes = []util.PodRoute{t3Route}

				initialDB = libovsdbtest.TestSetup{
					NBData: []libovsdbtest.TestData{
						&nbdb.LogicalSwitchPort{
							UUID:      t1.portUUID,
							Name:      util.GetLogicalPortName(t1.namespace, t1.podName),
							Addresses: []string{t1.podMAC, t1.podIP},
							ExternalIDs: map[string]string{
								"pod":       "true",
								"namespace": t1.namespace,
							},
							Options: map[string]string{
								// check requested-chassis will be updated to correct t1.nodeName value
								libovsdbops.RequestedChassis: requestedChassisForPod(t2),
								// check old value for iface-id-ver will be updated to pod.UID
								"iface-id-ver": "wrong_value",
							},
							PortSecurity: []string{fmt.Sprintf("%s %s", t1.podMAC, t1.podIP)},
						},
						&nbdb.LogicalSwitchPort{
							UUID:      t2.portUUID,
							Name:      util.GetLogicalPortName(t2.namespace, t2.podName),
							Addresses: []string{t2.podMAC, t2.podIP},
							ExternalIDs: map[string]string{
								"pod":       "true",
								"namespace": t2.namespace,
							},
							Options: map[string]string{
								libovsdbops.RequestedChassis: requestedChassisForPod(t2),
								//"iface-id-ver": is empty to check that it won't be set on update
							},
							PortSecurity: []string{fmt.Sprintf("%s %s", t2.podMAC, t2.podIP)},
						},
						&nbdb.LogicalSwitchPort{
							UUID:      t3.portUUID,
							Name:      util.GetLogicalPortName(t3.namespace, t3.podName),
							Addresses: []string{t3.podMAC, t3.podIP},
							ExternalIDs: map[string]string{
								"pod":       "true",
								"namespace": t3.namespace,
							},
							Options: map[string]string{
								// check requested-chassis will be updated to correct t1.nodeName value
								libovsdbops.RequestedChassis: requestedChassisForPod(t3),
								// check old value for iface-id-ver will be updated to pod.UID
								"iface-id-ver": "wrong_value",
							},
							PortSecurity: []string{fmt.Sprintf("%s %s", t3.podMAC, t3.podIP)},
						},
						&nbdb.LogicalSwitch{
							Name:  "node1",
							Ports: []string{t1.portUUID, t3.portUUID},
						},
						&nbdb.LogicalSwitch{
							Name:  "node2",
							Ports: []string{t2.portUUID},
						},
					},
				}
				// update TestPod to check nbdb lsp later
				t2.noIfaceIdVer = true

				pod1 := ovntest.NewPod(t1.namespace, t1.podName, t1.nodeName, t1.podIP)
				setPodAnnotations(pod1, t1)
				pod2 := ovntest.NewPod(t2.namespace, t2.podName, t2.nodeName, t2.podIP)
				setPodAnnotations(pod2, t2)
				pod3 := ovntest.NewPod(t3.namespace, t3.podName, t3.nodeName, t3.podIP)
				setPodAnnotations(pod3, t3)
				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
							*newNode(node2Name, "192.168.126.51/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{
							*pod1,
							*pod2,
							*pod3,
						},
					},
				)
				localPortUUIDs := map[string]string{}
				for _, localPod := range []testPod{t1, t3} {
					portName := util.GetLogicalPortName(localPod.namespace, localPod.podName)
					lsp, err := libovsdbops.GetLogicalSwitchPort(fakeOvn.nbClient, &nbdb.LogicalSwitchPort{Name: portName})
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					localPortUUIDs[portName] = lsp.UUID
				}
				t1.populateLogicalSwitchCache(fakeOvn)
				t2.populateLogicalSwitchCache(fakeOvn)
				t3.populateLogicalSwitchCache(fakeOvn)
				// pod annotations and lsp exist now

				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// check db values are updated to correlate with test pods settings
				expectedPodsAndSwitches := getDefaultNetExpectedPodsAndSwitches([]testPod{t1, t2, t3}, []string{"node1", "node2"})
				for _, item := range expectedPodsAndSwitches {
					if lsp, ok := item.(*nbdb.LogicalSwitchPort); ok && lsp.Name == util.GetLogicalPortName(t2.namespace, t2.podName) {
						// A remote-zone port keeps its MAC and IP as separate
						// address entries.
						lsp.Addresses = []string{t2.podMAC, t2.podIP}
					}
				}
				gomega.Eventually(fakeOvn.nbClient).Should(
					libovsdbtest.HaveDataIgnoringUUIDs(expectedPodsAndSwitches))
				// Existing ports for pods on the controller node are updated in
				// place. The remote pod port may be reconstructed during startup.
				for _, localPod := range []testPod{t1, t3} {
					portName := util.GetLogicalPortName(localPod.namespace, localPod.podName)
					gomega.Eventually(func() string {
						lsp, err := libovsdbops.GetLogicalSwitchPort(fakeOvn.nbClient, &nbdb.LogicalSwitchPort{
							Name: portName,
						})
						if err != nil {
							return ""
						}
						return lsp.UUID
					}).Should(gomega.Equal(localPortUUIDs[portName]))
				}
				// check annotations are preserved
				// makes sense only when handling is finished, therefore check after nbdb is updated
				annotations := getPodAnnotations(fakeOvn.fakeClient.KubeClient, t1.namespace, t1.podName)
				gomega.Expect(annotations).To(gomega.MatchJSON(t1.getAnnotationsJson()))
				annotations = getPodAnnotations(fakeOvn.fakeClient.KubeClient, t2.namespace, t2.podName)
				gomega.Expect(annotations).To(gomega.MatchJSON(t2.getAnnotationsJson()))
				annotations = getPodAnnotations(fakeOvn.fakeClient.KubeClient, t3.namespace, t3.podName)
				// remove the outdated route from pod t3
				t3.routes = []util.PodRoute{}
				gomega.Expect(annotations).To(gomega.MatchJSON(t3.getAnnotationsJson()))

				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("cleans stale LSPs and ignore cleanup of stale ports on nodes with no LS", func() {
			// may occur if sync nodes runs out of host subnets to assign therefore a logical switch for a node never gets created.
			// expect reconciliation not to fail and to continue reconciliation for existing pods.
			// this test proves reconciliation continues for existing pods by checking a pod that doesn't exist in kapi
			// is cleaned up in OVN.
			app.Action = func(*cli.Context) error {
				initialDB := libovsdbtest.TestSetup{
					NBData: []libovsdbtest.TestData{
						&nbdb.LogicalSwitchPort{
							UUID:      "namespace1_non-existing-pod-UUID",
							Name:      "namespace1_non-existing-pod",
							Addresses: []string{"0a:58:0a:80:02:03", "10.128.2.3"},
							ExternalIDs: map[string]string{
								"pod": "true",
							},
						},
						&nbdb.LogicalSwitch{
							UUID:  "ls-uuid",
							Name:  "node1",
							Ports: []string{"namespace1_non-existing-pod-UUID"},
						},
					},
				}
				testNodeWithLS := corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "node1",
						Annotations: map[string]string{},
					},
				}
				testNodeWithoutLS := corev1.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "node2",
						Annotations: map[string]string{},
					},
				}
				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NodeList{
						Items: []corev1.Node{
							testNodeWithLS,
							testNodeWithoutLS,
						},
					},
					// no pods - we want to test that cleanup of pod LSP is successful within OVN DB despite one node having
					// no logical switch
					&corev1.PodList{
						Items: []corev1.Pod{},
					},
				)
				err := fakeOvn.controller.lsManager.AddOrUpdateSwitch(testNodeWithLS.Name, []*net.IPNet{ovntest.MustParseIPNet(v4Node1Subnet)}, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				// expect stale logical switch port removed if reconciliation is successful
				expectData := []libovsdbtest.TestData{
					&nbdb.LogicalSwitch{
						UUID:  "ls-uuid",
						Name:  testNodeWithLS.Name,
						Ports: []string{},
					},
				}
				gomega.Eventually(fakeOvn.nbClient).Should(
					libovsdbtest.HaveData(expectData))
				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("Negative test: fails to add existing pod with an existing logical switch port on wrong node", func() {
			app.Action = func(*cli.Context) error {
				namespaceT := *ovntest.NewNamespace("namespace1")
				// use 2 pods for different test options
				t1 := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod1",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)

				initialDB = libovsdbtest.TestSetup{
					NBData: []libovsdbtest.TestData{
						&nbdb.LogicalSwitchPort{
							UUID:      t1.portUUID,
							Name:      util.GetLogicalPortName(t1.namespace, t1.podName),
							Addresses: []string{t1.podMAC, t1.podIP},
							ExternalIDs: map[string]string{
								"pod":       "true",
								"namespace": t1.namespace,
							},
							Options: map[string]string{
								// check requested-chassis will be updated to correct t1.nodeName value
								libovsdbops.RequestedChassis: requestedChassisForPod(t1),
								// check old value for iface-id-ver will be updated to pod.UID
								"iface-id-ver": "wrong_value",
							},
							PortSecurity: []string{fmt.Sprintf("%s %s", t1.podMAC, t1.podIP)},
						},
						&nbdb.LogicalSwitch{
							Name:  "node1",
							Ports: []string{},
						},
						&nbdb.LogicalSwitch{
							Name:  "node2",
							Ports: []string{t1.portUUID},
						},
					},
				}

				pod1 := ovntest.NewPod(t1.namespace, t1.podName, t1.nodeName, t1.podIP)
				setPodAnnotations(pod1, t1)
				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{
							*pod1,
						},
					},
				)
				t1.populateLogicalSwitchCache(fakeOvn)
				// pod annotations and lsp exist now

				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				// should fail to update a port on the wrong switch
				_, err = fakeOvn.controller.ReconcilePod(context.Background(), nil, pod1, nil)
				gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("failed to locate existing logical port")))
				gomega.Eventually(func(g gomega.Gomega) {
					lsp, err := libovsdbops.GetLogicalSwitchPort(fakeOvn.nbClient, &nbdb.LogicalSwitchPort{
						Name: util.GetLogicalPortName(t1.namespace, t1.podName),
					})
					g.Expect(err).NotTo(gomega.HaveOccurred())
					g.Expect(lsp.Options["iface-id-ver"]).To(gomega.Equal("wrong_value"))
				}).Should(gomega.Succeed())

				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("skips an unscheduled terminating pod", func() {
			app.Action = func(*cli.Context) error {

				namespaceT := *ovntest.NewNamespace("namespace1")
				t := newTPod(
					"node1",
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)

				p := ovntest.NewPod(t.namespace, t.podName, "", t.podIP)
				now := metav1.Now()
				p.SetDeletionTimestamp(&now)

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{
							*p,
						},
					},
				)
				// pod exists, networks annotations don't
				pod, err := fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Get(context.TODO(), t.podName, metav1.GetOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				_, ok := pod.Annotations[ovntypes.OvnPodAnnotationName]
				gomega.Expect(ok).To(gomega.BeFalse())

				err = fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				// port should not be in cache, because it should never have been added
				_, err = fakeOvn.controller.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
				gomega.Expect(err).To(gomega.HaveOccurred())
				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("retries a terminating pod still assigned to a deleted node", func() {
			pod := ovntest.NewPod("namespace1", "terminating", node1Name, "")
			now := metav1.Now()
			pod.DeletionTimestamp = &now
			fakeOvn.startWithDBSetup(initialDB, ovntest.NewNamespace(pod.Namespace), pod)
			oc := fakeOvn.controller
			gomega.Expect(oc.WatchNamespaces()).To(gomega.Succeed())
			// Startup needs the local node. Exercise the reconcile that runs
			// after its node and switch have disappeared from the caches.
			expected, err := oc.PodExpectedOnNetwork(pod)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(expected).To(gomega.BeTrue(), "a scheduled terminating pod still needs networking")
			_, err = oc.ReconcilePod(context.Background(), nil, pod, nil)
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("Non-existent node: %s in API for pod with terminating state", node1Name)))
			_, err = oc.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
			gomega.Expect(err).To(gomega.HaveOccurred(), "failed setup must leave no cached port")
		})

		ginkgo.It("deletes an outdated hybrid overlay subnet route in dual stack configuration", func() {
			app.Action = func(*cli.Context) error {

				namespaceT := *ovntest.NewNamespace("namespace1")
				t := newTPod(
					"node1",
					"10.128.1.0/24 fd11::/64",
					"",
					"10.128.1.1 fd11::1",
					"myPod",
					"10.128.1.30 fd11::30",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)

				// annotations without HO route
				expectedAnnotations := t.getAnnotationsJson()

				// add HO route
				t.routes = append(
					t.routes,
					util.PodRoute{
						Dest:    ovntest.MustParseIPNet("10.128.10.0/24"),
						NextHop: ovntest.MustParseIP("10.128.1.3"),
					},
				)

				// set annotattions on pod with the oudated HO route
				pod := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
				setPodAnnotations(pod, t)

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{
							*pod,
						},
					},
				)
				t.populateLogicalSwitchCache(fakeOvn)

				// pod exists with the expected annotation including the oudated HO route
				gomega.Eventually(func() string {
					return getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName)
				}, 2).Should(gomega.MatchJSON(t.getAnnotationsJson()))

				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// check that after start the HO route has been removed
				gomega.Eventually(func() string {
					return getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName)
				}, 2).Should(gomega.MatchJSON(expectedAnnotations))

				gomega.Eventually(fakeOvn.nbClient).Should(
					libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{t}, []string{"node1"})))
				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("won't release a completed pod IP if a running pod has the same IP", func() {
			app.Action = func(*cli.Context) error {
				namespaceT := *ovntest.NewNamespace("namespace1")

				completedTPod := newTPod(
					"node1",
					"10.128.1.0/24",
					"",
					"10.128.1.1",
					"myCompletedPod",
					"10.128.1.30",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)
				completedPod := ovntest.NewPod(completedTPod.namespace, completedTPod.podName, completedTPod.nodeName, completedTPod.podIP)
				setPodAnnotations(completedPod, completedTPod)
				completedPod.UID = types.UID(completedPod.ObjectMeta.Name)
				completedPod.Status.Phase = corev1.PodSucceeded

				runningTPod := newTPod(
					"node1",
					"10.128.1.0/24",
					"",
					"10.128.1.1 fd11::1",
					"myRunningPod",
					"10.128.1.30",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)
				runningPod := ovntest.NewPod(runningTPod.namespace, runningTPod.podName, runningTPod.nodeName, runningTPod.podIP)
				setPodAnnotations(runningPod, runningTPod)
				runningPod.UID = types.UID(runningPod.ObjectMeta.Name)

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{
							*runningPod,
							*completedPod,
						},
					},
				)
				runningTPod.populateLogicalSwitchCache(fakeOvn)

				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				podIP, podNet, _ := net.ParseCIDR("10.128.1.30/24")
				podNet.IP = podIP
				gomega.Expect(fakeOvn.controller.lsManager.OwnsIPs(
					fakeOvn.controller.GetNetworkScopedSwitchName(node1Name),
					fakeOvn.controller.podIPOwner(runningPod, ovntypes.DefaultNetworkName),
					[]*net.IPNet{podNet})).To(gomega.BeTrue())
				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("should handle a scheduled or failed remote pod with no IPs annotated", func() {
			app.Action = func(*cli.Context) error {
				namespaceT := *ovntest.NewNamespace("namespace1")
				t := newTPod(
					node2Name,
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)
				myPod := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)

				// testing how a scheduled non-annotated pod is handled is
				// tricky, let's settle with a failed pod which should be
				// handled in a similar way
				myPod.Status.Phase = corev1.PodFailed

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
							*newNode(node2Name, "192.168.126.203/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{*myPod},
					},
				)

				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				_, err = fakeOvn.controller.ReconcilePod(context.Background(), myPod, nil, nil)
				gomega.Expect(err).To(gomega.Succeed())
				gomega.Eventually(fakeOvn.nbClient).Should(
					libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{}, []string{"node1"})...))
				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.It("uses the controller node identity for pod locality", func() {
			app.Action = func(*cli.Context) error {
				localNode := newNode(node1Name, "192.168.126.202/24")
				remoteNode := newNode(node2Name, "192.168.126.203/24")

				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NodeList{
						Items: []corev1.Node{
							*localNode,
							*remoteNode,
						},
					},
				)

				localPod := ovntest.NewPod("ns1", "local-pod", node1Name, "10.128.1.3")
				remotePod := ovntest.NewPod("ns1", "remote-pod", node2Name, "10.128.1.4")
				unscheduledPod := ovntest.NewPod("ns1", "unscheduled-pod", "", "")

				gomega.Expect(fakeOvn.controller.isPodScheduledOnLocalNode(localPod)).To(gomega.BeTrue())
				gomega.Expect(fakeOvn.controller.isPodScheduledOnLocalNode(remotePod)).To(gomega.BeFalse())
				gomega.Expect(fakeOvn.controller.isPodScheduledOnLocalNode(unscheduledPod)).To(gomega.BeFalse())

				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})
		ginkgo.It("should correctly handle a pod running on no node", func() {
			app.Action = func(*cli.Context) error {
				namespaceT := *ovntest.NewNamespace("namespace1")
				t := newTPod(
					node2Name,
					"10.128.1.0/24",
					"10.128.1.2",
					"10.128.1.1",
					"myPod",
					"10.128.1.3",
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)
				myPod := ovntest.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
				myPod.Status.Phase = corev1.PodRunning
				setPodAnnotations(myPod, t)
				initialDB = libovsdbtest.TestSetup{
					NBData: []libovsdbtest.TestData{},
				}
				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{*myPod},
					},
				)

				err := fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				return nil
			}
			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})

		ginkgo.DescribeTable("should correctly handle a pod running on a no host subnet node", func(controllerNodeName string) {
			app.Action = func(*cli.Context) error {
				fakeOvn = NewFakeOVN(true, controllerNodeName)
				config.OVNKubernetesFeature.EnableMultiNetwork = true
				config.OVNKubernetesFeature.EnableNetworkSegmentation = true
				testNs := "namespace1"
				testPodIP := "10.128.1.3"
				namespaceT := *ovntest.NewNamespace(testNs)
				myPod := ovntest.NewPod(testNs, "myPod", node2Name, testPodIP)
				myPod.Status.Phase = corev1.PodRunning
				initialDB = libovsdbtest.TestSetup{
					NBData: []libovsdbtest.TestData{},
				}
				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{
							namespaceT,
						},
					},
					&corev1.NodeList{
						Items: []corev1.Node{
							*newNode(node1Name, "192.168.126.202/24"),
							// Add a hybrid overlay node
							{
								ObjectMeta: metav1.ObjectMeta{
									Name: node2Name,
								},
								Status: corev1.NodeStatus{
									Conditions: []corev1.NodeCondition{
										{
											Type:   corev1.NodeReady,
											Status: corev1.ConditionTrue,
										},
									},
								},
							},
						},
					},
					&corev1.PodList{
						Items: []corev1.Pod{*myPod},
					},
				)
				err := fakeOvn.controller.lsManager.AddOrUpdateSwitch(myPod.Spec.NodeName, nil, nil, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// No-host-subnet pods have no logical port, including on later updates.
				gomega.Expect(fakeOvn.controller.shouldEnsurePodLogicalPort(myPod, ovntypes.DefaultNetworkName)).To(gomega.BeFalse())
				_, err = fakeOvn.controller.ReconcilePod(context.Background(), myPod, myPod, nil)
				gomega.Expect(err).To(gomega.Succeed(), "skip open-port updates for no-host-subnet pods")
				gomega.Expect(fakeOvn.nbClient).To(libovsdbtest.HaveData([]libovsdbtest.TestData{}),
					"no-host-subnet updates must not create a logical port")

				return nil
			}
			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		},
			ginkgo.Entry("on the local node", node2Name),
			ginkgo.Entry("on a remote node", node1Name),
		)
	})
})
