// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"
	"fmt"
	"maps"
	"net"
	"strings"
	"testing"

	cnitypes "github.com/containernetworking/cni/pkg/types"
	"github.com/onsi/gomega"
	"github.com/onsi/gomega/format"

	corev1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	utilnet "k8s.io/utils/net"
	"k8s.io/utils/ptr"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"

	ovncnitypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/cni/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	kubetest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

var (
	nodeA = "node-a"
	nodeB = "node-b"

	tcp = corev1.ProtocolTCP
	udp = corev1.ProtocolUDP
)

type serviceController struct {
	*Controller
	serviceStore       cache.Store
	endpointSliceStore cache.Store
	libovsdbCleanup    *libovsdbtest.Context
}

func newControllerWithDBSetupForNetwork(dbSetup libovsdbtest.TestSetup, netInfo util.NetInfo, nadNamespace string) (*serviceController, error) {
	nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(dbSetup, nil)

	if err != nil {
		return nil, err
	}

	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true

	client := util.GetOVNClientset().GetOVNKubeControllerClientset()

	factoryMock, err := factory.NewOVNKubeControllerWatchFactory(client, "test-node")
	if err != nil {
		return nil, err
	}

	if err = factoryMock.Start(); err != nil {
		return nil, err
	}
	recorder := record.NewFakeRecorder(10)

	controller, err := NewController(client.KubeClient,
		nbClient,
		factoryMock.ServiceCoreInformer(),
		factoryMock.EndpointSliceCoreInformer(),
		factoryMock.NodeCoreInformer(),
		networkmanager.Default().Interface(),
		recorder,
		netInfo,
		nodeA,
	)
	if err != nil {
		return nil, err
	}

	if err = controller.initTopLevelCache(); err != nil {
		return nil, err
	}
	controller.state.useLBGroups = true
	controller.state.useTemplates = true

	// When testing services on UDN, add a NAD in the same namespace associated to the service
	if !netInfo.IsDefault() {
		if err = addSampleNAD(client, nadNamespace, netInfo); err != nil {
			return nil, err
		}
	}

	return &serviceController{
		controller,
		factoryMock.ServiceCoreInformer().Informer().GetStore(),
		factoryMock.EndpointSliceCoreInformer().Informer().GetStore(),
		cleanup,
	}, nil
}

func (c *serviceController) close() {
	c.libovsdbCleanup.Cleanup()
}

func (c *serviceController) testNodeInfo(nodeInfos ...*nodeInfo) *nodeInfo {
	nodeInfoByName := map[string]nodeInfo{}
	for _, nodeInfo := range nodeInfos {
		if nodeInfo == nil {
			continue
		}
		nodeInfoByName[nodeInfo.name] = *nodeInfo
	}
	return localNodeInfo(c.nodeName, nodeInfoByName)
}

func setServiceControllerStartupDone(c *Controller, done bool) {
	c.startupDoneLock.Lock()
	defer c.startupDoneLock.Unlock()
	c.startupDone = done
}

func drainServiceQueue(c *Controller) []string {
	keys := []string{}
	for c.queue.Len() > 0 {
		key, shutdown := c.queue.Get()
		if shutdown {
			break
		}
		keys = append(keys, key)
		c.queue.Done(key)
		c.queue.Forget(key)
	}
	return keys
}

func getSampleUDNNetInfo(namespace string, topology string) (util.NetInfo, error) {
	// Build subnets based on IPv4/IPv6 mode configuration
	// IPv6 subnet 2001:db8::/32 contains the UDN IPv6 endpoints (2001:db8::2, 2001:db8::3)
	var subnetParts []string
	if config.IPv4Mode {
		if topology == types.Layer3Topology {
			subnetParts = append(subnetParts, "192.168.200.0/16/24")
		} else {
			subnetParts = append(subnetParts, "192.168.200.0/16")
		}
	}
	if config.IPv6Mode {
		if topology == types.Layer3Topology {
			subnetParts = append(subnetParts, "2001:db8::/32/64")
		} else {
			subnetParts = append(subnetParts, "2001:db8::/32")
		}
	}
	subnets := strings.Join(subnetParts, ",")
	netInfo, err := util.NewNetInfo(&ovncnitypes.NetConf{
		Topology:   topology,
		NADName:    fmt.Sprintf("%s/nad1", namespace),
		MTU:        1400,
		Role:       "primary",
		Subnets:    subnets,
		NetConf:    cnitypes.NetConf{Name: fmt.Sprintf("net_%s", topology), Type: "ovn-k8s-cni-overlay"},
		JoinSubnet: "100.66.0.0/16",
	})
	if err != nil {
		return nil, err
	}
	mutableNetInfo := util.NewMutableNetInfo(netInfo)
	mutableNetInfo.AddNADs(util.GetNADName(namespace, "nad1"))
	return mutableNetInfo, nil
}

func addSampleNAD(client *util.OVNKubeControllerClientset, namespace string, netInfo util.NetInfo) error {
	_, err := client.NetworkAttchDefClient.K8sCniCncfIoV1().NetworkAttachmentDefinitions(namespace).Create(
		context.TODO(),
		kubetest.GenerateNAD(netInfo.GetNetworkName(), netInfo.GetNetworkName(), namespace, netInfo.TopologyType(), netInfo.Subnets()[0].String(), types.NetworkRolePrimary),
		metav1.CreateOptions{})
	return err
}

func TestSharedServiceControllerNetworkRegistration(t *testing.T) {
	g := gomega.NewWithT(t)

	oldIPv4Mode := config.IPv4Mode
	oldIPv6Mode := config.IPv6Mode
	config.IPv4Mode = true
	config.IPv6Mode = false
	t.Cleanup(func() {
		config.IPv4Mode = oldIPv4Mode
		config.IPv6Mode = oldIPv6Mode
	})

	const (
		namespace = "shared-services-test"
		name      = "svc"
		nadName   = "nad1"
	)
	serviceKey := namespacedServiceName(namespace, name)
	udn, err := getSampleUDNNetInfo(namespace, types.Layer3Topology)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	controller, err := newControllerWithDBSetupForNetwork(libovsdbtest.TestSetup{}, &util.DefaultNetInfo{}, namespace)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	defer controller.close()

	controller.networkManager = (&networkmanager.FakeNetworkManager{
		PrimaryNetworks: map[string]util.NetInfo{
			namespace: udn,
		},
		NADNetworks: map[string]util.NetInfo{
			util.GetNADName(namespace, nadName): udn,
		},
	}).Interface()

	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: corev1.ServiceSpec{
			Type:       corev1.ServiceTypeClusterIP,
			ClusterIP:  "10.96.0.10",
			ClusterIPs: []string{"10.96.0.10"},
			Ports: []corev1.ServicePort{{
				Protocol:   corev1.ProtocolTCP,
				Port:       80,
				TargetPort: intstr.FromInt32(8080),
			}},
		},
	}
	g.Expect(controller.serviceStore.Add(service)).To(gomega.Succeed())

	// A UDN can register while the shared controller is still waiting for its
	// initial informer sync. The startup sweep must still pick up that network.
	setServiceControllerStartupDone(controller.Controller, false)
	g.Expect(controller.RegisterNetwork(udn, NetworkOptions{
		RunRepair:    false,
		UseLBGroups:  true,
		UseTemplates: false,
	})).To(gomega.Succeed())
	g.Expect(controller.queue.Len()).To(gomega.Equal(0))

	setServiceControllerStartupDone(controller.Controller, true)
	g.Expect(controller.forEachNetworkState(func(_ string, state *networkState) error {
		controller.enqueueAllServicesForNetwork(state)
		return nil
	})).To(gomega.Succeed())
	g.Expect(drainServiceQueue(controller.Controller)).To(gomega.ConsistOf(
		scopedServiceQueueKey(udn.GetNetworkName(), serviceKey),
	))

	g.Expect(controller.ReconcileNetwork(udn, NetworkOptions{
		RunRepair:    false,
		UseLBGroups:  false,
		UseTemplates: false,
	})).To(gomega.Succeed())

	state, ok := controller.networkStates.Load(udn.GetNetworkName())
	g.Expect(ok).To(gomega.BeTrue())
	g.Expect(state.useLBGroups).To(gomega.BeFalse())
	g.Expect(state.useTemplates).To(gomega.BeFalse())
	g.Expect(drainServiceQueue(controller.Controller)).To(gomega.ConsistOf(
		scopedServiceQueueKey(udn.GetNetworkName(), serviceKey),
	))
}

func TestReconcileNetworkRefreshesNodeProjection(t *testing.T) {
	g := gomega.NewWithT(t)

	oldIPv4Mode := config.IPv4Mode
	oldIPv6Mode := config.IPv6Mode
	config.IPv4Mode = true
	config.IPv6Mode = false
	t.Cleanup(func() {
		config.IPv4Mode = oldIPv4Mode
		config.IPv6Mode = oldIPv6Mode
	})

	const (
		namespace   = "service-reconcile-test"
		nadName     = "nad1"
		networkName = "net_l2_reconcile"
	)
	netConf := func(subnets string) util.NetInfo {
		netInfo, err := util.NewNetInfo(&ovncnitypes.NetConf{
			Topology:   types.Layer2Topology,
			NADName:    util.GetNADName(namespace, nadName),
			MTU:        1400,
			Role:       types.NetworkRolePrimary,
			Subnets:    subnets,
			NetConf:    cnitypes.NetConf{Name: networkName, Type: "ovn-k8s-cni-overlay"},
			JoinSubnet: "100.66.0.0/16",
		})
		g.Expect(err).NotTo(gomega.HaveOccurred())
		return netInfo
	}
	initialNetInfo := netConf("192.168.200.0/24")
	updatedNetInfo := netConf("192.168.210.0/24")

	controller, err := newControllerWithDBSetupForNetwork(libovsdbtest.TestSetup{}, &util.DefaultNetInfo{}, namespace)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	defer controller.close()

	controller.networkManager = (&networkmanager.FakeNetworkManager{
		PrimaryNetworks: map[string]util.NetInfo{
			namespace: initialNetInfo,
		},
		NADNetworks: map[string]util.NetInfo{
			util.GetNADName(namespace, nadName): initialNetInfo,
		},
	}).Interface()
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeA,
			Annotations: map[string]string{
				util.OVNNodeHostCIDRs: `["10.0.0.1/24"]`,
			},
		},
	}
	controller.nodeName = nodeA
	g.Expect(controller.nodeInformer.Informer().GetStore().Add(node)).To(gomega.Succeed())

	g.Expect(controller.RegisterNetwork(initialNetInfo, NetworkOptions{
		RunRepair:    false,
		UseLBGroups:  true,
		UseTemplates: false,
	})).To(gomega.Succeed())
	nodePodSubnet := func(state *networkState) string {
		state.nodeInfoRWLock.RLock()
		defer state.nodeInfoRWLock.RUnlock()
		g.Expect(state.nodeInfosByName[nodeA].podSubnets).To(gomega.HaveLen(1))
		return state.nodeInfosByName[nodeA].podSubnets[0].String()
	}

	state, ok := controller.networkStates.Load(initialNetInfo.GetNetworkName())
	g.Expect(ok).To(gomega.BeTrue())
	g.Expect(nodePodSubnet(state)).To(gomega.Equal("192.168.200.0/24"))

	g.Expect(controller.ReconcileNetwork(updatedNetInfo, NetworkOptions{
		RunRepair:    false,
		UseLBGroups:  true,
		UseTemplates: false,
	})).To(gomega.Succeed())

	state, ok = controller.networkStates.Load(updatedNetInfo.GetNetworkName())
	g.Expect(ok).To(gomega.BeTrue())
	g.Expect(nodePodSubnet(state)).To(gomega.Equal("192.168.210.0/24"))
}

func TestNodeChangedPredicates(t *testing.T) {
	g := gomega.NewWithT(t)

	oldNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeA,
			Annotations: map[string]string{
				types.NodeSubnetsAnnotation: `{"default":["10.128.0.0/24"]}`,
				util.OVNNodeHostCIDRs:       `["10.0.0.1/24"]`,
			},
		},
	}

	unrelatedChange := oldNode.DeepCopy()
	unrelatedChange.Annotations["unrelated"] = "changed"
	g.Expect(nodeChangedForAnyNetwork(oldNode, unrelatedChange)).To(gomega.BeFalse())

	hostCIDRChange := oldNode.DeepCopy()
	hostCIDRChange.Annotations[util.OVNNodeHostCIDRs] = `["10.0.0.2/24"]`
	g.Expect(nodeChangedForAnyNetwork(oldNode, hostCIDRChange)).To(gomega.BeTrue())
	g.Expect(nodeChangedForNetwork(oldNode, hostCIDRChange, &util.DefaultNetInfo{})).To(gomega.BeTrue())

	otherNetworkSubnetChange := oldNode.DeepCopy()
	otherNetworkSubnetChange.Annotations[types.NodeSubnetsAnnotation] = `{"default":["10.128.0.0/24"],"other":["10.129.0.0/24"]}`
	g.Expect(nodeChangedForAnyNetwork(oldNode, otherNetworkSubnetChange)).To(gomega.BeTrue())
	g.Expect(nodeChangedForNetwork(oldNode, otherNetworkSubnetChange, &util.DefaultNetInfo{})).To(gomega.BeFalse())
}

// TestSyncServices - an end-to-end test for the services controller.
func TestSyncServices(t *testing.T) {
	// setup gomega parameters
	initialMaxLength := format.MaxLength
	temporarilyEnableGomegaMaxLengthFormat()
	t.Cleanup(func() {
		restoreGomegaMaxLengthFormat(initialMaxLength)
	})

	// define test constants
	const (
		nodeAEndpoint    = "10.128.0.2"
		nodeAEndpoint2   = "10.128.0.3"
		nodeAEndpointV6  = "fe00::5555:0:0:2"
		nodeAEndpoint2V6 = "fe00::5555:0:0:3"

		nodeBEndpointIP = "10.128.1.2"

		// UDN endpoints - IPs from the UDN subnet (192.168.200.0/16)
		// These match the subnet in getSampleUDNNetInfo
		nodeAEndpointUDN    = "192.168.200.2"
		nodeAEndpoint2UDN   = "192.168.200.3"
		nodeAEndpointV6UDN  = "2001:db8::2"
		nodeAEndpoint2V6UDN = "2001:db8::3"
		nodeBEndpointIPUDN  = "192.168.201.2"

		nodeAHostAddress = "10.0.0.1"
		nodeBHostAddress = "10.0.0.2"

		nodePort = 8989

		// the IPs below are only used in one test
		nodeAHostAddress2   = "10.2.2.2"
		nodeAHostAddress3   = "10.3.3.3"
		nodeAHostAddressV6  = "fd00::1:0:0:1"
		nodeAHostAddress2V6 = "fd00::2:0:0:2"
	)

	var (
		ns          = "testns"
		serviceName = "foo"

		serviceClusterIP   = "192.168.1.1"
		serviceClusterIPv6 = "fd00::7777:0:0:1"
		servicePort        = int32(80)
		outPort            = int32(3456)

		initialLsGroups = []string{types.ClusterLBGroupName, types.ClusterSwitchLBGroupName}
		initialLrGroups = []string{types.ClusterLBGroupName, types.ClusterRouterLBGroupName}
	)
	// setup global config
	oldGateway := config.Gateway.Mode
	oldClusterSubnet := config.Default.ClusterSubnets
	config.Kubernetes.OVNEmptyLbEvents = true
	config.IPv4Mode = true
	config.IPv6Mode = true
	defer func() {
		config.Kubernetes.OVNEmptyLbEvents = false
		config.IPv4Mode = false
		config.IPv6Mode = false
		config.Gateway.Mode = oldGateway
		config.Default.ClusterSubnets = oldClusterSubnet
	}()
	_, cidr4, _ := net.ParseCIDR("10.128.0.0/16")
	_, cidr6, _ := net.ParseCIDR("fe00:0:0:0:5555::0/64")
	config.Default.ClusterSubnets = []config.CIDRNetworkEntry{{CIDR: cidr4, HostSubnetLength: 26}, {CIDR: cidr6, HostSubnetLength: 26}}
	l3UDN, err := getSampleUDNNetInfo(ns, "layer3")
	if err != nil {
		t.Fatalf("Error creating UDNNetInfo: %v", err)
	}
	l2UDN, err := getSampleUDNNetInfo(ns, "layer2")
	if err != nil {
		t.Fatalf("Error creating UDNNetInfo: %v", err)
	}

	// define node configs
	nodeAInfo := getNodeInfo(nodeA, []string{nodeAHostAddress}, nil)
	nodeBInfo := getNodeInfo(nodeB, []string{nodeBHostAddress}, nil)

	nodeAMultiAddressesV4 := []string{nodeAHostAddress, nodeAHostAddress2, nodeAHostAddress3}
	nodeAMultiAddressesV6 := []string{nodeAHostAddressV6, nodeAHostAddress2V6}

	nodeAInfoMultiIP := getNodeInfo(nodeA, nodeAMultiAddressesV4, nodeAMultiAddressesV6)

	type networkData struct {
		netInfo              util.NetInfo
		initialDb            []libovsdbtest.TestData
		expectedDb           []libovsdbtest.TestData
		dbStateAfterDeleting []libovsdbtest.TestData
	}
	tests := []struct {
		name         string
		nodeAInfo    *nodeInfo
		nodeBInfo    *nodeInfo
		enableIPv6   bool
		slices       []discovery.EndpointSlice
		service      *corev1.Service
		networks     []networkData
		gatewayMode  string
		nodeToDelete string
	}{

		{
			name:      "create service from Single Stack Service without endpoints",
			nodeAInfo: nodeAInfo,
			nodeBInfo: nodeBInfo,
			slices: []discovery.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      serviceName + "ab23",
						Namespace: ns,
						Labels:    map[string]string{discovery.LabelServiceName: serviceName},
					},
					Ports:       []discovery.EndpointPort{},
					AddressType: discovery.AddressTypeIPv4,
					Endpoints:   []discovery.Endpoint{},
				},
			},
			service: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: serviceName, Namespace: ns},
				Spec: corev1.ServiceSpec{
					Type:       corev1.ServiceTypeClusterIP,
					ClusterIP:  serviceClusterIP,
					ClusterIPs: []string{serviceClusterIP},
					Selector:   map[string]string{"foo": "bar"},
					Ports: []corev1.ServicePort{{
						Port:       servicePort,
						Protocol:   corev1.ProtocolTCP,
						TargetPort: intstr.FromInt32(outPort),
					}},
				},
			},
			networks: []networkData{
				{
					netInfo: &util.DefaultNetInfo{},
					initialDb: []libovsdbtest.TestData{
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
					},
					expectedDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Name:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								IPAndPort(serviceClusterIP, servicePort): "",
							},
							ExternalIDs: loadBalancerExternalIDs(namespacedServiceName(ns, serviceName)),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						lbGroup(types.ClusterLBGroupName, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						nodeIPTemplate(nodeAInfo),
					},
				},
				{
					netInfo: l3UDN,
					initialDb: []libovsdbtest.TestData{
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork(nodeA, initialLsGroups, l3UDN),
						nodeLogicalSwitchForNetwork(nodeB, initialLsGroups, l3UDN),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l3UDN),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l3UDN),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l3UDN),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l3UDN),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l3UDN),
					},
					expectedDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								IPAndPort(serviceClusterIP, servicePort): "",
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l3UDN.GetNetworkName()),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork(nodeA, initialLsGroups, l3UDN),
						nodeLogicalSwitchForNetwork(nodeB, initialLsGroups, l3UDN),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l3UDN),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l3UDN),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l3UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN)),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l3UDN),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l3UDN),

						nodeIPTemplate(nodeAInfo),
					},
				},
				{
					netInfo: l2UDN,
					initialDb: []libovsdbtest.TestData{
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork("", initialLsGroups, l2UDN),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l2UDN),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l2UDN),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l2UDN),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l2UDN),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l2UDN),
					},
					expectedDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								IPAndPort(serviceClusterIP, servicePort): "",
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l2UDN.GetNetworkName()),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork("", initialLsGroups, l2UDN),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l2UDN),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l2UDN),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l2UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN)),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l2UDN),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l2UDN),

						nodeIPTemplate(nodeAInfo),
					},
				},
			},
		},
		{
			name:      "update service without endpoints",
			nodeAInfo: nodeAInfo,
			nodeBInfo: nodeBInfo,
			slices: []discovery.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      serviceName + "ab23",
						Namespace: ns,
						Labels:    map[string]string{discovery.LabelServiceName: serviceName},
					},
					Ports:       []discovery.EndpointPort{},
					AddressType: discovery.AddressTypeIPv4,
					Endpoints:   []discovery.Endpoint{},
				},
			},
			service: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: serviceName, Namespace: ns},
				Spec: corev1.ServiceSpec{
					Type:       corev1.ServiceTypeClusterIP,
					ClusterIP:  serviceClusterIP,
					ClusterIPs: []string{serviceClusterIP},
					Selector:   map[string]string{"foo": "bar"},
					Ports: []corev1.ServicePort{{
						Port:       servicePort,
						Protocol:   corev1.ProtocolTCP,
						TargetPort: intstr.FromInt32(outPort),
					}},
				},
			},
			networks: []networkData{
				{
					netInfo: &util.DefaultNetInfo{},
					initialDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Name:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								"192.168.0.1:6443": "",
							},
							ExternalIDs: loadBalancerExternalIDs(namespacedServiceName(ns, serviceName)),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitch("wrong-switch", []string{}, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						nodeLogicalRouter(nodeA, initialLrGroups, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						nodeLogicalRouter(nodeB, initialLrGroups, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						nodeLogicalRouter("node-c", []string{}, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
					},
					expectedDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Name:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								IPAndPort(serviceClusterIP, servicePort): "",
							},
							ExternalIDs: loadBalancerExternalIDs(namespacedServiceName(ns, serviceName)),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitch("wrong-switch", []string{}),
						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouter("node-c", []string{}),
						lbGroup(types.ClusterLBGroupName, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						nodeIPTemplate(nodeAInfo),
					},
				},
				{
					netInfo: l3UDN,
					initialDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								"192.168.0.1:6443": "",
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l3UDN.GetNetworkName()),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork(nodeA, initialLsGroups, l3UDN),
						nodeLogicalSwitchForNetwork(nodeB, initialLsGroups, l3UDN),
						nodeLogicalSwitchForNetwork("wrong-switch", []string{}, l3UDN, loadBalancerClusterWideTCPServiceName(ns, serviceName)),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l3UDN, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l3UDN, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						nodeLogicalRouterForNetwork("node-c", []string{}, l3UDN, loadBalancerClusterWideTCPServiceName(ns, serviceName)),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l3UDN),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l3UDN),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l3UDN),
					},
					expectedDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								IPAndPort(serviceClusterIP, servicePort): "",
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l3UDN.GetNetworkName()),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork(nodeA, initialLsGroups, l3UDN),
						nodeLogicalSwitchForNetwork(nodeB, initialLsGroups, l3UDN),
						nodeLogicalSwitchForNetwork("wrong-switch", []string{}, l3UDN),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l3UDN),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l3UDN),
						nodeLogicalRouterForNetwork("node-c", []string{}, l3UDN),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l3UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN)),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l3UDN),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l3UDN),

						nodeIPTemplate(nodeAInfo),
					},
				},
				{
					netInfo: l2UDN,
					initialDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								"192.168.0.1:6443": "",
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l2UDN.GetNetworkName()),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork("", initialLsGroups, l2UDN),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l2UDN, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l2UDN, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						nodeLogicalRouterForNetwork("node-c", []string{}, l2UDN, loadBalancerClusterWideTCPServiceName(ns, serviceName)),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l2UDN),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l2UDN),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l2UDN),
					},
					expectedDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								IPAndPort(serviceClusterIP, servicePort): "",
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l2UDN.GetNetworkName()),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork("", initialLsGroups, l2UDN),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l2UDN),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l2UDN),
						nodeLogicalRouterForNetwork("node-c", []string{}, l2UDN),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l2UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN)),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l2UDN),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l2UDN),

						nodeIPTemplate(nodeAInfo),
					},
				},
			},
		},
		{
			name:      "transition to endpoints, create nodeport",
			nodeAInfo: nodeAInfo,
			nodeBInfo: nodeBInfo,
			slices: []discovery.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      serviceName + "ab1",
						Namespace: ns,
						Labels:    map[string]string{discovery.LabelServiceName: serviceName},
					},
					Ports: []discovery.EndpointPort{
						{
							Protocol: &tcp,
							Port:     &outPort,
						},
					},
					AddressType: discovery.AddressTypeIPv4,
					Endpoints: []discovery.Endpoint{
						{
							Conditions: discovery.EndpointConditions{
								Ready: ptr.To(true),
							},
							Addresses: []string{nodeAEndpoint},
							NodeName:  &nodeA,
						},
						{
							Conditions: discovery.EndpointConditions{
								Ready: ptr.To(true),
							},
							Addresses: []string{nodeBEndpointIP},
							NodeName:  &nodeB,
						},
					},
				},
			},
			service: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: serviceName, Namespace: ns},
				Spec: corev1.ServiceSpec{
					Type:       corev1.ServiceTypeClusterIP,
					ClusterIP:  serviceClusterIP,
					ClusterIPs: []string{serviceClusterIP},
					Selector:   map[string]string{"foo": "bar"},
					Ports: []corev1.ServicePort{{
						Port:       servicePort,
						Protocol:   corev1.ProtocolTCP,
						TargetPort: intstr.FromInt32(outPort),
						NodePort:   nodePort,
					}},
				},
			},
			networks: []networkData{
				{
					netInfo: &util.DefaultNetInfo{},
					initialDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Name:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								"192.168.0.1:6443": "",
							},
							ExternalIDs: loadBalancerExternalIDs(namespacedServiceName(ns, serviceName)),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						nodeLogicalSwitch(nodeB, initialLsGroups, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						nodeLogicalRouter(nodeA, initialLrGroups, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						nodeLogicalRouter(nodeB, initialLrGroups, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
					},
					expectedDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Name:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								IPAndPort(serviceClusterIP, servicePort): formatEndpoints(outPort, nodeAEndpoint, nodeBEndpointIP),
							},
							ExternalIDs: loadBalancerExternalIDs(namespacedServiceName(ns, serviceName)),
						},
						nodeMergedTemplateLoadBalancer(nodePort, serviceName, ns, outPort, nodeAEndpoint, nodeBEndpointIP),
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						lbGroup(types.ClusterLBGroupName, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						lbGroup(types.ClusterSwitchLBGroupName, nodeMergedTemplateLoadBalancerName(ns, serviceName, corev1.IPv4Protocol)),
						lbGroup(types.ClusterRouterLBGroupName, nodeMergedTemplateLoadBalancerName(ns, serviceName, corev1.IPv4Protocol)),
						nodeIPTemplate(nodeAInfo),
					},
				},
				{
					netInfo: l3UDN,
					initialDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								"192.168.0.1:6443": "",
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l3UDN.GetNetworkName()),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork(nodeA, initialLsGroups, l3UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN)),
						nodeLogicalSwitchForNetwork(nodeB, initialLsGroups, l3UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN)),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l3UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN)),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l3UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN)),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l3UDN),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l3UDN),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l3UDN),
					},
					expectedDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								IPAndPort(serviceClusterIP, servicePort): formatEndpoints(outPort, nodeAEndpointUDN, nodeBEndpointIPUDN),
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l3UDN.GetNetworkName()),
						},
						nodeMergedTemplateLoadBalancerForNetwork(nodePort, serviceName, ns, outPort, l3UDN, nodeAEndpointUDN, nodeBEndpointIPUDN),

						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork(nodeA, initialLsGroups, l3UDN),
						nodeLogicalSwitchForNetwork(nodeB, initialLsGroups, l3UDN),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l3UDN),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l3UDN),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l3UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN)),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l3UDN, nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv4Protocol, l3UDN)),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l3UDN, nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv4Protocol, l3UDN)),

						nodeIPTemplate(nodeAInfo),
					},
				},
				{
					netInfo: l2UDN,
					initialDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								"192.168.0.1:6443": "",
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l2UDN.GetNetworkName()),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork("", initialLsGroups, l2UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN)),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l2UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN)),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l2UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN)),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l2UDN),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l2UDN),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l2UDN),
					},
					expectedDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								IPAndPort(serviceClusterIP, servicePort): formatEndpoints(outPort, nodeAEndpointUDN, nodeBEndpointIPUDN),
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l2UDN.GetNetworkName()),
						},
						nodeMergedTemplateLoadBalancerForNetwork(nodePort, serviceName, ns, outPort, l2UDN, nodeAEndpointUDN, nodeBEndpointIPUDN),

						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork("", initialLsGroups, l2UDN),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l2UDN),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l2UDN),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l2UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN)),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l2UDN, nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv4Protocol, l2UDN)),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l2UDN, nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv4Protocol, l2UDN)),

						nodeIPTemplate(nodeAInfo),
					},
				},
			},
		},
		{
			name:      "deleting a node should not leave stale load balancers",
			nodeAInfo: nodeAInfo,
			nodeBInfo: nodeBInfo,
			slices: []discovery.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      serviceName + "ab1",
						Namespace: ns,
						Labels:    map[string]string{discovery.LabelServiceName: serviceName},
					},
					Ports: []discovery.EndpointPort{
						{
							Protocol: &tcp,
							Port:     &outPort,
						},
					},
					AddressType: discovery.AddressTypeIPv4,
					Endpoints: []discovery.Endpoint{
						{
							Conditions: discovery.EndpointConditions{
								Ready: ptr.To(true),
							},
							Addresses: []string{nodeAEndpoint},
							NodeName:  &nodeA,
						},
						{
							Conditions: discovery.EndpointConditions{
								Ready: ptr.To(true),
							},
							Addresses: []string{nodeBEndpointIP},
							NodeName:  &nodeB,
						},
					},
				},
			},
			service: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: serviceName, Namespace: ns},
				Spec: corev1.ServiceSpec{
					Type:       corev1.ServiceTypeClusterIP,
					ClusterIP:  serviceClusterIP,
					ClusterIPs: []string{serviceClusterIP},
					Selector:   map[string]string{"foo": "bar"},
					Ports: []corev1.ServicePort{{
						Port:       servicePort,
						Protocol:   corev1.ProtocolTCP,
						TargetPort: intstr.FromInt32(outPort),
						NodePort:   nodePort,
					}},
				},
			},
			networks: []networkData{
				{
					netInfo: &util.DefaultNetInfo{},
					initialDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Name:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								"192.168.0.1:6443": "",
							},
							ExternalIDs: loadBalancerExternalIDs(namespacedServiceName(ns, serviceName)),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						lbGroup(types.ClusterLBGroupName, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
					},
					expectedDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Name:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								IPAndPort(serviceClusterIP, servicePort): formatEndpoints(outPort, nodeAEndpoint, nodeBEndpointIP),
							},
							ExternalIDs: loadBalancerExternalIDs(namespacedServiceName(ns, serviceName)),
						},
						nodeMergedTemplateLoadBalancer(nodePort, serviceName, ns, outPort, nodeAEndpoint, nodeBEndpointIP),
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						lbGroup(types.ClusterLBGroupName, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						lbGroup(types.ClusterSwitchLBGroupName, nodeMergedTemplateLoadBalancerName(ns, serviceName, corev1.IPv4Protocol)),
						lbGroup(types.ClusterRouterLBGroupName, nodeMergedTemplateLoadBalancerName(ns, serviceName, corev1.IPv4Protocol)),
						nodeIPTemplate(nodeAInfo),
					},
					dbStateAfterDeleting: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Name:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								IPAndPort(serviceClusterIP, servicePort): formatEndpoints(outPort, nodeAEndpoint, nodeBEndpointIP),
							},
							ExternalIDs: loadBalancerExternalIDs(namespacedServiceName(ns, serviceName)),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						lbGroup(types.ClusterLBGroupName, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						nodeIPTemplate(nodeAInfo),
					},
				},
				{
					netInfo: l3UDN,
					initialDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								"192.168.0.1:6443": "",
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l3UDN.GetNetworkName()),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork(nodeA, initialLsGroups, l3UDN),
						nodeLogicalSwitchForNetwork(nodeB, initialLsGroups, l3UDN),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l3UDN),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l3UDN),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l3UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN)),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l3UDN),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l3UDN),
					},
					expectedDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								IPAndPort(serviceClusterIP, servicePort): formatEndpoints(outPort, nodeAEndpointUDN, nodeBEndpointIPUDN),
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l3UDN.GetNetworkName()),
						},
						nodeMergedTemplateLoadBalancerForNetwork(nodePort, serviceName, ns, outPort, l3UDN, nodeAEndpointUDN, nodeBEndpointIPUDN),
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork(nodeA, initialLsGroups, l3UDN),
						nodeLogicalSwitchForNetwork(nodeB, initialLsGroups, l3UDN),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l3UDN),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l3UDN),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l3UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN)),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l3UDN, nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv4Protocol, l3UDN)),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l3UDN, nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv4Protocol, l3UDN)),

						nodeIPTemplate(nodeAInfo),
					},
					dbStateAfterDeleting: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								IPAndPort(serviceClusterIP, servicePort): formatEndpoints(outPort, nodeAEndpointUDN, nodeBEndpointIPUDN),
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l3UDN.GetNetworkName()),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork(nodeA, initialLsGroups, l3UDN),
						nodeLogicalSwitchForNetwork(nodeB, initialLsGroups, l3UDN),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l3UDN),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l3UDN),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l3UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN)),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l3UDN),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l3UDN),

						nodeIPTemplate(nodeAInfo),
					},
				},
				{
					netInfo: l2UDN,
					initialDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								"192.168.0.1:6443": "",
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l2UDN.GetNetworkName()),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork("", initialLsGroups, l2UDN),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l2UDN),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l2UDN),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l2UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN)),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l2UDN),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l2UDN),
					},
					expectedDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								IPAndPort(serviceClusterIP, servicePort): formatEndpoints(outPort, nodeAEndpointUDN, nodeBEndpointIPUDN),
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l2UDN.GetNetworkName()),
						},
						nodeMergedTemplateLoadBalancerForNetwork(nodePort, serviceName, ns, outPort, l2UDN, nodeAEndpointUDN, nodeBEndpointIPUDN),
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork("", initialLsGroups, l2UDN),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l2UDN),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l2UDN),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l2UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN)),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l2UDN, nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv4Protocol, l2UDN)),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l2UDN, nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv4Protocol, l2UDN)),

						nodeIPTemplate(nodeAInfo),
					},
					dbStateAfterDeleting: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								IPAndPort(serviceClusterIP, servicePort): formatEndpoints(outPort, nodeAEndpointUDN, nodeBEndpointIPUDN),
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l2UDN.GetNetworkName()),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitch(nodeB, initialLsGroups),
						nodeLogicalSwitchForNetwork("", initialLsGroups, l2UDN),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouter(nodeB, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l2UDN),
						nodeLogicalRouterForNetwork(nodeB, initialLrGroups, l2UDN),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l2UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN)),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l2UDN),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l2UDN),

						nodeIPTemplate(nodeAInfo),
					},
				},
			},

			nodeToDelete: nodeA,
		},
		{
			// Test for multiple IP support in Template LBs (https://github.com/ovn-kubernetes/ovn-kubernetes/pull/3557)
			name:       "NodePort service, multiple IP addresses, ETP=cluster",
			enableIPv6: true,
			nodeAInfo:  nodeAInfoMultiIP,
			nodeBInfo:  nil,
			slices: []discovery.EndpointSlice{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      serviceName + "ipv4",
						Namespace: ns,
						Labels:    map[string]string{discovery.LabelServiceName: serviceName},
					},
					Ports:       []discovery.EndpointPort{{Protocol: &tcp, Port: &outPort}},
					AddressType: discovery.AddressTypeIPv4,
					Endpoints:   kubetest.MakeReadyEndpointList(nodeA, nodeAEndpoint, nodeAEndpoint2),
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      serviceName + "ipv6",
						Namespace: ns,
						Labels:    map[string]string{discovery.LabelServiceName: serviceName},
					},
					Ports:       []discovery.EndpointPort{{Protocol: &tcp, Port: &outPort}},
					AddressType: discovery.AddressTypeIPv6,
					Endpoints:   kubetest.MakeReadyEndpointList(nodeA, nodeAEndpointV6, nodeAEndpoint2V6),
				},
			},
			service: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: serviceName, Namespace: ns},
				Spec: corev1.ServiceSpec{
					Type:                  corev1.ServiceTypeNodePort,
					ClusterIP:             serviceClusterIP,
					ClusterIPs:            []string{serviceClusterIP, serviceClusterIPv6},
					IPFamilies:            []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol},
					Selector:              map[string]string{"foo": "bar"},
					ExternalTrafficPolicy: corev1.ServiceExternalTrafficPolicyTypeCluster,
					Ports: []corev1.ServicePort{{
						Port:       servicePort,
						Protocol:   corev1.ProtocolTCP,
						TargetPort: intstr.FromInt32(outPort),
						NodePort:   30123,
					}},
				},
			},
			networks: []networkData{
				{
					netInfo: &util.DefaultNetInfo{},
					initialDb: []libovsdbtest.TestData{
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalRouter(nodeA, initialLrGroups),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
					},
					expectedDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Name:     loadBalancerClusterWideTCPServiceName(ns, serviceName),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								IPAndPort(serviceClusterIP, servicePort):   formatEndpoints(outPort, nodeAEndpoint, nodeAEndpoint2),
								IPAndPort(serviceClusterIPv6, servicePort): formatEndpoints(outPort, nodeAEndpointV6, nodeAEndpoint2V6),
							},
							ExternalIDs: loadBalancerExternalIDs(namespacedServiceName(ns, serviceName)),
						},
						&nbdb.LoadBalancer{
							UUID:     nodeMergedTemplateLoadBalancerName(ns, serviceName, corev1.IPv4Protocol),
							Name:     nodeMergedTemplateLoadBalancerName(ns, serviceName, corev1.IPv4Protocol),
							Options:  templateServicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								"^NODEIP_IPv4_1:30123": formatEndpoints(outPort, nodeAEndpoint, nodeAEndpoint2),
								"^NODEIP_IPv4_2:30123": formatEndpoints(outPort, nodeAEndpoint, nodeAEndpoint2),
								"^NODEIP_IPv4_0:30123": formatEndpoints(outPort, nodeAEndpoint, nodeAEndpoint2),
							},
							ExternalIDs: loadBalancerExternalIDs(namespacedServiceName(ns, serviceName)),
						},
						&nbdb.LoadBalancer{
							UUID:     nodeMergedTemplateLoadBalancerName(ns, serviceName, corev1.IPv6Protocol),
							Name:     nodeMergedTemplateLoadBalancerName(ns, serviceName, corev1.IPv6Protocol),
							Options:  templateServicesOptionsV6(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								"^NODEIP_IPv6_1:30123": formatEndpoints(outPort, nodeAEndpointV6, nodeAEndpoint2V6),
								"^NODEIP_IPv6_0:30123": formatEndpoints(outPort, nodeAEndpointV6, nodeAEndpoint2V6),
							},
							ExternalIDs: loadBalancerExternalIDs(namespacedServiceName(ns, serviceName)),
						},
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalRouter(nodeA, initialLrGroups),
						lbGroup(types.ClusterLBGroupName, loadBalancerClusterWideTCPServiceName(ns, serviceName)),
						lbGroup(types.ClusterSwitchLBGroupName,
							nodeMergedTemplateLoadBalancerName(ns, serviceName, corev1.IPv4Protocol),
							nodeMergedTemplateLoadBalancerName(ns, serviceName, corev1.IPv6Protocol)),
						lbGroup(types.ClusterRouterLBGroupName,
							nodeMergedTemplateLoadBalancerName(ns, serviceName, corev1.IPv4Protocol),
							nodeMergedTemplateLoadBalancerName(ns, serviceName, corev1.IPv6Protocol)),

						&nbdb.ChassisTemplateVar{
							UUID: nodeA, Chassis: nodeA,
							Variables: map[string]string{
								makeLBNodeIPTemplateNamePrefix(corev1.IPv4Protocol) + "0": nodeAMultiAddressesV4[0],
								makeLBNodeIPTemplateNamePrefix(corev1.IPv4Protocol) + "1": nodeAMultiAddressesV4[1],
								makeLBNodeIPTemplateNamePrefix(corev1.IPv4Protocol) + "2": nodeAMultiAddressesV4[2],

								makeLBNodeIPTemplateNamePrefix(corev1.IPv6Protocol) + "0": nodeAMultiAddressesV6[0],
								makeLBNodeIPTemplateNamePrefix(corev1.IPv6Protocol) + "1": nodeAMultiAddressesV6[1],
							},
						},
					},
				},
				{
					netInfo: l3UDN,
					initialDb: []libovsdbtest.TestData{
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitchForNetwork(nodeA, initialLsGroups, l3UDN),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l3UDN),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l3UDN),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l3UDN),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l3UDN),
					},
					expectedDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								// UDN endpoints use UDN-specific IPs
								IPAndPort(serviceClusterIP, servicePort):   formatEndpoints(outPort, nodeAEndpointUDN, nodeAEndpoint2UDN),
								IPAndPort(serviceClusterIPv6, servicePort): formatEndpoints(outPort, nodeAEndpointV6UDN, nodeAEndpoint2V6UDN),
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l3UDN.GetNetworkName()),
						},
						&nbdb.LoadBalancer{
							UUID:     nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv4Protocol, l3UDN),
							Name:     nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv4Protocol, l3UDN),
							Options:  templateServicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								"^NODEIP_IPv4_1:30123": formatEndpoints(outPort, nodeAEndpointUDN, nodeAEndpoint2UDN),
								"^NODEIP_IPv4_2:30123": formatEndpoints(outPort, nodeAEndpointUDN, nodeAEndpoint2UDN),
								"^NODEIP_IPv4_0:30123": formatEndpoints(outPort, nodeAEndpointUDN, nodeAEndpoint2UDN),
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l3UDN.GetNetworkName()),
						},
						&nbdb.LoadBalancer{
							UUID:     nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv6Protocol, l3UDN),
							Name:     nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv6Protocol, l3UDN),
							Options:  templateServicesOptionsV6(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								"^NODEIP_IPv6_1:30123": formatEndpoints(outPort, nodeAEndpointV6UDN, nodeAEndpoint2V6UDN),
								"^NODEIP_IPv6_0:30123": formatEndpoints(outPort, nodeAEndpointV6UDN, nodeAEndpoint2V6UDN),
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l3UDN.GetNetworkName()),
						},

						nodeLogicalSwitchForNetwork(nodeAInfo.name, initialLsGroups, l3UDN),
						nodeLogicalRouterForNetwork(nodeAInfo.name, initialLrGroups, l3UDN),

						nodeLogicalSwitch(nodeAInfo.name, initialLsGroups),
						nodeLogicalRouter(nodeAInfo.name, initialLrGroups),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),

						lbGroupForNetwork(types.ClusterLBGroupName, l3UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l3UDN)),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName,
							l3UDN,
							nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv4Protocol, l3UDN),
							nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv6Protocol, l3UDN)),
						lbGroupForNetwork(types.ClusterRouterLBGroupName,
							l3UDN,
							nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv4Protocol, l3UDN),
							nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv6Protocol, l3UDN)),

						&nbdb.ChassisTemplateVar{
							UUID: nodeAInfo.chassisID, Chassis: nodeAInfo.chassisID,
							Variables: map[string]string{
								makeLBNodeIPTemplateNamePrefix(corev1.IPv4Protocol) + "0": nodeAMultiAddressesV4[0],
								makeLBNodeIPTemplateNamePrefix(corev1.IPv4Protocol) + "1": nodeAMultiAddressesV4[1],
								makeLBNodeIPTemplateNamePrefix(corev1.IPv4Protocol) + "2": nodeAMultiAddressesV4[2],

								makeLBNodeIPTemplateNamePrefix(corev1.IPv6Protocol) + "0": nodeAMultiAddressesV6[0],
								makeLBNodeIPTemplateNamePrefix(corev1.IPv6Protocol) + "1": nodeAMultiAddressesV6[1],
							},
						},
					},
				},
				{
					netInfo: l2UDN,
					initialDb: []libovsdbtest.TestData{
						nodeLogicalSwitch(nodeA, initialLsGroups),
						nodeLogicalSwitchForNetwork("", initialLsGroups, l2UDN),

						nodeLogicalRouter(nodeA, initialLrGroups),
						nodeLogicalRouterForNetwork(nodeA, initialLrGroups, l2UDN),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),
						lbGroupForNetwork(types.ClusterLBGroupName, l2UDN),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName, l2UDN),
						lbGroupForNetwork(types.ClusterRouterLBGroupName, l2UDN),
					},
					expectedDb: []libovsdbtest.TestData{
						&nbdb.LoadBalancer{
							UUID:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Name:     clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN),
							Options:  servicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								// UDN endpoints use UDN-specific IPs
								IPAndPort(serviceClusterIP, servicePort):   formatEndpoints(outPort, nodeAEndpointUDN, nodeAEndpoint2UDN),
								IPAndPort(serviceClusterIPv6, servicePort): formatEndpoints(outPort, nodeAEndpointV6UDN, nodeAEndpoint2V6UDN),
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l2UDN.GetNetworkName()),
						},
						&nbdb.LoadBalancer{
							UUID:     nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv4Protocol, l2UDN),
							Name:     nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv4Protocol, l2UDN),
							Options:  templateServicesOptions(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								"^NODEIP_IPv4_1:30123": formatEndpoints(outPort, nodeAEndpointUDN, nodeAEndpoint2UDN),
								"^NODEIP_IPv4_2:30123": formatEndpoints(outPort, nodeAEndpointUDN, nodeAEndpoint2UDN),
								"^NODEIP_IPv4_0:30123": formatEndpoints(outPort, nodeAEndpointUDN, nodeAEndpoint2UDN),
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l2UDN.GetNetworkName()),
						},
						&nbdb.LoadBalancer{
							UUID:     nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv6Protocol, l2UDN),
							Name:     nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv6Protocol, l2UDN),
							Options:  templateServicesOptionsV6(),
							Protocol: &nbdb.LoadBalancerProtocolTCP,
							Vips: map[string]string{
								"^NODEIP_IPv6_1:30123": formatEndpoints(outPort, nodeAEndpointV6UDN, nodeAEndpoint2V6UDN),
								"^NODEIP_IPv6_0:30123": formatEndpoints(outPort, nodeAEndpointV6UDN, nodeAEndpoint2V6UDN),
							},
							ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(ns, serviceName), l2UDN.GetNetworkName()),
						},

						nodeLogicalSwitchForNetwork("", initialLsGroups, l2UDN),
						nodeLogicalRouterForNetwork(nodeAInfo.name, initialLrGroups, l2UDN),

						nodeLogicalSwitch(nodeAInfo.name, initialLsGroups),
						nodeLogicalRouter(nodeAInfo.name, initialLrGroups),

						lbGroup(types.ClusterLBGroupName),
						lbGroup(types.ClusterSwitchLBGroupName),
						lbGroup(types.ClusterRouterLBGroupName),

						lbGroupForNetwork(types.ClusterLBGroupName, l2UDN, clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, l2UDN)),
						lbGroupForNetwork(types.ClusterSwitchLBGroupName,
							l2UDN,
							nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv4Protocol, l2UDN),
							nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv6Protocol, l2UDN)),
						lbGroupForNetwork(types.ClusterRouterLBGroupName,
							l2UDN,
							nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv4Protocol, l2UDN),
							nodeMergedTemplateLoadBalancerNameForNetwork(ns, serviceName, corev1.IPv6Protocol, l2UDN)),

						&nbdb.ChassisTemplateVar{
							UUID: nodeAInfo.chassisID, Chassis: nodeAInfo.chassisID,
							Variables: map[string]string{
								makeLBNodeIPTemplateNamePrefix(corev1.IPv4Protocol) + "0": nodeAMultiAddressesV4[0],
								makeLBNodeIPTemplateNamePrefix(corev1.IPv4Protocol) + "1": nodeAMultiAddressesV4[1],
								makeLBNodeIPTemplateNamePrefix(corev1.IPv4Protocol) + "2": nodeAMultiAddressesV4[2],

								makeLBNodeIPTemplateNamePrefix(corev1.IPv6Protocol) + "0": nodeAMultiAddressesV6[0],
								makeLBNodeIPTemplateNamePrefix(corev1.IPv6Protocol) + "1": nodeAMultiAddressesV6[1],
							},
						},
					},
				},
			},
		},
	}

	for i, tt := range tests {
		for _, network := range tt.networks {
			t.Run(fmt.Sprintf("%d_%s_%s", i, tt.name, network.netInfo.GetNetworkName()), func(t *testing.T) {

				g := gomega.NewGomegaWithT(t)

				// Setup test-dependent parameters (default network vs UDN)
				netInfo := network.netInfo
				initialDb := network.initialDb
				expectedDb := network.expectedDb
				dbStateAfterDeleting := network.dbStateAfterDeleting
				if !netInfo.IsDefault() {
					nodeAInfo.gatewayRouterName = netInfo.GetNetworkScopedGWRouterName(nodeAInfo.gatewayRouterName)
					nodeAInfo.switchName = netInfo.GetNetworkScopedSwitchName(nodeAInfo.switchName)
					nodeBInfo.gatewayRouterName = netInfo.GetNetworkScopedGWRouterName(nodeBInfo.gatewayRouterName)
					nodeBInfo.switchName = netInfo.GetNetworkScopedSwitchName(nodeBInfo.switchName)

				}

				if tt.gatewayMode != "" {
					config.Gateway.Mode = config.GatewayMode(tt.gatewayMode)
				} else {
					config.Gateway.Mode = config.GatewayModeShared
				}

				if tt.enableIPv6 {
					config.IPv6Mode = true
					defer func() { config.IPv6Mode = false }()
				}

				// Create services controller
				var controller *serviceController
				var err error

				controller, err = newControllerWithDBSetupForNetwork(libovsdbtest.TestSetup{NBData: initialDb}, netInfo, ns)
				if err != nil {
					t.Fatalf("Error creating controller: %v", err)
				}
				defer controller.close()

				// Add k8s objects
				for _, slice := range tt.slices {
					err = controller.endpointSliceStore.Add(&slice)
					g.Expect(err).NotTo(gomega.HaveOccurred())
				}
				err = controller.serviceStore.Add(tt.service)
				g.Expect(err).NotTo(gomega.HaveOccurred())

				nodeInfo := controller.testNodeInfo(tt.nodeAInfo, tt.nodeBInfo)

				// Add mirrored endpoint slices when the controller runs on a UDN
				// Transform endpoint IPs from default cluster subnet to UDN subnet
				if !netInfo.IsDefault() {
					// IP transformation map: default network IPs -> UDN IPs
					ipTransformMap := map[string]string{
						nodeAEndpoint:    nodeAEndpointUDN,
						nodeAEndpoint2:   nodeAEndpoint2UDN,
						nodeAEndpointV6:  nodeAEndpointV6UDN,
						nodeAEndpoint2V6: nodeAEndpoint2V6UDN,
						nodeBEndpointIP:  nodeBEndpointIPUDN,
					}
					ipTransform := func(ip string) string {
						if udnIP, ok := ipTransformMap[ip]; ok {
							return udnIP
						}
						return ip
					}
					for _, slice := range tt.slices {
						err = controller.endpointSliceStore.Add(kubetest.MirrorEndpointSliceWithIPTransform(&slice, netInfo.GetNetworkName(), true, ipTransform))
						g.Expect(err).NotTo(gomega.HaveOccurred())
					}
				}

				// Trigger services controller
				controller.RequestFullSync(nodeInfo)

				serviceKey := scopedServiceQueueKey(netInfo.GetNetworkName(), namespacedServiceName(ns, serviceName))
				err = controller.syncService(serviceKey)
				if err != nil {
					t.Fatalf("syncServices error: %v", err)
				}

				// Check OVN DB
				g.Expect(controller.nbClient).To(libovsdbtest.HaveData(expectedDb))

				// If the test requires a node to be deleted, drive the shared node handler,
				// sync the service controller and check the OVN DB.
				if tt.nodeToDelete != "" {
					controller.onNodeDelete(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: tt.nodeToDelete}})

					g.Expect(controller.syncService(serviceKey)).To(gomega.Succeed())

					g.Expect(controller.nbClient).To(libovsdbtest.HaveData(dbStateAfterDeleting))
				}
			})
		}

	}
}

func TestReconcileNetworkSkipsUnregisteredNetwork(t *testing.T) {
	g := gomega.NewWithT(t)

	const namespace = "service-reconcile-unregistered-test"
	udn, err := getSampleUDNNetInfo(namespace, types.Layer3Topology)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	controller, err := newControllerWithDBSetupForNetwork(libovsdbtest.TestSetup{}, &util.DefaultNetInfo{}, namespace)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	defer controller.close()

	setServiceControllerStartupDone(controller.Controller, true)
	g.Expect(controller.ReconcileNetwork(udn, NetworkOptions{
		RunRepair:    false,
		UseLBGroups:  true,
		UseTemplates: false,
	})).To(gomega.Succeed())

	_, ok := controller.networkStates.Load(udn.GetNetworkName())
	g.Expect(ok).To(gomega.BeFalse())
}

// notFoundPrimaryNADNetworkManager returns a wrapped namespace NotFound from GetPrimaryNADForNamespace.
type notFoundPrimaryNADNetworkManager struct {
	networkmanager.Interface
}

func (m *notFoundPrimaryNADNetworkManager) GetPrimaryNADForNamespace(namespace string) (string, error) {
	return "", fmt.Errorf("failed to fetch namespace %q: %w", namespace,
		apierrors.NewNotFound(corev1.Resource("namespaces"), namespace))
}

func TestSkipServiceForNetwork_NotFoundDoNotSkip(t *testing.T) {
	g := gomega.NewWithT(t)

	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true

	c := &Controller{
		networkManager: &notFoundPrimaryNADNetworkManager{},
	}
	state := &networkState{netInfo: &util.DefaultNetInfo{}}

	g.Expect(c.skipServiceForNetwork(state, "svc1", "namespace1")).To(gomega.BeFalse())
}

func nodeLogicalSwitch(nodeName string, lbGroups []string, namespacedServiceNames ...string) *nbdb.LogicalSwitch {
	return nodeLogicalSwitchForNetwork(nodeName, lbGroups, &util.DefaultNetInfo{}, namespacedServiceNames...)
}

func nodeLogicalSwitchForNetwork(nodeName string, lbGroups []string, netInfo util.NetInfo, namespacedServiceNames ...string) *nbdb.LogicalSwitch {
	var externalIDs map[string]string
	lbGroupsForNetwork := lbGroups

	switchName := nodeSwitchNameForNetwork(nodeName, netInfo)

	if netInfo.IsPrimaryNetwork() {
		for _, lbGroup := range lbGroups {
			lbGroupsForNetwork = append(lbGroupsForNetwork, netInfo.GetNetworkScopedLoadBalancerGroupName(lbGroup))
		}
		externalIDs = getExternalIDsForNetwork(netInfo.GetNetworkName())
	}
	ls := &nbdb.LogicalSwitch{
		UUID:              switchName,
		Name:              switchName,
		LoadBalancerGroup: lbGroupsForNetwork,
		ExternalIDs:       externalIDs,
	}

	if len(namespacedServiceNames) > 0 {
		ls.LoadBalancer = namespacedServiceNames
	}
	return ls
}

func nodeLogicalRouter(nodeName string, lbGroups []string, namespacedServiceNames ...string) *nbdb.LogicalRouter {
	return nodeLogicalRouterForNetwork(nodeName, lbGroups, &util.DefaultNetInfo{}, namespacedServiceNames...)
}

func nodeLogicalRouterForNetwork(nodeName string, lbGroups []string, netInfo util.NetInfo, namespacedServiceNames ...string) *nbdb.LogicalRouter {
	var externalIDs map[string]string
	lbGroupsForNetwork := lbGroups

	routerName := nodeGWRouterNameForNetwork(nodeName, netInfo)

	if netInfo.IsPrimaryNetwork() {
		for _, lbGroup := range lbGroups {
			lbGroupsForNetwork = append(lbGroupsForNetwork, netInfo.GetNetworkScopedLoadBalancerGroupName(lbGroup))
		}
		externalIDs = getExternalIDsForNetwork(netInfo.GetNetworkName())
	}

	lr := &nbdb.LogicalRouter{
		UUID:              routerName,
		Name:              routerName,
		LoadBalancerGroup: lbGroups,
		ExternalIDs:       externalIDs,
	}

	if len(namespacedServiceNames) > 0 {
		lr.LoadBalancer = namespacedServiceNames
	}

	return lr
}

func nodeSwitchName(nodeName string) string {
	return nodeSwitchNameForNetwork(nodeName, &util.DefaultNetInfo{})
}

func nodeSwitchNameForNetwork(nodeName string, netInfo util.NetInfo) string {
	return netInfo.GetNetworkScopedSwitchName(fmt.Sprintf("switch-%s", nodeName))
}

func nodeGWRouterName(nodeName string) string {
	return nodeGWRouterNameForNetwork(nodeName, &util.DefaultNetInfo{})
}

func nodeGWRouterNameForNetwork(nodeName string, netInfo util.NetInfo) string {
	return netInfo.GetNetworkScopedGWRouterName(fmt.Sprintf("gr-%s", nodeName))
}

func lbGroup(name string, namespacedServiceNames ...string) *nbdb.LoadBalancerGroup {
	return lbGroupForNetwork(name, &util.DefaultNetInfo{}, namespacedServiceNames...)
}

func lbGroupForNetwork(name string, netInfo util.NetInfo, namespacedServiceNames ...string) *nbdb.LoadBalancerGroup {
	LBGroupName := netInfo.GetNetworkScopedLoadBalancerGroupName(name)
	lbg := &nbdb.LoadBalancerGroup{
		UUID: LBGroupName,
		Name: LBGroupName,
	}
	if len(namespacedServiceNames) > 0 {
		lbg.LoadBalancer = namespacedServiceNames
	}
	return lbg
}

func loadBalancerClusterWideTCPServiceName(ns string, serviceName string) string {
	return fmt.Sprintf("Service_%s_TCP_cluster", namespacedServiceName(ns, serviceName))
}

func namespacedServiceName(ns string, name string) string {
	return fmt.Sprintf("%s/%s", ns, name)
}

func clusterWideTCPServiceLoadBalancerName(ns string, serviceName string) string {
	return clusterWideTCPServiceLoadBalancerNameForNetwork(ns, serviceName, &util.DefaultNetInfo{})
}

func clusterWideTCPServiceLoadBalancerNameForNetwork(ns string, serviceName string, netInfo util.NetInfo) string {
	baseName := fmt.Sprintf("Service_%s_TCP_cluster", namespacedServiceName(ns, serviceName))
	return netInfo.GetNetworkScopedLoadBalancerName(baseName)
}

func nodeMergedTemplateLoadBalancerName(serviceNamespace string, serviceName string, addressFamily corev1.IPFamily) string {
	return nodeMergedTemplateLoadBalancerNameForNetwork(serviceNamespace, serviceName, addressFamily, &util.DefaultNetInfo{})
}

func nodeMergedTemplateLoadBalancerNameForNetwork(serviceNamespace string, serviceName string, addressFamily corev1.IPFamily, netInfo util.NetInfo) string {
	baseName := fmt.Sprintf(
		"Service_%s/%s_TCP_node_switch_template_%s_merged",
		serviceNamespace,
		serviceName,
		addressFamily)
	return netInfo.GetNetworkScopedLoadBalancerName(baseName)
}

func servicesOptions() map[string]string {
	return map[string]string{
		"event":              "false",
		"reject":             "true",
		"skip_snat":          "false",
		"neighbor_responder": "none",
		"hairpin_snat_ip":    "169.254.169.5 fd69::5",
	}
}

func servicesOptionsWithAffinityTimeout() map[string]string {
	options := servicesOptions()
	options["affinity_timeout"] = "10800"
	return options
}

func templateServicesOptions() map[string]string {
	// Template LBs need "options:template=true" and "options:address-family" set.
	opts := servicesOptions()
	opts["template"] = "true"
	opts["address-family"] = "ipv4"
	return opts
}

func templateServicesOptionsV6() map[string]string {
	// Template LBs need "options:template=true" and "options:address-family" set.
	opts := servicesOptions()
	opts["template"] = "true"
	opts["address-family"] = "ipv6"
	return opts
}

func getExternalIDsForNetwork(network string) map[string]string {
	if network == types.DefaultNetworkName {
		return map[string]string{}
	}

	return map[string]string{
		types.NetworkRoleExternalID: types.NetworkRolePrimary,
		types.NetworkExternalID:     network,
	}
}

func loadBalancerExternalIDs(namespacedServiceName string) map[string]string {
	return loadBalancerExternalIDsForNetwork(namespacedServiceName, types.DefaultNetworkName)
}

func loadBalancerExternalIDsForNetwork(namespacedServiceName string, network string) map[string]string {
	externalIDs := map[string]string{
		types.LoadBalancerKindExternalID:  "Service",
		types.LoadBalancerOwnerExternalID: namespacedServiceName,
	}
	maps.Copy(externalIDs, getExternalIDsForNetwork(network))
	return externalIDs

}

func nodeIPTemplate(node *nodeInfo) *nbdb.ChassisTemplateVar {
	return &nbdb.ChassisTemplateVar{
		UUID:    node.chassisID,
		Chassis: node.chassisID,
		Variables: map[string]string{
			makeLBNodeIPTemplateNamePrefix(corev1.IPv4Protocol) + "0": node.hostAddresses[0].String(),
		},
	}
}

func nodeMergedTemplateLoadBalancer(nodePort int32, serviceName string, serviceNamespace string, outputPort int32, endpointIPs ...string) *nbdb.LoadBalancer {
	return nodeMergedTemplateLoadBalancerForNetwork(nodePort, serviceName, serviceNamespace, outputPort, &util.DefaultNetInfo{}, endpointIPs...)
}

func nodeMergedTemplateLoadBalancerForNetwork(nodePort int32, serviceName string, serviceNamespace string, outputPort int32, netInfo util.NetInfo, endpointIPs ...string) *nbdb.LoadBalancer {
	nodeTemplateIP := makeTemplate(makeLBNodeIPTemplateNamePrefix(corev1.IPv4Protocol) + "0")
	return &nbdb.LoadBalancer{
		UUID:     nodeMergedTemplateLoadBalancerNameForNetwork(serviceNamespace, serviceName, corev1.IPv4Protocol, netInfo),
		Name:     nodeMergedTemplateLoadBalancerNameForNetwork(serviceNamespace, serviceName, corev1.IPv4Protocol, netInfo),
		Options:  templateServicesOptions(),
		Protocol: &nbdb.LoadBalancerProtocolTCP,
		Vips: map[string]string{
			IPAndPort(refTemplate(nodeTemplateIP.Name), nodePort): formatEndpoints(outputPort, endpointIPs...),
		},
		ExternalIDs: loadBalancerExternalIDsForNetwork(namespacedServiceName(serviceNamespace, serviceName), netInfo.GetNetworkName()),
	}
}

func refTemplate(template string) string {
	return "^" + template
}

func formatEndpoints(outputPort int32, ips ...string) string {
	var endpoints []string
	for _, ip := range ips {
		endpoints = append(endpoints, IPAndPort(ip, outputPort))
	}
	return strings.Join(endpoints, ",")
}

func IPAndPort(ip string, port int32) string {
	ipStr := ip
	if utilnet.IsIPv6String(ip) {
		ipStr = "[" + ip + "]"
	}

	return fmt.Sprintf("%s:%d", ipStr, port)
}

func getNodeInfo(nodeName string, nodeIPsV4 []string, nodeIPsV6 []string) *nodeInfo {
	var gwAddresses []net.IP
	ips := []net.IP{}

	if len(nodeIPsV4) > 0 {
		gwAddresses = append(gwAddresses, net.ParseIP(nodeIPsV4[0]))
		for _, ip := range nodeIPsV4 {
			ips = append(ips, net.ParseIP(ip))
		}
	}
	if len(nodeIPsV6) > 0 {
		gwAddresses = append(gwAddresses, net.ParseIP(nodeIPsV6[0]))
		for _, ip := range nodeIPsV6 {
			ips = append(ips, net.ParseIP(ip))
		}
	}

	return &nodeInfo{
		name:               nodeName,
		l3gatewayAddresses: gwAddresses,
		hostAddresses:      ips,
		gatewayRouterName:  nodeGWRouterName(nodeName),
		switchName:         nodeSwitchName(nodeName),
		chassisID:          nodeName,
	}
}

func temporarilyEnableGomegaMaxLengthFormat() {
	format.MaxLength = 0
}

func restoreGomegaMaxLengthFormat(originalLength int) {
	format.MaxLength = originalLength
}

type missingSecondRouteClient struct {
	libovsdbclient.Client
	reads       int
	missingUUID string
}

func (c *missingSecondRouteClient) WhereCacheByUUIDs(predicate any, uuids ...string) libovsdbclient.ConditionalAPI {
	// Repair iterates a map. Hide the second route whichever gateway comes first.
	if _, ok := predicate.(func(*nbdb.LogicalRouterStaticRoute) bool); ok && len(uuids) == 1 {
		c.reads++
		if c.reads == 2 {
			c.missingUUID = uuids[0]
			return c.Client.WhereCacheByUUIDs(predicate, "missing-route")
		}
	}
	return c.Client.WhereCacheByUUIDs(predicate, uuids...)
}

func TestServiceRepairKeepsEarlierGatewayDeletes(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "prepare the service repair configuration")
	netInfo, err := getSampleUDNNetInfo("test", types.Layer2Topology)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the primary Layer 2 network")

	nodes := map[string]nodeInfo{nodeA: {name: nodeA}, nodeB: {name: nodeB}}
	var data []libovsdbtest.TestData
	for name := range nodes {
		route := &nbdb.LogicalRouterStaticRoute{
			UUID:     "route-" + name,
			IPPrefix: "10.96.0.10",
			Nexthop:  "10.0.0.2",
			ExternalIDs: map[string]string{
				types.NetworkExternalID:           netInfo.GetNetworkName(),
				types.TopologyExternalID:          types.Layer2Topology,
				types.UDNEnabledServiceExternalID: "test/deleted",
			},
		}
		router := &nbdb.LogicalRouter{Name: netInfo.GetNetworkScopedGWRouterName(name), StaticRoutes: []string{route.UUID}}
		data = append(data, router, route)
	}
	nb, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: data}, nil)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "seed both gateway routers with stale service routes")
	t.Cleanup(cleanup.Cleanup)

	client := &missingSecondRouteClient{Client: nb}
	services := corelisters.NewServiceLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
	newRepair(services, client).runBeforeSync(false, netInfo, nodes)
	g.Expect(client.missingUUID).NotTo(gomega.BeEmpty(), "simulate a missing route on the second gateway")
	g.Eventually(func() ([]nbdb.LogicalRouterStaticRoute, error) {
		var routes []nbdb.LogicalRouterStaticRoute
		err := nb.List(t.Context(), &routes)
		return routes, err
	}, 3).Should(gomega.ConsistOf(gomega.HaveField("UUID", client.missingUUID)),
		"only the gateway whose route read failed should retain its stale route")
}

// TestConfigureUDNEnabledServiceRoute verifies that a UDN enabled service
// route is created on, and reused from, the network cluster router that owns
// it for both L3 and L2. It also checks idempotent updates,
// duplicate route removal, missing router errors and that routes belonging
// to other routers are left untouched.
func TestConfigureUDNEnabledServiceRoute(t *testing.T) {
	for _, tt := range []struct {
		// name is the subtest name.
		name string
		// topology is the network topology used to build the sample net
		// info, L2 or L3.
		topology string
		// ipv6 selects IPv6 cluster IP and next hop instead of IPv4.
		ipv6 bool
		// existing lists UUIDs of service routes pre-added to the target
		// router, exercising reuse and duplicate handling.
		existing []string
		// missingRouter omits the target router from the test database.
		missingRouter bool
		// wantErr expects configureUDNEnabledServiceRoute to fail.
		wantErr bool
	}{
		{name: "layer2 create", topology: types.Layer2Topology},
		{name: "layer3 create IPv6", topology: types.Layer3Topology, ipv6: true},
		{name: "layer2 reuse IPv6", topology: types.Layer2Topology, ipv6: true, existing: []string{"existing-route"}},
		{name: "duplicate routes", topology: types.Layer2Topology, existing: []string{"existing-route", "duplicate-route"}},
		{name: "missing router", topology: types.Layer2Topology, missingRouter: true, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
			config.IPv4Mode, config.IPv6Mode = !tt.ipv6, tt.ipv6
			t.Cleanup(func() { g.Expect(config.PrepareTestConfig()).To(gomega.Succeed()) })
			netInfo, err := getSampleUDNNetInfo("test", tt.topology)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			routerName := netInfo.GetNetworkScopedClusterRouterName()
			clusterIP, nextHop := "10.96.0.10", "10.0.0.2"
			if tt.ipv6 {
				clusterIP, nextHop = "fd00::10", "fd01::2"
			}
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "service"},
				Spec:       corev1.ServiceSpec{ClusterIP: clusterIP},
			}
			route := &nbdb.LogicalRouterStaticRoute{
				UUID:     "other-route",
				IPPrefix: clusterIP,
				Nexthop:  nextHop,
				Policy:   ptr.To(nbdb.LogicalRouterStaticRoutePolicyDstIP),
				ExternalIDs: map[string]string{
					types.NetworkExternalID:           netInfo.GetNetworkName(),
					types.TopologyExternalID:          tt.topology,
					types.UDNEnabledServiceExternalID: "test/service",
				},
			}
			router := &nbdb.LogicalRouter{Name: routerName}
			otherRouter := &nbdb.LogicalRouter{UUID: "other-router", Name: "other-router", StaticRoutes: []string{route.UUID}}
			data := []libovsdbtest.TestData{otherRouter, route}
			for _, routeUUID := range tt.existing {
				existingRoute := route.DeepCopy()
				existingRoute.UUID = routeUUID
				router.StaticRoutes = append(router.StaticRoutes, routeUUID)
				data = append(data, existingRoute)
			}
			if !tt.missingRouter {
				data = append(data, router)
			}

			nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: data}, nil)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			t.Cleanup(cleanup.Cleanup)

			c := &Controller{nbClient: nbClient}
			state := &networkState{netInfo: netInfo, nodeInfo: &nodeInfo{
				name: nodeA, mgmtIPs: []net.IP{net.ParseIP(nextHop)},
			}}

			getRoutes := func() []*nbdb.LogicalRouterStaticRoute {
				routes, err := libovsdbops.GetRouterLogicalRouterStaticRoutesWithPredicate(nbClient, &nbdb.LogicalRouter{Name: routerName}, func(*nbdb.LogicalRouterStaticRoute) bool { return true })
				g.Expect(err).NotTo(gomega.HaveOccurred())
				return routes
			}
			var existingRoutes []*nbdb.LogicalRouterStaticRoute
			if !tt.missingRouter {
				existingRoutes = getRoutes()
			}

			otherBefore, err := libovsdbops.GetLogicalRouter(nbClient, &nbdb.LogicalRouter{Name: otherRouter.Name})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			err = c.configureUDNEnabledServiceRoute(state, service)
			if tt.wantErr {
				g.Expect(err).To(gomega.HaveOccurred())
				return
			}
			g.Expect(err).NotTo(gomega.HaveOccurred())

			routes := getRoutes()
			g.Expect(routes).To(gomega.HaveLen(1))
			g.Expect(routes[0].IPPrefix).To(gomega.Equal(clusterIP))
			g.Expect(routes[0].Nexthop).To(gomega.Equal(nextHop))
			g.Expect(routes[0].ExternalIDs).To(gomega.Equal(route.ExternalIDs))
			g.Expect(routes[0].UUID).NotTo(gomega.Equal(route.UUID))
			if len(tt.existing) > 0 {
				g.Expect(existingRoutes).To(gomega.HaveLen(len(tt.existing)))
				g.Expect(routes[0].UUID).To(gomega.Equal(existingRoutes[0].UUID))
			}

			g.Expect(c.configureUDNEnabledServiceRoute(state, service)).To(gomega.Succeed())
			routesAfter := getRoutes()
			g.Expect(routesAfter).To(gomega.HaveLen(1))
			g.Expect(routesAfter[0].UUID).To(gomega.Equal(routes[0].UUID))

			routerAfter, err := libovsdbops.GetLogicalRouter(nbClient, &nbdb.LogicalRouter{Name: routerName})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(routerAfter.StaticRoutes).To(gomega.Equal([]string{routes[0].UUID}))
			otherAfter, err := libovsdbops.GetLogicalRouter(nbClient, &nbdb.LogicalRouter{Name: otherRouter.Name})
			g.Expect(err).NotTo(gomega.HaveOccurred())
			g.Expect(otherAfter).To(gomega.Equal(otherBefore))
		})
	}
}
