// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/urfave/cli/v2"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	libovsdbutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/networkmanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	ovntypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

var _ = ginkgo.Describe("OVN Pod Operations with network segmentation", func() {
	var (
		app       *cli.App
		fakeOvn   *FakeOVN
		initialDB libovsdbtest.TestSetup
	)

	const (
		node1Name = "node1"
	)

	ginkgo.BeforeEach(func() {
		// Restore global default values before each testcase
		gomega.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
		app = cli.NewApp()
		app.Name = "test"
		app.Flags = config.Flags

		config.OVNKubernetesFeature.EnableMultiNetwork = true
		config.OVNKubernetesFeature.EnableNetworkSegmentation = true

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

	ginkgo.Context("on startup", func() {
		ginkgo.It("reconciles an existing pod with missing 'role=primary' ovn annotation field", func() {
			app.Action = func(*cli.Context) error {
				namespaceT := *testing.NewNamespace("namespace1")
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

				// Remove network role as this is the expected initial
				t1.networkRole = ""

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
							Ports: []string{t1.portUUID},
						},
					},
				}

				pod1 := testing.NewPod(t1.namespace, t1.podName, t1.nodeName, t1.podIP)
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
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// check db values are updated to correlate with test pods settings
				gomega.Eventually(fakeOvn.nbClient).Should(
					libovsdbtest.HaveData(getDefaultNetExpectedPodsAndSwitches([]testPod{t1}, []string{"node1"})))
				// check annotations are updated with role=primary
				// makes sense only when handling is finished, therefore check after nbdb is updated
				annotations := getPodAnnotations(fakeOvn.fakeClient.KubeClient, t1.namespace, t1.podName)

				// Expect ovn pod annotated with role=primary
				t1.networkRole = ovntypes.NetworkRolePrimary
				gomega.Expect(annotations).To(gomega.MatchJSON(t1.getAnnotationsJson()))

				return nil
			}

			err := app.Run([]string{app.Name})
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
		})
	})

	ginkgo.Context("on pod add", func() {
		ginkgo.It("does not annotate a pod until its namespace appears in the namespace informer", func() {
			app.Action = func(*cli.Context) error {
				namespaceT := *testing.NewNamespace("namespace1")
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

				pod := testing.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)

				// Pod informer will see the pod, but the namespace informer will
				// not have the namespace yet. GetPrimaryNADForNamespace returns
				// an error, and GetNetworkRole will fail and pod annotation will
				// not be written.
				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{
						Items: []corev1.Namespace{},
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

				err := fakeOvn.controller.WatchNamespaces()
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				err = fakeOvn.controller.WatchPods(context.Background())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Observe the missing-namespace failure before allowing retry to succeed.
				gomega.Eventually(fakeOvn.fakeRecorder.Events).Should(gomega.Receive(gomega.And(
					gomega.ContainSubstring("ErrorAddingResource"),
					gomega.ContainSubstring(`namespace "namespace1" not found`),
				)))
				p, err := fakeOvn.fakeClient.KubeClient.CoreV1().Pods(t.namespace).Get(context.TODO(), t.podName, metav1.GetOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(p.Annotations).NotTo(gomega.HaveKey(ovntypes.OvnPodAnnotationName))

				// Create namespace so that it is added to the namespace informer.
				_, err = fakeOvn.fakeClient.KubeClient.CoreV1().Namespaces().Create(
					context.TODO(), &namespaceT, metav1.CreateOptions{})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				// Wait until the namespace is available to the next automatic retry.
				gomega.Eventually(func() error {
					_, getErr := fakeOvn.watcher.GetNamespace(namespaceT.Name)
					return getErr
				}).Should(gomega.Succeed(), "namespace informer should have the namespace")

				// The shared controller retries automatically. Once the namespace is
				// observable, the pod annotation should be written with role=primary.
				var podAnnotation *util.PodAnnotation
				gomega.Eventually(func() bool {
					annotations := getPodAnnotations(fakeOvn.fakeClient.KubeClient, t.namespace, t.podName)
					if len(annotations) == 0 {
						return false
					}
					podAnnotation, err = util.UnmarshalPodAnnotation(
						map[string]string{ovntypes.OvnPodAnnotationName: annotations},
						ovntypes.DefaultNetworkName,
					)
					if err != nil {
						return false
					}
					return podAnnotation.Role == ovntypes.NetworkRolePrimary
				}, 10*time.Second).Should(gomega.BeTrue(), fmt.Sprintf("pod annotation should be written and should have role=primary: %v", podAnnotation))

				return nil
			}

			gomega.Expect(app.Run([]string{app.Name})).To(gomega.Succeed())
		})
	})

	ginkgo.Context("on update", func() {
		ginkgo.DescribeTable("updates UDN open-port ACLs without recreating the pod logical switch port", func(ipv4, ipv6 bool) {
			app.Action = func(*cli.Context) error {
				namespaceT := *testing.NewNamespace("namespace1")
				nodeSubnet, nodeMgmtIP, nodeGWIP, podIP := "10.128.1.0/24", "10.128.1.2", "10.128.1.1", "10.128.1.3"
				primarySubnet := "192.168.0.0/16"
				config.IPv4Mode, config.IPv6Mode = ipv4, ipv6
				if !ipv4 {
					config.Default.ClusterSubnets = []config.CIDRNetworkEntry{{CIDR: testing.MustParseIPNet("fd00::/48"), HostSubnetLength: 64}}
					nodeSubnet, nodeMgmtIP, nodeGWIP, podIP = "fd00:0:0:1::/64", "fd00:0:0:1::2", "fd00:0:0:1::1", "fd00:0:0:1::3"
					primarySubnet = "fd01::/48"
				} else if ipv6 {
					config.Default.ClusterSubnets = append(config.Default.ClusterSubnets, config.CIDRNetworkEntry{CIDR: testing.MustParseIPNet("fd00::/48"), HostSubnetLength: 64})
					nodeSubnet += " fd00:0:0:1::/64"
					nodeMgmtIP += " fd00:0:0:1::2"
					nodeGWIP += " fd00:0:0:1::1"
					podIP += " fd00:0:0:1::3"
					primarySubnet += ",fd01::/48"
				}
				t := newTPod(
					node1Name,
					nodeSubnet,
					nodeMgmtIP,
					nodeGWIP,
					"myPod",
					podIP,
					"0a:58:0a:80:01:03",
					namespaceT.Name,
				)
				t.networkRole = ovntypes.NetworkRoleInfrastructure

				oldPod := testing.NewPod(t.namespace, t.podName, t.nodeName, t.podIP)
				setPodAnnotations(oldPod, t)
				oldPod.Annotations[util.UDNOpenPortsAnnotationName] = "- protocol: tcp\n  port: 8080"

				primaryNetwork := dummyLayer2PrimaryUserDefinedNetwork(primarySubnet)
				netInfo, err := util.NewNetInfo(primaryNetwork.netconf())
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				mutableNetInfo := util.NewMutableNetInfo(netInfo)
				primaryNADKey := namespaceT.Name + "/primary-network"
				mutableNetInfo.SetNADs(primaryNADKey)
				fakeOvn.networkManager = &networkmanager.FakeNetworkManager{
					PrimaryNetworks: map[string]util.NetInfo{namespaceT.Name: mutableNetInfo},
					NADNetworks:     map[string]util.NetInfo{primaryNADKey: mutableNetInfo},
				}

				node := newNode(node1Name, "192.168.126.202/24")
				if !ipv4 {
					node = newNodeNotEgressableV6Only(node1Name, "fc00::2/64")
				}
				node.Annotations, err = util.UpdateNodeHostSubnetAnnotation(node.Annotations, testing.MustParseIPNets(strings.Fields(nodeSubnet)...), ovntypes.DefaultNetworkName)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				fakeOvn.startWithDBSetup(initialDB,
					&corev1.NamespaceList{Items: []corev1.Namespace{namespaceT}},
					&corev1.NodeList{Items: []corev1.Node{*node}},
					&corev1.PodList{Items: []corev1.Pod{*oldPod}},
				)
				t.populateLogicalSwitchCache(fakeOvn)
				gomega.Expect(fakeOvn.controller.WatchNamespaces()).To(gomega.Succeed())
				gomega.Expect(fakeOvn.controller.setupUDNACLs(nil)).To(gomega.Succeed())
				_, err = fakeOvn.controller.addLogicalPort(context.Background(), oldPod)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				appliedState := fakeOvn.controller.GetPodState(oldPod)
				gomega.Expect(appliedState).NotTo(gomega.BeNil())
				lspBefore, err := libovsdbops.GetLogicalSwitchPort(fakeOvn.nbClient,
					&nbdb.LogicalSwitchPort{Name: t.portName})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				getIngressOpenPortACL := func() *nbdb.ACL {
					acls, err := libovsdbops.FindACLsWithPredicate(fakeOvn.nbClient, func(acl *nbdb.ACL) bool {
						return acl.Direction == nbdb.ACLDirectionToLport &&
							strings.Contains(acl.Match, fmt.Sprintf(`outport == "%s"`, t.portName))
					})
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					gomega.Expect(acls).To(gomega.HaveLen(1))
					return acls[0]
				}
				gomega.Expect(getIngressOpenPortACL().Match).To(gomega.ContainSubstring("tcp.dst == 8080"))

				newPod := oldPod.DeepCopy()
				newPod.Annotations[util.UDNOpenPortsAnnotationName] = "- protocol: udp\n  port: 5353"
				gomega.Expect(newPod.UID).To(gomega.Equal(oldPod.UID))
				gomega.Expect(fakeOvn.controller.shouldEnsurePodLogicalPort(newPod, ovntypes.DefaultNetworkName)).To(gomega.BeFalse())
				newState, err := fakeOvn.controller.ReconcilePod(context.Background(), oldPod, newPod, appliedState)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(newState).NotTo(gomega.BeNil())

				lspAfter, err := libovsdbops.GetLogicalSwitchPort(fakeOvn.nbClient,
					&nbdb.LogicalSwitchPort{Name: t.portName})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(lspAfter.UUID).To(gomega.Equal(lspBefore.UUID))
				gomega.Expect(lspAfter.Addresses).To(gomega.ConsistOf(t.podMAC+" "+t.podIP), "the same open-port ACL must cover every address on the pod port")
				updatedACL := getIngressOpenPortACL()
				gomega.Expect(updatedACL.Action).To(gomega.Equal(nbdb.ACLActionAllowRelated), "the updated rule must permit traffic")
				group, err := libovsdbops.GetPortGroup(fakeOvn.nbClient, &nbdb.PortGroup{Name: libovsdbutil.GetPortGroupName(fakeOvn.controller.getSecondaryPodsPortGroupDbIDs())})
				gomega.Expect(err).NotTo(gomega.HaveOccurred(), "read the secondary pod isolation group")
				gomega.Expect(group.ACLs).To(gomega.ContainElement(updatedACL.UUID), "attach the allow rule to the pod isolation group")
				gomega.Expect(updatedACL.Match).To(gomega.Equal(fmt.Sprintf(`outport == "%s" && (arp || nd || (udp.dst == 5353))`, t.portName)),
					"the ingress rule must allow UDP for both IP families")
				gomega.Expect(updatedACL.Match).NotTo(gomega.ContainSubstring("tcp.dst == 8080"))

				return nil
			}

			gomega.Expect(app.Run([]string{app.Name})).To(gomega.Succeed())
		},
			ginkgo.Entry("IPv4", true, false),
			ginkgo.Entry("IPv6", false, true),
			ginkgo.Entry("dual stack", true, true),
		)
	})
})
