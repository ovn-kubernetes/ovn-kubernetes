// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/feature"

	v1 "k8s.io/api/core/v1"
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
	ginkgo.Context("when multicast enabled for namespace", func() {
		ginkgo.BeforeEach(func() {
			enableMulticastForNamespace(fr)
		})

		ginkgo.It("should be able to send multicast UDP traffic between nodes", func() {
			testMulticastUDPTraffic(fr, clientNodeInfo, serverNodeInfo, defaultPodInterface)
		})
		ginkgo.It("should be able to receive multicast IGMP query", func() {
			testMulticastIGMPQuery(fr, clientNodeInfo, serverNodeInfo, defaultPodInterface)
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

func testMulticastIGMPQuery(f *framework.Framework, clientNodeInfo, serverNodeInfo nodeInfo, iface string) {
	ginkgo.GinkgoHelper()
	const (
		mcastGroup           string = "224.1.1.1"
		mcastV6Group         string = "ff3e::4321:1234"
		multicastListenerPod string = "multicast-listener-test-pod"
		multicastSourcePod   string = "multicast-source-test-pod"
		tcpdumpFileName      string = "tcpdump.txt"
		retryTimeout                = 5 * time.Minute // polling timeout
	)
	// IPv4 uses IGMP; IPv6 uses MLD (ICMPv6). Match capture filter and assertion to the IP family.
	tcpdumpFilter := "igmp"
	queryMatch := "igmp"
	queryKind := "IGMP"
	// Bind multicast to the pod interface (group%iface), same as testMulticastUDPTraffic.
	// Multicast group, UDP (-u), TTL (-T 2), during (-t 3000) seconds, report every (-i 5) seconds
	multicastSourceCommand := []string{"bash", "-c",
		fmt.Sprintf("iperf -c %s%%%s -u -T 2 -t 3000 -i 5", mcastGroup, iface)}

	if IsIPv6Cluster(f.ClientSet) {
		// MLD types: Query=130 (0x82), Report=131 (0x83), Done=132 (0x84), MLDv2 Report=143 (0x8f)
		// ovn-controller MLD queries include a Hop-by-Hop Router Alert, so Next Header is 0
		// and the ICMPv6 type is at offset 48 (icmp6 alone would miss these).
		tcpdumpFilter = "ip6 and ip6[6] == 0 and ip6[40] == 58 and (" +
			"ip6[48] == 130 or ip6[48] == 131 or ip6[48] == 132 or ip6[48] == 143)"
		// tcpdump prints e.g. "ICMP6, multicast listener query"
		queryMatch = "multicast listener query"
		queryKind = "MLD"
		// -V sets the domain to IPv6
		multicastSourceCommand = []string{"bash", "-c",
			fmt.Sprintf("iperf -c %s%%%s -u -T 2 -t 3000 -i 5 -V", mcastV6Group, iface)}
	}

	// Quote the filter so Bash does not treat parentheses in the MLD expression as shell syntax.
	tcpDumpCommand := []string{"bash", "-c",
		fmt.Sprintf("apk update; apk add tcpdump ; tcpdump -l -i %s '%s' > %s", iface, tcpdumpFilter, tcpdumpFileName)}

	// Create a multicast source pod
	ginkgo.By("creating a multicast source pod in node " + clientNodeInfo.name)
	_, err := createGenericPod(f, multicastSourcePod, clientNodeInfo.name, f.Namespace.Name, multicastSourceCommand)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	// Create a multicast listener pod with required privileges for tcpdump to capture IGMP/MLD queries
	ginkgo.By("creating a multicast listener pod in node " + serverNodeInfo.name)
	_, err = createPod(f, multicastListenerPod, serverNodeInfo.name, f.Namespace.Name, tcpDumpCommand, nil,
		func(p *v1.Pod) {
			p.Spec.Containers[0].SecurityContext = &v1.SecurityContext{
				Privileged: func(b bool) *bool { return &b }(true),
			}
		},
	)

	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	// Wait for tcpdump on listener pod to be ready
	err = wait.PollUntilContextTimeout(context.Background(), retryInterval, retryTimeout, true /*immediate*/, func(context.Context) (bool, error) {
		kubectlOut, err := e2ekubectl.RunKubectl(f.Namespace.Name, "exec", multicastListenerPod, "--", "/bin/bash", "-c", "ls")
		if err != nil {
			framework.Failf("failed to retrieve multicast %s query: %v", queryKind, err.Error())
		}
		if !strings.Contains(kubectlOut, tcpdumpFileName) {
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		framework.Failf("failed to retrieve multicast %s query: %v", queryKind, err.Error())
	}

	ginkgo.By(fmt.Sprintf("verifying that the %s query has been received", queryKind))
	// ovn-k leaves both mcast_idle_timeout and mcast_query_interval to default which means that
	// ovn-controller will send IGMP/MLD queries every 150 seconds.
	gomega.Eventually(func() (string, error) {
		return e2ekubectl.RunKubectl(f.Namespace.Name, "exec", multicastListenerPod, "--", "/bin/bash", "-c", fmt.Sprintf("grep %q %s", queryMatch, tcpdumpFileName))
	}, 2*150*time.Second, 5*time.Second).Should(gomega.ContainSubstring(queryMatch), fmt.Sprintf("Failed to retrieve multicast %s query within the expected time", queryKind))
}

func enableMulticastForNamespace(fr *framework.Framework) {
	ginkgo.GinkgoHelper()
	// annotate namespace to enable multicast
	namespace, err := fr.ClientSet.CoreV1().Namespaces().Get(context.Background(), fr.Namespace.Name, metav1.GetOptions{})
	framework.ExpectNoError(err, "Error getting Namespace %v: %v", fr.Namespace.Name, err)
	if namespace.ObjectMeta.Annotations == nil {
		namespace.ObjectMeta.Annotations = map[string]string{}
	}
	namespace.ObjectMeta.Annotations["k8s.ovn.org/multicast-enabled"] = "true"
	_, err = fr.ClientSet.CoreV1().Namespaces().Update(context.Background(), namespace, metav1.UpdateOptions{})
	framework.ExpectNoError(err, "Error updating Namespace %v: %v", fr.Namespace.Name, err)
}
