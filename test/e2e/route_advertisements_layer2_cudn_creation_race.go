// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	frrclient "github.com/metallb/frr-k8s/pkg/client/clientset/versioned"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	rav1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/routeadvertisements/v1"
	raclientset "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/routeadvertisements/v1/apis/clientset/versioned"
	apitypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/types"
	udnv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/userdefinednetwork/v1"
	udnclientset "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/userdefinednetwork/v1/apis/clientset/versioned"
	ovntypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	ovnutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/allocators"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/feature"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider"
	infraapi "github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider/api"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/kubernetes/test/e2e/framework"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	utilnet "k8s.io/utils/net"
)

var _ = ginkgo.Describe("BGP: advertised Layer2 CUDN creation race", feature.RouteAdvertisements, func() {
	f := wrappedTestFramework("bgp-layer2-startup")
	f.SkipNamespaceCreation = true

	// Each repetition starts a fresh network controller. Retrying a failed
	// request against an already running controller cannot exercise startup.
	ginkgo.It("passes external traffic through each advertising node", ginkgo.MustPassRepeatedly(10), ginkgo.SpecTimeout(10*time.Minute), func(ctx ginkgo.SpecContext) {
		nodes, err := e2enode.GetBoundedReadySchedulableNodes(ctx, f.ClientSet, 3)
		framework.ExpectNoError(err, "list schedulable nodes")
		if len(nodes.Items) < 3 {
			ginkgo.Skip("requires three schedulable nodes")
		}

		provider := infraprovider.Get()
		primary, err := provider.PrimaryNetwork()
		framework.ExpectNoError(err, "get the node infrastructure network")
		peer := infraapi.ExternalContainer{Name: routerContainerName}
		peerInterface, err := provider.GetExternalContainerNetworkInterface(peer, primary)
		framework.ExpectNoError(err, "get the BGP router interface facing the nodes")

		ns, err := f.CreateNamespace(ctx, f.BaseName, map[string]string{RequiredUDNNamespaceLabel: ""})
		framework.ExpectNoError(err, "create the primary UDN namespace")
		f.Namespace = ns
		subnets := reserveAdvertisedLayer2Subnets(ctx, f)
		const name = "bgp-layer2"
		labels := map[string]string{"app": name}

		ginkgo.By("creating RouteAdvertisements before its selected network")
		raClient := createStartupRouteAdvertisements(ctx, f, ns.Name)
		select {
		case <-time.After(5 * time.Second):
		case <-ctx.Done():
			framework.ExpectNoError(ctx.Err(), "wait before creating the CUDN")
		}
		createStartupLayer2CUDN(ctx, f, ns.Name, subnets)

		ginkgo.By("waiting for network creation and advertisement acceptance")
		gomega.Eventually(ctx, clusterUserDefinedNetworkReadyFunc(ctx, f.DynamicClient, ns.Name), 2*time.Minute, time.Second).
			Should(gomega.Succeed(), "wait for CUDN %s to become ready", ns.Name)
		gomega.Eventually(ctx, routeAdvertisementsReadyFunc(ctx, *raClient, ns.Name), 2*time.Minute, time.Second).
			Should(gomega.Succeed(), "wait for RouteAdvertisements %s to be accepted", ns.Name)

		ginkgo.By("creating a headless Service and one pod per node")
		_, err = f.ClientSet.CoreV1().Services(ns.Name).Create(ctx, &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: corev1.ServiceSpec{
				ClusterIP: corev1.ClusterIPNone,
				Selector:  labels,
				Ports:     []corev1.ServicePort{{Name: "http", Port: 8080}},
			},
		}, metav1.CreateOptions{})
		framework.ExpectNoError(err, "create the headless Service")

		podClient := f.ClientSet.CoreV1().Pods(ns.Name)
		ginkgo.DeferCleanup(func(ctx context.Context) {
			err := podClient.DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{LabelSelector: "app=" + name})
			framework.ExpectNoError(err, "delete the Layer2 test pods")
			gomega.Eventually(ctx, func(ctx context.Context) (int, error) {
				pods, err := podClient.List(ctx, metav1.ListOptions{LabelSelector: "app=" + name})
				if err != nil {
					return 0, err
				}
				return len(pods.Items), nil
			}, time.Minute, time.Second).Should(gomega.BeZero(), "wait for pods to stop using the CUDN")
		}, ginkgo.NodeTimeout(2*time.Minute))

		pods := make([]*corev1.Pod, 0, len(nodes.Items))
		nodeNames := make([]string, 0, len(nodes.Items))
		for i, node := range nodes.Items {
			nodeNames = append(nodeNames, node.Name)
			pod := newAgnhostPodOnNode(fmt.Sprintf("bgp-race-%d", i), node.Name, labels, getAgnHostHTTPPortBindFullCMD(8080)...)
			pods = append(pods, e2epod.NewPodClient(f).CreateSync(ctx, pod))
		}

		ginkgo.By("checking BGP paths and probing traffic through every advertising node")
		external := infraapi.ExternalContainer{Name: bgpExternalServerContainerName}
		serverIPs := getBGPServerContainerIPs(f)
		registerAdvertisedLayer2Diagnostics(f, nodeNames, subnets)
		for family, subnet := range subnets {
			serverIP := getFirstIPStringOfFamily(family, serverIPs)
			gomega.Expect(serverIP).NotTo(gomega.BeEmpty(), "the external BGP fixture needs a %s address", family)
			for i, node := range nodes.Items {
				nextHop, err := advertisedLayer2NodeNextHop(provider, primary, node.Name, family)
				framework.ExpectNoError(err, "get %s next hop for %s", family, node.Name)
				assertAdvertisedLayer2Route(ctx, peer, subnet, nextHop, family)

				// Use a pod on a different node to exercise the ingress node's
				// forwarding path even when FRR normally hashes to another node.
				target := pods[(i+1)%len(pods)]
				targetIP := startupPodIP(ctx, podClient, target, ns.Name, family)
				assertAdvertisedLayer2Ingress(ctx, peer, external, peerInterface.InfName, nextHop, targetIP, target.Name, family)

				pod := pods[i]
				podIP := startupPodIP(ctx, podClient, pod, ns.Name, family)
				gomega.Eventually(ctx, func() error {
					return curlAgnHostClientIPFromPod(pod.Namespace, pod.Name, podIP, serverIP, "8080")
				}, time.Minute, time.Second).Should(gomega.Succeed(),
					"external server should observe the %s source IP of pod %s", family, pod.Name)
			}
		}

		ginkgo.By("checking each node's bridge flows and SNAT rules on both routers")
		waitForAdvertisedLayer2Forwarding(ctx, f, nodeNames, subnets, true)
	})
})

func reserveAdvertisedLayer2Subnets(ctx context.Context, f *framework.Framework) map[utilnet.IPFamily]string {
	ginkgo.GinkgoHelper()
	name := f.Namespace.Name
	raClient, err := raclientset.NewForConfig(f.ClientConfig())
	framework.ExpectNoError(err, "create RouteAdvertisements client for cleanup")
	frr, err := frrclient.NewForConfig(f.ClientConfig())
	framework.ExpectNoError(err, "create FRRConfiguration client for cleanup")
	allocation, release, err := allocators.ReserveBGP(ctx, f)
	framework.ExpectNoError(err, "reserve BGP test subnets")
	// Keep the reservation until pods/VMs, the network, and its generated
	// advertisements are gone. A parallel spec can reuse the subnet on release.
	ginkgo.DeferCleanup(func(ctx context.Context) {
		cudns := f.DynamicClient.Resource(clusterUDNGVR)
		ras := raClient.K8sV1().RouteAdvertisements()
		err := ras.Delete(ctx, name, metav1.DeleteOptions{})
		if !apierrors.IsNotFound(err) {
			framework.ExpectNoError(err, "delete RouteAdvertisements %s", name)
		}
		err = cudns.Delete(ctx, name, metav1.DeleteOptions{})
		if !apierrors.IsNotFound(err) {
			framework.ExpectNoError(err, "delete CUDN %s", name)
		}
		gomega.Eventually(ctx, func(g gomega.Gomega, ctx context.Context) {
			_, err := cudns.Get(ctx, name, metav1.GetOptions{})
			g.Expect(err).To(gomega.MatchError(apierrors.IsNotFound, "NotFound"), "wait for CUDN %s to disappear", name)
			_, err = ras.Get(ctx, name, metav1.GetOptions{})
			g.Expect(err).To(gomega.MatchError(apierrors.IsNotFound, "NotFound"), "wait for RouteAdvertisements %s to disappear", name)
			exports, err := frr.ApiV1beta1().FRRConfigurations(metav1.NamespaceAll).List(ctx,
				metav1.ListOptions{LabelSelector: ovntypes.OvnRouteAdvertisementsKey + "=" + name})
			g.Expect(err).NotTo(gomega.HaveOccurred(), "list generated FRR configurations for %s", name)
			g.Expect(exports.Items).To(gomega.BeEmpty(), "wait for %s's generated FRR configurations to disappear", name)
		}, 2*time.Minute, time.Second).Should(gomega.Succeed())
		framework.ExpectNoError(release(ctx), "release BGP test subnets for %s", name)
	}, ginkgo.NodeTimeout(3*time.Minute))

	subnets := make(map[utilnet.IPFamily]string, 2)
	nodes, err := e2enode.GetBoundedReadySchedulableNodes(ctx, f.ClientSet, 1)
	framework.ExpectNoError(err, "discover the cluster address families")
	gomega.Expect(nodes.Items).NotTo(gomega.BeEmpty(), "discover a ready node")
	for _, ip := range e2enode.GetAddresses(&nodes.Items[0], corev1.NodeInternalIP) {
		switch utilnet.IPFamilyOfString(ip) {
		case utilnet.IPv4:
			subnets[utilnet.IPv4] = allocation.UDNSubnet
		case utilnet.IPv6:
			subnets[utilnet.IPv6] = allocation.UDNSubnet6
		}
	}
	gomega.Expect(subnets).NotTo(gomega.BeEmpty(), "cluster reports no supported IP families")
	return subnets
}

func createStartupRouteAdvertisements(ctx context.Context, f *framework.Framework, name string) *raclientset.Clientset {
	ginkgo.GinkgoHelper()
	raClient, err := raclientset.NewForConfig(f.ClientConfig())
	framework.ExpectNoError(err, "create RouteAdvertisements client")

	_, err = raClient.K8sV1().RouteAdvertisements().Create(ctx, &rav1.RouteAdvertisements{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: rav1.RouteAdvertisementsSpec{
			NetworkSelectors: apitypes.NetworkSelectors{{
				NetworkSelectionType: apitypes.ClusterUserDefinedNetworks,
				ClusterUserDefinedNetworkSelector: &apitypes.ClusterUserDefinedNetworkSelector{
					NetworkSelector: metav1.LabelSelector{MatchLabels: map[string]string{"advertise": name}},
				},
			}},
			FRRConfigurationSelector: metav1.LabelSelector{MatchLabels: map[string]string{"name": "receive-all"}},
			Advertisements:           []rav1.AdvertisementType{rav1.PodNetwork},
		},
	}, metav1.CreateOptions{})
	framework.ExpectNoError(err, "create RouteAdvertisements %s", name)
	return raClient
}

func createStartupLayer2CUDN(ctx context.Context, f *framework.Framework, name string, subnets map[utilnet.IPFamily]string) {
	ginkgo.GinkgoHelper()
	udnClient, err := udnclientset.NewForConfig(f.ClientConfig())
	framework.ExpectNoError(err, "create ClusterUserDefinedNetwork client")
	cudns := udnClient.K8sV1().ClusterUserDefinedNetworks()
	var cidrs udnv1.DualStackCIDRs
	for _, family := range []utilnet.IPFamily{utilnet.IPv4, utilnet.IPv6} {
		if cidr := subnets[family]; cidr != "" {
			cidrs = append(cidrs, udnv1.CIDR(cidr))
		}
	}
	layer2 := &udnv1.Layer2Config{
		Role:    udnv1.NetworkRolePrimary,
		Subnets: cidrs,
		IPAM:    &udnv1.IPAMConfig{Lifecycle: udnv1.IPAMLifecyclePersistent},
	}
	// The shared create-and-wait helper would serialize the CUDN and RA.
	_, err = cudns.Create(ctx, &udnv1.ClusterUserDefinedNetwork{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"advertise": name}},
		Spec: udnv1.ClusterUserDefinedNetworkSpec{
			NamespaceSelector: metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": f.Namespace.Name}},
			Network:           udnv1.NetworkSpec{Topology: udnv1.NetworkTopologyLayer2, Layer2: layer2},
		},
	}, metav1.CreateOptions{})
	framework.ExpectNoError(err, "create CUDN %s", name)
}

func startupPodIP(ctx context.Context, client corev1client.PodInterface, pod *corev1.Pod, cudnName string, family utilnet.IPFamily) string {
	ginkgo.GinkgoHelper()
	var ip string
	gomega.Eventually(ctx, func(ctx context.Context) error {
		current, err := client.Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		annotation, err := getPodAnnotationForAttachment(current, namespacedName(pod.Namespace, cudnName))
		if err != nil {
			return err
		}
		address := getFirstCIDROfFamily(family, annotation.IPs)
		if address == nil {
			return fmt.Errorf("pod has no %s address on CUDN %s", family, cudnName)
		}
		ip = address.IP.String()
		return nil
	}, 30*time.Second, time.Second).Should(gomega.Succeed(), "read the %s CUDN address of pod %s", family, pod.Name)
	return ip
}

func advertisedLayer2NodeNextHop(provider infraapi.Provider, primary infraapi.Network, nodeName string, family utilnet.IPFamily) (string, error) {
	iface, err := provider.GetK8NodeNetworkInterface(nodeName, primary)
	if err != nil {
		return "", fmt.Errorf("get interface on node %s: %w", nodeName, err)
	}
	if family == utilnet.IPv4 {
		if iface.IPv4 == "" {
			return "", fmt.Errorf("node %s has no IPv4 address on %s", nodeName, primary.Name())
		}
		return iface.IPv4, nil
	}
	// This is the link-local next hop used on the router's peering link.
	out, err := provider.ExecK8NodeCommand(nodeName, []string{"ip", "-o", "-6", "addr", "show", "dev", iface.InfName, "scope", "link"})
	if err != nil {
		return "", fmt.Errorf("read IPv6 link-local address on %s: %w", nodeName, err)
	}
	for _, field := range strings.Fields(out) {
		ip, _, err := net.ParseCIDR(field)
		if err == nil && ip.IsLinkLocalUnicast() {
			return ip.String(), nil
		}
	}
	return "", fmt.Errorf("node %s has no IPv6 link-local address on %s", nodeName, iface.InfName)
}

func assertAdvertisedLayer2Route(ctx context.Context, peer infraapi.ExternalContainer, subnet, nextHop string, family utilnet.IPFamily) {
	ginkgo.GinkgoHelper()
	ipVersion := familyIPFlag(family)
	gomega.Eventually(ctx, func() error {
		out, err := infraprovider.Get().ExecExternalContainerCommand(peer,
			[]string{"ip", "-j", ipVersion, "route", "show", "exact", subnet})
		if err != nil {
			return fmt.Errorf("read BGP routes for %s: %w", subnet, err)
		}
		var routes []kernelRoute
		if err := json.Unmarshal([]byte(out), &routes); err != nil {
			return fmt.Errorf("decode BGP routes for %s: %w", subnet, err)
		}
		if !hasBGPRoute(routes, subnet, nextHop) {
			return fmt.Errorf("no BGP route for %s through %s in %s", subnet, nextHop, out)
		}
		return nil
	}, time.Minute, time.Second).Should(gomega.Succeed(), "the outside router should learn the path through %s", nextHop)
}

func assertAdvertisedLayer2Ingress(ctx context.Context, peer, external infraapi.ExternalContainer, device, nextHop, podIP, podName string, family utilnet.IPFamily) {
	ginkgo.GinkgoHelper()
	gomega.Expect(device).NotTo(gomega.BeEmpty(), "the BGP router needs an interface towards the nodes")
	bits := 32
	if family == utilnet.IPv6 {
		bits = 128
	}
	provider := infraprovider.Get()
	changeRoute := func(operation string) (string, error) {
		return provider.ExecExternalContainerCommand(peer, []string{
			"ip", familyIPFlag(family), "route", operation, fmt.Sprintf("%s/%d", podIP, bits), "via", nextHop, "dev", device,
		})
	}
	// Only pin the destination under test. Other specs keep using BGP routes
	// for their own subnets, and the prefix route was verified above.
	out, err := changeRoute("add")
	framework.ExpectNoError(err, "pin destination %s to advertising next hop %s: %s", podIP, nextHop, out)
	defer func() {
		out, err := changeRoute("del")
		framework.ExpectNoError(err, "remove the pinned route for %s via %s: %s", podIP, nextHop, out)
	}()

	gomega.Eventually(ctx, func() (string, error) {
		return curlServiceAgnHostHostnameFromExternalContainer(external, podIP, "8080")
	}, time.Minute, time.Second).Should(gomega.Equal(podName),
		"the external client should reach pod %s (%s) through %s", podName, podIP, nextHop)
}

func familyIPFlag(family utilnet.IPFamily) string {
	if family == utilnet.IPv6 {
		return "-6"
	}
	return "-4"
}

func waitForAdvertisedLayer2Forwarding(ctx context.Context, f *framework.Framework, nodeNames []string, subnets map[utilnet.IPFamily]string, checkSNAT bool) {
	ginkgo.GinkgoHelper()
	bridge := deploymentconfig.Get().ExternalBridgeName()
	localGateway := IsGatewayModeLocal(f.ClientSet)
	gomega.Eventually(ctx, func(ctx context.Context) []string {
		nodePods, err := uplinkOVSPodsByNode(ctx, f)
		if err != nil {
			return []string{fmt.Sprintf("list ovnkube-node pods: %v", err)}
		}
		var failures []string
		for _, node := range nodeNames {
			pod, found := nodePods[node]
			if !found {
				failures = append(failures, "no ovnkube-node pod on "+node)
				continue
			}
			if err := checkAdvertisedLayer2Flows(f, pod, bridge, subnets, localGateway); err != nil {
				failures = append(failures, fmt.Sprintf("%s/%s: %v", node, bridge, err))
			}
			if checkSNAT {
				if err := checkAdvertisedLayer2SNATs(f, pod, subnets); err != nil {
					failures = append(failures, fmt.Sprintf("%s: %v", node, err))
				}
			}
		}
		return failures
	}, time.Minute, 2*time.Second).Should(gomega.BeEmpty(), "verify advertised Layer2 forwarding on %v", nodeNames)
}

// Check the installed ports as well as the subnet. A rule for a different
// network or the priority 103 drop rule must not satisfy the check.
func checkAdvertisedLayer2Flows(f *framework.Framework, pod corev1.Pod, bridge string, subnets map[utilnet.IPFamily]string, localGateway bool) error {
	run := func(cmd ...string) (string, error) {
		out, stderr, err := ExecCommandInContainerWithFullOutput(f, pod.Namespace, pod.Name, "ovnkube-controller", cmd...)
		if err != nil {
			return "", fmt.Errorf("%s: %w (%s)", strings.Join(cmd, " "), err, stderr)
		}
		return strings.TrimSpace(out), nil
	}
	ofport := func(name string) (string, error) {
		port, err := run("ovs-vsctl", "--timeout=5", "get", "Interface", name, "ofport")
		if err != nil {
			return "", err
		}
		if n, err := strconv.Atoi(port); err != nil || n <= 0 {
			return "", fmt.Errorf("invalid ofport %q for interface %s", port, name)
		}
		return port, nil
	}
	uplink, err := run("ovs-vsctl", "--timeout=5", "br-get-external-id", bridge, "bridge-uplink")
	if err != nil {
		return err
	}
	physical, err := ofport(uplink)
	if err != nil {
		return err
	}
	// Local gateway delivers traffic to the host stack. Shared gateway
	// delivers it to this CUDN's patch port.
	gateway := "LOCAL"
	if !localGateway {
		scopedNode := ovnutil.GetNetworkScopedNameForNetwork(ovntypes.CUDNPrefix+f.Namespace.Name, pod.Spec.NodeName)
		gateway, err = ofport(ovnutil.GetPatchPortName(bridge, scopedNode))
		if err != nil {
			return err
		}
	}
	flows, err := run("ovs-ofctl", "--timeout=5", "--no-stats", "--no-names", "dump-flows", bridge, "table=0")
	if err != nil {
		return err
	}
	var missing []string
	for family, subnet := range subnets {
		field := "nw"
		if family == utilnet.IPv6 {
			field = "ipv6"
		}
		if !hasAdvertisedRouteFlow(flows, "300", field+"_dst="+subnet, physical, gateway) {
			missing = append(missing, fmt.Sprintf("priority=300 dst=%s %s -> %s", subnet, physical, gateway))
		}
		if !hasAdvertisedRouteFlow(flows, "104", field+"_src="+subnet, gateway, physical) {
			missing = append(missing, fmt.Sprintf("priority=104 src=%s %s -> %s", subnet, gateway, physical))
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing advertised flows: %s", strings.Join(missing, ", "))
	}
	return nil
}

func hasAdvertisedRouteFlow(flows, priority, subnetMatch, inPort, outPort string) bool {
	for line := range strings.SplitSeq(flows, "\n") {
		match, action, ok := strings.Cut(line, " actions=")
		// ovs-ofctl prints output:LOCAL as LOCAL.
		if !ok || strings.TrimPrefix(action, "output:") != outPort {
			continue
		}
		fields := strings.Fields(strings.ReplaceAll(match, ",", " "))
		if slices.Contains(fields, "priority="+priority) && slices.Contains(fields, subnetMatch) && slices.Contains(fields, "in_port="+inPort) {
			return true
		}
	}
	return false
}

// A successful probe can miss a stale SNAT alongside valid rules. Read both
// routers and the subnet SNATs in one transaction in this node's zone.
func checkAdvertisedLayer2SNATs(f *framework.Framework, pod corev1.Pod, subnets map[utilnet.IPFamily]string) error {
	routers := []string{
		cudnGatewayRouterName(f.Namespace.Name, pod.Spec.NodeName),
		ovnutil.GetNetworkScopedNameForNetwork(ovntypes.CUDNPrefix+f.Namespace.Name, ovntypes.TransitRouter),
	}
	cmd := []string{"ovn-nbctl", "--timeout=5", "--format=csv", "--data=bare", "--no-headings",
		"--columns=name,nat", "list", "Logical_Router"}
	cmd = append(cmd, routers...)
	for _, subnet := range subnets {
		cmd = append(cmd, "--", "--columns=_uuid,logical_ip,match,allowed_ext_ips,exempted_ext_ips",
			"find", "NAT", "type=snat", fmt.Sprintf("logical_ip=%q", subnet))
	}
	out, stderr, err := ExecCommandInContainerWithFullOutput(f, pod.Namespace, pod.Name, deploymentconfig.Get().NBDBContainerName(), cmd...)
	if err != nil {
		return fmt.Errorf("read SNATs for %v: %w (%s)", routers, err, stderr)
	}

	// Only consider rows attached to these routers. Another network can use
	// the same subnet, and an empty match is valid with an address set.
	reader := csv.NewReader(strings.NewReader(out))
	reader.FieldsPerRecord = 2
	routerNATs := make(map[string][]string, len(routers))
	for range routers {
		row, err := reader.Read()
		if err != nil {
			return fmt.Errorf("read router NAT references: %w", err)
		}
		routerNATs[row[0]] = strings.Fields(row[1])
	}
	reader.FieldsPerRecord = 5
	rows, err := reader.ReadAll()
	if err != nil {
		return fmt.Errorf("read subnet SNAT rows: %w", err)
	}
	emptySet := func(value string) bool {
		return value == "" || value == "[]" || value == "{}"
	}
	var failures []error
	for _, router := range routers {
		for family, subnet := range subnets {
			found := false
			for _, row := range rows {
				if row[1] != subnet || !slices.Contains(routerNATs[router], row[0]) {
					continue
				}
				found = true
				match, allowed, exempted := row[2], row[3], row[4]
				if emptySet(allowed) && emptySet(exempted) && !strings.Contains(match, "ip"+string(family)+".dst") {
					failures = append(failures, fmt.Errorf("%s: SNAT %s for %s has no destination restriction (match=%q)", router, row[0], subnet, match))
				}
			}
			if !found {
				failures = append(failures, fmt.Errorf("%s: missing SNAT for %s", router, subnet))
			}
		}
	}
	return errors.Join(failures...)
}

func registerAdvertisedLayer2Diagnostics(f *framework.Framework, nodeNames []string, subnets map[utilnet.IPFamily]string) {
	ginkgo.GinkgoHelper()
	ginkgo.DeferCleanup(func(ctx context.Context) {
		if !ginkgo.CurrentSpecReport().Failed() {
			return
		}
		bridge := deploymentconfig.Get().ExternalBridgeName()
		pods, err := uplinkOVSPodsByNode(ctx, f)
		if err != nil {
			framework.Logf("find ovnkube-node pods for diagnostics: %v", err)
			return
		}
		for _, node := range nodeNames {
			pod, ok := pods[node]
			if !ok {
				framework.Logf("no ovnkube-node pod found for diagnostics on %s", node)
				continue
			}
			if err := checkAdvertisedLayer2SNATs(f, pod, subnets); err != nil {
				framework.Logf("SNAT check on %s: %v", node, err)
			}
			out, stderr, err := ExecCommandInContainerWithFullOutput(f, pod.Namespace, pod.Name, "ovnkube-controller",
				"timeout", "5", "ovs-ofctl", "dump-flows", bridge)
			if err != nil {
				framework.Logf("dump OpenFlow on %s/%s: %v (%s)", node, bridge, err, stderr)
				continue
			}
			for _, subnet := range subnets {
				var matches []string
				for _, flow := range strings.Split(out, "\n") {
					if strings.Contains(flow, subnet) {
						matches = append(matches, flow)
					}
				}
				framework.Logf("OpenFlow on %s/%s for %s: %v", node, bridge, subnet, matches)
			}
		}
	}, ginkgo.NodeTimeout(time.Minute))
}
