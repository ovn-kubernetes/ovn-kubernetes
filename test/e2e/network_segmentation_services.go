// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	nadclient "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/clientset/versioned/typed/k8s.cni.cncf.io/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/feature"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/images"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider"
	infraapi "github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider/api"

	kapi "k8s.io/api/core/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
	e2eendpointslice "k8s.io/kubernetes/test/e2e/framework/endpointslice"
	e2ekubectl "k8s.io/kubernetes/test/e2e/framework/kubectl"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	e2eservice "k8s.io/kubernetes/test/e2e/framework/service"
	utilnet "k8s.io/utils/net"
)

var _ = Describe("Network Segmentation: services", feature.NetworkSegmentation, func() {

	f := wrappedTestFramework("udn-services")
	f.SkipNamespaceCreation = true

	Context("on a user defined primary network", func() {
		const (
			nadName                      = "tenant-red"
			servicePort                  = 88
			serviceTargetPort            = 80
			userDefinedNetworkIPv4Subnet = "172.16.0.0/16" // first subnet in private range 172.16.0.0/12 (rfc1918)
			userDefinedNetworkIPv6Subnet = "2014:100:200::0/60"
			customL2IPv4Gateway          = "172.16.0.3"
			customL2IPv6Gateway          = "2014:100:200::3"
			customL2IPv4ReservedCIDR     = "172.16.1.0/24"
			customL2IPv6ReservedCIDR     = "2014:100:200::100/120"
			customL2IPv4InfraCIDR        = "172.16.0.0/30"
			customL2IPv6InfraCIDR        = "2014:100:200::/122"
		)

		var (
			cs        clientset.Interface
			nadClient nadclient.K8sCniCncfIoV1Interface
		)

		BeforeEach(func() {
			cs = f.ClientSet

			var err error
			nadClient, err = nadclient.NewForConfig(f.ClientConfig())
			Expect(err).NotTo(HaveOccurred())
			namespace, err := f.CreateNamespace(context.TODO(), f.BaseName, map[string]string{
				"e2e-framework":           f.BaseName,
				RequiredUDNNamespaceLabel: "",
			})
			f.Namespace = namespace
			Expect(err).NotTo(HaveOccurred())
		})

		It("replays NodePort programming when a namespace joins an active primary network", func() {
			ctx := context.Background()
			lateNamespace := f.Namespace.Name + "-late"
			_, err := cs.CoreV1().Namespaces().Create(ctx, &v1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: lateNamespace,
					Labels: map[string]string{
						RequiredUDNNamespaceLabel: "",
					},
				},
			}, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				Expect(cs.CoreV1().Namespaces().Delete(ctx, lateNamespace, metav1.DeleteOptions{})).To(Succeed())
			})

			jig := e2eservice.NewTestJig(cs, lateNamespace, "late-udn-service")
			service, err := jig.CreateUDPService(ctx, func(s *v1.Service) {
				policy := v1.IPFamilyPolicyPreferDualStack
				s.Spec.IPFamilyPolicy = &policy
				s.Spec.Ports = []v1.ServicePort{{
					Name:       "udp",
					Protocol:   v1.ProtocolUDP,
					Port:       servicePort,
					TargetPort: intstr.FromInt(serviceTargetPort),
				}}
				s.Spec.Type = v1.ServiceTypeNodePort
			})
			Expect(err).NotTo(HaveOccurred())

			cudnName := randomNetworkMetaName()
			cleanupManifest, err := createManifest("", newPrimaryClusterUDNManifest(cs, cudnName, f.Namespace.Name))
			DeferCleanup(cleanupManifest)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				Expect(cs.CoreV1().Services(lateNamespace).Delete(ctx, service.Name, metav1.DeleteOptions{})).To(Succeed())
				for _, namespace := range []string{f.Namespace.Name, lateNamespace} {
					Expect(cs.CoreV1().Pods(namespace).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{})).To(Succeed())
				}
				_, err := e2ekubectl.RunKubectl("", "delete", "clusteruserdefinednetwork", cudnName, "--wait", "--timeout=120s")
				Expect(err).NotTo(HaveOccurred())
			})

			Eventually(clusterUserDefinedNetworkReadyFunc(ctx, f.DynamicClient, cudnName), 30*time.Second, time.Second).Should(Succeed())
			nodes, err := e2enode.GetBoundedReadySchedulableNodes(ctx, cs, 1)
			Expect(err).NotTo(HaveOccurred())
			Expect(nodes.Items).To(HaveLen(1))
			node := &nodes.Items[0]

			By("starting the primary network on the selected node")
			networkPod := e2epod.NewAgnhostPod(f.Namespace.Name, "network-start", nil, nil, nil)
			networkPod.Spec.NodeName = node.Name
			e2epod.NewPodClient(f).CreateSync(ctx, networkPod)

			By("adding the namespace with its existing Service to the running CUDN")
			patch := fmt.Sprintf(`[{"op":"add","path":"/spec/namespaceSelector/matchExpressions/0/values/-","value":%q}]`, lateNamespace)
			_, err = e2ekubectl.RunKubectl("", "patch", "clusteruserdefinednetwork", cudnName, "--type=json", "-p="+patch)
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() error {
				_, err := nadClient.NetworkAttachmentDefinitions(lateNamespace).Get(ctx, cudnName, metav1.GetOptions{})
				return err
			}, 30*time.Second, time.Second).Should(Succeed(), "the primary NAD should be created in the late namespace")

			By("creating a backend and client after the primary NAD arrives")
			serverPod := e2epod.NewAgnhostPod(
				lateNamespace, "service-backend", nil, nil,
				[]v1.ContainerPort{{ContainerPort: serviceTargetPort, Protocol: v1.ProtocolUDP}},
				"-c", fmt.Sprintf(`
set -xe
iface=ovn-udn1
ips=$(ip -o addr show dev $iface | grep global | awk '{print $4}' | cut -d/ -f1 | paste -sd, -)
./agnhost netexec --udp-port=%d --udp-listen-addresses=$ips
`, serviceTargetPort))
			serverPod.Spec.Containers[0].Command = []string{"/bin/bash"}
			serverPod.Labels = jig.Labels
			serverPod.Spec.NodeName = node.Name
			serverPod = e2epod.PodClientNS(f, lateNamespace).CreateSync(ctx, serverPod)

			clientPod := e2epod.NewAgnhostPod(lateNamespace, "service-client", nil, nil, nil)
			clientPod.Spec.NodeName = node.Name
			clientPod = e2epod.PodClientNS(f, lateNamespace).CreateSync(ctx, clientPod)

			service, err = cs.CoreV1().Services(lateNamespace).Get(ctx, service.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			checkConnectionToNodePort(f, clientPod, service, node, "local node", serverPod.Name)
		})

		DescribeTable(
			// The test creates a client and nodeport service in a UDN backed by one pod and similarly
			// a nodeport service and a client in the default network. We expect ClusterIPs to be
			// reachable only within the same network. We expect NodePort services to be exposed
			// to all networks.
			// We verify the following scenarios:
			// - UDN client --> UDN service, with backend pod and client running on the same node:
			//   + clusterIP succeeds
			//   + nodeIP:nodePort works, when we only target the local node
			//
			// - UDN client --> UDN service, with backend pod and client running on different nodes:
			//   + clusterIP succeeds
			//   + nodeIP:nodePort succeeds, when we only target the local node
			//
			// - default-network client --> UDN service:
			//   + clusterIP fails
			//   + nodeIP:nodePort fails FOR NOW, when we only target the local node
			//
			// -  UDN service --> default-network:
			//   + clusterIP fails
			//   + nodeIP:nodePort fails FOR NOW, when we only target the local node

			"should be reachable through their cluster IP, node port and load balancer",
			func(
				netConfigParams networkAttachmentConfigParams,
			) {
				namespace := f.Namespace.Name
				jig := e2eservice.NewTestJig(cs, namespace, "udn-service")

				dynamicUDNEnabled := isDynamicUDNEnabled()

				By("Selecting 3 schedulable nodes")
				nodes, err := e2enode.GetBoundedReadySchedulableNodes(context.TODO(), f.ClientSet, 3)
				Expect(err).NotTo(HaveOccurred())
				Expect(len(nodes.Items)).To(BeNumerically(">", 2))

				By("Selecting nodes for pods and service")
				serverPodNodeName := nodes.Items[0].Name
				clientNode := nodes.Items[1].Name // when client runs on a different node than the server

				By("Creating the attachment configuration")
				netConfig := newNetworkAttachmentConfig(netConfigParams)
				netConfig.namespace = f.Namespace.Name
				_, err = nadClient.NetworkAttachmentDefinitions(f.Namespace.Name).Create(
					context.Background(),
					generateNAD(netConfig, f.ClientSet),
					metav1.CreateOptions{},
				)
				Expect(err).NotTo(HaveOccurred())

				By(fmt.Sprintf("Creating a UDN LoadBalancer service"))
				policy := v1.IPFamilyPolicyPreferDualStack
				udnService, err := jig.CreateUDPService(context.TODO(), func(s *v1.Service) {
					s.Spec.Ports = []v1.ServicePort{
						{
							Name:       "udp",
							Protocol:   v1.ProtocolUDP,
							Port:       servicePort,
							TargetPort: intstr.FromInt(serviceTargetPort),
						},
					}
					s.Spec.Type = v1.ServiceTypeLoadBalancer
					s.Spec.IPFamilyPolicy = &policy
				})
				framework.ExpectNoError(err)

				By("Wait for UDN LoadBalancer Ingress to pop up")
				udnService, err = jig.WaitForLoadBalancer(context.TODO(), 180*time.Second)
				framework.ExpectNoError(err)

				By("Creating a UDN backend pod")
				udnServerPod := e2epod.NewAgnhostPod(
					namespace, "backend-pod", nil, nil,
					[]v1.ContainerPort{
						{ContainerPort: (serviceTargetPort), Protocol: "UDP"}},
					"-c",
					fmt.Sprintf(`
set -xe
iface=ovn-udn1
ips=$(ip -o addr show dev $iface| grep global |awk '{print $4}' | cut -d/ -f1 | paste -sd, -)
./agnhost netexec --udp-port=%d --udp-listen-addresses=$ips
`, serviceTargetPort))
				udnServerPod.Spec.Containers[0].Command = []string{"/bin/bash"}

				udnServerPod.Labels = jig.Labels
				udnServerPod.Spec.NodeName = serverPodNodeName
				udnServerPod = e2epod.NewPodClient(f).CreateSync(context.TODO(), udnServerPod)

				By(fmt.Sprintf("Creating a UDN client pod on the same node (%s)", udnServerPod.Spec.NodeName))
				udnClientPod := e2epod.NewAgnhostPod(namespace, "udn-client", nil, nil, nil)
				udnClientPod.Spec.NodeName = udnServerPod.Spec.NodeName
				udnClientPod = e2epod.NewPodClient(f).CreateSync(context.TODO(), udnClientPod)

				// UDN -> UDN
				By("Connect to the UDN service cluster IP from the UDN client pod on the same node")
				checkConnectionToClusterIPs(f, udnClientPod, udnService, udnServerPod.Name)
				By("Connect to the UDN service nodePort on all 3 nodes from the UDN client pod")
				checkConnectionToLoadBalancers(f, udnClientPod, udnService, udnServerPod.Name)
				checkConnectionToNodePort(f, udnClientPod, udnService, &nodes.Items[0], "endpoint node", udnServerPod.Name)
				if !dynamicUDNEnabled {
					checkConnectionToNodePort(f, udnClientPod, udnService, &nodes.Items[1], "other node", udnServerPod.Name)
					checkConnectionToNodePort(f, udnClientPod, udnService, &nodes.Items[2], "other node", udnServerPod.Name)
				}
				By(fmt.Sprintf("Creating a UDN client pod on a different node (%s)", clientNode))
				udnClientPod2 := e2epod.NewAgnhostPod(namespace, "udn-client2", nil, nil, nil)
				udnClientPod2.Spec.NodeName = clientNode
				udnClientPod2 = e2epod.NewPodClient(f).CreateSync(context.TODO(), udnClientPod2)

				By("Connect to the UDN service from the UDN client pod on a different node")
				checkConnectionToClusterIPs(f, udnClientPod2, udnService, udnServerPod.Name)
				checkConnectionToLoadBalancers(f, udnClientPod2, udnService, udnServerPod.Name)
				checkConnectionToNodePort(f, udnClientPod2, udnService, &nodes.Items[1], "local node", udnServerPod.Name)
				checkConnectionToNodePort(f, udnClientPod2, udnService, &nodes.Items[0], "server node", udnServerPod.Name)
				if !dynamicUDNEnabled {
					checkConnectionToNodePort(f, udnClientPod2, udnService, &nodes.Items[2], "other node", udnServerPod.Name)
				}

				By("Connect to the UDN service from the UDN client external container")
				externalContainer := infraapi.ExternalContainer{Name: "frr"}
				if !dynamicUDNEnabled {
					checkConnectionToLoadBalancersFromExternalContainer(f, externalContainer, udnService, udnServerPod.Name)
				}
				checkConnectionToNodePortFromExternalContainer(externalContainer, udnService, &nodes.Items[0], "server node", udnServerPod.Name)
				if !dynamicUDNEnabled {
					checkConnectionToNodePortFromExternalContainer(externalContainer, udnService, &nodes.Items[1], "other node", udnServerPod.Name)
					checkConnectionToNodePortFromExternalContainer(externalContainer, udnService, &nodes.Items[2], "other node", udnServerPod.Name)
				}

				// Default network -> UDN
				// Check that it cannot connect
				By(fmt.Sprintf("Create a client pod in the default network on node %s", clientNode))
				defaultNetNamespace := &v1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name: f.Namespace.Name + "-default",
					},
				}
				f.AddNamespacesToDelete(defaultNetNamespace)
				_, err = cs.CoreV1().Namespaces().Create(context.Background(), defaultNetNamespace, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				defaultClient, err := createPod(f, "default-net-pod", clientNode, defaultNetNamespace.Name, []string{"sleep", "2000000"}, nil)
				Expect(err).NotTo(HaveOccurred())

				By("Verify the connection of the client in the default network to the UDN service")
				checkNoConnectionToClusterIPs(f, defaultClient, udnService)
				checkNoConnectionToLoadBalancers(f, defaultClient, udnService)
				checkNoConnectionToNodePort(f, defaultClient, udnService, &nodes.Items[1], "local node") // TODO change to checkConnectionToNodePort when we have full UDN support in ovnkube-node

				checkConnectionToNodePort(f, defaultClient, udnService, &nodes.Items[0], "server node", udnServerPod.Name)
				if !dynamicUDNEnabled {
					checkConnectionToNodePort(f, defaultClient, udnService, &nodes.Items[2], "other node", udnServerPod.Name)
				}

				// UDN -> Default network
				// Create a backend pod and service in the default network and verify that the client pod in the UDN
				// cannot reach it
				By(fmt.Sprintf("Creating a backend pod in the default network on node %s", serverPodNodeName))
				defaultLabels := map[string]string{"app": "default-app"}

				defaultServerPod, err := createPod(f, "backend-pod-default", serverPodNodeName,
					defaultNetNamespace.Name, []string{"/agnhost", "netexec", "--udp-port=" + fmt.Sprint(serviceTargetPort)}, defaultLabels,
					func(pod *v1.Pod) {
						pod.Spec.Containers[0].Ports = []v1.ContainerPort{{ContainerPort: (serviceTargetPort), Protocol: "UDP"}}
					})
				Expect(err).NotTo(HaveOccurred())

				By("create a node port service in the default network")
				defaultService := &v1.Service{
					ObjectMeta: metav1.ObjectMeta{Name: "service-default"},
					Spec: v1.ServiceSpec{
						Ports: []v1.ServicePort{
							{
								Name:       "udp-port",
								Port:       int32(servicePort),
								Protocol:   v1.ProtocolUDP,
								TargetPort: intstr.FromInt(serviceTargetPort),
							},
						},
						Selector:       defaultLabels,
						Type:           v1.ServiceTypeNodePort,
						IPFamilyPolicy: &policy,
					},
				}

				defaultService, err = f.ClientSet.CoreV1().Services(defaultNetNamespace.Name).Create(context.TODO(), defaultService, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())

				By("Verify the UDN client connection to the default network service")
				checkNoConnectionToLoadBalancers(f, udnClientPod2, defaultService)
				checkConnectionToNodePort(f, udnClientPod2, defaultService, &nodes.Items[0], "server node", defaultServerPod.Name)
				checkNoConnectionToNodePort(f, udnClientPod2, defaultService, &nodes.Items[1], "local node")
				checkConnectionToNodePort(f, udnClientPod2, defaultService, &nodes.Items[2], "other node", defaultServerPod.Name)
				checkNoConnectionToClusterIPs(f, udnClientPod2, defaultService)

				// Make sure that restarting OVNK after applying a UDN with an affected service won't result
				// in OVNK in CLBO state https://issues.redhat.com/browse/OCPBUGS-41499
				if netConfigParams.topology == "layer3" { // no need to run it for layer 2 as well
					By("Restart ovnkube-node on one node and verify that the new ovnkube-node pod goes to the running state")
					err = restartOVNKubeNodePod(cs, deploymentconfig.Get().OVNKubernetesNamespace(), clientNode)
					Expect(err).NotTo(HaveOccurred())
				}
			},

			Entry(
				"L3 primary UDN, cluster-networked pods, NodePort service",
				networkAttachmentConfigParams{
					name:     nadName,
					topology: "layer3",
					cidr:     primaryLayer3MultiCIDRs(),
					role:     "primary",
				},
			),
			Entry(
				"L2 primary UDN, cluster-networked pods, NodePort service",
				networkAttachmentConfigParams{
					name:     nadName,
					topology: "layer2",
					cidr:     joinStrings(userDefinedNetworkIPv4Subnet, userDefinedNetworkIPv6Subnet),
					role:     "primary",
				},
			),
			Entry(
				"L2 primary UDN with custom network, cluster-networked pods, NodePort service",
				networkAttachmentConfigParams{
					name:                nadName,
					topology:            "layer2",
					cidr:                joinStrings(userDefinedNetworkIPv4Subnet, userDefinedNetworkIPv6Subnet),
					role:                "primary",
					defaultGatewayIPs:   joinStrings(customL2IPv4Gateway, customL2IPv6Gateway),
					reservedCIDRs:       joinStrings(customL2IPv4ReservedCIDR, customL2IPv6ReservedCIDR),
					infrastructureCIDRs: joinStrings(customL2IPv4InfraCIDR, customL2IPv6InfraCIDR),
				},
			),
		)

		// This test validates service traffic policies on a primary UDN and
		// isolation between two different primary UDNs. The backend pod runs on
		// one node ("endpoint node"); clients run on the endpoint node and on a
		// different node.
		//   - InternalTrafficPolicy=Local: the ClusterIP is reachable only from a
		//     client co-located with the endpoint.
		//   - ExternalTrafficPolicy=Local: from outside the cluster the NodePort
		//     is reachable only on the node that hosts the endpoint.
		//   - A client on a different primary UDN cannot reach the service.
		DescribeTable(
			"should honor InternalTrafficPolicy=Local, ExternalTrafficPolicy=Local and isolate services across networks",
			func(netConfigParams networkAttachmentConfigParams) {
				namespace := f.Namespace.Name
				jig := e2eservice.NewTestJig(cs, namespace, "udn-svc-tp")

				By("Selecting 3 schedulable nodes")
				nodes, err := e2enode.GetBoundedReadySchedulableNodes(context.TODO(), cs, 3)
				Expect(err).NotTo(HaveOccurred())
				Expect(len(nodes.Items)).To(BeNumerically(">", 2))
				endpointNode := &nodes.Items[0]
				otherNode := &nodes.Items[1]
				thirdNode := &nodes.Items[2]

				By("Creating the UDN attachment configuration")
				netConfig := newNetworkAttachmentConfig(netConfigParams)
				netConfig.namespace = namespace
				_, err = nadClient.NetworkAttachmentDefinitions(namespace).Create(
					context.Background(),
					generateNAD(netConfig, cs),
					metav1.CreateOptions{},
				)
				Expect(err).NotTo(HaveOccurred())

				By("Creating a NodePort UDN service with InternalTrafficPolicy=Cluster and ExternalTrafficPolicy=Cluster")
				policy := v1.IPFamilyPolicyPreferDualStack
				udnService, err := jig.CreateUDPService(context.TODO(), func(s *v1.Service) {
					s.Spec.Ports = []v1.ServicePort{
						{
							Name:       "udp",
							Protocol:   v1.ProtocolUDP,
							Port:       servicePort,
							TargetPort: intstr.FromInt(serviceTargetPort),
						},
					}
					s.Spec.Type = v1.ServiceTypeNodePort
					s.Spec.ExternalTrafficPolicy = v1.ServiceExternalTrafficPolicyCluster
					s.Spec.IPFamilyPolicy = &policy
				})
				framework.ExpectNoError(err)

				By("Creating a UDN backend pod on the endpoint node")
				udnServerPod := e2epod.NewAgnhostPod(
					namespace, "backend-pod", nil, nil,
					[]v1.ContainerPort{
						{ContainerPort: (serviceTargetPort), Protocol: "UDP"}},
					"-c",
					fmt.Sprintf(`
set -xe
iface=ovn-udn1
ips=$(ip -o addr show dev $iface| grep global |awk '{print $4}' | cut -d/ -f1 | paste -sd, -)
./agnhost netexec --udp-port=%d --udp-listen-addresses=$ips
`, serviceTargetPort))
				udnServerPod.Spec.Containers[0].Command = []string{"/bin/bash"}
				udnServerPod.Labels = jig.Labels
				udnServerPod.Spec.NodeName = endpointNode.Name
				udnServerPod = e2epod.NewPodClient(f).CreateSync(context.TODO(), udnServerPod)

				By("Creating a UDN client pod on the endpoint node")
				clientSameNode := e2epod.NewAgnhostPod(namespace, "udn-client-same-node", nil, nil, nil)
				clientSameNode.Spec.NodeName = endpointNode.Name
				clientSameNode = e2epod.NewPodClient(f).CreateSync(context.TODO(), clientSameNode)

				By("Creating a UDN client pod on a different node")
				clientOtherNode := e2epod.NewAgnhostPod(namespace, "udn-client-other-node", nil, nil, nil)
				clientOtherNode.Spec.NodeName = otherNode.Name
				clientOtherNode = e2epod.NewPodClient(f).CreateSync(context.TODO(), clientOtherNode)

				By("Verifying the ClusterIP is reachable from both clients with InternalTrafficPolicy=Cluster")
				checkConnectionToClusterIPs(f, clientSameNode, udnService, udnServerPod.Name)
				checkConnectionToClusterIPs(f, clientOtherNode, udnService, udnServerPod.Name)

				By("Creating a second namespace on a different primary UDN")
				udnNamespace2, err := f.CreateNamespace(context.TODO(), f.BaseName+"-udn2", map[string]string{
					"e2e-framework":           f.BaseName,
					RequiredUDNNamespaceLabel: "",
				})
				Expect(err).NotTo(HaveOccurred())
				f.AddNamespacesToDelete(udnNamespace2)

				netConfig2Params := netConfigParams
				netConfig2Params.namespace = udnNamespace2.Name
				netConfig2Params.networkName = "" // generate a distinct network name so this is a different UDN
				netConfig2 := newNetworkAttachmentConfig(netConfig2Params)
				_, err = nadClient.NetworkAttachmentDefinitions(udnNamespace2.Name).Create(
					context.Background(),
					generateNAD(netConfig2, cs),
					metav1.CreateOptions{},
				)
				Expect(err).NotTo(HaveOccurred())

				By("Verifying a client on a different primary UDN cannot reach the service")
				otherNetClient, err := createPod(f, "other-udn-client", otherNode.Name, udnNamespace2.Name, []string{"sleep", "2000000"}, nil)
				Expect(err).NotTo(HaveOccurred())
				checkNoConnectionToClusterIPs(f, otherNetClient, udnService)

				By("Switching the service to InternalTrafficPolicy=Local")
				itpLocal := v1.ServiceInternalTrafficPolicyLocal
				udnService, err = jig.UpdateService(context.TODO(), func(s *v1.Service) {
					s.Spec.InternalTrafficPolicy = &itpLocal
				})
				framework.ExpectNoError(err)

				By("Verifying the ClusterIP is reachable only from the client co-located with the endpoint")
				checkConnectionToClusterIPs(f, clientSameNode, udnService, udnServerPod.Name)
				waitForNoConnectionToClusterIPs(f, clientOtherNode, udnService)

				By("Verifying the NodePort is reachable on endpoint and non-endpoint nodes with ExternalTrafficPolicy=Cluster")
				checkConnectionToNodePort(f, clientOtherNode, udnService, endpointNode, "endpoint node", udnServerPod.Name)
				checkConnectionToNodePort(f, clientOtherNode, udnService, otherNode, "non-endpoint node", udnServerPod.Name)

				By("Switching the service to ExternalTrafficPolicy=Local")
				udnService, err = jig.UpdateService(context.TODO(), func(s *v1.Service) {
					s.Spec.ExternalTrafficPolicy = v1.ServiceExternalTrafficPolicyLocal
				})
				framework.ExpectNoError(err)

				// ExternalTrafficPolicy=Local only affects traffic entering the cluster
				// from outside. Pod-to-NodePort traffic uses the switch VIP, which keeps
				// all endpoints, so a pod can still reach a local NodePort regardless of
				// the policy.
				By("Verifying the NodePort on the endpoint node is still reachable from a co-located pod")
				checkConnectionToNodePort(f, clientSameNode, udnService, endpointNode, "endpoint node", udnServerPod.Name)

				By("Creating a test-owned external client on the provider's primary network")
				providerCtx := infraprovider.Get().NewTestContext()
				providerPrimaryNetwork, err := infraprovider.Get().PrimaryNetwork()
				Expect(err).NotTo(HaveOccurred(), "provider primary network must be available")
				externalContainerPort := infraprovider.Get().GetExternalContainerPort()
				externalContainer, err := providerCtx.CreateExternalContainer(infraapi.ExternalContainer{
					Name:    "udn-svc-etp-ext-client",
					Image:   images.AgnHost(),
					Network: providerPrimaryNetwork,
					CmdArgs: httpServerContainerCmd(uint16(externalContainerPort)),
					ExtPort: externalContainerPort,
				})
				Expect(err).NotTo(HaveOccurred(), "external container must be created")

				By("Verifying the NodePort is reachable from outside the cluster only on the node that hosts the endpoint")
				checkConnectionToNodePortFromExternalContainer(externalContainer, udnService, endpointNode, "endpoint node", udnServerPod.Name)
				checkNoConnectionToNodePortFromExternalContainer(externalContainer, udnService, otherNode, "non-endpoint node")
				checkNoConnectionToNodePortFromExternalContainer(externalContainer, udnService, thirdNode, "non-endpoint node")
			},
			Entry(
				"L3 primary UDN",
				networkAttachmentConfigParams{
					name:     nadName,
					topology: "layer3",
					cidr:     primaryLayer3MultiCIDRs(),
					role:     "primary",
				},
			),
			Entry(
				"L2 primary UDN",
				networkAttachmentConfigParams{
					name:     nadName,
					topology: "layer2",
					cidr:     joinStrings(userDefinedNetworkIPv4Subnet, userDefinedNetworkIPv6Subnet),
					role:     "primary",
				},
			),
		)

		// This test validates that a ClusterIP service is reachable from a pod in
		// a different namespace that is attached to the same primary UDN (two NADs
		// in two namespaces sharing the same network name).
		DescribeTable(
			"should be reachable through its cluster IP from a pod in a different namespace attached to the same network",
			func(netConfigParams networkAttachmentConfigParams) {
				serverNamespace := f.Namespace.Name
				jig := e2eservice.NewTestJig(cs, serverNamespace, "udn-shared-nad-svc")

				By("Creating a second namespace that shares the same primary UDN")
				clientNamespace, err := f.CreateNamespace(context.TODO(), f.BaseName+"-client", map[string]string{
					"e2e-framework":           f.BaseName,
					RequiredUDNNamespaceLabel: "",
				})
				Expect(err).NotTo(HaveOccurred())
				f.AddNamespacesToDelete(clientNamespace)

				sharedNetworkName := "shared-" + netConfigParams.topology

				By("Creating the shared NAD in the server namespace")
				serverNetConfig := newNetworkAttachmentConfig(netConfigParams)
				serverNetConfig.namespace = serverNamespace
				serverNetConfig.networkName = sharedNetworkName
				_, err = nadClient.NetworkAttachmentDefinitions(serverNamespace).Create(
					context.Background(),
					generateNAD(serverNetConfig, cs),
					metav1.CreateOptions{},
				)
				Expect(err).NotTo(HaveOccurred())

				By("Creating the shared NAD in the client namespace")
				clientNetConfig := newNetworkAttachmentConfig(netConfigParams)
				clientNetConfig.namespace = clientNamespace.Name
				clientNetConfig.networkName = sharedNetworkName
				_, err = nadClient.NetworkAttachmentDefinitions(clientNamespace.Name).Create(
					context.Background(),
					generateNAD(clientNetConfig, cs),
					metav1.CreateOptions{},
				)
				Expect(err).NotTo(HaveOccurred())

				By("Creating a ClusterIP UDN service in the server namespace")
				policy := v1.IPFamilyPolicyPreferDualStack
				udnService, err := jig.CreateUDPService(context.TODO(), func(s *v1.Service) {
					s.Spec.Ports = []v1.ServicePort{
						{
							Name:       "udp",
							Protocol:   v1.ProtocolUDP,
							Port:       servicePort,
							TargetPort: intstr.FromInt(serviceTargetPort),
						},
					}
					s.Spec.Type = v1.ServiceTypeClusterIP
					s.Spec.IPFamilyPolicy = &policy
				})
				framework.ExpectNoError(err)

				By("Creating a UDN backend pod in the server namespace")
				udnServerPod := e2epod.NewAgnhostPod(
					serverNamespace, "backend-pod", nil, nil,
					[]v1.ContainerPort{
						{ContainerPort: (serviceTargetPort), Protocol: "UDP"}},
					"-c",
					fmt.Sprintf(`
set -xe
iface=ovn-udn1
ips=$(ip -o addr show dev $iface| grep global |awk '{print $4}' | cut -d/ -f1 | paste -sd, -)
./agnhost netexec --udp-port=%d --udp-listen-addresses=$ips
`, serviceTargetPort))
				udnServerPod.Spec.Containers[0].Command = []string{"/bin/bash"}
				udnServerPod.Labels = jig.Labels
				udnServerPod = e2epod.NewPodClient(f).CreateSync(context.TODO(), udnServerPod)

				By("Creating a client pod in the other namespace attached to the same network")
				clientPod, err := createPod(f, "client-pod", "", clientNamespace.Name, []string{"sleep", "2000000"}, nil)
				Expect(err).NotTo(HaveOccurred())

				By("Verifying the client in the other namespace can reach the ClusterIP service")
				checkConnectionToClusterIPs(f, clientPod, udnService, udnServerPod.Name)
			},
			Entry(
				"L3 primary UDN",
				networkAttachmentConfigParams{
					name:     nadName,
					topology: "layer3",
					cidr:     primaryLayer3MultiCIDRs(),
					role:     "primary",
				},
			),
			Entry(
				"L2 primary UDN",
				networkAttachmentConfigParams{
					name:     nadName,
					topology: "layer2",
					cidr:     joinStrings(userDefinedNetworkIPv4Subnet, userDefinedNetworkIPv6Subnet),
					role:     "primary",
				},
			),
		)

	})

})

// client netns -- veth --> host veth IP:NodePort -- Linux DNAT --> ClusterIP -- OVN --> backend
//
// On the return path, the ingress node's route to the client has MTU 1280.
// Its ICMP error must reach the backend, which can be on either node.
var _ = Describe("Service host-generated PMTUD", feature.Service, feature.NetworkSegmentation, func() {
	f := wrappedTestFramework("service-pmtud")
	const backendPort = 8443
	const responseBytes = 64 * 1024

	for _, family := range []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol} {
		familyFlag, subnetPrefix, hostPrefix := "-4", "/30", "/32"
		addrPrefix, counter := "192.168.231.", "IcmpInDestUnreachs"
		if family == v1.IPv6Protocol {
			familyFlag, subnetPrefix, hostPrefix = "-6", "/126", "/128"
			addrPrefix, counter = "fd00:1319:3655::", "Icmp6InPktTooBigs"
		}
		DescribeTable(fmt.Sprintf("delivers related ICMP errors to the TCP backend [%s]", family), func(ctx SpecContext, remoteBackend bool, hostVethIP, clientIP string) {
			if !isNetworkSegmentationEnabled() {
				Skip("requires network segmentation")
			}
			if family == v1.IPv4Protocol && !isIPv4Supported(f.ClientSet) || family == v1.IPv6Protocol && !isIPv6Supported(f.ClientSet) {
				Skip(fmt.Sprintf("requires %s", family))
			}
			nodes, err := e2enode.GetBoundedReadySchedulableNodes(ctx, f.ClientSet, 2)
			framework.ExpectNoError(err)
			ingressNode := nodes.Items[0].Name
			backendNode := ingressNode
			if remoteBackend {
				if len(nodes.Items) < 2 {
					Skip("cross-node backend requires two ready, schedulable nodes")
				}
				backendNode = nodes.Items[1].Name
			}
			provider := infraprovider.Get()
			run := func(args ...string) string {
				GinkgoHelper()
				out, err := provider.ExecK8NodeCommand(ingressNode, args)
				framework.ExpectNoError(err, "running %v on %s", args, ingressNode)
				return strings.TrimSpace(out)
			}

			if family == v1.IPv4Protocol && run("sysctl", "-n", "net.ipv4.icmp_errors_use_inbound_ifaddr") != "0" {
				Skip("requires route-based ICMP source selection to exercise the host masquerade flow")
			}

			By("connecting a client namespace directly to the ingress node")
			clientNS := f.Namespace.Name
			hostIf := fmt.Sprintf("pmtud-%.8s", f.Namespace.UID)
			run("ip", "netns", "add", clientNS)
			DeferCleanup(func() { run("ip", "netns", "del", clientNS) })
			run("ip", "link", "add", hostIf, "type", "veth", "peer", "name", "eth0", "netns", clientNS)
			// Remove the host route immediately, even if a socket still holds the namespace.
			DeferCleanup(func() { run("ip", "link", "del", hostIf) })
			run("ip", "link", "set", hostIf, "up")
			run("ip", "-n", clientNS, "link", "set", "eth0", "up")
			run("ip", familyFlag, "addr", "add", hostVethIP+subnetPrefix, "dev", hostIf)
			run("ip", "-n", clientNS, familyFlag, "addr", "add", clientIP+subnetPrefix, "dev", "eth0")
			// Keep the advertised MSS above the bottleneck even after lowering the host route MTU.
			run("ip", "-n", clientNS, familyFlag, "route", "add", hostVethIP+hostPrefix, "dev", "eth0", "advmss", "1360")
			if family == v1.IPv4Protocol {
				run("sysctl", "-w", "net.ipv4.conf."+hostIf+".forwarding=1")
			} else {
				run("sysctl", "-w", "net.ipv6.conf."+hostIf+".forwarding=1")
				run("sh", "-ec", `if [ -f "/proc/sys/net/ipv6/conf/$1/force_forwarding" ]; then sysctl -w "net.ipv6.conf.$1.force_forwarding=1"; fi`, "sh", hostIf)
			}

			By("serving a 64 KiB file through NodePort")
			backend := e2epod.NewAgnhostPod(f.Namespace.Name, "backend", nil, nil, nil, "-ec",
				fmt.Sprintf("dd if=/dev/zero of=/tmp/payload bs=%d count=1 && exec /agnhost test-webserver --port=%d", responseBytes, backendPort))
			backend.Spec.Containers[0].Command = []string{"/bin/sh"}
			backend.Spec.NodeName = backendNode
			backend.Labels = map[string]string{"app": "pmtud-backend"}
			backend = e2epod.NewPodClient(f).CreateSync(ctx, backend)
			probing, err := e2ekubectl.RunKubectl(f.Namespace.Name, "exec", backend.Name, "--", "sysctl", "-n", "net.ipv4.tcp_mtu_probing")
			framework.ExpectNoError(err)
			Expect(strings.TrimSpace(probing)).To(Equal("0"), "TCP black-hole probing must not mask a lost ICMP error")
			service, err := f.ClientSet.CoreV1().Services(f.Namespace.Name).Create(ctx, &v1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "pmtud"},
				Spec: v1.ServiceSpec{
					Type:       v1.ServiceTypeNodePort,
					IPFamilies: []v1.IPFamily{family},
					Selector:   backend.Labels,
					Ports:      []v1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(backendPort)}},
				},
			}, metav1.CreateOptions{})
			framework.ExpectNoError(err)
			framework.ExpectNoError(e2eendpointslice.WaitForEndpointCount(ctx, f.ClientSet, f.Namespace.Name, service.Name, 1))
			url := "http://" + net.JoinHostPort(hostVethIP, strconv.Itoa(int(service.Spec.Ports[0].NodePort))) + "/tmp/payload"
			download := func() (string, error) {
				out, err := provider.ExecK8NodeCommand(ingressNode, []string{"ip", "netns", "exec", clientNS,
					"curl", "-q", "--noproxy", "*", "--fail", "--silent", "--show-error", "--max-time", "20",
					"--output", "/dev/null", "--write-out", "%{size_download}", url})
				return strings.TrimSpace(out), err
			}
			By("downloading the full response before lowering the return-route MTU")
			Eventually(download, time.Minute, time.Second).Should(Equal(strconv.Itoa(responseBytes)))

			// A transfer can succeed if its segments already fit. Check for feedback in this backend's network namespace.
			pmtudErrors := func() uint64 {
				GinkgoHelper()
				var stats struct{ Kernel map[string]uint64 }
				out, err := e2ekubectl.RunKubectl(f.Namespace.Name, "exec", backend.Name, "--", "nstat", "-aszj", counter)
				framework.ExpectNoError(err)
				framework.ExpectNoError(json.Unmarshal([]byte(out), &stats))
				Expect(stats.Kernel).To(HaveKey(counter))
				return stats.Kernel[counter]
			}
			By("downloading the same response with a 1280-byte return-route MTU")
			run("ip", familyFlag, "route", "add", clientIP+hostPrefix, "dev", hostIf, "mtu", "1280")
			before := pmtudErrors()
			size, err := download()
			framework.ExpectNoError(err)
			Expect(size).To(Equal(strconv.Itoa(responseBytes)))
			Expect(pmtudErrors()).To(BeNumerically(">", before), "the backend must receive an ICMP error")
		},
			// Use separate connected subnets so both entries can run on the same ingress node.
			Entry("with a backend on the ingress node", false, addrPrefix+"1", addrPrefix+"2"),
			Entry("with a backend on another node", true, addrPrefix+"5", addrPrefix+"6"),
		)
	}
})

// TODO Once https://github.com/ovn-kubernetes/ovn-kubernetes/pull/4567 merges, use the vendored *TestJig.Run(), which tests
// the reachability of a service through its name and through its cluster IP. For now only test the cluster IP.

const OvnNodeIfAddr = "k8s.ovn.org/node-primary-ifaddr"

type primaryIfAddrAnnotation struct {
	IPv4 string `json:"ipv4,omitempty"`
	IPv6 string `json:"ipv6,omitempty"`
}

// ParseNodeHostIPDropNetMask returns the parsed host IP addresses found on a node's host CIDR annotation. Removes the mask.
func ParseNodeHostIPDropNetMask(node *kapi.Node) (sets.Set[string], error) {
	nodeIfAddrAnnotation, ok := node.Annotations[OvnNodeIfAddr]
	if !ok {
		return nil, newAnnotationNotSetError("%s annotation not found for node %q", OvnNodeIfAddr, node.Name)
	}
	nodeIfAddr := &primaryIfAddrAnnotation{}
	if err := json.Unmarshal([]byte(nodeIfAddrAnnotation), nodeIfAddr); err != nil {
		return nil, fmt.Errorf("failed to unmarshal annotation: %s for node %q, err: %v", OvnNodeIfAddr, node.Name, err)
	}

	var cfg []string
	if nodeIfAddr.IPv4 != "" {
		cfg = append(cfg, nodeIfAddr.IPv4)
	}
	if nodeIfAddr.IPv6 != "" {
		cfg = append(cfg, nodeIfAddr.IPv6)
	}
	if len(cfg) == 0 {
		return nil, fmt.Errorf("node: %q does not have any IP information set", node.Name)
	}

	for i, cidr := range cfg {
		ip, _, err := net.ParseCIDR(cidr)
		if err != nil || ip == nil {
			return nil, fmt.Errorf("failed to parse node host cidr: %v", err)
		}
		cfg[i] = ip.String()
	}
	return sets.New(cfg...), nil
}

func checkConnectionToAgnhostPod(f *framework.Framework, clientPod *v1.Pod, expectedOutput, cmd string) error {
	return wait.PollImmediate(200*time.Millisecond, 5*time.Second, func() (bool, error) {
		stdout, stderr, err2 := ExecShellInPodWithFullOutput(f, clientPod.Namespace, clientPod.Name, cmd)
		fmt.Printf("stdout=%s\n", stdout)
		fmt.Printf("stderr=%s\n", stderr)
		fmt.Printf("err=%v\n", err2)

		if stderr != "" {
			return false, fmt.Errorf("stderr=%s", stderr)
		}

		if err2 != nil {
			return false, err2
		}
		return stdout == expectedOutput, nil
	})
}

func checkNoConnectionToAgnhostPod(f *framework.Framework, clientPod *v1.Pod, cmd string) error {
	err := wait.PollImmediate(500*time.Millisecond, 2*time.Second, func() (bool, error) {
		stdout, stderr, err2 := ExecShellInPodWithFullOutput(f, clientPod.Namespace, clientPod.Name, cmd)
		fmt.Printf("stdout=%s\n", stdout)
		fmt.Printf("stderr=%s\n", stderr)
		fmt.Printf("err=%v\n", err2)

		if stderr != "" {
			return false, nil
		}

		if err2 != nil {
			return false, err2
		}
		if stdout != "" {
			return true, fmt.Errorf("Connection unexpectedly succeeded. Stdout: %s\n", stdout)
		}
		return false, nil
	})

	if err != nil {
		if wait.Interrupted(err) {
			// The timeout occurred without the connection succeeding, which is what we expect
			return nil
		}
		return err
	}
	return fmt.Errorf("Error: %s/%s was able to connect (cmd=%s) ", clientPod.Namespace, clientPod.Name, cmd)
}

func checkConnectionToClusterIPs(f *framework.Framework, clientPod *v1.Pod, service *v1.Service, expectedOutput string) {
	checkConnectionOrNoConnectionToClusterIPs(f, clientPod, service, expectedOutput, true)
}

func checkNoConnectionToClusterIPs(f *framework.Framework, clientPod *v1.Pod, service *v1.Service) {
	checkConnectionOrNoConnectionToClusterIPs(f, clientPod, service, "", false)
}

func checkConnectionOrNoConnectionToClusterIPs(f *framework.Framework, clientPod *v1.Pod, service *v1.Service, expectedOutput string, shouldConnect bool) {
	var err error
	servicePort := service.Spec.Ports[0].Port
	notStr := ""
	if !shouldConnect {
		notStr = "not "
	}

	for _, clusterIP := range service.Spec.ClusterIPs {
		msg := fmt.Sprintf("Client %s/%s should %sreach service %s/%s on cluster IP %s port %d",
			clientPod.Namespace, clientPod.Name, notStr, service.Namespace, service.Name, clusterIP, servicePort)
		By(msg)

		cmd := fmt.Sprintf(`/bin/sh -c 'echo hostname | nc -u -w 1 %s %d '`, clusterIP, servicePort)

		if shouldConnect {
			err = checkConnectionToAgnhostPod(f, clientPod, expectedOutput, cmd)
		} else {
			err = checkNoConnectionToAgnhostPod(f, clientPod, cmd)
		}
		framework.ExpectNoError(err, fmt.Sprintf("Failed to verify that %s", msg))
	}
}

// waitForNoConnectionToClusterIPs waits for clientPod to stop reaching the
// service (giving an InternalTrafficPolicy change time to converge in OVN) and
// then verifies that the denial is sustained. checkNoConnectionToClusterIPs
// fails on the first successful probe, so it cannot be used on its own right
// after a Service update.
func waitForNoConnectionToClusterIPs(f *framework.Framework, clientPod *v1.Pod, service *v1.Service) {
	GinkgoHelper()
	servicePort := service.Spec.Ports[0].Port
	for _, clusterIP := range service.Spec.ClusterIPs {
		msg := fmt.Sprintf("Client %s/%s should stop reaching service %s/%s on cluster IP %s port %d",
			clientPod.Namespace, clientPod.Name, service.Namespace, service.Name, clusterIP, servicePort)
		By(msg)
		cmd := fmt.Sprintf(`/bin/sh -c 'echo hostname | nc -u -w 1 %s %d '`, clusterIP, servicePort)
		Eventually(func() (string, error) {
			stdout, _, execErr := ExecShellInPodWithFullOutput(f, clientPod.Namespace, clientPod.Name, cmd)
			return stdout, execErr
		}).WithTimeout(10*time.Second).WithPolling(500*time.Millisecond).Should(BeEmpty(), "Failed to verify that %s", msg)
	}
	// Confirm the denial is sustained.
	checkNoConnectionToClusterIPs(f, clientPod, service)
}

func checkConnectionToNodePort(f *framework.Framework, clientPod *v1.Pod, service *v1.Service, node *v1.Node, nodeRoleMsg, expectedOutput string) {
	checkConnectionOrNoConnectionToNodePort(f, clientPod, service, node, nodeRoleMsg, expectedOutput, true)
}

func checkNoConnectionToNodePort(f *framework.Framework, clientPod *v1.Pod, service *v1.Service, node *v1.Node, nodeRoleMsg string) {
	checkConnectionOrNoConnectionToNodePort(f, clientPod, service, node, nodeRoleMsg, "", false)
}

func checkConnectionOrNoConnectionToNodePort(f *framework.Framework, clientPod *v1.Pod, service *v1.Service, node *v1.Node, nodeRoleMsg, expectedOutput string, shouldConnect bool) {
	var err error
	nodePort := service.Spec.Ports[0].NodePort
	notStr := ""
	if !shouldConnect {
		notStr = "not "
	}
	nodeIPs, err := ParseNodeHostIPDropNetMask(node)
	Expect(err).NotTo(HaveOccurred())

	for nodeIP := range nodeIPs {
		msg := fmt.Sprintf("Client %s/%s should %sconnect to NodePort service %s/%s on %s:%d (node %s, %s)",
			clientPod.Namespace, clientPod.Name, notStr, service.Namespace, service.Name, nodeIP, nodePort, node.Name, nodeRoleMsg)
		By(msg)
		cmd := fmt.Sprintf(`/bin/sh -c 'echo hostname | nc -u -w 1 %s %d '`, nodeIP, nodePort)

		if shouldConnect {
			err = checkConnectionToAgnhostPod(f, clientPod, expectedOutput, cmd)
		} else {
			err = checkNoConnectionToAgnhostPod(f, clientPod, cmd)
		}
		framework.ExpectNoError(err, fmt.Sprintf("Failed to verify that %s", msg))
	}
}

func checkConnectionToLoadBalancers(f *framework.Framework, clientPod *v1.Pod, service *v1.Service, expectedOutput string) {
	checkConnectionOrNoConnectionToLoadBalancers(f, clientPod, service, expectedOutput, true)
}

func checkNoConnectionToLoadBalancers(f *framework.Framework, clientPod *v1.Pod, service *v1.Service) {
	checkConnectionOrNoConnectionToLoadBalancers(f, clientPod, service, "", false)
}

func checkConnectionOrNoConnectionToLoadBalancers(f *framework.Framework, clientPod *v1.Pod, service *v1.Service, expectedOutput string, shouldConnect bool) {
	var err error
	port := service.Spec.Ports[0].Port
	notStr := ""
	if !shouldConnect {
		notStr = "not "
	}
	for _, lbIngress := range filterLoadBalancerIngressByIPFamily(f, service) {
		msg := fmt.Sprintf("Client %s/%s should %sreach service %s/%s on LoadBalancer IP %s port %d",
			clientPod.Namespace, clientPod.Name, notStr, service.Namespace, service.Name, lbIngress.IP, port)
		By(msg)

		cmd := fmt.Sprintf(`/bin/sh -c 'echo hostname | nc -u -w 1 %s %d '`, lbIngress.IP, port)

		if shouldConnect {
			err = checkConnectionToAgnhostPod(f, clientPod, expectedOutput, cmd)
		} else {
			err = checkNoConnectionToAgnhostPod(f, clientPod, cmd)
		}
		framework.ExpectNoError(err, fmt.Sprintf("Failed to verify that %s", msg))
	}
}

func checkConnectionToNodePortFromExternalContainer(externalContainer infraapi.ExternalContainer, service *v1.Service, node *v1.Node, nodeRoleMsg, expectedOutput string) {
	GinkgoHelper()
	var err error
	nodePort := service.Spec.Ports[0].NodePort
	nodeIPs, err := ParseNodeHostIPDropNetMask(node)
	Expect(err).NotTo(HaveOccurred())

	for nodeIP := range nodeIPs {
		msg := fmt.Sprintf("Client at external container %s should connect to NodePort service %s/%s on %s:%d (node %s, %s)",
			externalContainer.GetName(), service.Namespace, service.Name, nodeIP, nodePort, node.Name, nodeRoleMsg)
		By(msg)
		Eventually(func() (string, error) {
			return infraprovider.Get().ExecExternalContainerCommand(externalContainer, []string{
				"/bin/bash", "-c", fmt.Sprintf("echo hostname | nc -u -w 1 %s %d", nodeIP, nodePort),
			})
		}).
			WithTimeout(5*time.Second).
			WithPolling(200*time.Millisecond).
			Should(Equal(expectedOutput), "Failed to verify that %s", msg)
	}
}

func checkNoConnectionToNodePortFromExternalContainer(externalContainer infraapi.ExternalContainer, service *v1.Service, node *v1.Node, nodeRoleMsg string) {
	GinkgoHelper()
	nodePort := service.Spec.Ports[0].NodePort
	nodeIPs, err := ParseNodeHostIPDropNetMask(node)
	Expect(err).NotTo(HaveOccurred())

	for nodeIP := range nodeIPs {
		msg := fmt.Sprintf("Client at external container %s should not connect to NodePort service %s/%s on %s:%d (node %s, %s)",
			externalContainer.GetName(), service.Namespace, service.Name, nodeIP, nodePort, node.Name, nodeRoleMsg)
		By(msg)
		probe := func() (string, error) {
			return infraprovider.Get().ExecExternalContainerCommand(externalContainer, []string{
				"/bin/bash", "-c", fmt.Sprintf("echo hostname | nc -u -w 1 %s %d", nodeIP, nodePort),
			})
		}
		// Give the ExternalTrafficPolicy change time to converge, then confirm the
		// denial is sustained.
		Eventually(probe).WithTimeout(5*time.Second).WithPolling(200*time.Millisecond).Should(BeEmpty(), "Failed to verify that %s", msg)
		Consistently(probe).WithTimeout(2*time.Second).WithPolling(500*time.Millisecond).Should(BeEmpty(), "Failed to verify that %s", msg)
	}
}

func checkConnectionToLoadBalancersFromExternalContainer(f *framework.Framework, externalContainer infraapi.ExternalContainer, service *v1.Service, expectedOutput string) {
	GinkgoHelper()
	port := service.Spec.Ports[0].Port

	for _, lbIngress := range filterLoadBalancerIngressByIPFamily(f, service) {
		msg := fmt.Sprintf("Client at external container %s should reach service %s/%s on LoadBalancer IP %s port %d",
			externalContainer.GetName(), service.Namespace, service.Name, lbIngress.IP, port)
		By(msg)
		Eventually(func() (string, error) {
			return infraprovider.Get().ExecExternalContainerCommand(externalContainer, []string{
				"/bin/bash", "-c", fmt.Sprintf("echo hostname | nc -u -w 1 %s %d", lbIngress.IP, port),
			})
		}).
			// It takes some time for the container to receive the dynamic routing
			WithTimeout(20*time.Second).
			WithPolling(200*time.Millisecond).
			Should(Equal(expectedOutput), "Failed to verify that %s", msg)
	}
}

func filterLoadBalancerIngressByIPFamily(f *framework.Framework, service *v1.Service) []v1.LoadBalancerIngress {
	GinkgoHelper()
	// Work around two metallb v0.14.9 issues:
	// Always refetch the LB IPs as they might be updated from under our feet
	// https://github.com/metallb/metallb/issues/2723
	service, err := f.ClientSet.CoreV1().Services(service.Namespace).Get(context.Background(), service.Name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())

	// The MetalLB environment setup that we consume directly from their repo is
	// configured statically with dual stack address pools and will just
	// allocate dual stack addresses to the service even if the service does not
	// have dualstack ClusterIPs. So filter out invalid addresses.
	// https://github.com/metallb/metallb/issues/2724
	lbIngressIPs := slices.Clone(service.Status.LoadBalancer.Ingress)
	if len(service.Spec.ClusterIPs) == 1 {
		isIpv6 := utilnet.IsIPv6String(service.Spec.ClusterIPs[0])
		lbIngressIPs = slices.DeleteFunc(lbIngressIPs, func(lbIngressIP v1.LoadBalancerIngress) bool {
			sameIPFamily := utilnet.IsIPv6String(lbIngressIP.IP) == isIpv6
			return !sameIPFamily
		})
	}
	return lbIngressIPs
}
