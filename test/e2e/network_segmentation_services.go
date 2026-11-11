// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"time"

	nadclient "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/client/clientset/versioned/typed/k8s.cni.cncf.io/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/feature"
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

	})

	Context("on a cluster user defined primary network spanning namespaces", func() {
		const (
			servicePort       = 88
			serviceTargetPort = 80
			// 172.16.0.0/16 is in the rfc1918 range and, unlike 172.18.0.0/16,
			// does not overlap the KIND node/docker network used in CI.
			cudnL2IPv4Subnet = "172.16.0.0/16"
			cudnL2IPv6Subnet = "2014:100:200::0/60"
		)

		var cs clientset.Interface

		BeforeEach(func() {
			cs = f.ClientSet
			namespace, err := f.CreateNamespace(context.TODO(), f.BaseName, map[string]string{
				"e2e-framework":           f.BaseName,
				RequiredUDNNamespaceLabel: "",
			})
			Expect(err).NotTo(HaveOccurred(), "creating the CUDN test namespace should succeed")
			f.Namespace = namespace
		})

		// A ClusterUserDefinedNetwork spans multiple namespaces. Pods in any of its
		// namespaces share the same primary network, so they must reach each other's
		// services across namespaces, while pods on the default network or on a
		// different CUDN must not. NodePort services remain reachable from all networks.
		DescribeTable(
			"services are reachable across the CUDN namespaces and isolated from other networks",
			func(topology, cidr string) {
				ctx := context.Background()

				By("Selecting 3 schedulable nodes")
				nodes, err := e2enode.GetBoundedReadySchedulableNodes(ctx, cs, 3)
				Expect(err).NotTo(HaveOccurred())
				Expect(len(nodes.Items)).To(BeNumerically(">", 2))

				ns1 := f.Namespace.Name
				By("Creating a second namespace that joins the same CUDN")
				ns2Obj := &v1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name:   ns1 + "-2",
						Labels: map[string]string{RequiredUDNNamespaceLabel: ""},
					},
				}
				f.AddNamespacesToDelete(ns2Obj)
				_, err = cs.CoreV1().Namespaces().Create(ctx, ns2Obj, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred(), "creating the second CUDN namespace %s should succeed", ns2Obj.Name)
				ns2 := ns2Obj.Name

				By("Creating a primary CUDN spanning both namespaces")
				cudnName := randomNetworkMetaName()
				cudnParams := networkAttachmentConfigParams{
					name:      cudnName,
					namespace: ns1 + "," + ns2,
					topology:  topology,
					cidr:      cidr,
					role:      "primary",
				}
				cleanupCUDN, err := createManifest("", generateClusterUserDefinedNetworkManifest(&cudnParams, cs))
				Expect(err).NotTo(HaveOccurred(), "creating the CUDN %s manifest should succeed", cudnName)
				// Register temp-file cleanup separately so it still runs even if the
				// resource deletion below fails partway through.
				DeferCleanup(cleanupCUDN)
				DeferCleanup(func() {
					var errs []error
					// Delete the pods first so the CUDN's NADs are no longer in
					// use, otherwise deleting the CUDN blocks on its finalizer.
					for _, ns := range []string{ns1, ns2} {
						if err := cs.CoreV1().Pods(ns).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{}); err != nil {
							errs = append(errs, fmt.Errorf("deleting pods in namespace %s: %w", ns, err))
						}
					}
					if _, err := e2ekubectl.RunKubectl("", "delete", "clusteruserdefinednetwork", cudnName, "--wait", "--timeout=120s"); err != nil {
						errs = append(errs, fmt.Errorf("deleting CUDN %s: %w", cudnName, err))
					}
					Expect(errors.Join(errs...)).To(Succeed(), "cleaning up CUDN %s and its pods should succeed", cudnName)
				})
				Eventually(clusterUserDefinedNetworkReadyFunc(ctx, f.DynamicClient, cudnName), 30*time.Second, time.Second).Should(Succeed(), "CUDN %s should become ready", cudnName)

				By("Creating a NodePort service backed by a pod in the first namespace")
				jig := e2eservice.NewTestJig(cs, ns1, "cudn-service")
				policy := v1.IPFamilyPolicyPreferDualStack
				service, err := jig.CreateUDPService(ctx, func(s *v1.Service) {
					s.Spec.IPFamilyPolicy = &policy
					s.Spec.Ports = []v1.ServicePort{{
						Name:       "udp",
						Protocol:   v1.ProtocolUDP,
						Port:       servicePort,
						TargetPort: intstr.FromInt(serviceTargetPort),
					}}
					s.Spec.Type = v1.ServiceTypeNodePort
				})
				Expect(err).NotTo(HaveOccurred(), "creating the NodePort service should succeed")

				backendPod := udnUDPBackendPod(ns1, "cudn-backend", serviceTargetPort)
				backendPod.Labels = jig.Labels
				backendPod.Spec.NodeName = nodes.Items[0].Name
				backendPod = e2epod.PodClientNS(f, ns1).CreateSync(ctx, backendPod)

				service, err = cs.CoreV1().Services(ns1).Get(ctx, service.Name, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred(), "getting the NodePort service should succeed")

				By("Connecting to the service cluster IP from a pod in the same CUDN namespace")
				clientNs1 := e2epod.NewAgnhostPod(ns1, "cudn-client-ns1", nil, nil, nil)
				clientNs1.Spec.NodeName = nodes.Items[1].Name
				clientNs1 = e2epod.PodClientNS(f, ns1).CreateSync(ctx, clientNs1)
				waitForClusterIPsReachable(f, clientNs1, service, backendPod.Name)

				By("Connecting to the service cluster IP from a pod in the other CUDN namespace")
				clientNs2 := e2epod.NewAgnhostPod(ns2, "cudn-client-ns2", nil, nil, nil)
				// Schedule on a different node than the backend (nodes.Items[0]) so
				// the cross-namespace cluster IP check also exercises cross-node traffic.
				clientNs2.Spec.NodeName = nodes.Items[2].Name
				clientNs2 = e2epod.PodClientNS(f, ns2).CreateSync(ctx, clientNs2)
				waitForClusterIPsReachable(f, clientNs2, service, backendPod.Name)

				By("Verifying the NodePort is reachable from the CUDN client")
				waitForNodePortReachable(f, clientNs2, service, &nodes.Items[0], backendPod.Name)

				By("Verifying a default-network pod cannot reach the CUDN cluster IP")
				defaultNs := &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns1 + "-default"}}
				f.AddNamespacesToDelete(defaultNs)
				_, err = cs.CoreV1().Namespaces().Create(ctx, defaultNs, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred(), "creating the default-network namespace %s should succeed", defaultNs.Name)
				defaultClient, err := createPod(f, "default-net-client", nodes.Items[1].Name, defaultNs.Name, []string{"sleep", "2000000"}, nil)
				Expect(err).NotTo(HaveOccurred(), "creating the default-network client pod should succeed")
				checkNoConnectionToClusterIPs(f, defaultClient, service)

				By("Verifying the NodePort is still reachable from the default-network pod")
				checkConnectionToNodePort(f, defaultClient, service, &nodes.Items[0], "server node", backendPod.Name)

				By("Creating a separate CUDN in a third namespace")
				ns3Obj := &v1.Namespace{
					ObjectMeta: metav1.ObjectMeta{
						Name:   ns1 + "-3",
						Labels: map[string]string{RequiredUDNNamespaceLabel: ""},
					},
				}
				f.AddNamespacesToDelete(ns3Obj)
				_, err = cs.CoreV1().Namespaces().Create(ctx, ns3Obj, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred(), "creating the separate-CUDN namespace %s should succeed", ns3Obj.Name)
				ns3 := ns3Obj.Name
				otherCUDNName := randomNetworkMetaName()
				otherCUDNParams := networkAttachmentConfigParams{
					name:      otherCUDNName,
					namespace: ns3,
					topology:  topology,
					cidr:      cidr,
					role:      "primary",
				}
				cleanupOtherCUDN, err := createManifest("", generateClusterUserDefinedNetworkManifest(&otherCUDNParams, cs))
				Expect(err).NotTo(HaveOccurred(), "creating the separate CUDN %s manifest should succeed", otherCUDNName)
				// Register temp-file cleanup separately so it still runs even if the
				// resource deletion below fails partway through.
				DeferCleanup(cleanupOtherCUDN)
				DeferCleanup(func() {
					var errs []error
					if err := cs.CoreV1().Pods(ns3).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{}); err != nil {
						errs = append(errs, fmt.Errorf("deleting pods in namespace %s: %w", ns3, err))
					}
					if _, err := e2ekubectl.RunKubectl("", "delete", "clusteruserdefinednetwork", otherCUDNName, "--wait", "--timeout=120s"); err != nil {
						errs = append(errs, fmt.Errorf("deleting CUDN %s: %w", otherCUDNName, err))
					}
					Expect(errors.Join(errs...)).To(Succeed(), "cleaning up CUDN %s and its pods should succeed", otherCUDNName)
				})
				Eventually(clusterUserDefinedNetworkReadyFunc(ctx, f.DynamicClient, otherCUDNName), 30*time.Second, time.Second).Should(Succeed(), "CUDN %s should become ready", otherCUDNName)

				By("Verifying a pod on a different CUDN cannot reach the first CUDN cluster IP")
				clientNs3 := e2epod.NewAgnhostPod(ns3, "other-cudn-client", nil, nil, nil)
				// Schedule on a different node than the backend (nodes.Items[0]) so the
				// NodePort check below exercises cross-node access from a different CUDN.
				clientNs3.Spec.NodeName = nodes.Items[1].Name
				clientNs3 = e2epod.PodClientNS(f, ns3).CreateSync(ctx, clientNs3)
				checkNoConnectionToClusterIPs(f, clientNs3, service)

				By("Verifying the NodePort is still reachable from the pod on a different CUDN")
				waitForNodePortReachable(f, clientNs3, service, &nodes.Items[0], backendPod.Name)
			},
			Entry("Layer3 primary CUDN", "layer3", primaryLayer3MultiCIDRs()),
			Entry("Layer2 primary CUDN", "layer2", joinStrings(cudnL2IPv4Subnet, cudnL2IPv6Subnet)),
		)
	})

})

// udnUDPBackendPod returns an agnhost pod that serves UDP on the primary UDN
// interface (ovn-udn1), suitable as a Service backend on a user defined network.
func udnUDPBackendPod(namespace, name string, targetPort int) *v1.Pod {
	pod := e2epod.NewAgnhostPod(
		namespace, name, nil, nil,
		[]v1.ContainerPort{{ContainerPort: int32(targetPort), Protocol: v1.ProtocolUDP}},
		"-c",
		fmt.Sprintf(`
set -xe
iface=ovn-udn1
ips=$(ip -o addr show dev $iface | grep global | awk '{print $4}' | cut -d/ -f1 | paste -sd, -)
./agnhost netexec --udp-port=%d --udp-listen-addresses=$ips
`, targetPort))
	pod.Spec.Containers[0].Command = []string{"/bin/bash"}
	return pod
}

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

// waitForClusterIPsReachable polls until the client pod can reach every cluster
// IP of the service. It tolerates the extra time OVN needs to program a service
// across the namespaces of a user defined network, which the short fixed poll in
// checkConnectionToClusterIPs may not cover on the first connection.
func waitForClusterIPsReachable(f *framework.Framework, clientPod *v1.Pod, service *v1.Service, expectedOutput string) {
	GinkgoHelper()
	port := service.Spec.Ports[0].Port
	for _, clusterIP := range service.Spec.ClusterIPs {
		cmd := fmt.Sprintf(`/bin/sh -c 'echo hostname | nc -u -w 1 %s %d'`, clusterIP, port)
		Eventually(func() (string, error) {
			stdout, _, execErr := ExecShellInPodWithFullOutput(f, clientPod.Namespace, clientPod.Name, cmd)
			return stdout, execErr
		}).WithTimeout(60*time.Second).WithPolling(2*time.Second).Should(Equal(expectedOutput),
			fmt.Sprintf("client %s/%s should reach service %s/%s on cluster IP %s port %d",
				clientPod.Namespace, clientPod.Name, service.Namespace, service.Name, clusterIP, port))
	}
}

// waitForNodePortReachable polls until the client pod can reach the service's
// NodePort on every host IP of the given node. Like waitForClusterIPsReachable it
// tolerates the extra time OVN needs to program a service on a user defined
// network, which the short fixed poll in checkConnectionToNodePort may not cover
// on the first connection.
func waitForNodePortReachable(f *framework.Framework, clientPod *v1.Pod, service *v1.Service, node *v1.Node, expectedOutput string) {
	GinkgoHelper()
	nodePort := service.Spec.Ports[0].NodePort
	nodeIPs, err := ParseNodeHostIPDropNetMask(node)
	Expect(err).NotTo(HaveOccurred(), "parsing host IPs of node %s should succeed", node.Name)
	for nodeIP := range nodeIPs {
		cmd := fmt.Sprintf(`/bin/sh -c 'echo hostname | nc -u -w 1 %s %d'`, nodeIP, nodePort)
		Eventually(func() (string, error) {
			stdout, _, execErr := ExecShellInPodWithFullOutput(f, clientPod.Namespace, clientPod.Name, cmd)
			return stdout, execErr
		}).WithTimeout(60*time.Second).WithPolling(2*time.Second).Should(Equal(expectedOutput),
			fmt.Sprintf("client %s/%s should reach NodePort service %s/%s on node IP %s port %d (node %s)",
				clientPod.Namespace, clientPod.Name, service.Namespace, service.Name, nodeIP, nodePort, node.Name))
	}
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
