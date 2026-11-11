// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/urfave/cli/v2"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kapitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	hotypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/hybrid-overlay/pkg/types"
	cm "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/clustermanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	egressfirewallfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressfirewall/v1/apis/clientset/versioned/fake"
	egressipfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1/apis/clientset/versioned/fake"
	egressqosfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressqos/v1/apis/clientset/versioned/fake"
	egressservicefake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressservice/v1/apis/clientset/versioned/fake"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kube"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func newTestNode(name, os, ovnHostSubnet, hybridHostSubnet, drMAC string) corev1.Node {
	var err error
	annotations := make(map[string]string)
	if ovnHostSubnet != "" {
		annotations, err = util.UpdateNodeHostSubnetAnnotation(annotations, ovntest.MustParseIPNets(ovnHostSubnet), types.DefaultNetworkName)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	}
	if hybridHostSubnet != "" {
		annotations[hotypes.HybridOverlayNodeSubnet] = hybridHostSubnet
	}
	if drMAC != "" {
		annotations[hotypes.HybridOverlayDRMAC] = drMAC
	}
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      map[string]string{corev1.LabelOSStable: os},
			Annotations: annotations,
		},
	}
}

func newTestHONode(name, hybridHostSubnet, drMAC string) corev1.Node {
	annotations := make(map[string]string)
	if hybridHostSubnet != "" {
		annotations[hotypes.HybridOverlayNodeSubnet] = hybridHostSubnet
	}
	if drMAC != "" {
		annotations[hotypes.HybridOverlayDRMAC] = drMAC
	}
	annotations[util.OvnNodeChassisID] = "79fdcfc4-6fe6-4cd3-8242-c0f85a4668ec"
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      map[string]string{corev1.LabelOSStable: "windows"},
			Annotations: annotations,
		},
	}
}

func setupHybridOverlayOVNObjects(node tNode, hoNodeName, hoSubnet, nodeHOIP, nodeHOMAC string) (*nbdb.LogicalRouterStaticRoute, *nbdb.LogicalRouterStaticRoute, *nbdb.LogicalRouterPolicy, *nbdb.LogicalRouterPolicy, *nbdb.LogicalSwitchPort) {
	name := types.HybridSubnetPrefix + node.Name
	if hoNodeName != "" {
		name = name + ":" + hoNodeName
	}
	hybridOverlayLRSR1 := &nbdb.LogicalRouterStaticRoute{
		UUID: types.HybridSubnetPrefix + node.Name + "LRSR1-UUID",
		ExternalIDs: map[string]string{
			"name": name,
		},
		IPPrefix: hoSubnet,
		Nexthop:  nodeHOIP,
	}
	hybridOverlayLRSR2 := &nbdb.LogicalRouterStaticRoute{
		UUID: types.HybridSubnetPrefix + node.Name + "-gr-UUID",
		ExternalIDs: map[string]string{
			"name": types.HybridSubnetPrefix + node.Name + types.HybridOverlayGRSubfix,
		},
		IPPrefix: hoSubnet,
		Nexthop:  node.DrLrpIP,
	}
	hybridOverlayLRP1 := &nbdb.LogicalRouterPolicy{
		UUID:   types.HybridSubnetPrefix + node.Name + "-LRP1-UUID",
		Action: "reroute",
		ExternalIDs: map[string]string{
			"name": name,
		},
		Match:    "inport == \"" + types.RouterToSwitchPrefix + node.Name + "\" && ip4.dst == " + hoSubnet,
		Nexthops: []string{nodeHOIP},
		Priority: types.HybridOverlaySubnetPriority,
	}
	hybridOverlayLRP2 := &nbdb.LogicalRouterPolicy{
		UUID:   types.HybridOverlayPrefix + node.Name + "-LRP2-UUID",
		Action: "reroute",
		ExternalIDs: map[string]string{
			"name": types.HybridSubnetPrefix + node.Name + types.HybridOverlayGRSubfix,
		},
		Match:    "ip4.src == " + node.LrpIP + " && ip4.dst == " + hoSubnet,
		Nexthops: []string{nodeHOIP},
		Priority: types.HybridOverlaySubnetPriority,
	}
	hybridOverlayLSP := &nbdb.LogicalSwitchPort{
		UUID:      types.HybridOverlayPrefix + node.Name + "-UUID",
		Name:      types.HybridOverlayPrefix + node.Name,
		Addresses: []string{nodeHOMAC},
	}
	return hybridOverlayLRSR1, hybridOverlayLRSR2, hybridOverlayLRP1, hybridOverlayLRP2, hybridOverlayLSP

}

func hybridRoutesOnRouter(client libovsdbclient.Client, router string) ([]*nbdb.LogicalRouterStaticRoute, error) {
	return libovsdbops.GetRouterLogicalRouterStaticRoutesWithPredicate(client, &nbdb.LogicalRouter{Name: router},
		func(route *nbdb.LogicalRouterStaticRoute) bool {
			return strings.HasPrefix(route.ExternalIDs["name"], types.HybridSubnetPrefix)
		})
}

func hybridPolicies(client libovsdbclient.Client) ([]*nbdb.LogicalRouterPolicy, error) {
	return libovsdbops.FindALogicalRouterPoliciesWithPredicate(client, types.OVNClusterRouter,
		func(p *nbdb.LogicalRouterPolicy) bool { return p.Priority == types.HybridOverlaySubnetPriority })
}

const hybridMonitorTimeout = 3 * time.Second

func expectHybridPolicies(client libovsdbclient.Client, destination, subnet, drIP string) {
	ginkgo.GinkgoHelper()
	gomega.Eventually(hybridPolicies, hybridMonitorTimeout).WithArguments(client).Should(gomega.ConsistOf(
		gomega.And(
			gomega.HaveField("ExternalIDs", gomega.HaveKeyWithValue("name", "hybrid-subnet-node1:"+destination)),
			gomega.HaveField("Action", nbdb.LogicalRouterPolicyActionReroute),
			gomega.HaveField("Nexthops", gomega.ConsistOf(drIP)),
			gomega.HaveField("Match", `inport == "rtos-node1" && ip4.dst == `+subnet)),
		gomega.And(
			gomega.HaveField("ExternalIDs", gomega.HaveKeyWithValue("name", "hybrid-subnet-node1-gr")),
			gomega.HaveField("Action", nbdb.LogicalRouterPolicyActionReroute),
			gomega.HaveField("Nexthops", gomega.ConsistOf(drIP)),
			gomega.HaveField("Match", "ip4.src == 100.64.0.2 && ip4.dst == "+subnet)),
	), "the inport and gateway policies should reroute traffic for %s through %s", subnet, drIP)
}

func expectHybridRoutesAndPolicies(client libovsdbclient.Client, destination, subnet, drIP string) {
	ginkgo.GinkgoHelper()
	for _, want := range []struct{ router, name, nextHop string }{
		{types.OVNClusterRouter, "hybrid-subnet-node1:" + destination, drIP},
		{"GR_node1", "hybrid-subnet-node1-gr", "100.64.0.1"},
	} {
		gomega.Eventually(func() ([]*nbdb.LogicalRouterStaticRoute, error) {
			return hybridRoutesOnRouter(client, want.router)
		}, hybridMonitorTimeout).Should(gomega.ConsistOf(gomega.And(
			gomega.HaveField("ExternalIDs", gomega.HaveKeyWithValue("name", want.name)),
			gomega.HaveField("IPPrefix", subnet), gomega.HaveField("Nexthop", want.nextHop))),
			"check the hybrid route on %s", want.router)
	}
	expectHybridPolicies(client, destination, subnet, drIP)
}

var _ = ginkgo.Describe("Hybrid SDN Master Operations", func() {
	var (
		app             *cli.App
		stopChan        chan struct{}
		wg              *sync.WaitGroup
		fexec           *ovntest.FakeExec
		libovsdbCleanup *libovsdbtest.Context

		f *factory.WatchFactory
	)

	const (
		clusterIPNet string = "10.1.0.0"
		clusterCIDR  string = clusterIPNet + "/16"
	)

	ginkgo.BeforeEach(func() {
		// Restore global default values before each testcase
		gomega.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
		app = cli.NewApp()
		app.Name = "test"
		app.Flags = config.Flags
		stopChan = make(chan struct{})
		wg = &sync.WaitGroup{}
		fexec = ovntest.NewFakeExec()
		err := util.SetExec(fexec)
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		libovsdbCleanup = nil
	})

	ginkgo.AfterEach(func() {

		close(stopChan)
		wg.Wait()
		if libovsdbCleanup != nil {
			libovsdbCleanup.Cleanup()
		}
		f.Shutdown()
		wg.Wait()
	})

	const hybridOverlayClusterCIDR string = "11.1.0.0/16/24"

	ginkgo.It("allocates and assigns a hybrid-overlay subnet to a Windows node that doesn't have one", func() {
		app.Action = func(ctx *cli.Context) error {
			const (
				nodeName   string = "node1"
				nodeSubnet string = "11.1.0.0/24"
			)

			_, err := config.InitConfig(ctx, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			dbSetup := libovsdbtest.TestSetup{}
			kubeFakeClient := fake.NewSimpleClientset(&corev1.NodeList{
				Items: []corev1.Node{
					newTestNode(nodeName, "windows", "", "", ""),
				},
			})
			egressFirewallFakeClient := &egressfirewallfake.Clientset{}
			egressIPFakeClient := &egressipfake.Clientset{}
			egressQoSFakeClient := &egressqosfake.Clientset{}
			fakeClient := &util.OVNClientset{
				KubeClient:           kubeFakeClient,
				EgressIPClient:       egressIPFakeClient,
				EgressFirewallClient: egressFirewallFakeClient,
				EgressQoSClient:      egressQoSFakeClient,
			}

			f, err = factory.NewOVNKubeControllerWatchFactory(fakeClient.GetOVNKubeControllerClientset(), "test-node")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = f.Start()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
			libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			clusterController, err := NewOvnController(
				fakeClient.GetOVNKubeControllerClientset(),
				f,
				stopChan,
				nil,
				networkmanager.Default().Interface(),
				libovsdbOvnNBClient,
				libovsdbOvnSBClient,
				record.NewFakeRecorder(10),
				wg,
				nil,
				NewPortCache(stopChan),
				nil,
				"node1",
			)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			c, cancel := context.WithCancel(ctx.Context)
			defer cancel()
			clusterManager, err := cm.NewClusterManager(fakeClient.GetClusterManagerClientset(), f, "identity", nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = clusterManager.Start(c)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			defer clusterManager.Stop()
			startDefaultNodeController(clusterController)

			// Windows node should be allocated a subnet
			gomega.Eventually(func() (map[string]string, error) {
				updatedNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.TODO(), nodeName, metav1.GetOptions{})
				if err != nil {
					return nil, err
				}
				return updatedNode.Annotations, nil
			}, 2).Should(gomega.HaveKeyWithValue(hotypes.HybridOverlayNodeSubnet, nodeSubnet))

			gomega.Eventually(func() error {
				updatedNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.TODO(), nodeName, metav1.GetOptions{})
				if err != nil {
					return err
				}
				_, err = util.ParseNodeHostSubnetAnnotation(updatedNode, types.DefaultNetworkName)
				return err
			}, 2).Should(gomega.MatchError("could not find \"k8s.ovn.org/node-subnets\" annotation"))

			gomega.Eventually(fexec.CalledMatchesExpected, 2).Should(gomega.BeTrue(), fexec.ErrorDesc)

			// nothing should be done in OVN dbs from HO running on windows node; the
			// transit switch is created before node reconciliation starts
			gomega.Eventually(clusterController.nbClient).Should(libovsdbtest.HaveDataIgnoringUUIDs(
				append(dbSetup.NBData, expectedTransitSwitch())))
			gomega.Eventually(clusterController.sbClient).Should(libovsdbtest.HaveDataIgnoringUUIDs(dbSetup.SBData))

			return nil
		}

		err := app.Run([]string{
			app.Name,
			"-loglevel=5",
			"-no-hostsubnet-nodes=" + corev1.LabelOSStable + "=windows",
			"-enable-hybrid-overlay",
			"-hybrid-overlay-cluster-subnets=" + hybridOverlayClusterCIDR,
			"-init-gateways",
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})

	ginkgo.It("sets up and cleans up a Linux node with a OVN hostsubnet annotation", func() {
		app.Action = func(ctx *cli.Context) error {
			const (
				nodeHOMAC string = "0a:58:0a:01:01:03"
				hoSubnet  string = "11.1.0.0/16"
				nodeHOIP  string = "10.1.1.3"
			)
			node1 := tNode{
				Name:                 "node1",
				NodeIP:               "1.2.3.4",
				NodeLRPMAC:           "0a:58:0a:01:01:01",
				LrpIP:                "100.64.0.2",
				DrLrpIP:              "100.64.0.1",
				PhysicalBridgeMAC:    "11:22:33:44:55:66",
				SystemID:             "cb9ec8fa-b409-4ef3-9f42-d9283c47aac6",
				NodeSubnet:           "10.1.1.0/24",
				GWRouter:             types.GWRouterPrefix + "node1",
				GatewayRouterIPMask:  "172.16.16.2/24",
				GatewayRouterIP:      "172.16.16.2",
				GatewayRouterNextHop: "172.16.16.1",
				PhysicalBridgeName:   "br-eth0",
				NodeGWIP:             "10.1.1.1/24",
				NodeMgmtPortIP:       "10.1.1.2",
				//NodeMgmtPortMAC:      "0a:58:0a:01:01:02",
				NodeMgmtPortMAC: "0a:58:64:40:00:03",
				DnatSnatIP:      "169.254.0.1",
			}
			testNode := node1.k8sNode("2")

			kubeFakeClient := fake.NewSimpleClientset(&corev1.NodeList{
				Items: []corev1.Node{testNode},
			})
			egressFirewallFakeClient := &egressfirewallfake.Clientset{}
			egressIPFakeClient := &egressipfake.Clientset{}
			egressQoSFakeClient := &egressqosfake.Clientset{}
			egressServiceFakeClient := &egressservicefake.Clientset{}
			fakeClient := &util.OVNClientset{
				KubeClient:           kubeFakeClient,
				EgressIPClient:       egressIPFakeClient,
				EgressFirewallClient: egressFirewallFakeClient,
				EgressQoSClient:      egressQoSFakeClient,
				EgressServiceClient:  egressServiceFakeClient,
			}

			vlanID := 1024
			_, err := config.InitConfig(ctx, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			nodeAnnotator := kube.NewNodeAnnotator(&kube.Kube{KClient: kubeFakeClient}, testNode.Name)
			l3Config := node1.gatewayConfig(config.GatewayModeShared, uint(vlanID))
			err = util.SetL3GatewayConfig(nodeAnnotator, l3Config)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = util.UpdateNodeManagementPortMACAddresses(&testNode, nodeAnnotator,
				ovntest.MustParseMAC(node1.NodeMgmtPortMAC), types.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = util.SetNodeHostSubnetAnnotation(nodeAnnotator, ovntest.MustParseIPNets(node1.NodeSubnet))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = util.SetNodeHostCIDRs(nodeAnnotator, sets.New(fmt.Sprintf("%s/24", node1.NodeIP)))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = nodeAnnotator.Run(context.Background())
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			updatedNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.TODO(), testNode.Name, metav1.GetOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			f, err = factory.NewOVNKubeControllerWatchFactory(fakeClient.GetOVNKubeControllerClientset(), "test-node")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = f.Start()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			expectedClusterLBGroup := newLoadBalancerGroup(types.ClusterLBGroupName)
			expectedSwitchLBGroup := newLoadBalancerGroup(types.ClusterSwitchLBGroupName)
			expectedRouterLBGroup := newLoadBalancerGroup(types.ClusterRouterLBGroupName)
			expectedOVNClusterRouter := newOVNClusterRouter()
			ovnClusterRouterLRP := &nbdb.LogicalRouterPort{
				Name:     types.GWRouterToJoinSwitchPrefix + types.OVNClusterRouter,
				Networks: []string{"100.64.0.1/16"},
				UUID:     types.GWRouterToJoinSwitchPrefix + types.OVNClusterRouter + "-UUID",
			}
			expectedOVNClusterRouter.Ports = []string{ovnClusterRouterLRP.UUID}
			expectedNodeSwitch := node1.logicalSwitch([]string{expectedClusterLBGroup.UUID, expectedSwitchLBGroup.UUID})
			expectedClusterRouterPortGroup := newRouterPortGroup()
			expectedClusterPortGroup := newClusterPortGroup()

			dbSetup := libovsdbtest.TestSetup{
				NBData: []libovsdbtest.TestData{
					newClusterJoinSwitch(),
					expectedNodeSwitch,
					ovnClusterRouterLRP,
					expectedOVNClusterRouter,
					expectedClusterRouterPortGroup,
					expectedClusterPortGroup,
					expectedClusterLBGroup,
					expectedSwitchLBGroup,
					expectedRouterLBGroup,
				},
			}
			var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
			libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			expectedDatabaseState := []libovsdbtest.TestData{ovnClusterRouterLRP}
			expectedDatabaseState = addNodeLogicalFlows(expectedDatabaseState, expectedOVNClusterRouter, expectedNodeSwitch, expectedClusterRouterPortGroup, expectedClusterPortGroup, &node1)

			clusterController, err := NewOvnController(
				fakeClient.GetOVNKubeControllerClientset(),
				f,
				stopChan,
				nil,
				networkmanager.Default().Interface(),
				libovsdbOvnNBClient,
				libovsdbOvnSBClient,
				record.NewFakeRecorder(10),
				wg,
				nil,
				NewPortCache(stopChan),
				nil,
				"node1",
			)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			setupCOPP := true
			setupClusterController(clusterController, setupCOPP)

			//assuming all the pods have finished processing
			atomic.StoreUint32(&clusterController.allInitialPodsProcessed, 1)

			c, cancel := context.WithCancel(ctx.Context)
			defer cancel()
			clusterManager, err := cm.NewClusterManager(fakeClient.GetClusterManagerClientset(), f, "identity", nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(clusterManager).NotTo(gomega.BeNil())
			err = clusterManager.Start(c)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			defer clusterManager.Stop()

			// Let the real code run and ensure OVN database sync
			startDefaultNodeController(clusterController)

			gomega.Eventually(func() (map[string]string, error) {
				updatedNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.TODO(), testNode.Name, metav1.GetOptions{})
				if err != nil {
					return nil, err
				}
				return updatedNode.Annotations, nil
			}, 2).Should(gomega.HaveKeyWithValue(hotypes.HybridOverlayDRMAC, nodeHOMAC))

			gomega.Eventually(func() (map[string]string, error) {
				updatedNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.TODO(), testNode.Name, metav1.GetOptions{})
				if err != nil {
					return nil, err
				}
				return updatedNode.Annotations, nil
			}, 2).Should(gomega.HaveKeyWithValue(hotypes.HybridOverlayDRIP, nodeHOIP))

			subnet := ovntest.MustParseIPNet(node1.NodeSubnet)
			err = clusterController.syncNodeGateway(updatedNode)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			var clusterSubnets []*net.IPNet
			for _, clusterSubnet := range config.Default.ClusterSubnets {
				clusterSubnets = append(clusterSubnets, clusterSubnet.CIDR)
			}

			skipSnat := false
			expectedDatabaseState = generateGatewayInitExpectedNB(expectedDatabaseState, expectedOVNClusterRouter,
				expectedNodeSwitch, node1.Name, clusterSubnets, []*net.IPNet{subnet}, l3Config,
				[]*net.IPNet{classBIPAddress(node1.LrpIP)}, []*net.IPNet{classBIPAddress(node1.DrLrpIP)}, skipSnat,
				node1.NodeMgmtPortIP, "1400")

			hybridSubnetStaticRoute1, hybridLogicalRouterStaticRoute, hybridSubnetLRP1, hybridSubnetLRP2, hybridLogicalSwitchPort := setupHybridOverlayOVNObjects(node1, "", hoSubnet, nodeHOIP, nodeHOMAC)

			for _, obj := range expectedDatabaseState {
				if logicalRouter, ok := obj.(*nbdb.LogicalRouter); ok {
					if logicalRouter.Name == "GR_node1" {
						logicalRouter.StaticRoutes = append(logicalRouter.StaticRoutes, hybridLogicalRouterStaticRoute.UUID)
					}
				}
			}

			expectedNodeSwitch.Ports = append(expectedNodeSwitch.Ports, hybridLogicalSwitchPort.UUID)
			expectedOVNClusterRouter.Policies = append(expectedOVNClusterRouter.Policies, hybridSubnetLRP1.UUID, hybridSubnetLRP2.UUID)
			expectedOVNClusterRouter.StaticRoutes = append(expectedOVNClusterRouter.StaticRoutes, hybridSubnetStaticRoute1.UUID)

			// IC handler always creates per-node transit-switch resources for the local zone:
			// rtots-<node> LRP on ovn_cluster_router peered with tstor-<node> LSP on transit_switch.
			rtotsLRP := &nbdb.LogicalRouterPort{
				UUID:     types.RouterToTransitSwitchPrefix + node1.Name + "-UUID",
				Name:     types.RouterToTransitSwitchPrefix + node1.Name,
				MAC:      "0a:58:64:58:00:02",
				Networks: []string{"100.88.0.2/16"},
				Options:  map[string]string{"mcast_flood": "true"},
			}
			tstorLSP := &nbdb.LogicalSwitchPort{
				UUID:        types.TransitSwitchToRouterPrefix + node1.Name + "-UUID",
				Name:        types.TransitSwitchToRouterPrefix + node1.Name,
				Type:        "router",
				Addresses:   []string{"router"},
				ExternalIDs: map[string]string{"node": node1.Name},
				Options: map[string]string{
					libovsdbops.RouterPort:      rtotsLRP.Name,
					libovsdbops.RequestedTnlKey: "2",
				},
			}
			transitSwitch := expectedTransitSwitch()
			transitSwitch.Ports = []string{tstorLSP.UUID}
			expectedOVNClusterRouter.Ports = append(expectedOVNClusterRouter.Ports, rtotsLRP.UUID)

			expectedDatabaseStateWithHybridNode := append([]libovsdbtest.TestData{hybridSubnetStaticRoute1, hybridSubnetLRP2, hybridSubnetLRP1, hybridLogicalSwitchPort, hybridLogicalRouterStaticRoute, rtotsLRP, tstorLSP, transitSwitch}, expectedDatabaseState...)
			expectedStaticMACBinding := &nbdb.StaticMACBinding{
				UUID:               "MAC-binding-HO-UUID",
				IP:                 nodeHOIP,
				LogicalPort:        "rtos-node1",
				MAC:                nodeHOMAC,
				OverrideDynamicMAC: true,
			}
			expectedDatabaseStateWithHybridNode = append(expectedDatabaseStateWithHybridNode, expectedStaticMACBinding)
			gomega.Eventually(libovsdbOvnNBClient).Should(libovsdbtest.HaveData(expectedDatabaseStateWithHybridNode))

			err = fakeClient.KubeClient.CoreV1().Nodes().Delete(context.TODO(), node1.Name, *metav1.NewDeleteOptions(0))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			// the best way to check if a node is deleted is to check some of the explicitly deleted elements
			gomega.Eventually(func() ([]string, error) {
				clusterRouter, err := libovsdbops.GetLogicalRouter(clusterController.nbClient, &nbdb.LogicalRouter{Name: types.OVNClusterRouter})
				if err != nil {
					return nil, err
				}
				return clusterRouter.Policies, nil
			}, 2).Should(gomega.BeEmpty())

			gomega.Eventually(func() error {
				_, err := libovsdbops.GetLogicalSwitchPort(clusterController.nbClient, &nbdb.LogicalSwitchPort{Name: "jtor-GR_node1"})
				if err != nil {
					return err
				}
				return nil

			}, 2).Should(gomega.Equal(libovsdbclient.ErrNotFound))

			gomega.Eventually(func() ([]string, error) {
				ovnJoinSwitch, err := libovsdbops.GetLogicalSwitch(clusterController.nbClient, &nbdb.LogicalSwitch{Name: "join"})
				if err != nil {
					return nil, err
				}
				return ovnJoinSwitch.Ports, err

			}, 2).Should(gomega.BeEmpty())

			//check if the hybrid overlay elements have been cleaned up
			gomega.Eventually(func() ([]*nbdb.LogicalRouterStaticRoute, error) {
				p := func(item *nbdb.LogicalRouterStaticRoute) bool {
					if item.ExternalIDs["name"] == "hybrid-subnet-node1-gr" ||
						strings.Contains(item.ExternalIDs["name"], "hybrid-subnet-node1") {
						return true
					}
					return false
				}
				logicalRouterStaticRoutes, err := libovsdbops.FindLogicalRouterStaticRoutesWithPredicate(clusterController.nbClient, p)
				if err != nil {
					return nil, err
				}
				return logicalRouterStaticRoutes, nil
			}, 2).Should(gomega.BeEmpty())

			gomega.Eventually(func() ([]*nbdb.LogicalRouterPolicy, error) {
				p := func(item *nbdb.LogicalRouterPolicy) bool {
					if strings.Contains(item.ExternalIDs["name"], "hybrid-subnet-node1") ||
						item.ExternalIDs["name"] == "hybrid-subnet-node1-gr" {
						return true
					}
					return false
				}
				logicalRouterPolicies, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(clusterController.nbClient, p)
				if err != nil {
					return nil, err
				}
				return logicalRouterPolicies, nil

			}, 2).Should(gomega.BeEmpty())

			gomega.Eventually(func() error {
				_, err := libovsdbops.GetLogicalSwitchPort(clusterController.nbClient, &nbdb.LogicalSwitchPort{Name: "int-node1"})
				if err != nil {
					return err
				}
				return nil
			}, 2).Should(gomega.Equal(libovsdbclient.ErrNotFound))

			gomega.Eventually(clusterController.nbClient.Get, 2).WithArguments(context.Background(), expectedStaticMACBinding).Should(gomega.Equal(libovsdbclient.ErrNotFound))

			return nil
		}
		err := app.Run([]string{
			app.Name,
			"-cluster-subnets=" + clusterCIDR,
			"-gateway-mode=shared",
			"-enable-hybrid-overlay",
			"-hybrid-overlay-cluster-subnets=" + hybridOverlayClusterCIDR,
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})

	ginkgo.It("handles a Linux node with no annotation but an existing port and lrp", func() {
		app.Action = func(ctx *cli.Context) error {
			const (
				nodeHOMAC string = "0a:58:0a:01:01:03"
				hoSubnet  string = "11.1.0.0/16"
				nodeHOIP  string = "10.1.1.3"
			)
			node1 := tNode{
				Name:                 "node1",
				NodeIP:               "1.2.3.4",
				NodeLRPMAC:           "0a:58:0a:01:01:01",
				LrpIP:                "100.64.0.2",
				DrLrpIP:              "100.64.0.1",
				PhysicalBridgeMAC:    "11:22:33:44:55:66",
				SystemID:             "cb9ec8fa-b409-4ef3-9f42-d9283c47aac6",
				NodeSubnet:           "10.1.1.0/24",
				GWRouter:             types.GWRouterPrefix + "node1",
				GatewayRouterIPMask:  "172.16.16.2/24",
				GatewayRouterIP:      "172.16.16.2",
				GatewayRouterNextHop: "172.16.16.1",
				PhysicalBridgeName:   "br-eth0",
				NodeGWIP:             "10.1.1.1/24",
				NodeMgmtPortIP:       "10.1.1.2",
				NodeMgmtPortMAC:      "0a:58:0a:01:01:02",
				DnatSnatIP:           "169.254.0.1",
			}

			testNode := node1.k8sNode("2")

			kubeFakeClient := fake.NewSimpleClientset(&corev1.NodeList{
				Items: []corev1.Node{testNode},
			})
			egressFirewallFakeClient := &egressfirewallfake.Clientset{}
			egressIPFakeClient := &egressipfake.Clientset{}
			egressQoSFakeClient := &egressqosfake.Clientset{}
			egressServiceFakeClient := &egressservicefake.Clientset{}
			fakeClient := &util.OVNClientset{
				KubeClient:           kubeFakeClient,
				EgressIPClient:       egressIPFakeClient,
				EgressFirewallClient: egressFirewallFakeClient,
				EgressQoSClient:      egressQoSFakeClient,
				EgressServiceClient:  egressServiceFakeClient,
			}

			vlanID := 1024
			_, err := config.InitConfig(ctx, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			nodeAnnotator := kube.NewNodeAnnotator(&kube.Kube{KClient: kubeFakeClient}, testNode.Name)
			l3Config := node1.gatewayConfig(config.GatewayModeShared, uint(vlanID))
			err = util.SetL3GatewayConfig(nodeAnnotator, l3Config)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = util.UpdateNodeManagementPortMACAddresses(&testNode, nodeAnnotator,
				ovntest.MustParseMAC(node1.NodeMgmtPortMAC), types.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			err = util.SetNodeHostSubnetAnnotation(nodeAnnotator, ovntest.MustParseIPNets(node1.NodeSubnet))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = util.SetNodeHostCIDRs(nodeAnnotator, sets.New(fmt.Sprintf("%s/24", node1.NodeIP)))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = nodeAnnotator.Run(context.Background())
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			updatedNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.TODO(), testNode.Name, metav1.GetOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			f, err = factory.NewOVNKubeControllerWatchFactory(fakeClient.GetOVNKubeControllerClientset(), "test-node")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = f.Start()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			expectedClusterLBGroup := newLoadBalancerGroup(types.ClusterLBGroupName)
			expectedSwitchLBGroup := newLoadBalancerGroup(types.ClusterSwitchLBGroupName)
			expectedOVNClusterRouter := newOVNClusterRouter()
			ovnClusterRouterLRP := &nbdb.LogicalRouterPort{
				Name:     types.GWRouterToJoinSwitchPrefix + types.OVNClusterRouter,
				Networks: []string{"100.64.0.1/16"},
				UUID:     types.GWRouterToJoinSwitchPrefix + types.OVNClusterRouter + "-UUID",
			}
			expectedOVNClusterRouter.Ports = []string{ovnClusterRouterLRP.UUID}
			expectedNodeSwitch := node1.logicalSwitch([]string{expectedClusterLBGroup.UUID, expectedSwitchLBGroup.UUID})
			expectedClusterRouterPortGroup := newRouterPortGroup()
			expectedClusterPortGroup := newClusterPortGroup()

			expectedDatabaseState := []libovsdbtest.TestData{ovnClusterRouterLRP}
			expectedDatabaseState = addNodeLogicalFlows(expectedDatabaseState, expectedOVNClusterRouter, expectedNodeSwitch, expectedClusterRouterPortGroup, expectedClusterPortGroup, &node1)

			subnet := ovntest.MustParseIPNet(node1.NodeSubnet)

			var clusterSubnets []*net.IPNet
			for _, clusterSubnet := range config.Default.ClusterSubnets {
				clusterSubnets = append(clusterSubnets, clusterSubnet.CIDR)
			}

			skipSnat := false
			expectedDatabaseState = generateGatewayInitExpectedNB(expectedDatabaseState, expectedOVNClusterRouter,
				expectedNodeSwitch, node1.Name, clusterSubnets, []*net.IPNet{subnet}, l3Config,
				[]*net.IPNet{classBIPAddress(node1.LrpIP)}, []*net.IPNet{classBIPAddress(node1.DrLrpIP)}, skipSnat,
				node1.NodeMgmtPortIP, "1400")

			hybridSubnetStaticRoute1, hybridLogicalRouterStaticRoute, hybridSubnetLRP1, hybridSubnetLRP2, hybridLogicalSwitchPort := setupHybridOverlayOVNObjects(node1, "", hoSubnet, nodeHOIP, nodeHOMAC)

			for _, obj := range expectedDatabaseState {
				if logicalRouter, ok := obj.(*nbdb.LogicalRouter); ok {
					if logicalRouter.Name == "GR_node1" {
						logicalRouter.StaticRoutes = append(logicalRouter.StaticRoutes, hybridLogicalRouterStaticRoute.UUID)
					}
				}
			}

			expectedNodeSwitch.Ports = append(expectedNodeSwitch.Ports, hybridLogicalSwitchPort.UUID)
			expectedOVNClusterRouter.Policies = append(expectedOVNClusterRouter.Policies, hybridSubnetLRP1.UUID, hybridSubnetLRP2.UUID)
			expectedOVNClusterRouter.StaticRoutes = append(expectedOVNClusterRouter.StaticRoutes, hybridSubnetStaticRoute1.UUID)

			// IC handler always creates per-node transit-switch resources for the local zone:
			// rtots-<node> LRP on ovn_cluster_router peered with tstor-<node> LSP on transit_switch.
			rtotsLRP := &nbdb.LogicalRouterPort{
				UUID:     types.RouterToTransitSwitchPrefix + node1.Name + "-UUID",
				Name:     types.RouterToTransitSwitchPrefix + node1.Name,
				MAC:      "0a:58:64:58:00:02",
				Networks: []string{"100.88.0.2/16"},
				Options:  map[string]string{"mcast_flood": "true"},
			}
			tstorLSP := &nbdb.LogicalSwitchPort{
				UUID:        types.TransitSwitchToRouterPrefix + node1.Name + "-UUID",
				Name:        types.TransitSwitchToRouterPrefix + node1.Name,
				Type:        "router",
				Addresses:   []string{"router"},
				ExternalIDs: map[string]string{"node": node1.Name},
				Options: map[string]string{
					libovsdbops.RouterPort:      rtotsLRP.Name,
					libovsdbops.RequestedTnlKey: "2",
				},
			}
			transitSwitch := expectedTransitSwitch()
			transitSwitch.Ports = []string{tstorLSP.UUID}
			expectedOVNClusterRouter.Ports = append(expectedOVNClusterRouter.Ports, rtotsLRP.UUID)

			expectedDatabaseStateWithHybridNode := append([]libovsdbtest.TestData{hybridSubnetStaticRoute1, hybridSubnetLRP2, hybridSubnetLRP1, hybridLogicalSwitchPort, hybridLogicalRouterStaticRoute, rtotsLRP, tstorLSP, transitSwitch}, expectedDatabaseState...)
			expectedStaticMACBinding := &nbdb.StaticMACBinding{
				UUID:               "MAC-binding-HO-UUID",
				IP:                 nodeHOIP,
				LogicalPort:        "rtos-node1",
				MAC:                nodeHOMAC,
				OverrideDynamicMAC: true,
			}
			expectedDatabaseStateWithHybridNode = append(expectedDatabaseStateWithHybridNode, expectedStaticMACBinding)

			dbSetup := libovsdbtest.TestSetup{
				NBData: expectedDatabaseStateWithHybridNode,
			}
			var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
			libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			clusterController, err := NewOvnController(
				fakeClient.GetOVNKubeControllerClientset(),
				f,
				stopChan,
				nil,
				networkmanager.Default().Interface(),
				libovsdbOvnNBClient,
				libovsdbOvnSBClient,
				record.NewFakeRecorder(10),
				wg,
				nil,
				NewPortCache(stopChan),
				nil,
				"node1",
			)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			setupCOPP := true
			setupClusterController(clusterController, setupCOPP)

			err = clusterController.syncNodeGateway(updatedNode)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			//assuming all the pods have finished processing
			atomic.StoreUint32(&clusterController.allInitialPodsProcessed, 1)
			// Let the real code run and ensure OVN database sync

			c, cancel := context.WithCancel(ctx.Context)
			defer cancel()
			clusterManager, err := cm.NewClusterManager(fakeClient.GetClusterManagerClientset(), f, "identity", nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(clusterManager).NotTo(gomega.BeNil())
			err = clusterManager.Start(c)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			defer clusterManager.Stop()

			startDefaultNodeController(clusterController)

			gomega.Eventually(func() (map[string]string, error) {
				updatedNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.TODO(), testNode.Name, metav1.GetOptions{})
				if err != nil {
					return nil, err
				}
				return updatedNode.Annotations, nil
			}, 2).Should(gomega.HaveKeyWithValue(hotypes.HybridOverlayDRMAC, nodeHOMAC))

			gomega.Consistently(libovsdbOvnNBClient, 2).Should(libovsdbtest.HaveData(expectedDatabaseStateWithHybridNode))

			return nil
		}
		err := app.Run([]string{
			app.Name,
			"-cluster-subnets=" + clusterCIDR,
			"-gateway-mode=shared",
			"-enable-hybrid-overlay",
			"-hybrid-overlay-cluster-subnets=" + hybridOverlayClusterCIDR,
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})

	ginkgo.It("cluster handles a linux node when hybridOverlayClusterCIDR in unset but the HO annotations are available on windows nodes", func() {
		app.Action = func(ctx *cli.Context) error {
			const (
				//linNodeName   string = "node-linux"
				winNodeName string = "node-windows"
				//linNodeSubnet string = "10.1.2.0/24"
				winNodeSubnet string = "10.1.3.0/24"
				//linNodeHOIP   string = "10.1.2.3"
				//linNodeHOMAC  string = "0a:58:0a:01:02:03"
				nodeHOMAC string = "0a:58:0a:01:01:03"
				hoSubnet  string = "11.1.0.0/16"
				nodeHOIP  string = "10.1.1.3"
			)
			node1 := tNode{
				Name:                 "node1",
				NodeIP:               "1.2.3.4",
				NodeLRPMAC:           "0a:58:0a:01:01:01",
				LrpIP:                "100.64.0.2",
				DrLrpIP:              "100.64.0.1",
				PhysicalBridgeMAC:    "11:22:33:44:55:66",
				SystemID:             "cb9ec8fa-b409-4ef3-9f42-d9283c47aac6",
				NodeSubnet:           "10.1.1.0/24",
				GWRouter:             types.GWRouterPrefix + "node1",
				GatewayRouterIPMask:  "172.16.16.2/24",
				GatewayRouterIP:      "172.16.16.2",
				GatewayRouterNextHop: "172.16.16.1",
				PhysicalBridgeName:   "br-eth0",
				NodeGWIP:             "10.1.1.1/24",
				NodeMgmtPortIP:       "10.1.1.2",
				NodeMgmtPortMAC:      "0a:58:0a:01:01:02",
				DnatSnatIP:           "169.254.0.1",
			}
			testNode := node1.k8sNode("2")

			kubeFakeClient := fake.NewSimpleClientset(&corev1.NodeList{
				Items: []corev1.Node{

					{
						ObjectMeta: metav1.ObjectMeta{
							Name:   winNodeName,
							Labels: map[string]string{corev1.LabelOSStable: "windows"},
							Annotations: map[string]string{
								hotypes.HybridOverlayNodeSubnet: winNodeSubnet,
							},
						},
					},
					testNode,
				},
			})
			egressFirewallFakeClient := &egressfirewallfake.Clientset{}
			egressIPFakeClient := &egressipfake.Clientset{}
			egressQoSFakeClient := &egressqosfake.Clientset{}
			egressServiceFakeClient := &egressservicefake.Clientset{}
			fakeClient := &util.OVNClientset{
				KubeClient:           kubeFakeClient,
				EgressIPClient:       egressIPFakeClient,
				EgressFirewallClient: egressFirewallFakeClient,
				EgressQoSClient:      egressQoSFakeClient,
				EgressServiceClient:  egressServiceFakeClient,
			}

			vlanID := 1024
			_, err := config.InitConfig(ctx, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			nodeAnnotator := kube.NewNodeAnnotator(&kube.Kube{KClient: kubeFakeClient}, testNode.Name)
			l3Config := node1.gatewayConfig(config.GatewayModeShared, uint(vlanID))
			err = util.SetL3GatewayConfig(nodeAnnotator, l3Config)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = util.UpdateNodeManagementPortMACAddresses(&testNode, nodeAnnotator,
				ovntest.MustParseMAC(node1.NodeMgmtPortMAC), types.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = util.SetNodeHostSubnetAnnotation(nodeAnnotator, ovntest.MustParseIPNets(node1.NodeSubnet))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = util.SetNodeHostCIDRs(nodeAnnotator, sets.New(fmt.Sprintf("%s/24", node1.NodeIP)))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = nodeAnnotator.Run(context.Background())
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			updatedNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.TODO(), testNode.Name, metav1.GetOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			f, err = factory.NewOVNKubeControllerWatchFactory(fakeClient.GetOVNKubeControllerClientset(), "test-node")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = f.Start()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			expectedClusterLBGroup := newLoadBalancerGroup(types.ClusterLBGroupName)
			expectedSwitchLBGroup := newLoadBalancerGroup(types.ClusterSwitchLBGroupName)
			expectedRouterLBGroup := newLoadBalancerGroup(types.ClusterRouterLBGroupName)
			expectedOVNClusterRouter := newOVNClusterRouter()
			ovnClusterRouterLRP := &nbdb.LogicalRouterPort{
				Name:     types.GWRouterToJoinSwitchPrefix + types.OVNClusterRouter,
				Networks: []string{"100.64.0.1/16"},
				UUID:     types.GWRouterToJoinSwitchPrefix + types.OVNClusterRouter + "-UUID",
			}
			expectedOVNClusterRouter.Ports = []string{ovnClusterRouterLRP.UUID}
			expectedNodeSwitch := node1.logicalSwitch([]string{expectedClusterLBGroup.UUID, expectedSwitchLBGroup.UUID})
			expectedClusterRouterPortGroup := newRouterPortGroup()
			expectedClusterPortGroup := newClusterPortGroup()

			dbSetup := libovsdbtest.TestSetup{
				NBData: []libovsdbtest.TestData{
					newClusterJoinSwitch(),
					expectedNodeSwitch,
					ovnClusterRouterLRP,
					expectedOVNClusterRouter,
					expectedClusterRouterPortGroup,
					expectedClusterPortGroup,
					expectedClusterLBGroup,
					expectedSwitchLBGroup,
					expectedRouterLBGroup,
				},
			}
			var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
			libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			expectedDatabaseState := []libovsdbtest.TestData{ovnClusterRouterLRP}
			expectedDatabaseState = addNodeLogicalFlows(expectedDatabaseState, expectedOVNClusterRouter, expectedNodeSwitch, expectedClusterRouterPortGroup, expectedClusterPortGroup, &node1)

			clusterController, err := NewOvnController(
				fakeClient.GetOVNKubeControllerClientset(),
				f,
				stopChan,
				nil,
				networkmanager.Default().Interface(),
				libovsdbOvnNBClient,
				libovsdbOvnSBClient,
				record.NewFakeRecorder(10),
				wg,
				nil,
				NewPortCache(stopChan),
				nil,
				"node1",
			)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			setupCOPP := true
			setupClusterController(clusterController, setupCOPP)

			//assuming all the pods have finished processing
			atomic.StoreUint32(&clusterController.allInitialPodsProcessed, 1)
			// Let the real code run and ensure OVN database sync

			c, cancel := context.WithCancel(ctx.Context)
			defer cancel()
			clusterManager, err := cm.NewClusterManager(fakeClient.GetClusterManagerClientset(), f, "identity", nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(clusterManager).NotTo(gomega.BeNil())
			err = clusterManager.Start(c)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			defer clusterManager.Stop()

			startDefaultNodeController(clusterController)

			gomega.Eventually(func() (map[string]string, error) {
				updatedNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.TODO(), testNode.Name, metav1.GetOptions{})
				if err != nil {
					return nil, err
				}
				return updatedNode.Annotations, nil
			}, 2).Should(gomega.HaveKeyWithValue(hotypes.HybridOverlayDRMAC, nodeHOMAC))

			subnet := ovntest.MustParseIPNet(node1.NodeSubnet)
			err = clusterController.syncNodeGateway(updatedNode)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			var clusterSubnets []*net.IPNet
			for _, clusterSubnet := range config.Default.ClusterSubnets {
				clusterSubnets = append(clusterSubnets, clusterSubnet.CIDR)
			}

			skipSnat := false
			expectedDatabaseState = generateGatewayInitExpectedNB(expectedDatabaseState, expectedOVNClusterRouter,
				expectedNodeSwitch, node1.Name, clusterSubnets, []*net.IPNet{subnet}, l3Config,
				[]*net.IPNet{classBIPAddress(node1.LrpIP)}, []*net.IPNet{classBIPAddress(node1.DrLrpIP)}, skipSnat,
				node1.NodeMgmtPortIP, "1400")

			hybridSubnetStaticRoute1, hybridLogicalRouterStaticRoute, hybridSubnetLRP1, hybridSubnetLRP2, hybridLogicalSwitchPort := setupHybridOverlayOVNObjects(node1, winNodeName, winNodeSubnet, nodeHOIP, nodeHOMAC)

			for _, obj := range expectedDatabaseState {
				if logicalRouter, ok := obj.(*nbdb.LogicalRouter); ok {
					if logicalRouter.Name == "GR_node1" {
						logicalRouter.StaticRoutes = append(logicalRouter.StaticRoutes, hybridLogicalRouterStaticRoute.UUID)
					}
				}
			}

			expectedNodeSwitch.Ports = append(expectedNodeSwitch.Ports, hybridLogicalSwitchPort.UUID)
			expectedOVNClusterRouter.Policies = append(expectedOVNClusterRouter.Policies, hybridSubnetLRP1.UUID, hybridSubnetLRP2.UUID)
			expectedOVNClusterRouter.StaticRoutes = append(expectedOVNClusterRouter.StaticRoutes, hybridSubnetStaticRoute1.UUID)

			// IC handler always creates per-node transit-switch resources for the local zone:
			// rtots-<node> LRP on ovn_cluster_router peered with tstor-<node> LSP on transit_switch.
			rtotsLRP := &nbdb.LogicalRouterPort{
				UUID:     types.RouterToTransitSwitchPrefix + node1.Name + "-UUID",
				Name:     types.RouterToTransitSwitchPrefix + node1.Name,
				MAC:      "0a:58:64:58:00:02",
				Networks: []string{"100.88.0.2/16"},
				Options:  map[string]string{"mcast_flood": "true"},
			}
			tstorLSP := &nbdb.LogicalSwitchPort{
				UUID:        types.TransitSwitchToRouterPrefix + node1.Name + "-UUID",
				Name:        types.TransitSwitchToRouterPrefix + node1.Name,
				Type:        "router",
				Addresses:   []string{"router"},
				ExternalIDs: map[string]string{"node": node1.Name},
				Options: map[string]string{
					libovsdbops.RouterPort:      rtotsLRP.Name,
					libovsdbops.RequestedTnlKey: "2",
				},
			}
			transitSwitch := expectedTransitSwitch()
			transitSwitch.Ports = []string{tstorLSP.UUID}
			expectedOVNClusterRouter.Ports = append(expectedOVNClusterRouter.Ports, rtotsLRP.UUID)

			expectedDatabaseStateWithHybridNode := append([]libovsdbtest.TestData{hybridSubnetStaticRoute1, hybridSubnetLRP2, hybridSubnetLRP1, hybridLogicalSwitchPort, hybridLogicalRouterStaticRoute, rtotsLRP, tstorLSP, transitSwitch}, expectedDatabaseState...)
			expectedStaticMACBinding := &nbdb.StaticMACBinding{
				UUID:               "MAC-binding-HO-UUID",
				IP:                 nodeHOIP,
				LogicalPort:        "rtos-node1",
				MAC:                nodeHOMAC,
				OverrideDynamicMAC: true,
			}
			expectedDatabaseStateWithHybridNode = append(expectedDatabaseStateWithHybridNode, expectedStaticMACBinding)
			gomega.Eventually(libovsdbOvnNBClient).Should(libovsdbtest.HaveData(expectedDatabaseStateWithHybridNode))

			err = fakeClient.KubeClient.CoreV1().Nodes().Delete(context.TODO(), node1.Name, *metav1.NewDeleteOptions(0))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			// the best way to check if a node is deleted is to check some of the explicitly deleted elements
			gomega.Eventually(func() ([]string, error) {
				clusterRouter, err := libovsdbops.GetLogicalRouter(clusterController.nbClient, &nbdb.LogicalRouter{Name: types.OVNClusterRouter})
				if err != nil {
					return nil, err
				}
				return clusterRouter.Policies, nil
			}, 20).Should(gomega.BeEmpty())

			gomega.Eventually(func() error {
				_, err := libovsdbops.GetLogicalSwitchPort(clusterController.nbClient, &nbdb.LogicalSwitchPort{Name: "jtor-GR_node1"})
				if err != nil {
					return err
				}
				return nil

			}, 2).Should(gomega.Equal(libovsdbclient.ErrNotFound))

			gomega.Eventually(func() ([]string, error) {
				ovnJoinSwitch, err := libovsdbops.GetLogicalSwitch(clusterController.nbClient, &nbdb.LogicalSwitch{Name: "join"})
				if err != nil {
					return nil, err
				}
				return ovnJoinSwitch.Ports, err

			}, 2).Should(gomega.BeEmpty())

			//check if the hybrid overlay elements have been cleaned up
			gomega.Eventually(func() ([]*nbdb.LogicalRouterStaticRoute, error) {
				p := func(item *nbdb.LogicalRouterStaticRoute) bool {
					if item.ExternalIDs["name"] == "hybrid-subnet-node1-gr" ||
						strings.Contains(item.ExternalIDs["name"], "hybrid-subnet-node1") {
						return true
					}
					return false
				}
				logicalRouterStaticRoutes, err := libovsdbops.FindLogicalRouterStaticRoutesWithPredicate(clusterController.nbClient, p)
				if err != nil {
					return nil, err
				}
				return logicalRouterStaticRoutes, nil
			}, 2).Should(gomega.BeEmpty())

			gomega.Eventually(func() ([]*nbdb.LogicalRouterPolicy, error) {
				p := func(item *nbdb.LogicalRouterPolicy) bool {
					if strings.Contains(item.ExternalIDs["name"], "hybrid-subnet-node1") ||
						item.ExternalIDs["name"] == "hybrid-subnet-node1-gr" {
						return true
					}
					return false
				}
				logicalRouterPolicies, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(clusterController.nbClient, p)
				if err != nil {
					return nil, err
				}
				return logicalRouterPolicies, nil

			}, 2).Should(gomega.BeEmpty())

			gomega.Eventually(func() error {
				_, err := libovsdbops.GetLogicalSwitchPort(clusterController.nbClient, &nbdb.LogicalSwitchPort{Name: "int-node1"})
				if err != nil {
					return err
				}
				return nil
			}, 2).Should(gomega.Equal(libovsdbclient.ErrNotFound))

			return nil
		}
		err := app.Run([]string{
			app.Name,
			"--no-hostsubnet-nodes=kubernetes.io/os=windows",
			"-cluster-subnets=" + clusterCIDR,
			"-gateway-mode=shared",
			"-enable-hybrid-overlay",
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

	})

	ginkgo.It("handles a OVN node is switched to a HO node", func() {
		app.Action = func(ctx *cli.Context) error {
			const (
				hoNodeName   string = "node2"
				hoNodeSubnet string = "10.1.3.0/24"
				hoNodeDRMAC  string = "00:7f:0e:7f:ed:b5"
				nodeHOMAC    string = "0a:58:0a:01:01:03"
				nodeHOIP     string = "10.1.1.3"
			)
			node1 := tNode{
				Name:                 "node1",
				NodeIP:               "1.2.3.4",
				NodeLRPMAC:           "0a:58:0a:01:01:01",
				LrpIP:                "100.64.0.2",
				DrLrpIP:              "100.64.0.1",
				PhysicalBridgeMAC:    "11:22:33:44:55:66",
				SystemID:             "cb9ec8fa-b409-4ef3-9f42-d9283c47aac6",
				NodeSubnet:           "10.1.1.0/24",
				GWRouter:             types.GWRouterPrefix + "node1",
				GatewayRouterIPMask:  "172.16.16.2/24",
				GatewayRouterIP:      "172.16.16.2",
				GatewayRouterNextHop: "172.16.16.1",
				PhysicalBridgeName:   "br-eth0",
				NodeGWIP:             "10.1.1.1/24",
				NodeMgmtPortIP:       "10.1.1.2",
				NodeMgmtPortMAC:      "0a:58:0a:01:01:02",
				DnatSnatIP:           "169.254.0.1",
			}

			node2 := tNode{
				Name:                 hoNodeName,
				NodeIP:               "1.2.3.5",
				NodeLRPMAC:           "0a:58:0a:01:02:01",
				LrpIP:                "100.64.0.3",
				DrLrpIP:              "100.64.0.1",
				PhysicalBridgeMAC:    "00:7f:0e:7f:ed:b5",
				SystemID:             "cb9ec8fa-b409-4ef3-9f42-d9283c47abc6",
				NodeSubnet:           hoNodeSubnet,
				GWRouter:             types.GWRouterPrefix + "node2",
				GatewayRouterIPMask:  "172.16.16.2/24",
				GatewayRouterIP:      "172.16.16.2",
				GatewayRouterNextHop: "172.16.16.1",
				PhysicalBridgeName:   "br-eth0",
				NodeGWIP:             "10.1.3.1/24",
				NodeMgmtPortIP:       "10.1.3.2",
				NodeMgmtPortMAC:      "0a:58:0a:01:02:02",
				DnatSnatIP:           "169.254.0.1",
			}
			testNode1 := node1.k8sNode("2")
			testNode2 := node2.k8sNode("3")
			testNode2.Annotations["k8s.ovn.org/node-subnets"] = "{\"default\":[\"10.1.3.0/24\"]}"

			kubeFakeClient := fake.NewSimpleClientset(&corev1.NodeList{
				Items: []corev1.Node{
					testNode1,
					testNode2,
				},
			})
			egressFirewallFakeClient := &egressfirewallfake.Clientset{}
			egressIPFakeClient := &egressipfake.Clientset{}
			egressQoSFakeClient := &egressqosfake.Clientset{}
			egressServiceFakeClient := &egressservicefake.Clientset{}
			fakeClient := &util.OVNClientset{
				KubeClient:           kubeFakeClient,
				EgressIPClient:       egressIPFakeClient,
				EgressFirewallClient: egressFirewallFakeClient,
				EgressQoSClient:      egressQoSFakeClient,
				EgressServiceClient:  egressServiceFakeClient,
			}

			vlanID := 1024
			_, err := config.InitConfig(ctx, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			nodeAnnotator := kube.NewNodeAnnotator(&kube.Kube{KClient: kubeFakeClient}, testNode1.Name)
			l3Config := node1.gatewayConfig(config.GatewayModeShared, uint(vlanID))
			err = util.SetL3GatewayConfig(nodeAnnotator, l3Config)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = util.UpdateNodeManagementPortMACAddresses(&testNode1, nodeAnnotator,
				ovntest.MustParseMAC(node1.NodeMgmtPortMAC), types.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = util.SetNodeHostSubnetAnnotation(nodeAnnotator, ovntest.MustParseIPNets(node1.NodeSubnet))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = util.SetNodeHostCIDRs(nodeAnnotator, sets.New(fmt.Sprintf("%s/24", node1.NodeIP)))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = nodeAnnotator.Run(context.Background())
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			updatedNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.TODO(), testNode1.Name, metav1.GetOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			f, err = factory.NewOVNKubeControllerWatchFactory(fakeClient.GetOVNKubeControllerClientset(), "test-node")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = f.Start()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			expectedClusterLBGroup := newLoadBalancerGroup(types.ClusterLBGroupName)
			expectedSwitchLBGroup := newLoadBalancerGroup(types.ClusterSwitchLBGroupName)
			expectedRouterLBGroup := newLoadBalancerGroup(types.ClusterRouterLBGroupName)
			expectedOVNClusterRouter := newOVNClusterRouter()
			ovnClusterRouterLRP := &nbdb.LogicalRouterPort{
				Name:     types.GWRouterToJoinSwitchPrefix + types.OVNClusterRouter,
				Networks: []string{"100.64.0.1/16"},
				UUID:     types.GWRouterToJoinSwitchPrefix + types.OVNClusterRouter + "-UUID",
			}
			expectedOVNClusterRouter.Ports = []string{ovnClusterRouterLRP.UUID}
			expectedNodeSwitch := node1.logicalSwitch([]string{expectedClusterLBGroup.UUID, expectedSwitchLBGroup.UUID})
			expectedClusterRouterPortGroup := newRouterPortGroup()
			expectedClusterPortGroup := newClusterPortGroup()

			dbSetup := libovsdbtest.TestSetup{
				NBData: []libovsdbtest.TestData{
					newClusterJoinSwitch(),
					expectedNodeSwitch,
					ovnClusterRouterLRP,
					expectedOVNClusterRouter,
					expectedClusterRouterPortGroup,
					expectedClusterPortGroup,
					expectedClusterLBGroup,
					expectedSwitchLBGroup,
					expectedRouterLBGroup,
				},
			}
			var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
			libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			clusterController, err := NewOvnController(
				fakeClient.GetOVNKubeControllerClientset(),
				f,
				stopChan,
				nil,
				networkmanager.Default().Interface(),
				libovsdbOvnNBClient,
				libovsdbOvnSBClient,
				record.NewFakeRecorder(10),
				wg,
				nil,
				NewPortCache(stopChan),
				nil,
				"node1",
			)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			setupCOPP := true
			setupClusterController(clusterController, setupCOPP)

			//assuming all the pods have finished processing
			atomic.StoreUint32(&clusterController.allInitialPodsProcessed, 1)
			// Let the real code run and ensure OVN database sync

			c, cancel := context.WithCancel(ctx.Context)
			defer cancel()
			clusterManager, err := cm.NewClusterManager(fakeClient.GetClusterManagerClientset(), f, "identity", nil)
			gomega.Expect(clusterManager).NotTo(gomega.BeNil())
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = clusterManager.Start(c)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			defer clusterManager.Stop()

			startDefaultNodeController(clusterController)

			// switch the node to a HO node
			testNode2.Labels = map[string]string{corev1.LabelOSStable: "windows"}
			testNode2.Annotations[hotypes.HybridOverlayNodeSubnet] = hoNodeSubnet
			testNode2.Annotations[hotypes.HybridOverlayDRMAC] = hoNodeDRMAC
			_, err = fakeClient.KubeClient.CoreV1().Nodes().Update(context.TODO(), &testNode2, metav1.UpdateOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			gomega.Eventually(func() (map[string]string, error) {
				updatedNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.TODO(), testNode1.Name, metav1.GetOptions{})
				if err != nil {
					return nil, err
				}
				return updatedNode.Annotations, nil
			}, 2).Should(gomega.HaveKeyWithValue(hotypes.HybridOverlayDRMAC, nodeHOMAC))

			//ensure hybrid overlay elements have been added
			err = clusterController.syncNodeGateway(updatedNode)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			gomega.Eventually(func() ([]*nbdb.LogicalRouterStaticRoute, error) {
				p := func(item *nbdb.LogicalRouterStaticRoute) bool {
					return item.ExternalIDs["name"] == "hybrid-subnet-node1-gr" &&
						item.Nexthop == "100.64.0.1" &&
						item.IPPrefix == hoNodeSubnet
				}
				logicalRouterStaticRoutes, err := libovsdbops.FindLogicalRouterStaticRoutesWithPredicate(clusterController.nbClient, p)
				if err != nil {
					return nil, err
				}
				return logicalRouterStaticRoutes, nil
			}, 2).Should(gomega.HaveLen(1))

			gomega.Eventually(func() ([]*nbdb.LogicalRouterStaticRoute, error) {
				p := func(item *nbdb.LogicalRouterStaticRoute) bool {
					return strings.Contains(item.ExternalIDs["name"], "hybrid-subnet-node1") &&
						item.Nexthop == nodeHOIP &&
						item.IPPrefix == hoNodeSubnet
				}
				logicalRouterStaticRoutes, err := libovsdbops.FindLogicalRouterStaticRoutesWithPredicate(clusterController.nbClient, p)
				if err != nil {
					return nil, err
				}
				return logicalRouterStaticRoutes, nil
			}, 2).Should(gomega.HaveLen(1))

			gomega.Eventually(func() ([]*nbdb.LogicalRouterPolicy, error) {
				p := func(item *nbdb.LogicalRouterPolicy) bool {
					return item.ExternalIDs["name"] == "hybrid-subnet-node1-gr" &&
						item.Match == fmt.Sprintf("ip4.src == 100.64.0.2 && ip4.dst == %s", hoNodeSubnet) &&
						item.Action == "reroute" &&
						item.Nexthops[0] == nodeHOIP
				}
				logicalRouterPolicies, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(clusterController.nbClient, p)
				if err != nil {
					return nil, err
				}
				return logicalRouterPolicies, nil
			}, 2).Should(gomega.HaveLen(1))

			ginkgo.By("replacing the routes and policies when the hybrid subnet changes")
			const newSubnet = "10.1.4.0/24"
			hybridNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.Background(), hoNodeName, metav1.GetOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "get the hybrid node before changing its subnet")
			hybridNode.Annotations[hotypes.HybridOverlayNodeSubnet] = newSubnet
			_, err = fakeClient.KubeClient.CoreV1().Nodes().Update(context.Background(), hybridNode, metav1.UpdateOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "publish the new hybrid subnet")
			expectHybridRoutesAndPolicies(clusterController.nbClient, hoNodeName, newSubnet, nodeHOIP)
			return nil
		}
		err := app.Run([]string{
			app.Name,
			"--no-hostsubnet-nodes=kubernetes.io/os=windows",
			"-cluster-subnets=" + clusterCIDR,
			"-gateway-mode=shared",
			"-enable-hybrid-overlay",
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})

	ginkgo.It("handles a HO node is switched to a OVN node", func() {
		app.Action = func(ctx *cli.Context) error {
			const (
				hoNodeName   string = "node-windows"
				hoNodeSubnet string = "10.1.3.0/24"
				hoNodeDRMAC  string = "00:7f:0e:7f:ed:b5"
				nodeHOMAC    string = "0a:58:0a:01:01:03"
				hoSubnet     string = "11.1.0.0/16"
				nodeHOIP     string = "10.1.1.3"
			)
			node1 := tNode{
				Name:                 "node1",
				NodeIP:               "1.2.3.4",
				NodeLRPMAC:           "0a:58:0a:01:01:01",
				LrpIP:                "100.64.0.2",
				DrLrpIP:              "100.64.0.1",
				PhysicalBridgeMAC:    "11:22:33:44:55:66",
				SystemID:             "cb9ec8fa-b409-4ef3-9f42-d9283c47aac6",
				NodeSubnet:           "10.1.1.0/24",
				GWRouter:             types.GWRouterPrefix + "node1",
				GatewayRouterIPMask:  "172.16.16.2/24",
				GatewayRouterIP:      "172.16.16.2",
				GatewayRouterNextHop: "172.16.16.1",
				PhysicalBridgeName:   "br-eth0",
				NodeGWIP:             "10.1.1.1/24",
				NodeMgmtPortIP:       "10.1.1.2",
				NodeMgmtPortMAC:      "0a:58:0a:01:01:02",
				DnatSnatIP:           "169.254.0.1",
			}
			testNode := node1.k8sNode("2")
			kubeFakeClient := fake.NewSimpleClientset(&corev1.NodeList{
				Items: []corev1.Node{
					newTestHONode(hoNodeName, hoNodeSubnet, hoNodeDRMAC),
					testNode,
				},
			})
			egressFirewallFakeClient := &egressfirewallfake.Clientset{}
			egressIPFakeClient := &egressipfake.Clientset{}
			egressQoSFakeClient := &egressqosfake.Clientset{}
			egressServiceFakeClient := &egressservicefake.Clientset{}
			fakeClient := &util.OVNClientset{
				KubeClient:           kubeFakeClient,
				EgressIPClient:       egressIPFakeClient,
				EgressFirewallClient: egressFirewallFakeClient,
				EgressQoSClient:      egressQoSFakeClient,
				EgressServiceClient:  egressServiceFakeClient,
			}

			vlanID := 1024
			_, err := config.InitConfig(ctx, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			nodeAnnotator := kube.NewNodeAnnotator(&kube.Kube{KClient: kubeFakeClient}, testNode.Name)
			l3Config := node1.gatewayConfig(config.GatewayModeShared, uint(vlanID))
			err = util.SetL3GatewayConfig(nodeAnnotator, l3Config)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = util.UpdateNodeManagementPortMACAddresses(&testNode, nodeAnnotator,
				ovntest.MustParseMAC(node1.NodeMgmtPortMAC), types.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = util.SetNodeHostSubnetAnnotation(nodeAnnotator, ovntest.MustParseIPNets(node1.NodeSubnet))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = util.SetNodeHostCIDRs(nodeAnnotator, sets.New(fmt.Sprintf("%s/24", node1.NodeIP)))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = nodeAnnotator.Run(context.Background())
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			updatedNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.TODO(), testNode.Name, metav1.GetOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			f, err = factory.NewOVNKubeControllerWatchFactory(fakeClient.GetOVNKubeControllerClientset(), "test-node")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = f.Start()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			expectedClusterLBGroup := newLoadBalancerGroup(types.ClusterLBGroupName)
			expectedSwitchLBGroup := newLoadBalancerGroup(types.ClusterSwitchLBGroupName)
			expectedRouterLBGroup := newLoadBalancerGroup(types.ClusterRouterLBGroupName)
			expectedOVNClusterRouter := newOVNClusterRouter()
			ovnClusterRouterLRP := &nbdb.LogicalRouterPort{
				Name:     types.GWRouterToJoinSwitchPrefix + types.OVNClusterRouter,
				Networks: []string{"100.64.0.1/16"},
				UUID:     types.GWRouterToJoinSwitchPrefix + types.OVNClusterRouter + "-UUID",
			}
			expectedOVNClusterRouter.Ports = []string{ovnClusterRouterLRP.UUID}
			expectedNodeSwitch := node1.logicalSwitch([]string{expectedClusterLBGroup.UUID, expectedSwitchLBGroup.UUID})
			expectedClusterRouterPortGroup := newRouterPortGroup()
			expectedClusterPortGroup := newClusterPortGroup()

			dbSetup := libovsdbtest.TestSetup{
				NBData: []libovsdbtest.TestData{
					newClusterJoinSwitch(),
					expectedNodeSwitch,
					ovnClusterRouterLRP,
					expectedOVNClusterRouter,
					expectedClusterRouterPortGroup,
					expectedClusterPortGroup,
					expectedClusterLBGroup,
					expectedSwitchLBGroup,
					expectedRouterLBGroup,
				},
			}
			var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
			libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			clusterController, err := NewOvnController(
				fakeClient.GetOVNKubeControllerClientset(),
				f,
				stopChan,
				nil,
				networkmanager.Default().Interface(),
				libovsdbOvnNBClient,
				libovsdbOvnSBClient,
				record.NewFakeRecorder(10),
				wg,
				nil,
				NewPortCache(stopChan),
				nil,
				"node1",
			)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			setupCOPP := true
			setupClusterController(clusterController, setupCOPP)

			//assuming all the pods have finished processing
			atomic.StoreUint32(&clusterController.allInitialPodsProcessed, 1)
			// Let the real code run and ensure OVN database sync

			c, cancel := context.WithCancel(ctx.Context)
			defer cancel()
			clusterManager, err := cm.NewClusterManager(fakeClient.GetClusterManagerClientset(), f, "identity", nil)
			gomega.Expect(clusterManager).NotTo(gomega.BeNil())
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = clusterManager.Start(c)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			defer clusterManager.Stop()

			startDefaultNodeController(clusterController)

			gomega.Eventually(func() (map[string]string, error) {
				updatedNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.TODO(), testNode.Name, metav1.GetOptions{})
				if err != nil {
					return nil, err
				}
				return updatedNode.Annotations, nil
			}, 2).Should(gomega.HaveKeyWithValue(hotypes.HybridOverlayDRMAC, nodeHOMAC))

			err = clusterController.syncNodeGateway(updatedNode)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			// switch the node to a ovn node
			ginkgo.By("Removing the windows node label and switching to OVN node")
			patch := []map[string]string{
				{"op": "remove", "path": "/metadata/labels"},
			}
			patchData, err := json.Marshal(&patch)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			// trigger update event
			_, err = fakeClient.KubeClient.CoreV1().Nodes().Patch(context.TODO(), hoNodeName,
				kapitypes.JSONPatchType, patchData, metav1.PatchOptions{})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			//check if the hybrid overlay elements have been cleaned up
			gomega.Eventually(func() ([]*nbdb.LogicalRouterStaticRoute, error) {
				p := func(item *nbdb.LogicalRouterStaticRoute) bool {
					if item.ExternalIDs["name"] == "hybrid-subnet-node1-gr" ||
						item.ExternalIDs["name"] == "hybrid-subnet-node1:node-windows" {
						return true
					}
					return false
				}
				logicalRouterStaticRoutes, err := libovsdbops.FindLogicalRouterStaticRoutesWithPredicate(clusterController.nbClient, p)
				if err != nil {
					return nil, err
				}
				return logicalRouterStaticRoutes, nil
			}, 2).Should(gomega.BeEmpty())

			gomega.Eventually(func() ([]*nbdb.LogicalRouterPolicy, error) {
				p := func(item *nbdb.LogicalRouterPolicy) bool {
					return strings.Contains(item.ExternalIDs["name"], "hybrid-subnet-node1")
				}
				logicalRouterPolicies, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(clusterController.nbClient, p)
				if err != nil {
					return nil, err
				}
				return logicalRouterPolicies, nil

			}, 2).Should(gomega.BeEmpty())

			return nil
		}
		err := app.Run([]string{
			app.Name,
			"--no-hostsubnet-nodes=kubernetes.io/os=windows",
			"-cluster-subnets=" + clusterCIDR,
			"-gateway-mode=shared",
			"-enable-hybrid-overlay",
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})

	ginkgo.It("cleans up a Linux node that has hybridOverlay annotations and database objects when hybrid overlay is disabled", func() {
		app.Action = func(ctx *cli.Context) error {
			const (
				nodeHOMAC string = "0a:58:0a:01:01:03"
				hoSubnet  string = "11.1.0.0/16"
				nodeHOIP  string = "10.1.1.3"
			)
			node1 := tNode{
				Name:                 "node1",
				NodeIP:               "1.2.3.4",
				NodeLRPMAC:           "0a:58:0a:01:01:01",
				LrpIP:                "100.64.0.2",
				DrLrpIP:              "100.64.0.1",
				PhysicalBridgeMAC:    "11:22:33:44:55:66",
				SystemID:             "cb9ec8fa-b409-4ef3-9f42-d9283c47aac6",
				NodeSubnet:           "10.1.1.0/24",
				GWRouter:             types.GWRouterPrefix + "node1",
				GatewayRouterIPMask:  "172.16.16.2/24",
				GatewayRouterIP:      "172.16.16.2",
				GatewayRouterNextHop: "172.16.16.1",
				PhysicalBridgeName:   "br-eth0",
				NodeGWIP:             "10.1.1.1/24",
				NodeMgmtPortIP:       "10.1.1.2",
				//NodeMgmtPortMAC:      "0a:58:0a:01:01:02",
				NodeMgmtPortMAC: "0a:58:64:40:00:03",
				DnatSnatIP:      "169.254.0.1",
			}
			testNode := node1.k8sNode("2")
			testNode.Annotations = map[string]string{
				hotypes.HybridOverlayDRIP:  nodeHOIP,
				hotypes.HybridOverlayDRMAC: nodeHOMAC,
				"k8s.ovn.org/ovn-node-id":  "2",
			}

			kubeFakeClient := fake.NewSimpleClientset(&corev1.NodeList{
				Items: []corev1.Node{testNode},
			})
			egressFirewallFakeClient := &egressfirewallfake.Clientset{}
			egressIPFakeClient := &egressipfake.Clientset{}
			egressQoSFakeClient := &egressqosfake.Clientset{}
			fakeClient := &util.OVNKubeControllerClientset{
				KubeClient:           kubeFakeClient,
				EgressIPClient:       egressIPFakeClient,
				EgressFirewallClient: egressFirewallFakeClient,
				EgressQoSClient:      egressQoSFakeClient,
			}

			vlanID := 1024
			_, err := config.InitConfig(ctx, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			nodeAnnotator := kube.NewNodeAnnotator(&kube.Kube{KClient: kubeFakeClient}, testNode.Name)
			l3Config := node1.gatewayConfig(config.GatewayModeShared, uint(vlanID))
			err = util.SetL3GatewayConfig(nodeAnnotator, l3Config)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = util.UpdateNodeManagementPortMACAddresses(&testNode, nodeAnnotator,
				ovntest.MustParseMAC(node1.NodeMgmtPortMAC), types.DefaultNetworkName)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = util.SetNodeHostSubnetAnnotation(nodeAnnotator, ovntest.MustParseIPNets(node1.NodeSubnet))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = util.SetNodeHostCIDRs(nodeAnnotator, sets.New(fmt.Sprintf("%s/24", node1.NodeIP)))
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = nodeAnnotator.Run(context.Background())
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			f, err = factory.NewOVNKubeControllerWatchFactory(fakeClient, "test-node")
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = f.Start()
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			expectedClusterLBGroup := newLoadBalancerGroup(types.ClusterLBGroupName)
			expectedSwitchLBGroup := newLoadBalancerGroup(types.ClusterSwitchLBGroupName)
			expectedRouterLBGroup := newLoadBalancerGroup(types.ClusterRouterLBGroupName)
			expectedOVNClusterRouter := newOVNClusterRouter()
			ovnClusterRouterLRP := &nbdb.LogicalRouterPort{
				Name:     types.GWRouterToJoinSwitchPrefix + types.OVNClusterRouter,
				Networks: []string{"100.64.0.1/16"},
				UUID:     types.GWRouterToJoinSwitchPrefix + types.OVNClusterRouter + "-UUID",
			}
			expectedOVNClusterRouter.Ports = []string{ovnClusterRouterLRP.UUID}
			expectedNodeSwitch := node1.logicalSwitch([]string{expectedClusterLBGroup.UUID, expectedSwitchLBGroup.UUID})
			expectedClusterRouterPortGroup := newRouterPortGroup()
			expectedClusterPortGroup := newClusterPortGroup()

			hybridSubnetStaticRoute1, hybridLogicalRouterStaticRoute, hybridSubnetLRP1, hybridSubnetLRP2, hybridLogicalSwitchPort := setupHybridOverlayOVNObjects(node1, "", hoSubnet, nodeHOIP, nodeHOMAC)
			expectedStaticMACBinding := &nbdb.StaticMACBinding{
				UUID:               "MAC-binding-HO-UUID",
				IP:                 nodeHOIP,
				LogicalPort:        "rtos-node1",
				MAC:                nodeHOMAC,
				OverrideDynamicMAC: true,
			}

			dbSetup := libovsdbtest.TestSetup{
				NBData: []libovsdbtest.TestData{
					newClusterJoinSwitch(),
					expectedNodeSwitch,
					ovnClusterRouterLRP,
					expectedOVNClusterRouter,
					expectedClusterRouterPortGroup,
					expectedClusterPortGroup,
					expectedClusterLBGroup,
					expectedSwitchLBGroup,
					expectedRouterLBGroup,
					hybridSubnetStaticRoute1,
					hybridLogicalRouterStaticRoute,
					hybridSubnetLRP1,
					hybridSubnetLRP2,
					hybridLogicalSwitchPort,
					expectedStaticMACBinding,
				},
			}
			var libovsdbOvnNBClient, libovsdbOvnSBClient libovsdbclient.Client
			libovsdbOvnNBClient, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			clusterController, err := NewOvnController(
				fakeClient,
				f,
				stopChan,
				nil,
				networkmanager.Default().Interface(),
				libovsdbOvnNBClient,
				libovsdbOvnSBClient,
				record.NewFakeRecorder(10),
				wg,
				nil,
				NewPortCache(stopChan),
				nil,
				"node1",
			)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			setupCOPP := true
			setupClusterController(clusterController, setupCOPP)

			gomega.Eventually(func() (map[string]string, error) {
				updatedNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.TODO(), testNode.Name, metav1.GetOptions{})
				if err != nil {
					return nil, err
				}
				return updatedNode.Annotations, nil
			}, 2).Should(gomega.HaveKeyWithValue(hotypes.HybridOverlayDRMAC, nodeHOMAC))

			gomega.Eventually(func() (map[string]string, error) {
				updatedNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.TODO(), testNode.Name, metav1.GetOptions{})
				if err != nil {
					return nil, err
				}
				return updatedNode.Annotations, nil
			}, 2).Should(gomega.HaveKeyWithValue(hotypes.HybridOverlayDRIP, nodeHOIP))

			//assuming all the pods have finished processing
			atomic.StoreUint32(&clusterController.allInitialPodsProcessed, 1)
			// Let the real code run and ensure OVN database sync
			startDefaultNodeController(clusterController)

			gomega.Eventually(func() (map[string]string, error) {
				updatedNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.TODO(), testNode.Name, metav1.GetOptions{})
				if err != nil {
					return nil, err
				}
				return updatedNode.Annotations, nil
			}, 2).ShouldNot(gomega.HaveKey(hotypes.HybridOverlayDRMAC))

			gomega.Eventually(func() (map[string]string, error) {
				updatedNode, err := fakeClient.KubeClient.CoreV1().Nodes().Get(context.TODO(), testNode.Name, metav1.GetOptions{})
				if err != nil {
					return nil, err
				}
				return updatedNode.Annotations, nil
			}, 2).ShouldNot(gomega.HaveKey(hotypes.HybridOverlayDRIP))

			gomega.Eventually(func() ([]*nbdb.LogicalRouterStaticRoute, error) {
				p := func(item *nbdb.LogicalRouterStaticRoute) bool {
					if item.ExternalIDs["name"] == "hybrid-subnet-node1-gr" ||
						strings.Contains(item.ExternalIDs["name"], "hybrid-subnet-node1") {
						return true
					}
					return false
				}
				logicalRouterStaticRoutes, err := libovsdbops.FindLogicalRouterStaticRoutesWithPredicate(clusterController.nbClient, p)
				if err != nil {
					return nil, err
				}
				return logicalRouterStaticRoutes, nil
			}, 2).Should(gomega.BeEmpty())

			gomega.Eventually(func() ([]*nbdb.LogicalRouterPolicy, error) {
				p := func(item *nbdb.LogicalRouterPolicy) bool {
					if strings.Contains(item.ExternalIDs["name"], "hybrid-subnet-node1") ||
						item.ExternalIDs["name"] == "hybrid-subnet-node1-gr" {
						return true
					}
					return false
				}
				logicalRouterPolicies, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(clusterController.nbClient, p)
				if err != nil {
					return nil, err
				}
				return logicalRouterPolicies, nil

			}, 2).Should(gomega.BeEmpty())

			gomega.Eventually(func() error {
				_, err := libovsdbops.GetLogicalSwitchPort(clusterController.nbClient, &nbdb.LogicalSwitchPort{Name: "int-node1"})
				if err != nil {
					return err
				}
				return nil
			}, 2).Should(gomega.Equal(libovsdbclient.ErrNotFound))

			gomega.Eventually(clusterController.nbClient.Get, 2).WithArguments(context.Background(), expectedStaticMACBinding).Should(gomega.Equal(libovsdbclient.ErrNotFound))

			return nil
		}
		err := app.Run([]string{
			app.Name,
			"-cluster-subnets=" + clusterCIDR,
			"-gateway-mode=shared",
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})

})

type hybridLookupClient struct {
	libovsdbclient.Client
	routeReads, policyReads int
	onLookup                func()
	attemptDeadlines        []time.Time
	transactionDeadline     time.Time
}

func (c *hybridLookupClient) Where(models ...model.Model) libovsdbclient.ConditionalAPI {
	return &hybridLookupAPI{c.Client.Where(models...), c}
}

func (c *hybridLookupClient) WhereCache(predicate any) libovsdbclient.ConditionalAPI {
	return &hybridLookupAPI{c.Client.WhereCache(predicate), c}
}

func (c *hybridLookupClient) WhereCacheByUUIDs(predicate any, uuids ...string) libovsdbclient.ConditionalAPI {
	return &hybridLookupAPI{c.Client.WhereCacheByUUIDs(predicate, uuids...), c}
}

func (c *hybridLookupClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	results, err := c.Client.Transact(ctx, ops...)
	deadline, _ := ctx.Deadline()
	if err != nil {
		c.attemptDeadlines = append(c.attemptDeadlines, deadline)
	} else {
		c.transactionDeadline = deadline
	}
	return results, err
}

type hybridLookupAPI struct {
	libovsdbclient.ConditionalAPI
	client *hybridLookupClient
}

func (a *hybridLookupAPI) List(ctx context.Context, result any) error {
	c := a.client
	// Once cleanup succeeds, SyncNodes scans for stale switches
	// and routers outside the hybrid overlay startup poll.
	if c.transactionDeadline.IsZero() {
		deadline, _ := ctx.Deadline()
		c.attemptDeadlines = append(c.attemptDeadlines, deadline)
	}
	switch result.(type) {
	case *[]*nbdb.LogicalRouterStaticRoute:
		c.routeReads++
	case *[]*nbdb.LogicalRouterPolicy:
		c.policyReads++
	default:
		return a.ConditionalAPI.List(ctx, result)
	}
	if c.onLookup != nil {
		c.onLookup()
	}
	return a.ConditionalAPI.List(ctx, result)
}

type hybridCleanupFailureClient struct {
	libovsdbclient.Client
	failTable    string
	failOnce     bool
	transactions [][]ovsdb.Operation
}

func (c *hybridCleanupFailureClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	c.transactions = append(c.transactions, ops)
	for _, op := range ops {
		if (c.failTable == "" || op.Table == c.failTable) && (!c.failOnce || len(c.transactions) == 1) {
			return nil, fmt.Errorf("injected hybrid overlay cleanup failure")
		}
	}
	return c.Client.Transact(ctx, ops...)
}

func (c *hybridCleanupFailureClient) removedRouterReferences() map[string][]any {
	ginkgo.GinkgoHelper()
	gomega.Expect(c.transactions).To(gomega.HaveLen(1), "submit destination cleanup as a single transaction")
	removed := map[string][]any{}
	for _, op := range c.transactions[0] {
		if op.Op != ovsdb.OperationMutate || op.Table != nbdb.LogicalRouterTable {
			continue
		}
		for _, mutation := range op.Mutations {
			if values, ok := mutation.Value.(ovsdb.OvsSet); ok && mutation.Mutator == ovsdb.MutateOperationDelete {
				removed[mutation.Column] = append(removed[mutation.Column], values.GoSet...)
			}
		}
	}
	return removed
}

var _ = ginkgo.Describe("Hybrid overlay cleanup without node metadata", func() {
	var fakeOvn *FakeOVN
	ginkgo.BeforeEach(func() {
		gomega.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "prepare the hybrid cleanup test configuration")
		config.HybridOverlay.Enabled = true
		var err error
		config.Kubernetes.NoHostSubnetNodes, err = metav1.LabelSelectorAsSelector(&metav1.LabelSelector{
			MatchLabels: map[string]string{corev1.LabelOSStable: "windows"},
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "select Windows nodes for hybrid overlay")
		fakeOvn = NewFakeOVN(false, "node1")
	})
	ginkgo.AfterEach(func() { fakeOvn.shutdown() })

	ginkgo.DescribeTable("does not transact when the cluster router has no hybrid overlay state", func(routerExists bool) {
		data := []libovsdbtest.TestData{}
		if routerExists {
			data = append(data, &nbdb.LogicalRouter{UUID: "cluster-UUID", Name: types.OVNClusterRouter})
		}
		fakeOvn.startWithDBSetup(libovsdbtest.TestSetup{NBData: data})
		client := &hybridCleanupFailureClient{Client: fakeOvn.nbClient}
		fakeOvn.controller.nbClient = client
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "windows"}}
		for range 2 {
			gomega.Expect(fakeOvn.controller.deleteHoNodeEvent(node)).To(gomega.Succeed(), "cleanup must succeed on repeated deletes")
		}
		gomega.Expect(client.transactions).To(gomega.BeEmpty(), "neither delete should submit a transaction")
		gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData(data), "cleanup must leave the original router state intact")
	},
		ginkgo.Entry("missing cluster router", false),
		ginkgo.Entry("empty cluster router", true),
	)

	ginkgo.DescribeTable("reconciles hybrid destinations deleted during downtime", func(destination string, replacement bool) {
		const subnet = "11.1.0.0/24"
		local := newTestNode("node1", "linux", "10.1.1.0/24", "", "")
		source := tNode{Name: local.Name, DrLrpIP: "100.64.0.1", LrpIP: "100.64.0.2"}
		route, gwRoute, policy, gwPolicy, _ := setupHybridOverlayOVNObjects(source, destination, subnet, "10.1.1.3", "")
		cluster := &nbdb.LogicalRouter{UUID: "cluster-UUID", Name: types.OVNClusterRouter}
		gateway := &nbdb.LogicalRouter{UUID: "gateway-UUID", Name: "GR_node1"}
		nodes := []*corev1.Node{&local}
		var want []libovsdbtest.TestData
		if replacement {
			// Neither claimant has installed its own cluster records yet.
			current := newTestHONode("replacement", subnet, "")
			other := newTestHONode("other", subnet, "")
			nodes = append(nodes, &current, &other)
			cluster.Policies = []string{gwPolicy.UUID}
			gateway.StaticRoutes = []string{gwRoute.UUID}
			want = append(want, gwRoute, gwPolicy)
		}
		want = append(want, cluster.DeepCopy(), gateway.DeepCopy())
		cluster.StaticRoutes = []string{route.UUID}
		cluster.Policies = []string{policy.UUID, gwPolicy.UUID}
		gateway.StaticRoutes = []string{gwRoute.UUID}
		data := []libovsdbtest.TestData{cluster, gateway, route, gwRoute, policy, gwPolicy}
		fakeOvn.startWithDBSetup(libovsdbtest.TestSetup{NBData: data}, &local)
		oc := fakeOvn.controller
		store := oc.watchFactory.NodeInformer().GetStore()
		for _, node := range nodes[1:] {
			gomega.Expect(store.Add(node)).To(gomega.Succeed(), "publish the claim for %s", node.Name)
		}
		client := &hybridCleanupFailureClient{Client: oc.nbClient, failTable: nbdb.LogicalRouterTable, failOnce: true}
		lookups := &hybridLookupClient{Client: client}
		if !replacement {
			oc.nbClient = lookups
		}
		gomega.Expect(oc.SyncNodes(nodes)).To(gomega.Succeed(), "clean up without a delete event")
		gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData(want),
			"remove the old destination and keep gateway records only for a live claim")
		if !replacement {
			gomega.Expect(client.transactions).To(gomega.HaveLen(2), "retry the failed transaction with all records still available")
			gomega.Expect(lookups.transactionDeadline).NotTo(gomega.BeZero(), "submit the cleanup transaction with a deadline")
			gomega.Expect(lookups.attemptDeadlines).To(gomega.HaveEach(lookups.transactionDeadline),
				"discovery and cleanup must share the startup deadline across both attempts")
		}
		gomega.Expect(oc.SyncNodes(nodes)).To(gomega.Succeed(), "repeat startup after cleanup")
		gomega.Expect(fakeOvn.nbClient).To(libovsdbtest.HaveData(want), "preserve the reconciled state")
		if replacement {
			other := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "other"}}
			gomega.Expect(store.Delete(other)).To(gomega.Succeed(), "withdraw the other claim")
			gomega.Expect(oc.deleteHoNodeEvent(other)).To(gomega.Succeed(),
				"release one claim before either destination has installed its own records")
			gomega.Expect(fakeOvn.nbClient).To(libovsdbtest.HaveData(want), "the replacement still needs the gateway rows")

			// The replacement disappears before it installs a route or inport
			// policy that would identify the gateway rows on a later delete.
			deleted := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "replacement"}}
			gomega.Expect(store.Delete(deleted)).To(gomega.Succeed(), "withdraw the replacement's claim")
			oc.nbClient = &hybridCleanupFailureClient{Client: fakeOvn.nbClient}
			gomega.Expect(oc.deleteHoNodeEvent(deleted)).To(gomega.MatchError(gomega.ContainSubstring("injected hybrid overlay cleanup failure")),
				"attempt to remove the retained gateway rows")
			gomega.Expect(fakeOvn.nbClient).To(libovsdbtest.HaveData(want), "keep both rows available for retry")
			oc.nbClient = fakeOvn.nbClient
			gomega.Expect(oc.deleteHoNodeEvent(deleted)).To(gomega.Succeed(), "retry the name-only delete")
			gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData([]libovsdbtest.TestData{
				&nbdb.LogicalRouter{UUID: cluster.UUID, Name: cluster.Name},
				&nbdb.LogicalRouter{UUID: gateway.UUID, Name: gateway.Name},
			}), "remove the gateway route and policy after the last claim is gone")
		}
	},
		ginkgo.Entry("the subnet is no longer used", "windows", false),
		ginkgo.Entry("the subnet has new owners that disappear before setup", "windows", true),
		ginkgo.Entry("a legacy destination named cluster is gone", "", false),
	)

	ginkgo.DescribeTable("keeps gateway rows when a replacement claims the subnet during OVN discovery", func(startup, repair bool) {
		const subnet = "11.1.0.0/24"
		local := newTestNode("node1", "linux", "10.1.1.0/24", "", "")
		replacement := newTestHONode("replacement", subnet, "")
		source := tNode{Name: local.Name, DrLrpIP: "100.64.0.1", LrpIP: "100.64.0.2"}
		route, gwRoute, policy, gwPolicy, _ := setupHybridOverlayOVNObjects(source, "old", subnet, "10.1.1.3", "")
		cluster := &nbdb.LogicalRouter{UUID: "cluster-UUID", Name: types.OVNClusterRouter}
		gateway := &nbdb.LogicalRouter{UUID: "gateway-UUID", Name: "GR_node1"}
		var extra []libovsdbtest.TestData
		if !startup {
			// Live deletion must leave unrelated orphan cleanup to startup.
			orphan := gwRoute.DeepCopy()
			orphan.UUID, orphan.IPPrefix = "orphan-UUID", "11.1.1.0/24"
			gateway.StaticRoutes = []string{orphan.UUID}
			extra = append(extra, orphan)
		}
		afterDelete := append([]libovsdbtest.TestData{cluster.DeepCopy(), gateway.DeepCopy()}, extra...)
		cluster.Policies = []string{gwPolicy.UUID}
		gateway.StaticRoutes = append(gateway.StaticRoutes, gwRoute.UUID)
		retained := append([]libovsdbtest.TestData{cluster.DeepCopy(), gateway.DeepCopy(), gwRoute, gwPolicy}, extra...)
		cluster.Policies = append(cluster.Policies, policy.UUID)
		cluster.StaticRoutes = []string{route.UUID}
		data := append([]libovsdbtest.TestData{cluster, gateway, route, gwRoute, policy, gwPolicy}, extra...)
		fakeOvn.startWithDBSetup(libovsdbtest.TestSetup{NBData: data}, &local)
		oc := fakeOvn.controller
		store := oc.watchFactory.NodeInformer().GetStore()
		if repair {
			old := newTestHONode("old", subnet, "")
			invalid := newTestHONode(replacement.Name, "invalid", "")
			gomega.Expect(store.Add(&old)).To(gomega.Succeed(), "publish the old subnet owner")
			gomega.Expect(store.Add(&invalid)).To(gomega.Succeed(), "publish the malformed replacement")
			gomega.Expect(oc.SyncNodes([]*corev1.Node{&local, &old, &invalid})).To(gomega.Succeed(),
				"discover the replacement before its subnet can be parsed")
			gomega.Expect(store.Delete(&old)).To(gomega.Succeed(), "withdraw the old subnet owner")
		}
		oc.nbClient = &hybridLookupClient{Client: fakeOvn.nbClient, onLookup: sync.OnceFunc(func() {
			gomega.Expect(store.Add(&replacement)).To(gomega.Succeed(), "publish the new claim while reading OVN")
		})}
		if startup {
			gomega.Expect(oc.SyncNodes([]*corev1.Node{&local})).To(gomega.Succeed(), "recheck claims before committing startup cleanup")
		} else {
			old := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "old"}}
			gomega.Expect(oc.deleteHoNodeEvent(old)).To(gomega.Succeed(), "delete the old destination before the replacement reconciles")
		}
		gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData(retained), "preserve the gateway route and policy for the new claim")

		gomega.Expect(store.Delete(&replacement)).To(gomega.Succeed(), "withdraw the claim before setup")
		deleted := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: replacement.Name}}
		gomega.Expect(oc.deleteHoNodeEvent(deleted)).To(gomega.Succeed(), "delete the replacement by name")
		gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData(afterDelete), "remove the retained rows when the last claim disappears")
	},
		ginkgo.Entry("startup cleanup", true, false),
		ginkgo.Entry("live deletion", false, false),
		ginkgo.Entry("live deletion after a malformed claim is repaired", false, true),
	)

	ginkgo.DescribeTable("avoids repeated hybrid route discovery for managed nodes at bootstrap", func(shared bool) {
		const subnet = "11.1.0.0/24"
		config.Default.Transport = types.NetworkTransportNoOverlay
		destination := "windows"
		if shared {
			config.HybridOverlay.ClusterSubnets = []config.CIDRNetworkEntry{{CIDR: ovntest.MustParseIPNet(subnet)}}
			destination = ""
		}
		local := newTestNode("node1", "linux", "10.1.1.0/24", "", "")
		current := newTestHONode("windows", subnet, "")
		route, _, policy, _, _ := setupHybridOverlayOVNObjects(tNode{Name: local.Name}, destination, subnet, "10.1.1.3", "")
		cluster := &nbdb.LogicalRouter{UUID: "cluster-UUID", Name: types.OVNClusterRouter,
			StaticRoutes: []string{route.UUID}, Policies: []string{policy.UUID}}
		fakeOvn.startWithDBSetup(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{cluster, route, policy}}, &local, &current)
		oc := fakeOvn.controller
		client := &hybridLookupClient{Client: oc.nbClient}
		oc.nbClient = client
		nodes := []*corev1.Node{&local, &current}
		for i := 1; i <= 3; i++ {
			remote := newTestNode(fmt.Sprintf("remote%d", i), "linux", fmt.Sprintf("10.1.%d.0/24", i+1), "", "")
			remote.Annotations[util.OvnNodeChassisID] = fmt.Sprintf("remote-%d", i)
			remote.Annotations[util.OVNNodeEncapIPs] = fmt.Sprintf("[\"192.0.2.%d\"]", i)
			nodes = append(nodes, &remote)
		}
		gomega.Expect(oc.SyncNodes(nodes)).To(gomega.Succeed(), "discover hybrid destinations during startup")
		for _, remote := range nodes[2:] {
			gomega.Expect(oc.ReconcileNode(context.Background(), nil, remote, nil, nil)).To(gomega.Succeed(),
				"bootstrap managed node %s", remote.Name)
		}
		gomega.Expect(client.routeReads).To(gomega.BeNumerically("<=", 1), "avoid scanning cluster routes for each remote node")
		gomega.Expect(client.policyReads).To(gomega.BeNumerically("<=", 1), "avoid scanning cluster policies for each remote node")
		gomega.Expect(fakeOvn.nbClient).To(libovsdbtest.HaveData([]libovsdbtest.TestData{cluster, route, policy}),
			"leave active hybrid records in place")
	},
		ginkgo.Entry("per-node subnets", false),
		ginkgo.Entry("configured cluster subnet", true),
	)

	ginkgo.It("removes a destination that switches to OVN before its first node event", func() {
		const subnet = "11.1.0.0/24"
		config.Default.Transport = types.NetworkTransportNoOverlay
		local := newTestNode("node1", "linux", "10.1.1.0/24", "", "")
		hybrid := newTestHONode("remote", subnet, "")
		route, _, _, _, _ := setupHybridOverlayOVNObjects(tNode{Name: local.Name}, hybrid.Name, subnet, "10.1.1.3", "")
		cluster := &nbdb.LogicalRouter{UUID: "cluster-UUID", Name: types.OVNClusterRouter, StaticRoutes: []string{route.UUID}}
		data := []libovsdbtest.TestData{cluster, route}
		fakeOvn.startWithDBSetup(libovsdbtest.TestSetup{NBData: data}, &local, &hybrid)
		oc := fakeOvn.controller
		gomega.Expect(oc.SyncNodes([]*corev1.Node{&local, &hybrid})).To(gomega.Succeed(), "discover the current destination")
		gomega.Expect(oc.nbClient).To(libovsdbtest.HaveData(data), "keep the active route during startup")

		managed := newTestNode(hybrid.Name, "linux", "10.1.2.0/24", "", "")
		managed.Annotations[util.OvnNodeChassisID] = "remote-id"
		managed.Annotations[util.OVNNodeEncapIPs] = "[\"192.0.2.10\"]"
		gomega.Expect(oc.ReconcileNode(context.Background(), nil, &managed, nil, nil)).To(gomega.Succeed(),
			"process the first event after the role change")
		gomega.Eventually(hybridRoutesOnRouter, hybridMonitorTimeout).WithArguments(oc.nbClient, types.OVNClusterRouter).Should(gomega.BeEmpty(),
			"clean up the route even though there was no previous node event")
	})

	ginkgo.It("removes an orphaned gateway route on upgrade after the destination node is gone", func() {
		local := newTestNode("node1", "linux", "10.1.1.0/24", "", "")
		source := tNode{Name: local.Name, DrLrpIP: "100.64.0.1"}
		_, orphan, _, _, _ := setupHybridOverlayOVNObjects(source, "deleted", "11.1.0.0/24", "", "")
		_, pending, policy, _, _ := setupHybridOverlayOVNObjects(source, "pending", "11.1.1.0/24", "10.1.1.3", "")
		pending.UUID = "pending-UUID"
		cluster := &nbdb.LogicalRouter{UUID: "cluster-UUID", Name: types.OVNClusterRouter, Policies: []string{policy.UUID}}
		gateway := &nbdb.LogicalRouter{UUID: "gateway-UUID", Name: "GR_node1", StaticRoutes: []string{pending.UUID}}
		want := []libovsdbtest.TestData{cluster, gateway.DeepCopy(), policy, pending}
		gateway.StaticRoutes = append(gateway.StaticRoutes, orphan.UUID)
		data := []libovsdbtest.TestData{cluster, gateway, policy, pending, orphan}
		current := newTestHONode("pending", pending.IPPrefix, "")
		fakeOvn.startWithDBSetup(libovsdbtest.TestSetup{NBData: data}, &local, &current)

		nodes := []*corev1.Node{&local, &current}
		gomega.Expect(fakeOvn.controller.SyncNodes(nodes)).To(gomega.Succeed(), "clean up without the deleted node")
		gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData(want),
			"remove only the orphan and keep the route still referenced by an inport policy")
		gomega.Expect(fakeOvn.controller.SyncNodes(nodes)).To(gomega.Succeed(), "repeat startup cleanup")
		gomega.Expect(fakeOvn.nbClient).To(libovsdbtest.HaveData(want), "leave the remaining route in place")
	})

	ginkgo.It("keeps shared gateway rows when a replacement subnet is malformed", func() {
		local := newTestNode("node1", "linux", "10.1.1.0/24", "", "")
		replacement := newTestHONode("replacement", "invalid", "")
		other := newTestHONode("other", "11.1.1.0/24", "")
		source := tNode{Name: local.Name, DrLrpIP: "100.64.0.1", LrpIP: "100.64.0.2"}
		route, gwRoute, policy, gwPolicy, _ := setupHybridOverlayOVNObjects(source, "old", "11.1.0.0/24", "10.1.1.3", "")
		_, otherRoute, _, otherPolicy, _ := setupHybridOverlayOVNObjects(source, other.Name, "11.1.1.0/24", "10.1.1.3", "")
		otherRoute.UUID, otherPolicy.UUID = "other-route-UUID", "other-policy-UUID"
		cluster := &nbdb.LogicalRouter{UUID: "cluster-UUID", Name: types.OVNClusterRouter, Policies: []string{gwPolicy.UUID, otherPolicy.UUID}}
		gateway := &nbdb.LogicalRouter{UUID: "gateway-UUID", Name: "GR_node1", StaticRoutes: []string{gwRoute.UUID, otherRoute.UUID}}
		want := []libovsdbtest.TestData{cluster.DeepCopy(), gateway, gwRoute, gwPolicy, otherRoute, otherPolicy}
		cluster.StaticRoutes = []string{route.UUID}
		cluster.Policies = append(cluster.Policies, policy.UUID)
		data := []libovsdbtest.TestData{cluster, gateway, route, gwRoute, policy, gwPolicy, otherRoute, otherPolicy}
		fakeOvn.startWithDBSetup(libovsdbtest.TestSetup{NBData: data}, &local, &replacement, &other)

		oc := fakeOvn.controller
		nodes := []*corev1.Node{&local, &replacement, &other}
		gomega.Expect(oc.SyncNodes(nodes)).To(gomega.Succeed(), "discover a replacement with an invalid subnet")
		gomega.Eventually(oc.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData(want),
			"remove the old destination's cluster route and inport policy but keep the shared gateway rows")
		gomega.Expect(oc.SyncNodes(nodes)).To(gomega.Succeed(), "restart with only gateway records left")
		gomega.Expect(oc.nbClient).To(libovsdbtest.HaveData(want), "keep the gateway-only rows across a second startup")

		gomega.Expect(oc.watchFactory.NodeInformer().GetStore().Delete(&replacement)).To(gomega.Succeed(), "withdraw the malformed claim")
		gomega.Expect(oc.deleteHoNodeEvent(&replacement)).To(gomega.Succeed(), "delete the replacement without another restart")
		gomega.Eventually(oc.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData([]libovsdbtest.TestData{
			&nbdb.LogicalRouter{UUID: cluster.UUID, Name: cluster.Name, Policies: []string{otherPolicy.UUID}},
			&nbdb.LogicalRouter{UUID: gateway.UUID, Name: gateway.Name, StaticRoutes: []string{otherRoute.UUID}},
			otherRoute, otherPolicy,
		}), "release only the unclaimed gateway rows on live deletion")
	})

	ginkgo.DescribeTable("finishes interrupted gateway route cleanup on upgrade", func(shared bool) {
		const subnet, reused, owned = "11.1.0.0/24", "11.1.1.0/24", "11.1.2.0/24"
		if shared {
			config.HybridOverlay.ClusterSubnets = []config.CIDRNetworkEntry{{CIDR: ovntest.MustParseIPNet(subnet)}}
		}
		local := newTestNode("node1", "linux", "10.1.1.0/24", "", "")
		former := newTestNode("former", "linux", "", subnet, "")
		replaced := newTestNode("replaced", "linux", "", reused, "")
		current := newTestHONode("current", reused, "")
		pending := newTestHONode("pending", owned, "")
		nodes := []*corev1.Node{&local, &former, &replaced, &pending}

		// The old controller deleted the cluster records before the gateway route.
		source := tNode{Name: local.Name, DrLrpIP: "100.64.0.1"}
		_, orphan, _, _, _ := setupHybridOverlayOVNObjects(source, former.Name, subnet, "", "")
		active := orphan.DeepCopy()
		active.UUID, active.IPPrefix = "active-UUID", reused
		unrelated := orphan.DeepCopy()
		unrelated.UUID, unrelated.ExternalIDs["name"] = "unrelated-UUID", "hybrid-subnet-node2-gr"
		route, gwRoute, _, _, _ := setupHybridOverlayOVNObjects(source, pending.Name, owned, "10.1.1.3", "")
		gwRoute.UUID = "owned-UUID"
		cluster := &nbdb.LogicalRouter{UUID: "cluster-UUID", Name: types.OVNClusterRouter, StaticRoutes: []string{route.UUID}}
		gateway := &nbdb.LogicalRouter{UUID: "gateway-UUID", Name: "GR_node1", StaticRoutes: []string{active.UUID, unrelated.UUID, gwRoute.UUID}}
		want := []libovsdbtest.TestData{cluster, gateway.DeepCopy(), active, unrelated, route, gwRoute}
		gateway.StaticRoutes = append(gateway.StaticRoutes, orphan.UUID)
		data := []libovsdbtest.TestData{cluster, gateway, active, unrelated, route, gwRoute, orphan}
		// The replacement appeared after the initial list. Without a fresh
		// check before the first transaction, startup deletes its gateway route.
		fakeOvn.startWithDBSetup(libovsdbtest.TestSetup{NBData: data}, &local, &former, &replaced, &pending, &current)
		gomega.Expect(fakeOvn.controller.SyncNodes(nodes)).To(gomega.Succeed(), "reconcile gateway routes with the latest claims")
		if shared {
			want = data
		}
		gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData(want),
			"preserve shared, reassigned, unrelated and active routes")
	},
		ginkgo.Entry("per-node subnets", false),
		ginkgo.Entry("configured cluster subnet", true),
	)

	injectMissingRoute := func(routerName string) func() {
		ginkgo.GinkgoHelper()
		oc := fakeOvn.controller
		// A route can disappear between reading the router and reading its routes.
		router, err := libovsdbops.GetLogicalRouter(oc.nbClient, &nbdb.LogicalRouter{Name: routerName})
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "read %s before simulating a stale reference", routerName)
		stale := router.DeepCopy()
		stale.StaticRoutes = append(stale.StaticRoutes, uuid.NewString())
		cache := oc.nbClient.Cache().Table(nbdb.LogicalRouterTable)
		_, err = cache.Update(router.UUID, stale, false)
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "inject a stale route reference on %s", routerName)
		return func() {
			ginkgo.GinkgoHelper()
			_, err := cache.Update(router.UUID, router, false)
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "restore the complete router cache")
		}
	}

	ginkgo.DescribeTable("preserves both routes until the router cache is complete", func(routerName string) {
		const subnet = "11.1.0.0/24"
		local := newTestNode("node1", "linux", "10.1.1.0/24", "", "")
		former := newTestNode("former", "linux", "", subnet, "")
		source := tNode{Name: local.Name, DrLrpIP: "100.64.0.1"}
		route, gwRoute, _, _, _ := setupHybridOverlayOVNObjects(source, former.Name, subnet, "10.1.1.3", "")
		cluster := &nbdb.LogicalRouter{UUID: "cluster-UUID", Name: types.OVNClusterRouter}
		gateway := &nbdb.LogicalRouter{UUID: "gateway-UUID", Name: "GR_node1"}
		empty := []libovsdbtest.TestData{cluster.DeepCopy(), gateway.DeepCopy()}
		cluster.StaticRoutes = []string{route.UUID}
		gateway.StaticRoutes = []string{gwRoute.UUID}
		data := []libovsdbtest.TestData{cluster, gateway, route, gwRoute}
		fakeOvn.startWithDBSetup(libovsdbtest.TestSetup{NBData: data}, &local, &former)
		oc := fakeOvn.controller

		restore := injectMissingRoute(routerName)
		var err error
		if routerName == types.OVNClusterRouter {
			err = oc.SyncNodes([]*corev1.Node{&local, &former})
		} else {
			err = oc.deleteHoNodeEvent(&former)
		}
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("failed to find all static routes")),
			"an incomplete lookup on %s must defer cleanup", routerName)

		restore()
		gomega.Expect(fakeOvn.nbClient).To(libovsdbtest.HaveData(data), "keep both routes available for retry")
		if routerName == types.OVNClusterRouter {
			gomega.Expect(oc.SyncNodes([]*corev1.Node{&local, &former})).To(gomega.Succeed(), "retry startup with a complete cache")
		} else {
			gomega.Expect(oc.deleteHoNodeEvent(&former)).To(gomega.Succeed(), "retry the destination cleanup")
		}
		gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData(empty), "remove both routes on retry")
	},
		ginkgo.Entry("startup checks the cluster router", types.OVNClusterRouter),
		ginkgo.Entry("destination cleanup checks the gateway router", "GR_node1"),
	)

	ginkgo.It("continues source cleanup after an incomplete gateway route read", func() {
		source := tNode{Name: "node1", DrLrpIP: "100.64.0.1"}
		route, gwRoute, _, _, _ := setupHybridOverlayOVNObjects(source, "windows", "11.1.0.0/24", "10.1.1.3", "")
		binding := &nbdb.StaticMACBinding{UUID: "binding-UUID", LogicalPort: "rtos-node1", IP: route.Nexthop, MAC: "0a:58:0a:01:01:03"}
		cluster := &nbdb.LogicalRouter{UUID: "cluster-UUID", Name: types.OVNClusterRouter}
		gateway := &nbdb.LogicalRouter{UUID: "gateway-UUID", Name: "GR_node1"}
		empty := []libovsdbtest.TestData{cluster.DeepCopy(), gateway.DeepCopy()}
		gateway.StaticRoutes = []string{gwRoute.UUID}
		pending := []libovsdbtest.TestData{cluster.DeepCopy(), gateway, gwRoute}
		cluster.StaticRoutes = []string{route.UUID}
		fakeOvn.startWithDBSetup(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{cluster, gateway, route, gwRoute, binding}})

		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: source.Name}}
		restore := injectMissingRoute(gateway.Name)
		err := fakeOvn.controller.deleteHybridOverlayPort(node)
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("failed to find all static routes")))
		restore()
		gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData(pending),
			"remove the cluster route and MAC binding even though the gateway route needs a retry")
		gomega.Expect(fakeOvn.controller.deleteHybridOverlayPort(node)).To(gomega.Succeed(), "retry source cleanup with the gateway route available")
		gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData(empty), "remove the remaining gateway route on retry")
	})

	ginkgo.DescribeTable("distinguishes a legacy destination named cluster from a shared subnet", func(shared bool) {
		const subnet = "11.1.0.0/16"
		if shared {
			config.HybridOverlay.ClusterSubnets = []config.CIDRNetworkEntry{{CIDR: ovntest.MustParseIPNet(subnet)}}
		}
		// Older controllers used the same unsuffixed name in both modes.
		source := tNode{Name: "node1", LrpIP: "100.64.0.2", DrLrpIP: "100.64.0.1"}
		route, gwRoute, policy, gwPolicy, _ := setupHybridOverlayOVNObjects(source, "", subnet, "10.1.1.3", "")
		cluster := &nbdb.LogicalRouter{UUID: "cluster-UUID", Name: types.OVNClusterRouter}
		gateway := &nbdb.LogicalRouter{UUID: "gateway-UUID", Name: "GR_node1"}
		empty := []libovsdbtest.TestData{cluster.DeepCopy(), gateway.DeepCopy()}
		cluster.StaticRoutes = []string{route.UUID}
		cluster.Policies = []string{policy.UUID, gwPolicy.UUID}
		gateway.StaticRoutes = []string{gwRoute.UUID}
		data := []libovsdbtest.TestData{cluster, gateway, route, gwRoute, policy, gwPolicy}
		fakeOvn.startWithDBSetup(libovsdbtest.TestSetup{NBData: data})

		if shared {
			fakeOvn.controller.nbClient = &hybridLookupClient{Client: fakeOvn.nbClient, onLookup: func() {
				ginkgo.Fail("deleting a destination must skip shared subnet discovery")
			}}
		}
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "cluster"}}
		gomega.Expect(fakeOvn.controller.deleteHoNodeEvent(node)).To(gomega.Succeed(), "delete the destination by name")
		if shared {
			gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData(data), "shared subnet must survive node deletion")
		} else {
			gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData(empty), "legacy routes and policies must be removed")
		}
	},
		ginkgo.Entry("per-node subnet", false),
		ginkgo.Entry("configured cluster subnet", true),
	)

	ginkgo.It("allows startup while local hybrid cleanup is pending before the switch add", func() {
		local := newTestNode("node1", "linux", "10.1.1.0/24", "", "")
		route := &nbdb.LogicalRouterStaticRoute{
			UUID: "route-UUID", IPPrefix: "11.1.0.0/24", Nexthop: "10.1.2.3",
			ExternalIDs: map[string]string{"name": "hybrid-subnet-node2:node1"},
		}
		cluster := &nbdb.LogicalRouter{UUID: "cluster-UUID", Name: types.OVNClusterRouter, StaticRoutes: []string{route.UUID}}
		fakeOvn.startWithDBSetup(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{cluster, route}}, &local)
		oc := fakeOvn.controller
		// The node was still hybrid during discovery, but is OVN-managed
		// by the time the local bootstrap runs.
		hybrid := newTestHONode(local.Name, route.IPPrefix, "")
		gomega.Expect(oc.SyncNodes([]*corev1.Node{&hybrid})).To(gomega.Succeed(), "discover the local hybrid destination")
		oc.nbClient = &hybridCleanupFailureClient{Client: fakeOvn.nbClient}
		err := oc.ReconcileNode(context.Background(), nil, &local, nil, nil)
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("injected hybrid overlay cleanup failure")),
			"fail the local bootstrap before node setup")
		gomega.Expect(oc.hasLocalNodeSwitchState(&local)).To(gomega.BeFalse(), "no switch should be ready yet")
		_, addFailed := oc.addNodeFailed.Load(local.Name)
		gomega.Expect(addFailed).To(gomega.BeFalse(), "the initial switch add has not run")
		_, cleanupFailed := oc.hybridTransitionFailed.Load(local.Name)
		gomega.Expect(cleanupFailed).To(gomega.BeTrue(), "the controller must remember the failed cleanup")
		gomega.Expect(oc.waitForInitialNodeSync()).To(gomega.Succeed(), "keep the node handler registered for retry")
	})

	ginkgo.It("continues deleting the node switch when destination cleanup fails", func() {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "windows"}}
		sw := &nbdb.LogicalSwitch{UUID: "windows-UUID", Name: node.Name}
		route := &nbdb.LogicalRouterStaticRoute{
			UUID: "route-UUID", IPPrefix: "11.1.0.0/24", Nexthop: "10.1.1.3",
			ExternalIDs: map[string]string{"name": "hybrid-subnet-node1:windows"},
		}
		cluster := &nbdb.LogicalRouter{UUID: "cluster-UUID", Name: types.OVNClusterRouter, StaticRoutes: []string{route.UUID}}
		fakeOvn.startWithDBSetup(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{cluster, route, sw}})
		oc := fakeOvn.controller
		oc.nbClient = &hybridCleanupFailureClient{Client: fakeOvn.nbClient}
		gomega.Expect(oc.deleteNodeEvent(node)).To(gomega.MatchError(gomega.And(
			gomega.ContainSubstring("failed to remove hybrid overlay routes"),
			gomega.ContainSubstring("failed to delete logical switch windows"))), "report both failed deletions")

		oc.nbClient = &hybridCleanupFailureClient{Client: fakeOvn.nbClient, failTable: nbdb.LogicalRouterTable}
		gomega.Expect(oc.deleteNodeEvent(node)).To(gomega.MatchError(gomega.ContainSubstring("injected hybrid overlay cleanup failure")),
			"keep destination cleanup pending when switch deletion succeeds")
		gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData([]libovsdbtest.TestData{cluster, route}),
			"only the destination route should remain for retry")
		oc.nbClient = fakeOvn.nbClient
		gomega.Expect(oc.deleteNodeEvent(node)).To(gomega.Succeed(), "retry destination cleanup after switch deletion")
		gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData([]libovsdbtest.TestData{
			&nbdb.LogicalRouter{UUID: cluster.UUID, Name: cluster.Name},
		}), "the retry should remove the remaining route")
	})

	startWithHybridDestination := func(destination, oldSuffix, oldSubnet, currentSubnet string) (corev1.Node, corev1.Node) {
		ginkgo.GinkgoHelper()
		const drIP, mac = "10.1.1.3", "0a:58:0a:01:01:03"
		source := tNode{Name: "node1", LrpIP: "100.64.0.2", DrLrpIP: "100.64.0.1"}
		route, gwRoute, policy, gwPolicy, lsp := setupHybridOverlayOVNObjects(source, oldSuffix, oldSubnet, drIP, mac)
		local := newTestNode(source.Name, "linux", "10.1.1.0/24", "", mac)
		local.Annotations[hotypes.HybridOverlayDRIP] = drIP
		current := newTestHONode(destination, currentSubnet, "")
		clusterPort := &nbdb.LogicalRouterPort{
			UUID: "cluster-port-UUID", Name: types.GWRouterToJoinSwitchPrefix + types.OVNClusterRouter,
			Networks: []string{source.DrLrpIP + "/16"},
		}
		gwPort := &nbdb.LogicalRouterPort{
			UUID: "gw-port-UUID", Name: types.GWRouterToJoinSwitchPrefix + "GR_node1",
			Networks: []string{source.LrpIP + "/16"},
		}
		fakeOvn.startWithDBSetup(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{
			&nbdb.LogicalRouter{UUID: "cluster-UUID", Name: types.OVNClusterRouter, Ports: []string{clusterPort.UUID},
				StaticRoutes: []string{route.UUID}, Policies: []string{policy.UUID, gwPolicy.UUID}},
			&nbdb.LogicalRouter{UUID: "gateway-UUID", Name: "GR_node1", Ports: []string{gwPort.UUID}, StaticRoutes: []string{gwRoute.UUID}},
			&nbdb.LogicalSwitch{UUID: "switch-UUID", Name: source.Name, Ports: []string{lsp.UUID}},
			clusterPort, gwPort, lsp, route, gwRoute, policy, gwPolicy,
		}}, &local, &current)
		return local, current
	}

	ginkgo.DescribeTable("checks for a surviving inport policy when no node claims the subnet", func(hasPolicy bool) {
		const subnet = "11.1.0.0/24"
		source := tNode{Name: "node1", DrLrpIP: "100.64.0.1", LrpIP: "100.64.0.2"}
		route, gwRoute, _, gwPolicy, _ := setupHybridOverlayOVNObjects(source, "old", subnet, "10.1.1.3", "")
		cluster := &nbdb.LogicalRouter{UUID: "cluster-UUID", Name: types.OVNClusterRouter}
		gateway := &nbdb.LogicalRouter{UUID: "gateway-UUID", Name: "GR_node1"}
		want := []libovsdbtest.TestData{cluster.DeepCopy(), gateway.DeepCopy()}
		cluster.Policies = []string{gwPolicy.UUID}
		gateway.StaticRoutes = []string{gwRoute.UUID}
		data := []libovsdbtest.TestData{cluster, gateway, route, gwRoute, gwPolicy}
		if hasPolicy {
			_, _, policy, _, _ := setupHybridOverlayOVNObjects(source, "replacement", subnet, "10.1.1.3", "")
			cluster.Policies = append(cluster.Policies, policy.UUID)
			data = append(data, policy)
			want = []libovsdbtest.TestData{cluster.DeepCopy(), gateway, gwRoute, gwPolicy, policy}
		}
		cluster.StaticRoutes = []string{route.UUID}
		fakeOvn.startWithDBSetup(libovsdbtest.TestSetup{NBData: data})

		deleted := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "old"}}
		gomega.Expect(fakeOvn.controller.deleteHoNodeEvent(deleted)).To(gomega.Succeed(), "delete the only destination with a route")
		gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData(want),
			"keep the gateway route and policy only while the replacement's inport policy exists")
	},
		ginkgo.Entry("the inport policy alone protects the gateway rows", true),
		ginkgo.Entry("the gateway rows are removed without an inport policy", false),
	)

	ginkgo.DescribeTable("keeps gateway state when another node takes over the subnet before retry", func(policyOnly bool) {
		const subnet, drIP = "11.1.0.0/24", "10.1.1.3"
		_, original := startWithHybridDestination("old", "old", subnet, subnet)
		oc := fakeOvn.controller
		store := oc.watchFactory.NodeInformer().GetStore()
		gwRoutes, err := hybridRoutesOnRouter(oc.nbClient, "GR_node1")
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "read the original gateway route")
		gomega.Expect(gwRoutes).To(gomega.HaveLen(1), "expect one gateway route for the original subnet")
		policies, err := hybridPolicies(oc.nbClient)
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "read the original policies")
		gomega.Expect(policies).To(gomega.HaveLen(2), "expect the inport and gateway policies")

		ginkgo.By("failing deletion while no other node claims the subnet")
		gomega.Expect(store.Delete(&original)).To(gomega.Succeed(), "withdraw the original node's claim")
		old := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: original.Name}}
		failed := &hybridCleanupFailureClient{Client: fakeOvn.nbClient}
		oc.nbClient = failed
		gomega.Expect(oc.deleteHoNodeEvent(old)).To(gomega.MatchError(gomega.ContainSubstring("injected hybrid overlay cleanup failure")),
			"reject the first cleanup transaction")
		removed := failed.removedRouterReferences()
		gomega.Expect(removed["static_routes"]).To(gomega.ContainElement(ovsdb.UUID{GoUUID: gwRoutes[0].UUID}),
			"the first attempt should remove the gateway route")
		gomega.Expect(removed["policies"]).To(gomega.ConsistOf(ovsdb.UUID{GoUUID: policies[0].UUID}, ovsdb.UUID{GoUUID: policies[1].UUID}),
			"the first attempt should remove both the inport and gateway policies")

		ginkgo.By("publishing the replacement's claim before retrying deletion")
		replacement := newTestHONode("replacement", subnet, "")
		gomega.Expect(store.Add(&replacement)).To(gomega.Succeed(), "publish the replacement node")
		oc.nbClient = fakeOvn.nbClient
		if policyOnly {
			oc.nbClient = &hybridCleanupFailureClient{Client: fakeOvn.nbClient, failTable: nbdb.LogicalRouterStaticRouteTable}
		}
		err = oc.ReconcileNode(context.Background(), nil, &replacement, nil, nil)
		if policyOnly {
			gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("injected hybrid overlay cleanup failure")),
				"interrupt replacement setup after the policies but before the cluster route")
			oc.nbClient = fakeOvn.nbClient
		} else {
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "program the replacement before retrying the old node")
		}
		for range 2 {
			gomega.Expect(oc.deleteHoNodeEvent(old)).To(gomega.Succeed(), "retry deleting the old node by name")
			if policyOnly {
				gomega.Eventually(hybridRoutesOnRouter, hybridMonitorTimeout).WithArguments(oc.nbClient, types.OVNClusterRouter).Should(gomega.BeEmpty(),
					"only the old node had a cluster route")
				gomega.Eventually(hybridRoutesOnRouter, hybridMonitorTimeout).WithArguments(oc.nbClient, "GR_node1").Should(gomega.ConsistOf(gomega.HaveField("IPPrefix", subnet)),
					"the replacement's policy still needs the gateway route")
				expectHybridPolicies(oc.nbClient, replacement.Name, subnet, drIP)
			} else {
				expectHybridRoutesAndPolicies(oc.nbClient, replacement.Name, subnet, drIP)
			}
		}
	},
		ginkgo.Entry("replacement setup completed", false),
		ginkgo.Entry("replacement has only its policy", true),
	)

	ginkgo.DescribeTable("preserves working hybrid routes and policies across a controller restart", func(destination, oldSuffix string) {
		const subnet = "11.1.0.0/24"
		local, current := startWithHybridDestination(destination, oldSuffix, subnet, subnet)
		oc := fakeOvn.controller
		policies := func() ([]*nbdb.LogicalRouterPolicy, error) {
			return libovsdbops.FindALogicalRouterPoliciesWithPredicate(oc.nbClient, types.OVNClusterRouter, func(*nbdb.LogicalRouterPolicy) bool { return true })
		}
		beforeRoutes := map[string][]*nbdb.LogicalRouterStaticRoute{}
		for _, router := range []string{types.OVNClusterRouter, "GR_node1"} {
			routes, err := hybridRoutesOnRouter(oc.nbClient, router)
			gomega.Expect(err).NotTo(gomega.HaveOccurred(), "read routes on %s before restart", router)
			gomega.Expect(routes).To(gomega.HaveLen(1), "expect one hybrid route on %s", router)
			beforeRoutes[router] = routes
		}
		beforePolicies, err := policies()
		gomega.Expect(err).NotTo(gomega.HaveOccurred(), "read source and gateway policies before restart")
		gomega.Expect(beforePolicies).To(gomega.HaveLen(2), "expect the source and gateway policies before restart")

		gomega.Expect(oc.SyncNodes([]*corev1.Node{&local, &current})).To(gomega.Succeed(), "sync nodes on restart")
		gomega.Expect(oc.ReconcileNode(context.Background(), nil, &current, nil, nil)).To(gomega.Succeed(), "bootstrap the hybrid destination")
		for router, original := range beforeRoutes {
			gomega.Eventually(func() ([]*nbdb.LogicalRouterStaticRoute, error) {
				return hybridRoutesOnRouter(oc.nbClient, router)
			}, hybridMonitorTimeout).Should(gomega.ConsistOf(original), "preserve the original route and UUID on %s", router)
		}
		gomega.Eventually(policies, hybridMonitorTimeout).Should(gomega.ConsistOf(beforePolicies), "reuse both policies with their original UUIDs")
	},
		ginkgo.Entry("per-node routes", "windows", "windows"),
		ginkgo.Entry("legacy records for a node named cluster", "cluster", ""),
		ginkgo.Entry("suffixed records for a node named cluster", "cluster", "cluster"),
	)

	ginkgo.It("replaces a hybrid subnet that changes between discovery and the first node event", func() {
		const oldSubnet, newSubnet = "11.1.0.0/24", "11.1.1.0/24"
		local, current := startWithHybridDestination("windows", "windows", oldSubnet, newSubnet)
		original := newTestHONode(current.Name, oldSubnet, "")
		oc := fakeOvn.controller
		gomega.Expect(oc.SyncNodes([]*corev1.Node{&local, &original})).To(gomega.Succeed(), "discover the original subnet")
		expectHybridRoutesAndPolicies(oc.nbClient, current.Name, oldSubnet, "10.1.1.3")
		gomega.Expect(oc.ReconcileNode(context.Background(), nil, &current, nil, nil)).To(gomega.Succeed(),
			"reconcile the updated subnet without a previous event")
		expectHybridRoutesAndPolicies(oc.nbClient, current.Name, newSubnet, "10.1.1.3")
	})

	ginkgo.DescribeTable("replaces the old subnet when a failed move to OVN is reverted", func(destination, oldSuffix string) {
		const oldSubnet, newSubnet = "11.1.0.0/24", "11.1.1.0/24"
		_, current := startWithHybridDestination(destination, oldSuffix, oldSubnet, newSubnet)
		oc := fakeOvn.controller
		gomega.Expect(oc.lsManager.AddNoHostSubnetSwitch(destination)).To(gomega.Succeed(), "register the original hybrid switch")
		original := newTestHONode(destination, oldSubnet, "")
		managed := newTestNode(destination, "linux", "", "", "")
		oc.nbClient = &hybridCleanupFailureClient{Client: fakeOvn.nbClient}
		err := oc.ReconcileNode(context.Background(), &original, &managed, nil, nil)
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("injected hybrid overlay cleanup failure")),
			"the move to OVN must stop before setup when route cleanup fails")

		oc.nbClient = fakeOvn.nbClient
		gomega.Expect(oc.ReconcileNode(context.Background(), &managed, &current, nil, nil)).To(gomega.Succeed(), "return to hybrid overlay")
		expectHybridRoutesAndPolicies(oc.nbClient, destination, newSubnet, "10.1.1.3")
	},
		ginkgo.Entry("per-node routes", "windows", "windows"),
		ginkgo.Entry("legacy records for a node named cluster", "cluster", ""),
	)

	ginkgo.DescribeTable("removes destination routes atomically and preserves other nodes",
		func(ipFamily, subnet, otherSubnet, gatewayTarget string, policyOnly bool) {
			drIP, otherDRIP, gatewayIP, clusterIP := "10.1.1.3", "10.1.2.3", "100.64.0.2", "100.64.0.1"
			if ipFamily == "ip6" {
				drIP, otherDRIP, gatewayIP, clusterIP = "fd10::3", "fd10:0:0:1::3", "fd98::2", "fd98::1"
			}
			cluster := &nbdb.LogicalRouter{UUID: "cluster-UUID", Name: types.OVNClusterRouter}
			gateway := &nbdb.LogicalRouter{UUID: "gateway-UUID", Name: "GR_node1"}
			data := []libovsdbtest.TestData{cluster, gateway}
			expectedCluster, expectedGateway := cluster.DeepCopy(), gateway.DeepCopy()
			expected := []libovsdbtest.TestData{expectedCluster, expectedGateway}
			var deletedPolicies, deletedRoutes []ovsdb.UUID
			addPolicy := func(target string, policy *nbdb.LogicalRouterPolicy) {
				cluster.Policies = append(cluster.Policies, policy.UUID)
				data = append(data, policy)
				if target == "windows" {
					deletedPolicies = append(deletedPolicies, ovsdb.UUID{GoUUID: policy.UUID})
				} else {
					expectedCluster.Policies = append(expectedCluster.Policies, policy.UUID)
					expected = append(expected, policy)
				}
			}
			for _, target := range []string{"windows", "windows-extra"} {
				prefix := subnet
				if target != "windows" {
					prefix = otherSubnet
				}
				policy := &nbdb.LogicalRouterPolicy{
					UUID: uuid.NewString(), Priority: types.HybridOverlaySubnetPriority, Action: "reroute",
					Match:    fmt.Sprintf(`inport == "rtos-node1" && %s.dst == %s`, ipFamily, prefix),
					Nexthops: []string{drIP}, ExternalIDs: map[string]string{"name": "hybrid-subnet-node1:" + target},
				}
				addPolicy(target, policy)
				// Setup updates one gateway policy per source. Its match
				// depends on which destination was programmed last.
				if target == gatewayTarget {
					gatewayPolicy := policy.DeepCopy()
					gatewayPolicy.UUID = uuid.NewString()
					gatewayPolicy.Match = fmt.Sprintf("%s.src == %s && %s.dst == %s", ipFamily, gatewayIP, ipFamily, prefix)
					gatewayPolicy.ExternalIDs = map[string]string{"name": "hybrid-subnet-node1-gr"}
					addPolicy(target, gatewayPolicy)
				}
				if policyOnly && target == "windows" {
					continue
				}
				route := &nbdb.LogicalRouterStaticRoute{
					UUID: uuid.NewString(), IPPrefix: prefix, Nexthop: drIP,
					ExternalIDs: map[string]string{"name": "hybrid-subnet-node1:" + target},
				}
				gatewayRoute := route.DeepCopy()
				gatewayRoute.UUID = uuid.NewString()
				gatewayRoute.Nexthop = clusterIP
				gatewayRoute.ExternalIDs = map[string]string{"name": "hybrid-subnet-node1-gr"}
				cluster.StaticRoutes = append(cluster.StaticRoutes, route.UUID)
				gateway.StaticRoutes = append(gateway.StaticRoutes, gatewayRoute.UUID)
				data = append(data, route, gatewayRoute)
				if target == "windows" {
					deletedRoutes = []ovsdb.UUID{{GoUUID: route.UUID}, {GoUUID: gatewayRoute.UUID}}
				} else {
					expectedCluster.StaticRoutes = []string{route.UUID}
					expectedGateway.StaticRoutes = []string{gatewayRoute.UUID}
					expected = append(expected, route, gatewayRoute)
				}
			}
			// The source named node1-gr uses the same name as node1's gateway
			// records. Neither its cluster route nor its inport policy is a gateway.
			otherPolicy := &nbdb.LogicalRouterPolicy{
				UUID: "other-source-policy-UUID", Priority: types.HybridOverlaySubnetPriority, Action: "reroute",
				Match:    fmt.Sprintf(`inport == "rtos-node1-gr" && %s.dst == %s`, ipFamily, subnet),
				Nexthops: []string{otherDRIP}, ExternalIDs: map[string]string{"name": "hybrid-subnet-node1-gr"},
			}
			otherRoute := &nbdb.LogicalRouterStaticRoute{
				UUID: "other-source-route-UUID", IPPrefix: subnet, Nexthop: otherDRIP,
				ExternalIDs: map[string]string{"name": "hybrid-subnet-node1-gr"},
			}
			cluster.Policies = append(cluster.Policies, otherPolicy.UUID)
			cluster.StaticRoutes = append(cluster.StaticRoutes, otherRoute.UUID)
			data = append(data, otherPolicy, otherRoute)
			expectedCluster.Policies = append(expectedCluster.Policies, otherPolicy.UUID)
			expectedCluster.StaticRoutes = append(expectedCluster.StaticRoutes, otherRoute.UUID)
			expected = append(expected, otherPolicy, otherRoute)
			// A different feature's policy to the same subnet must not be removed.
			unrelated := &nbdb.LogicalRouterPolicy{
				UUID: "unrelated-policy-UUID", Priority: types.HybridOverlaySubnetPriority, Action: "allow",
				Match: fmt.Sprintf("%s.dst == %s", ipFamily, subnet), ExternalIDs: map[string]string{"name": "unrelated"},
			}
			cluster.Policies = append(cluster.Policies, unrelated.UUID)
			data = append(data, unrelated)
			expectedCluster.Policies = append(expectedCluster.Policies, unrelated.UUID)
			expected = append(expected, unrelated)
			fakeOvn.startWithDBSetup(libovsdbtest.TestSetup{NBData: data})
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "windows"}}

			ginkgo.By("retaining discovery records when the cleanup transaction fails")
			failed := &hybridCleanupFailureClient{Client: fakeOvn.nbClient}
			fakeOvn.controller.nbClient = failed
			gomega.Expect(fakeOvn.controller.deleteHoNodeEvent(node)).To(gomega.MatchError(gomega.ContainSubstring("injected hybrid overlay cleanup failure")),
				"surface the failed cleanup transaction")
			removed := failed.removedRouterReferences()
			gomega.Expect(removed["policies"]).To(gomega.ConsistOf(deletedPolicies), "remove the destination policies in the attempted transaction")
			gomega.Expect(removed["static_routes"]).To(gomega.ConsistOf(deletedRoutes), "remove both route references in that same transaction")
			gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData(data), "retain all discovery records for the next attempt")
			fakeOvn.controller.nbClient = fakeOvn.nbClient

			ginkgo.By("deleting from a name-only node even when neither node exists in the informer")
			for range 2 {
				gomega.Expect(fakeOvn.controller.ReconcileNode(context.Background(), node, nil, nil, nil)).To(gomega.Succeed(),
					"delete the hybrid destination using only its name")
				gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData(expected), "preserve routes and policies for the other destination")
			}
		},
		ginkgo.Entry("IPv4 gateway policy matches the deleted node", "ip4", "11.1.0.0/24", "11.1.1.0/24", "windows", false),
		ginkgo.Entry("IPv6 gateway policy matches the deleted node", "ip6", "fd11::/64", "fd11:0:0:1::/64", "windows", false),
		ginkgo.Entry("IPv6 gateway policy matches the surviving node", "ip6", "fd11::/64", "fd11:0:0:1::/64", "windows-extra", false),
		ginkgo.Entry("partial setup before routes exist", "ip4", "11.1.0.0/24", "11.1.1.0/24", "windows", true),
	)

	ginkgo.DescribeTable("removes source-node bindings without a DRIP and preserves similarly named nodes", func(deletedSource, ipFamily, subnet string) {
		drIP, gatewayIP, clusterIP := "10.1.1.3", "100.64.0.2", "100.64.0.1"
		if ipFamily == "ip6" {
			drIP, gatewayIP, clusterIP = "fd10::3", "fd98::2", "fd98::1"
		}
		cluster := &nbdb.LogicalRouter{UUID: "cluster-UUID", Name: types.OVNClusterRouter}
		expectedCluster := cluster.DeepCopy()
		data := []libovsdbtest.TestData{cluster}
		expected := []libovsdbtest.TestData{expectedCluster}
		for _, source := range []string{"node1", "node10", "node1-extra", "node1-gr"} {
			policy := &nbdb.LogicalRouterPolicy{
				UUID: source + "-policy-UUID", Priority: types.HybridOverlaySubnetPriority, Action: "reroute",
				Match:    fmt.Sprintf(`inport == "rtos-%s" && %s.dst == %s`, source, ipFamily, subnet),
				Nexthops: []string{drIP}, ExternalIDs: map[string]string{"name": "hybrid-subnet-" + source},
			}
			gatewayPolicy := policy.DeepCopy()
			gatewayPolicy.UUID = source + "-gateway-policy-UUID"
			gatewayPolicy.Match = fmt.Sprintf("%s.src == %s && %s.dst == %s", ipFamily, gatewayIP, ipFamily, subnet)
			gatewayPolicy.ExternalIDs = map[string]string{"name": "hybrid-subnet-" + source + "-gr"}
			route := &nbdb.LogicalRouterStaticRoute{
				UUID: source + "-route-UUID", IPPrefix: subnet, Nexthop: drIP,
				ExternalIDs: map[string]string{"name": "hybrid-subnet-" + source},
			}
			gatewayRoute := route.DeepCopy()
			gatewayRoute.UUID = source + "-gateway-route-UUID"
			gatewayRoute.Nexthop = clusterIP
			gatewayRoute.ExternalIDs = map[string]string{"name": "hybrid-subnet-" + source + "-gr"}
			gateway := &nbdb.LogicalRouter{UUID: source + "-gateway-UUID", Name: "GR_" + source, StaticRoutes: []string{gatewayRoute.UUID}}
			cluster.Policies = append(cluster.Policies, policy.UUID, gatewayPolicy.UUID)
			cluster.StaticRoutes = append(cluster.StaticRoutes, route.UUID)
			data = append(data, policy, gatewayPolicy, route, gatewayRoute, gateway)
			if source != deletedSource {
				expected = append(expected, policy, gatewayPolicy, route, gatewayRoute, gateway)
				expectedCluster.Policies = append(expectedCluster.Policies, policy.UUID, gatewayPolicy.UUID)
				expectedCluster.StaticRoutes = append(expectedCluster.StaticRoutes, route.UUID)
			} else {
				expectedGateway := gateway.DeepCopy()
				expectedGateway.StaticRoutes = nil
				expected = append(expected, expectedGateway)
			}
			for i, ip := range []string{"10.1.1.3", "fd10::3"} {
				binding := &nbdb.StaticMACBinding{UUID: fmt.Sprintf("%s-binding-%d-UUID", source, i),
					LogicalPort: "rtos-" + source, IP: ip, MAC: "0a:58:0a:01:01:03", OverrideDynamicMAC: true}
				data = append(data, binding)
				if source != deletedSource {
					expected = append(expected, binding)
				}
			}
		}
		fakeOvn.startWithDBSetup(libovsdbtest.TestSetup{NBData: data})
		for range 2 {
			gomega.Expect(fakeOvn.controller.deleteHybridOverlayPort(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: deletedSource}})).To(gomega.Succeed(),
				"remove hybrid bindings for %s without a DRIP annotation", deletedSource)
			gomega.Eventually(fakeOvn.nbClient, hybridMonitorTimeout).Should(libovsdbtest.HaveData(expected), "preserve other sources when removing %s", deletedSource)
		}
	},
		ginkgo.Entry("IPv4 base-name collision", "node1", "ip4", "11.1.0.0/16"),
		ginkgo.Entry("IPv4 gateway-name collision", "node1-gr", "ip4", "11.1.0.0/16"),
		ginkgo.Entry("IPv6 base-name collision", "node1", "ip6", "fd11::/64"),
		ginkgo.Entry("IPv6 gateway-name collision", "node1-gr", "ip6", "fd11::/64"),
	)
})
