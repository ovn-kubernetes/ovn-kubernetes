// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/feature"

	v1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/kubernetes/test/e2e/framework"
	e2ekubectl "k8s.io/kubernetes/test/e2e/framework/kubectl"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	e2eskipper "k8s.io/kubernetes/test/e2e/framework/skipper"
)

type nodeInfo struct {
	name   string
	nodeIP string
}

var _ = ginkgo.Describe("Multicast", feature.Multicast, func() {

	fr := wrappedTestFramework("multicast")

	var (
		clientNodeInfo, serverNodeInfo nodeInfo
	)
	ginkgo.BeforeEach(func() {
		nodes, err := e2enode.GetBoundedReadySchedulableNodes(context.TODO(), fr.ClientSet, 2)
		framework.ExpectNoError(err)
		if len(nodes.Items) < 2 {
			e2eskipper.Skipf(
				"Test requires >= 2 Ready nodes, but there are only %v nodes",
				len(nodes.Items))
		}

		ips := e2enode.CollectAddresses(nodes, v1.NodeInternalIP)

		clientNodeInfo = nodeInfo{
			name:   nodes.Items[0].Name,
			nodeIP: ips[0],
		}

		serverNodeInfo = nodeInfo{
			name:   nodes.Items[1].Name,
			nodeIP: ips[1],
		}
	})
	ginkgo.Context("IGMP querier gating", func() {
		ginkgo.It("toggles mcast_querier with the namespace multicast annotation", ginkgo.Serial, func(ctx ginkgo.SpecContext) {
			const pollTimeout = 60 * time.Second
			nodes := []string{clientNodeInfo.name, serverNodeInfo.name}
			skipUnlessMulticastSupported(ctx, fr, clientNodeInfo.name)

			ginkgo.By("checking queriers are off while the namespace is not annotated")
			skipIfUnrelatedMulticastEnabled(ctx, fr)
			expectNodeMcastQuerier(ctx, fr, nodesWithGatedQuerier(ctx, fr, nodes), "false", pollTimeout)

			ginkgo.By("enabling multicast on the namespace")
			setNamespaceMulticast(ctx, fr, "true")
			expectNodeMcastQuerier(ctx, fr, nodes, "true", pollTimeout)

			ginkgo.By("disabling multicast on the namespace")
			setNamespaceMulticast(ctx, fr, "false")
			skipIfUnrelatedMulticastEnabled(ctx, fr)
			expectNodeMcastQuerier(ctx, fr, nodesWithGatedQuerier(ctx, fr, nodes), "false", pollTimeout)
		})
	})

	ginkgo.Context("when multicast enabled for namespace", func() {
		ginkgo.BeforeEach(func() {
			enableMulticastForNamespace(fr)
		})

		ginkgo.It("should be able to send multicast UDP traffic between nodes", func() {
			testMulticastUDPTraffic(fr, clientNodeInfo, serverNodeInfo, defaultPodInterface)
		})
		ginkgo.It("should be able to receive multicast IGMP query", func() {
			testMulticastIGMPQuery(fr, clientNodeInfo, serverNodeInfo)
		})
		ginkgo.It("should preserve namespace and policy port-group membership when a pod is recreated", func(ctx ginkgo.SpecContext) {
			const podName = "recreated-pod"
			const policyName = "deny-recreated-pod"
			const pollTimeout = 60 * time.Second
			const pollInterval = time.Second
			namespace := fr.Namespace.Name
			ovnNamespace := deploymentconfig.Get().OVNKubernetesNamespace()
			// Use a schedulable node for both incarnations and inspect its local NBDB.
			apiCtx, cancel := context.WithTimeout(ctx, pollTimeout)
			dbPods, err := fr.ClientSet.CoreV1().Pods(ovnNamespace).List(apiCtx, metav1.ListOptions{
				LabelSelector: "app=ovnkube-node",
				FieldSelector: "spec.nodeName=" + clientNodeInfo.name,
			})
			cancel()
			framework.ExpectNoError(err, "find the NBDB on node %s", clientNodeInfo.name)
			gomega.Expect(dbPods.Items).To(gomega.HaveLen(1), "expected one ovnkube-node pod on %s", clientNodeInfo.name)
			dbPod := &dbPods.Items[0]
			runNBCTL := func(pollCtx context.Context, args ...string) (string, error) {
				queryCtx, cancel := context.WithTimeout(pollCtx, 10*time.Second)
				defer cancel()
				return runOVNNBCTLOnPod(queryCtx, fr, dbPod, append([]string{"--timeout=10"}, args...)...)
			}
			findGroup := func(pollCtx context.Context, ownerType, name, column string) (string, error) {
				return runNBCTL(pollCtx, "--data=bare", "--no-heading", "--columns="+column, "find", "Port_Group",
					"external_ids:k8s.ovn.org/owner-controller=default-network-controller",
					"external_ids:k8s.ovn.org/owner-type="+ownerType, fmt.Sprintf("external_ids:k8s.ovn.org/name=%q", name))
			}
			apiCtx, cancel = context.WithTimeout(ctx, pollTimeout)
			_, err = fr.ClientSet.NetworkingV1().NetworkPolicies(namespace).Create(apiCtx, &networkingv1.NetworkPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: policyName},
				Spec: networkingv1.NetworkPolicySpec{
					PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": podName}},
					PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
				},
			}, metav1.CreateOptions{})
			cancel()
			framework.ExpectNoError(err, "create the policy before either pod incarnation")
			pollCtx, cancelPoll := context.WithTimeout(ctx, pollTimeout)
			defer cancelPoll()
			gomega.Eventually(pollCtx, func() (string, error) {
				return findGroup(pollCtx, "NetworkPolicy", namespace+":"+policyName, "_uuid")
			}).WithPolling(pollInterval).ShouldNot(gomega.BeEmpty(), "wait for the selecting policy to be applied")
			cancelPoll()

			create := func() *v1.Pod {
				createCtx, cancel := context.WithTimeout(ctx, framework.PodStartTimeout)
				defer cancel()
				pod := newAgnhostPodOnNode(podName, dbPod.Spec.NodeName, map[string]string{"app": podName}, "/agnhost", "pause")
				return e2epod.NewPodClient(fr).CreateSync(createCtx, pod)
			}
			assertMembership := func(pod *v1.Pod, staleUUID string) string {
				ginkgo.GinkgoHelper()
				// Cancel in-flight queries when the whole membership poll expires.
				pollCtx, cancel := context.WithTimeout(ctx, pollTimeout)
				defer cancel()
				var portUUID string
				gomega.Eventually(pollCtx, func(g gomega.Gomega) {
					var err error
					portUUID, err = runNBCTL(pollCtx, "--data=bare", "--no-heading", "--columns=_uuid", "find", "Logical_Switch_Port",
						"name="+namespace+"_"+podName, "options:iface-id-ver="+string(pod.UID))
					g.Expect(err).NotTo(gomega.HaveOccurred(), "query the LSP belonging to pod UID %s", pod.UID)
					g.Expect(portUUID).NotTo(gomega.BeEmpty(), "the LSP must belong to the current pod UID")
					for ownerType, name := range map[string]string{"Namespace": namespace, "NetworkPolicy": namespace + ":" + policyName} {
						ports, lookupErr := findGroup(pollCtx, ownerType, name, "ports")
						g.Expect(lookupErr).NotTo(gomega.HaveOccurred(), "query %s port-group membership", ownerType)
						g.Expect(ports).To(gomega.ContainSubstring(portUUID), "%s must contain the current port", ownerType)
						if staleUUID != "" && staleUUID != portUUID {
							g.Expect(ports).NotTo(gomega.ContainSubstring(staleUUID), "%s must not retain the deleted port", ownerType)
						}
					}
				}).WithPolling(pollInterval).Should(gomega.Succeed(), "reconcile namespace and policy membership for pod UID %s", pod.UID)
				return portUUID
			}
			oldPod := create()
			oldPortUUID := assertMembership(oldPod, "")
			deleteCtx, cancel := context.WithTimeout(ctx, e2epod.PodDeleteTimeout)
			err = e2epod.DeletePodWithWait(deleteCtx, fr.ClientSet, oldPod)
			cancel()
			framework.ExpectNoError(err, "delete the original pod")
			newPod := create()
			gomega.Expect(newPod.UID).NotTo(gomega.Equal(oldPod.UID), "the recreated pod must have a different UID to exercise replacement cleanup")
			assertMembership(newPod, oldPortUUID)
		})
	})
})

func testMulticastUDPTraffic(fr *framework.Framework, clientNodeInfo, serverNodeInfo nodeInfo, iface string) {
	ginkgo.GinkgoHelper()
	const (
		mcastSource  = "pod-client"
		mcastServer1 = "pod-server1"
		mcastServer2 = "pod-server2"
		mcastServer3 = "pod-server3"
	)
	var (
		mcastGroupIPv4    = "224.3.3.3"
		mcastGroupIPv4Bad = "224.5.5.5"
		mcastGroupIPv6    = "ff3e::4321:1234"
		mcastGroupIPv6Bad = "ff3e::4321:1235"
	)

	mcastGroup := mcastGroupIPv4
	mcastGroupBad := mcastGroupIPv4Bad
	if IsIPv6Cluster(fr.ClientSet) {
		mcastGroup = mcastGroupIPv6
		mcastGroupBad = mcastGroupIPv6Bad
	}
	ns := fr.Namespace.Name
	// Start the multicast source (iperf client is the sender in multicast)
	ginkgo.By("creating a pod as a multicast source in node " + clientNodeInfo.name)
	// multicast group (-c 224.3.3.3), UDP (-u), TTL (-T 3), during (-t 3000) seconds, report every (-i 5) seconds
	iperf := fmt.Sprintf("iperf -c %s%%%s -u -T 3 -t 3000 -i 5", mcastGroup, iface)
	if IsIPv6Cluster(fr.ClientSet) {
		iperf = iperf + " -V"
	}
	cmd := []string{"/bin/sh", "-c", iperf}
	clientPod := newLatestAgnhostPod(fr.Namespace.Name, mcastSource, cmd...)
	clientPod.Spec.NodeName = clientNodeInfo.name
	e2epod.NewPodClient(fr).CreateSync(context.TODO(), clientPod)

	// Start a multicast listener on the same groups and verify it received the traffic (iperf server is the multicast listener)
	// join multicast group (-B 224.3.3.3), UDP (-u), during (-t 30) seconds, report every (-i 1) seconds
	ginkgo.By("creating first multicast listener pod in node " + serverNodeInfo.name)
	iperf = fmt.Sprintf("iperf -s -B %s%%%s -u -t 180 -i 5", mcastGroup, iface)
	if IsIPv6Cluster(fr.ClientSet) {
		iperf = iperf + " -V"
	}
	cmd = []string{"/bin/sh", "-c", iperf}
	mcastServerPod1 := newLatestAgnhostPod(fr.Namespace.Name, mcastServer1, cmd...)
	mcastServerPod1.Spec.NodeName = serverNodeInfo.name
	e2epod.NewPodClient(fr).CreateSync(context.TODO(), mcastServerPod1)

	// Start a multicast listener on on other group and verify it does not receive the traffic (iperf server is the multicast listener)
	// join multicast group (-B 224.4.4.4), UDP (-u), during (-t 30) seconds, report every (-i 1) seconds
	ginkgo.By("creating second multicast listener pod in node " + serverNodeInfo.name)
	iperf = fmt.Sprintf("iperf -s -B %s%%%s -u -t 180 -i 5", mcastGroupBad, iface)
	if IsIPv6Cluster(fr.ClientSet) {
		iperf = iperf + " -V"
	}
	cmd = []string{"/bin/sh", "-c", iperf}
	mcastServerPod2 := newLatestAgnhostPod(fr.Namespace.Name, mcastServer2, cmd...)
	mcastServerPod2.Spec.NodeName = serverNodeInfo.name
	e2epod.NewPodClient(fr).CreateSync(context.TODO(), mcastServerPod2)

	// Start a multicast listener on the same groups and verify it received the traffic (iperf server is the multicast listener)
	// join multicast group (-B 224.3.3.3), UDP (-u), during (-t 30) seconds, report every (-i 1) seconds
	ginkgo.By("creating first multicast listener pod in node " + clientNodeInfo.name)
	iperf = fmt.Sprintf("iperf -s -B %s%%%s -u -t 180 -i 5", mcastGroup, iface)
	if IsIPv6Cluster(fr.ClientSet) {
		iperf = iperf + " -V"
	}
	cmd = []string{"/bin/sh", "-c", iperf}
	mcastServerPod3 := newLatestAgnhostPod(fr.Namespace.Name, mcastServer3, cmd...)
	mcastServerPod3.Spec.NodeName = clientNodeInfo.name
	e2epod.NewPodClient(fr).CreateSync(context.TODO(), mcastServerPod3)

	ginkgo.By("checking if pod server1 received multicast traffic")
	gomega.Eventually(func() (string, error) {
		return e2epod.GetPodLogs(context.TODO(), fr.ClientSet, ns, mcastServer1, mcastServer1)
	},
		30*time.Second, 1*time.Second).Should(gomega.ContainSubstring("connected"))

	ginkgo.By("checking if pod server2 does not received multicast traffic")
	gomega.Eventually(func() (string, error) {
		return e2epod.GetPodLogs(context.TODO(), fr.ClientSet, ns, mcastServer2, mcastServer2)
	},
		30*time.Second, 1*time.Second).ShouldNot(gomega.ContainSubstring("connected"))

	ginkgo.By("checking if pod server3 received multicast traffic")
	gomega.Eventually(func() (string, error) {
		return e2epod.GetPodLogs(context.TODO(), fr.ClientSet, ns, mcastServer3, mcastServer3)
	},
		30*time.Second, 1*time.Second).Should(gomega.ContainSubstring("connected"))

}

func testMulticastIGMPQuery(f *framework.Framework, clientNodeInfo, serverNodeInfo nodeInfo) {
	ginkgo.GinkgoHelper()
	const (
		mcastGroup           string = "224.1.1.1"
		mcastV6Group         string = "ff3e::4321:1234"
		multicastListenerPod string = "multicast-listener-test-pod"
		multicastSourcePod   string = "multicast-source-test-pod"
		tcpdumpFileName      string = "tcpdump.txt"
		retryTimeout                = 5 * time.Minute // polling timeout
	)
	var (
		tcpDumpCommand = []string{"bash", "-c",
			fmt.Sprintf("apk update; apk add tcpdump ; tcpdump -i any igmp > %s", tcpdumpFileName)}
		// Multicast group (-c 224.1.1.1), UDP (-u), TTL (-T 2), during (-t 3000) seconds, report every (-i 5) seconds
		multicastSourceCommand = []string{"bash", "-c",
			fmt.Sprintf("iperf -c %s -u -T 2 -t 3000 -i 5", mcastGroup)}
	)

	// FIXME(trozet): the tcpdump filter is not correct for ipv6, it should be
	// 'icmp6 and (ip6[40] == 0x8a or ip6[40] == 0x8b or ip6[40] == 0x8c or ip6[40] == 0x8d)'
	// additionally this function needs to be modified like testMulticastUDPTraffic to specify correct pod interfaces
	if IsIPv6Cluster(f.ClientSet) {
		// Multicast group (-c ff3e::4321:1234), UDP (-u), TTL (-T 2), during (-t 3000) seconds, report every (-i 5) seconds, -V (Set the domain to IPv6)
		multicastSourceCommand = []string{"bash", "-c",
			fmt.Sprintf("iperf -c %s -u -T 2 -t 3000 -i 5 -V", mcastV6Group)}
	}
	// Create a multicast source pod
	ginkgo.By("creating a multicast source pod in node " + clientNodeInfo.name)
	_, err := createGenericPod(f, multicastSourcePod, clientNodeInfo.name, f.Namespace.Name, multicastSourceCommand)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	// Create a multicast listener pod
	ginkgo.By("creating a multicast listener pod in node " + serverNodeInfo.name)
	_, err = createGenericPod(f, multicastListenerPod, serverNodeInfo.name, f.Namespace.Name, tcpDumpCommand)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	// Wait for tcpdump on listener pod to be ready
	err = wait.PollUntilContextTimeout(context.Background(), retryInterval, retryTimeout, true /*immediate*/, func(context.Context) (bool, error) {
		kubectlOut, err := e2ekubectl.RunKubectl(f.Namespace.Name, "exec", multicastListenerPod, "--", "/bin/bash", "-c", "ls")
		if err != nil {
			framework.Failf("failed to retrieve multicast IGMP query: %v", err.Error())
		}
		if !strings.Contains(kubectlOut, tcpdumpFileName) {
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		framework.Failf("failed to retrieve multicast IGMP query: %v", err.Error())
	}

	ginkgo.By("verifying that the IGMP query has been received")
	// ovn-k leaves both mcast_idle_timeout and mcast_query_interval to default which means that
	// ovn-controller will send IGMP queries every 150 seconds.
	gomega.Eventually(func() (string, error) {
		return e2ekubectl.RunKubectl(f.Namespace.Name, "exec", multicastListenerPod, "--", "/bin/bash", "-c", fmt.Sprintf("grep igmp %s", tcpdumpFileName))
	}, 2*150*time.Second, 5*time.Second).Should(gomega.ContainSubstring("igmp"), "Failed to retrieve multicast IGMP query within the expected time")
}

func enableMulticastForNamespace(fr *framework.Framework) {
	ginkgo.GinkgoHelper()
	setNamespaceMulticast(context.Background(), fr, "true")
}

func setNamespaceMulticast(ctx context.Context, fr *framework.Framework, enabled string) {
	ginkgo.GinkgoHelper()
	apiCtx := ctx
	cancel := func() {}
	// The querier spec passes its context on disable. Bound those API calls.
	// The enable path passes a background context and stays unbounded.
	if ctx.Done() != nil {
		apiCtx, cancel = context.WithTimeout(ctx, 10*time.Second)
	}
	defer cancel()
	namespace, err := fr.ClientSet.CoreV1().Namespaces().Get(apiCtx, fr.Namespace.Name, metav1.GetOptions{})
	framework.ExpectNoError(err, "Error getting Namespace %v: %v", fr.Namespace.Name, err)
	if namespace.ObjectMeta.Annotations == nil {
		namespace.ObjectMeta.Annotations = map[string]string{}
	}
	namespace.ObjectMeta.Annotations["k8s.ovn.org/multicast-enabled"] = enabled
	_, err = fr.ClientSet.CoreV1().Namespaces().Update(apiCtx, namespace, metav1.UpdateOptions{})
	framework.ExpectNoError(err, "Error updating Namespace %v: %v", fr.Namespace.Name, err)
}

func skipUnlessMulticastSupported(ctx context.Context, fr *framework.Framework, nodeName string) {
	ginkgo.GinkgoHelper()
	dbPod, err := ovnNodeDBPod(ctx, fr, nodeName)
	framework.ExpectNoError(err, "find the NBDB on node %s", nodeName)
	queryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = runOVNNBCTLOnPod(queryCtx, fr, dbPod,
		"--timeout=10", "--data=bare", "--no-heading",
		"get", "Logical_Switch", nodeName, "other_config:mcast_snoop")
	if err != nil && strings.Contains(err.Error(), `no key "mcast_snoop"`) {
		e2eskipper.Skipf("multicast support is disabled; node %s has no mcast_snoop", nodeName)
	}
	framework.ExpectNoError(err, "read mcast_snoop on node %s", nodeName)
}

func ovnNodeDBPod(ctx context.Context, fr *framework.Framework, nodeName string) (*v1.Pod, error) {
	listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	dbPods, err := fr.ClientSet.CoreV1().Pods(deploymentconfig.Get().OVNKubernetesNamespace()).List(listCtx, metav1.ListOptions{
		LabelSelector: "app=ovnkube-node",
		FieldSelector: "spec.nodeName=" + nodeName,
	})
	if err != nil {
		return nil, err
	}
	if len(dbPods.Items) == 0 {
		return nil, fmt.Errorf("no ovnkube-node pod on %s", nodeName)
	}
	return &dbPods.Items[0], nil
}

func skipIfUnrelatedMulticastEnabled(ctx context.Context, fr *framework.Framework) {
	ginkgo.GinkgoHelper()
	listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	nsList, err := fr.ClientSet.CoreV1().Namespaces().List(listCtx, metav1.ListOptions{})
	cancel()
	framework.ExpectNoError(err, "list namespaces before querier-off check")

	var enabled []string
	for _, ns := range nsList.Items {
		if ns.Name == fr.Namespace.Name {
			continue
		}
		if ns.Annotations["k8s.ovn.org/multicast-enabled"] == "true" {
			enabled = append(enabled, ns.Name)
		}
	}
	if len(enabled) > 0 {
		e2eskipper.Skipf("skipping querier-off check; unrelated namespaces have multicast enabled: %s", strings.Join(enabled, ", "))
	}
}

// nodesWithGatedQuerier drops nodes that a nodes-first upgrade left on the
// previous ovnkube-node image. That release always sets mcast_querier, so the
// "off" assertions apply only to nodes already running this release. Once
// every image matches, including after control-plane-last and in lanes that
// do not set HOLDBACK_NODE, every node is checked.
func nodesWithGatedQuerier(ctx context.Context, fr *framework.Framework, nodes []string) []string {
	ginkgo.GinkgoHelper()
	previous := previousReleaseNodes(ctx, fr)
	if len(previous) == 0 {
		return nodes
	}
	skip := map[string]struct{}{}
	for _, name := range previous {
		skip[name] = struct{}{}
	}
	upgraded := make([]string, 0, len(nodes))
	for _, name := range nodes {
		if _, old := skip[name]; old {
			framework.Logf("node %s is still on the previous release; its mcast_querier stays true", name)
			continue
		}
		upgraded = append(upgraded, name)
	}
	gomega.Expect(upgraded).NotTo(gomega.BeEmpty(), "expected an upgraded node for the querier-off check")
	return upgraded
}

// previousReleaseNodes returns the nodes still running the previous
// ovnkube-node image. The image ID identifies them: the upgrade loads the old
// image onto one node under the new tag, so that node is the minority image.
// HOLDBACK_NODE, when set, names that node and its image is used instead of
// guessing. Uniform images mean there is nothing to exclude.
func previousReleaseNodes(ctx context.Context, fr *framework.Framework) []string {
	ginkgo.GinkgoHelper()
	listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pods, err := fr.ClientSet.CoreV1().Pods(deploymentconfig.Get().OVNKubernetesNamespace()).List(listCtx, metav1.ListOptions{
		LabelSelector: "app=ovnkube-node",
	})
	framework.ExpectNoError(err, "list ovnkube-node pods to find the pre-upgrade node")

	imageByNode := map[string]string{}
	nodesByImage := map[string][]string{}
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp != nil || pod.Spec.NodeName == "" {
			continue
		}
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name != "nb-ovsdb" || status.ImageID == "" {
				continue
			}
			// kind records an imported image as import-<date>@sha256:<digest>.
			// The same digest with another name prefix is still one release.
			digest := imageDigest(status.ImageID)
			imageByNode[pod.Spec.NodeName] = digest
			nodesByImage[digest] = append(nodesByImage[digest], pod.Spec.NodeName)
		}
	}
	if len(nodesByImage) < 2 {
		return nil
	}
	if holdback := os.Getenv("HOLDBACK_NODE"); holdback != "" {
		if imageID, ok := imageByNode[holdback]; ok && len(nodesByImage[imageID]) < len(imageByNode) {
			return nodesByImage[imageID]
		}
	}
	minorityCount := len(imageByNode)
	minorityImage := ""
	tied := false
	for imageID, names := range nodesByImage {
		switch {
		case len(names) < minorityCount:
			minorityCount = len(names)
			minorityImage = imageID
			tied = false
		case len(names) == minorityCount:
			tied = true
		}
	}
	if tied || minorityImage == "" || minorityCount >= len(imageByNode)-minorityCount {
		return nil
	}
	return nodesByImage[minorityImage]
}

// imageDigest is the content id of a container status image ID. A sha256
// digest is the same release whatever name prefix the runtime put in front
// of it. An ID with no digest is returned unchanged, so two such IDs stay
// distinct.
func imageDigest(imageID string) string {
	if at := strings.LastIndex(imageID, "@"); at >= 0 {
		imageID = imageID[at+1:]
	}
	if i := strings.LastIndex(imageID, "sha256:"); i >= 0 {
		return imageID[i:]
	}
	return imageID
}

func expectNodeMcastQuerier(ctx context.Context, fr *framework.Framework, nodes []string, want string, timeout time.Duration) {
	ginkgo.GinkgoHelper()
	for _, nodeName := range nodes {
		dbPod, err := ovnNodeDBPod(ctx, fr, nodeName)
		framework.ExpectNoError(err, "find the NBDB on node %s", nodeName)
		gomega.Eventually(func() (string, error) {
			queryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			out, err := runOVNNBCTLOnPod(queryCtx, fr, dbPod,
				"--timeout=10", "--data=bare", "--no-heading",
				"get", "Logical_Switch", nodeName, "other_config:mcast_querier")
			return strings.Trim(out, "\" \n"), err
		}, timeout, time.Second).Should(gomega.Equal(want), "mcast_querier on node %s", nodeName)
	}
}
