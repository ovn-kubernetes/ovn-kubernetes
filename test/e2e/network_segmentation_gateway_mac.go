// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	ovnkubeutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/feature"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/images"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider"
	infraapi "github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider/api"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
)

const gatewayMACMigrationTestNetwork = "gateway-mac"

var _ = Describe("Network Segmentation: primary UDN gateway MAC reconciliation", feature.NetworkSegmentation, Serial, func() {
	const migratedGatewayMAC = "02:42:ac:12:d1:d1"

	f := wrappedTestFramework("network-segmentation-gateway-mac")
	f.SkipNamespaceCreation = true

	var (
		cs                clientset.Interface
		providerCtx       infraapi.Context
		externalContainer infraapi.ExternalContainer
	)

	BeforeEach(func(ctx SpecContext) {
		cs = f.ClientSet

		namespace, err := f.CreateNamespace(ctx, f.BaseName, map[string]string{
			"e2e-framework":           f.BaseName,
			RequiredUDNNamespaceLabel: "",
		})
		Expect(err).NotTo(HaveOccurred(), "failed to create primary UDN test namespace")
		f.Namespace = namespace

		providerCtx = infraprovider.Get().NewTestContext()
		primaryProviderNetwork, err := infraprovider.Get().PrimaryNetwork()
		framework.ExpectNoError(err, "failed to get primary provider network")
		externalContainerPort := infraprovider.Get().GetExternalContainerPort()
		externalContainer = infraapi.ExternalContainer{
			Name:    "primary-udn-gateway-mac-external",
			Image:   images.AgnHost(),
			Network: primaryProviderNetwork,
			CmdArgs: httpServerContainerCmd(uint16(externalContainerPort)),
			ExtPort: externalContainerPort,
		}
		externalContainer, err = providerCtx.CreateExternalContainer(externalContainer)
		framework.ExpectNoError(err, "failed to create external container")
		createdExternalContainer := externalContainer
		providerCtx.AddCleanUpFn(func() error {
			return providerCtx.DeleteExternalContainer(createdExternalContainer)
		})
	})

	It("updates the primary UDN gateway port when the default gateway MAC changes", func(ctx SpecContext) {
		By("creating a primary L3 user-defined network")
		udnManifest := newPrimaryUserDefinedNetworkManifest(cs, gatewayMACMigrationTestNetwork)
		cleanup, err := createManifest(f.Namespace.Name, udnManifest)
		DeferCleanup(cleanup)
		Expect(err).NotTo(HaveOccurred(), "failed to create primary UDN")
		Eventually(ctx, userDefinedNetworkReadyFunc(ctx, f.DynamicClient, f.Namespace.Name, gatewayMACMigrationTestNetwork),
			30*time.Second, time.Second).Should(Succeed(), "primary UDN should become ready")

		By("creating a pod on the selected node")
		nodes, err := e2enode.GetReadySchedulableNodes(ctx, cs)
		framework.ExpectNoError(err, "failed to list ready schedulable nodes")
		e2enode.Filter(nodes, func(node v1.Node) bool {
			_, isControlPlane := node.Labels["node-role.kubernetes.io/control-plane"]
			_, isMaster := node.Labels["node-role.kubernetes.io/master"]
			return !isControlPlane && !isMaster
		})
		Expect(nodes.Items).NotTo(BeEmpty(), "test requires at least one schedulable worker node")
		node := nodes.Items[0]
		podConfig := podConfig("primary-udn-client")
		podConfig.namespace = f.Namespace.Name
		udnPod := runUDNPod(cs, f.Namespace.Name, *podConfig, func(pod *v1.Pod) {
			pod.Spec.NodeName = node.Name
		})
		Expect(udnPod.Spec.NodeName).To(Equal(node.Name), "UDN pod should run on the selected node")

		By("getting the ovnkube-node pod on the selected node")
		ovnkPod, err := findOVNKubeNodePod(ctx, cs, deploymentconfig.Get().OVNKubernetesNamespace(), node.Name)
		framework.ExpectNoError(err, "failed to get ovnkube-node pod")
		originalMAC, err := getMACAddress(*ovnkPod)
		framework.ExpectNoError(err, "failed to get original gateway bridge MAC")
		Expect(originalMAC.String()).NotTo(Equal(migratedGatewayMAC), "test requires a different migration MAC")

		defaultGwPortName := defaultGatewayRouterExtPortName(node.Name)
		udnGwPortName := ovnkubeutil.GetNetworkScopedGWRouterExtPortName(
			ovnkubeutil.GenerateUDNNetworkName(f.Namespace.Name, gatewayMACMigrationTestNetwork), node.Name)
		By(fmt.Sprintf("checking initial MACs on %s and %s", defaultGwPortName, udnGwPortName))
		defaultGwMAC, err := logicalRouterPortMAC(*ovnkPod, defaultGwPortName)
		framework.ExpectNoError(err, "failed to get default gateway port MAC")
		Expect(defaultGwMAC).To(Equal(originalMAC.String()), "default gateway port should initially use the bridge MAC")
		udnGwMAC, err := logicalRouterPortMAC(*ovnkPod, udnGwPortName)
		framework.ExpectNoError(err, "failed to get primary UDN gateway port MAC")
		Expect(udnGwMAC).To(Equal(originalMAC.String()), "primary UDN gateway port should initially use the bridge MAC")

		By("checking baseline north-south connectivity")
		assertClientExternalConnectivity(cs, *podConfig,
			externalContainer.GetIPv4(), externalContainer.GetIPv6(), externalContainer.GetPort())

		By(fmt.Sprintf("changing %s MAC to %s", deploymentconfig.Get().ExternalBridgeName(), migratedGatewayMAC))
		DeferCleanup(func() {
			By("restoring the original gateway MAC and waiting for reconciliation")
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()

			waitForGatewayMACWriteCompletion(cleanupCtx, *ovnkPod)
			Eventually(cleanupCtx, func(g Gomega) {
				g.Expect(setMACAddressWithContext(cleanupCtx, *ovnkPod, originalMAC.String())).
					To(Succeed(), "failed to restore gateway bridge MAC")
			}, 2*time.Minute, 2*time.Second).Should(Succeed(), "gateway bridge MAC restore failed after retries")
			waitForGatewayMACWriteCompletion(cleanupCtx, *ovnkPod)

			By("restarting ovnkube-node to restore host networking")
			Expect(restartOVNKubeNodePod(cs, deploymentconfig.Get().OVNKubernetesNamespace(), node.Name)).
				To(Succeed(), "failed to restart ovnkube-node after restoring the gateway MAC")
			ovnkPod, err = findOVNKubeNodePod(cleanupCtx, cs, deploymentconfig.Get().OVNKubernetesNamespace(), node.Name)
			Expect(err).NotTo(HaveOccurred(), "failed to get the restarted ovnkube-node pod")

			Eventually(cleanupCtx, func(g Gomega) {
				expectGatewayMACReconciliation(
					cleanupCtx,
					g,
					cs,
					*ovnkPod,
					node.Name,
					originalMAC.String(),
					defaultGwPortName,
					udnGwPortName,
				)
			}, 2*time.Minute, 2*time.Second).Should(Succeed(), "gateway did not reconcile back to the original MAC")

			Expect(flushGatewayNeighborCache(*ovnkPod)).
				To(Succeed(), "failed to flush neighbor cache after restoring the gateway MAC")
			externalIPs := nonEmptyStrings(externalContainer.GetIPv4(), externalContainer.GetIPv6())
			Expect(purgeGatewayMACBindings(*ovnkPod, externalIPs...)).
				To(Succeed(), "failed to purge stale MAC bindings after restoring the gateway MAC")

			By("checking north-south connectivity after restoring the original gateway MAC")
			assertClientExternalConnectivity(cs, *podConfig,
				externalContainer.GetIPv4(), externalContainer.GetIPv6(), externalContainer.GetPort())
			waitForHostAPIConnectivity(cleanupCtx, cs, *ovnkPod)
		})
		framework.ExpectNoError(setMACAddress(*ovnkPod, migratedGatewayMAC), "failed to migrate gateway bridge MAC")

		By("waiting for the default and primary UDN gateway ports to use the new MAC")
		Eventually(ctx, func(g Gomega, ctx SpecContext) {
			expectGatewayMACReconciliation(
				ctx,
				g,
				cs,
				*ovnkPod,
				node.Name,
				migratedGatewayMAC,
				defaultGwPortName,
				udnGwPortName,
			)
		}, 2*time.Minute, 2*time.Second).Should(Succeed())

		Expect(flushGatewayNeighborCache(*ovnkPod)).
			To(Succeed(), "failed to flush neighbor cache after gateway MAC migration")
		externalIPs := nonEmptyStrings(externalContainer.GetIPv4(), externalContainer.GetIPv6())
		Expect(purgeGatewayMACBindings(*ovnkPod, externalIPs...)).
			To(Succeed(), "failed to purge stale MAC bindings after gateway MAC migration")

		By("checking north-south connectivity after gateway MAC migration")
		assertClientExternalConnectivity(cs, *podConfig,
			externalContainer.GetIPv4(), externalContainer.GetIPv6(), externalContainer.GetPort())
	})
})

func expectGatewayMACReconciliation(
	ctx context.Context,
	g Gomega,
	cs clientset.Interface,
	ovnkPod v1.Pod,
	nodeName, expectedMAC, defaultGwPortName, udnGwPortName string,
) {
	bridgeMAC, err := getMACAddress(ovnkPod)
	g.Expect(err).NotTo(HaveOccurred(), "failed to read gateway bridge MAC")
	g.Expect(bridgeMAC.String()).To(Equal(expectedMAC),
		"gateway bridge should use MAC %s", expectedMAC)

	annotationMAC, err := nodeGatewayAnnotationMAC(ctx, cs, nodeName)
	g.Expect(err).NotTo(HaveOccurred(), "failed to read the default gateway MAC annotation")
	g.Expect(annotationMAC).To(Equal(expectedMAC),
		"node annotation should contain gateway MAC %s", expectedMAC)

	actualDefaultMAC, err := logicalRouterPortMAC(ovnkPod, defaultGwPortName)
	g.Expect(err).NotTo(HaveOccurred(), "failed to read default gateway port MAC")
	g.Expect(actualDefaultMAC).To(Equal(expectedMAC),
		"default gateway port should use gateway MAC %s", expectedMAC)

	actualUDNMAC, err := logicalRouterPortMAC(ovnkPod, udnGwPortName)
	g.Expect(err).NotTo(HaveOccurred(), "failed to read primary UDN gateway port MAC")
	g.Expect(actualUDNMAC).To(Equal(expectedMAC),
		"primary UDN gateway port should use gateway MAC %s", expectedMAC)
}

func nonEmptyStrings(values ...string) []string {
	nonEmpty := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" {
			nonEmpty = append(nonEmpty, value)
		}
	}
	return nonEmpty
}

// flushGatewayNeighborCache clears stale ARP/NDP state left by the gateway
// bridge MAC change. Later Serial specs depend on kubelet reaching the API
// server from this shared node.
func flushGatewayNeighborCache(ovnkPod v1.Pod) error {
	cmd := "set -e; ip neigh flush all; ip -6 neigh flush all"
	if _, err := runHostCmdWithTimeout(ovnkPod.Namespace, ovnkPod.Name, cmd, hostCommandTimeout); err != nil {
		return fmt.Errorf("failed to flush gateway neighbor cache: %w", err)
	}
	return nil
}

func waitForGatewayMACWriteCompletion(ctx context.Context, ovnkPod v1.Pod) {
	pattern := fmt.Sprintf(
		"ovs[-]vsctl.*set bridge %s other-config:hwaddr",
		deploymentconfig.Get().ExternalBridgeName(),
	)
	cmd := fmt.Sprintf("if pgrep -f %q >/dev/null; then exit 1; fi", pattern)
	Eventually(ctx, func(g Gomega) {
		_, err := runHostCmdWithTimeout(ovnkPod.Namespace, ovnkPod.Name, cmd, hostCommandTimeout)
		g.Expect(err).NotTo(HaveOccurred(), "failed to check for an outstanding gateway MAC write")
	}, 30*time.Second, time.Second).Should(Succeed(), "gateway MAC write did not finish")
}

func purgeGatewayMACBindings(ovnkPod v1.Pod, ips ...string) error {
	if len(ips) == 0 {
		return nil
	}

	conditions := make([]string, 0, len(ips))
	for _, ip := range ips {
		conditions = append(conditions, fmt.Sprintf("$2==%q", ip))
	}
	// Capture the query output before filtering it and enable fail-fast shell
	// behavior so a failed query or any failed destroy returns a nonzero status.
	cmd := fmt.Sprintf(
		"set -eu\n"+
			"query=\"$(ovn-sbctl --timeout=9 --format=csv --no-headings --data=bare --columns=_uuid,ip list MAC_Binding)\"\n"+
			"uuids=\"$(printf '%%s\\n' \"$query\" | awk -F, '%s{print $1}')\"\n"+
			"for u in $uuids; do\n"+
			"    ovn-sbctl --timeout=9 --if-exists destroy MAC_Binding \"$u\"\n"+
			"done",
		strings.Join(conditions, "||"),
	)
	if _, err := runHostCmdWithTimeout(ovnkPod.Namespace, ovnkPod.Name, cmd, hostCommandTimeout); err != nil {
		return fmt.Errorf("failed to purge dynamic MAC bindings for %v: %w", ips, err)
	}
	return nil
}

// waitForHostAPIConnectivity verifies that the mutated node regained the
// host-network path kubelet uses to reach the Kubernetes API.
func waitForHostAPIConnectivity(ctx context.Context, cs clientset.Interface, ovnkPod v1.Pod) {
	service, err := cs.CoreV1().Services("default").Get(ctx, "kubernetes", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred(), "failed to get the Kubernetes service")
	Expect(service.Spec.ClusterIP).NotTo(BeEmpty(), "Kubernetes service has no cluster IP")

	apiAddress := net.JoinHostPort(service.Spec.ClusterIP, "443")
	cmd := fmt.Sprintf("curl --fail --connect-timeout 2 --max-time 5 -k -sS https://%s/healthz", apiAddress)
	Eventually(ctx, func(g Gomega) {
		g.Expect(flushGatewayNeighborCache(ovnkPod)).
			To(Succeed(), "failed to flush neighbor cache while waiting for host API connectivity")
		output, err := runHostCmdWithTimeout(ovnkPod.Namespace, ovnkPod.Name, cmd, hostCommandTimeout)
		g.Expect(err).NotTo(HaveOccurred(), "failed to check host connectivity to the Kubernetes API")
		g.Expect(output).To(ContainSubstring("ok"), "unexpected Kubernetes API healthz response: %s", output)
	}, 2*time.Minute, 2*time.Second).Should(Succeed(), "host did not regain Kubernetes API connectivity")
}

func logicalRouterPortMAC(ovnkPod v1.Pod, portName string) (string, error) {
	cmd := fmt.Sprintf("ovn-nbctl --if-exists get Logical_Router_Port %s mac", portName)
	output, err := runHostCmdWithTimeout(ovnkPod.Namespace, ovnkPod.Name, cmd, hostCommandTimeout)
	if err != nil {
		return "", fmt.Errorf("failed to get MAC of logical router port %s: %w", portName, err)
	}
	mac := strings.Trim(strings.TrimSpace(output), `"`)
	if mac == "" {
		return "", fmt.Errorf("logical router port %s does not exist", portName)
	}
	if _, err := net.ParseMAC(mac); err != nil {
		return "", fmt.Errorf("logical router port %s has invalid MAC %q: %w", portName, mac, err)
	}
	return mac, nil
}

func nodeGatewayAnnotationMAC(ctx context.Context, cs clientset.Interface, nodeName string) (string, error) {
	node, err := cs.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to get node %s: %w", nodeName, err)
	}
	var gatewayConfig struct {
		Default struct {
			MACAddress string `json:"mac-address"`
		} `json:"default"`
	}
	unmarshalErr := json.Unmarshal([]byte(node.Annotations[ovnkubeutil.OvnNodeL3GatewayConfig]), &gatewayConfig)
	if unmarshalErr != nil {
		return "", fmt.Errorf("failed to parse gateway config annotation for node %s: %w", nodeName, unmarshalErr)
	}
	return strings.Trim(gatewayConfig.Default.MACAddress, `"`), nil
}
