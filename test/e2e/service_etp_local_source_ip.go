// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/feature"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kubernetes/test/e2e/framework"
	e2eendpointslice "k8s.io/kubernetes/test/e2e/framework/endpointslice"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	e2eskipper "k8s.io/kubernetes/test/e2e/framework/skipper"
	"k8s.io/utils/ptr"
)

// In local gateway mode, traffic from outside the node to an
// externalTrafficPolicy=Local NodePort is DNATed on the host and sent to OVN
// through the management port. A no-SNAT exemption for the NodePort keeps the
// client source IP on that path. If the first packet of a new connection sees
// the DNAT but not yet the exemption, it is SNATed to the management port IP,
// and conntrack keeps that translation for the whole connection.
//
// ovnkube-node re-programs these rules whenever the node-local endpoints of the
// service change. The test changes them repeatedly while a client on another
// node keeps opening new connections, and fails if any connection reaches the
// backend with the backend node's management port IP as its source.
var _ = ginkgo.Describe("Service externalTrafficPolicy=Local NodePort source IP", feature.Service, func() {
	const (
		backendHTTPPort = 8080
		backendUDPPort  = 8081
		serviceHTTPPort = 80
		serviceUDPPort  = 81
		// Each cycle adds and then removes one extra local endpoint, so the
		// node re-programs the service rules twice per cycle.
		endpointChangeCycles = 10
		// Below this number of answered requests the result says nothing.
		minAnsweredRequests = 100
		clientPodName       = "etp-local-client"
	)

	f := wrappedTestFramework("svc-etp-local-src-ip")

	ginkgo.It("is kept for new connections while the node-local endpoints change", func(ctx ginkgo.SpecContext) {
		if !IsGatewayModeLocal(f.ClientSet) {
			e2eskipper.Skipf("Test requires local gateway mode")
		}
		if !isIPv4Supported(f.ClientSet) {
			e2eskipper.Skipf("Test requires an IPv4 or dual-stack cluster")
		}
		nodes, err := e2enode.GetBoundedReadySchedulableNodes(ctx, f.ClientSet, 2)
		framework.ExpectNoError(err)
		if len(nodes.Items) < 2 {
			e2eskipper.Skipf("Test requires 2 Ready nodes, but there are only %d", len(nodes.Items))
		}
		backendNode, clientNode := &nodes.Items[0], &nodes.Items[1]

		backendNodeIP, err := matchIPv4StringFamily(e2enode.GetAddresses(backendNode, v1.NodeInternalIP))
		framework.ExpectNoError(err, "backend node %s has no IPv4 InternalIP", backendNode.Name)
		clientNodeIP, err := matchIPv4StringFamily(e2enode.GetAddresses(clientNode, v1.NodeInternalIP))
		framework.ExpectNoError(err, "client node %s has no IPv4 InternalIP", clientNode.Name)
		nodeSubnets, err := util.ParseNodeHostSubnetAnnotation(backendNode, types.DefaultNetworkName)
		framework.ExpectNoError(err, "failed to read the node subnets of %s", backendNode.Name)
		nodeSubnet, err := util.MatchFirstIPNetFamily(false, nodeSubnets)
		framework.ExpectNoError(err, "backend node %s has no IPv4 node subnet", backendNode.Name)
		mgmtPortIP := util.GetNodeManagementIfAddr(nodeSubnet).IP.String()
		framework.Logf("backend node %s (%s, management port %s), client node %s (%s)",
			backendNode.Name, backendNodeIP, mgmtPortIP, clientNode.Name, clientNodeIP)

		// Every backend pod adds one endpoint address per IP family.
		addressesPerPod := 1
		if isDualStackCluster(nodes) {
			addressesPerPod = 2
		}
		backendLabels := map[string]string{"app": "etp-local-src-ip"}
		backendCommand := []string{"/agnhost", "netexec",
			fmt.Sprintf("--http-port=%d", backendHTTPPort), fmt.Sprintf("--udp-port=%d", backendUDPPort)}
		// Removing an endpoint waits for the pod to be gone; keep that short.
		fastDelete := func(pod *v1.Pod) { pod.Spec.TerminationGracePeriodSeconds = ptr.To[int64](1) }

		ginkgo.By("Creating a backend pod and an externalTrafficPolicy=Local NodePort service")
		_, err = createPod(f, "etp-local-backend-0", backendNode.Name, f.Namespace.Name, backendCommand, backendLabels, fastDelete)
		framework.ExpectNoError(err)
		svc := nodePortServiceSpecFrom("etp-local-src-ip", v1.IPFamilyPolicyPreferDualStack, backendHTTPPort, backendUDPPort,
			serviceHTTPPort, serviceUDPPort, backendLabels, v1.ServiceExternalTrafficPolicyTypeLocal)
		svc, err = f.ClientSet.CoreV1().Services(f.Namespace.Name).Create(ctx, svc, metav1.CreateOptions{})
		framework.ExpectNoError(err)
		framework.ExpectNoError(e2eendpointslice.WaitForEndpointCount(ctx, f.ClientSet, f.Namespace.Name, svc.Name, addressesPerPod))
		nodePort, _ := nodePortsFromService(svc)
		target := fmt.Sprintf("http://%s/clientip", net.JoinHostPort(backendNodeIP, fmt.Sprint(nodePort)))

		// The client runs in the host network of another node, so its traffic
		// reaches the backend node from outside, like external traffic does.
		// Every curl is a new connection. Several run at once to open many
		// connections during each rule update. netexec answers /clientip with
		// the "IP:port" it sees as the source of the request.
		ginkgo.By(fmt.Sprintf("Starting a host network client on %s that keeps opening new connections to %s", clientNode.Name, target))
		clientScript := fmt.Sprintf(`while true; do
  for i in 1 2 3 4; do
    (if out=$(curl -s --max-time 2 %s); then echo "ANSWER $out"; else echo "NO-ANSWER"; fi) &
  done
  wait
done`, target)
		_, err = createPod(f, clientPodName, clientNode.Name, f.Namespace.Name, []string{"bash", "-c", clientScript}, nil,
			func(pod *v1.Pod) { pod.Spec.HostNetwork = true })
		framework.ExpectNoError(err)

		ginkgo.By(fmt.Sprintf("Adding and removing a second local endpoint %d times", endpointChangeCycles))
		for i := 1; i <= endpointChangeCycles; i++ {
			podName := fmt.Sprintf("etp-local-backend-%d", i)
			_, err = createPod(f, podName, backendNode.Name, f.Namespace.Name, backendCommand, backendLabels, fastDelete)
			framework.ExpectNoError(err)
			framework.ExpectNoError(e2eendpointslice.WaitForEndpointCount(ctx, f.ClientSet, f.Namespace.Name, svc.Name, 2*addressesPerPod))
			// Give ovnkube-node time to re-program the rules, so the next
			// change opens its own update window instead of merging with this one.
			time.Sleep(2 * time.Second)
			framework.ExpectNoError(e2epod.DeletePodWithWaitByName(ctx, f.ClientSet, podName, f.Namespace.Name))
			framework.ExpectNoError(e2eendpointslice.WaitForEndpointCount(ctx, f.ClientSet, f.Namespace.Name, svc.Name, addressesPerPod))
			time.Sleep(2 * time.Second)
		}

		ginkgo.By("Checking the source IP that the backend saw for every answered request")
		logs, err := e2epod.GetPodLogs(ctx, f.ClientSet, f.Namespace.Name, clientPodName, clientPodName+"-container")
		framework.ExpectNoError(err)
		sourceCounts := map[string]int{}
		answered, notAnswered := 0, 0
		for _, line := range strings.Split(logs, "\n") {
			switch {
			case strings.HasPrefix(line, "ANSWER "):
				answered++
				source, _, err := net.SplitHostPort(strings.TrimPrefix(line, "ANSWER "))
				if err != nil {
					source = "unparsable: " + line
				}
				sourceCounts[source]++
			case line == "NO-ANSWER":
				// A connection that starts while an update has removed the
				// DNAT can time out. The client retries, so this is not the
				// failure this test looks for.
				notAnswered++
			}
		}
		framework.Logf("answered requests: %d, not answered: %d, source IPs seen by the backend: %v",
			answered, notAnswered, sourceCounts)

		gomega.Expect(answered).To(gomega.BeNumerically(">=", minAnsweredRequests),
			"the client got too few answers for a meaningful result")
		gomega.Expect(sourceCounts).To(gomega.HaveKey(clientNodeIP),
			"no request reached the backend with the client node IP as its source")
		gomega.Expect(sourceCounts).NotTo(gomega.HaveKey(mgmtPortIP),
			"%d new connections reached the backend SNATed to the management port IP %s of node %s",
			sourceCounts[mgmtPortIP], mgmtPortIP, backendNode.Name)
	})
})
