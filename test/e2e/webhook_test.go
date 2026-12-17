// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/kubernetes/test/e2e/framework"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	utilnet "k8s.io/utils/net"

	nadclient "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/thirdparty/crd/network-attachment-definition-client/v1/apis/clientset/versioned/typed/k8s.cni.cncf.io/v1"

	ovntypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/feature"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/images"
)

var _ = ginkgo.Describe("Pod network annotation admission", func() {
	f := wrappedTestFramework("pod-network-admission")
	ginkgo.BeforeEach(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, err := f.ClientSet.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx, "ovn-kubernetes-admission-webhook-pod", metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			ginkgo.Skip("requires the OVN pod admission webhook")
		}
		framework.ExpectNoError(err, "read OVN pod admission webhook configuration")
	})
	ginkgo.DescribeTable("rejects protected annotations on creation and updates", func(key string) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		pods := f.ClientSet.CoreV1().Pods(f.Namespace.Name)
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "annotation-test", Annotations: map[string]string{key: ""}}, Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "test", Image: images.AgnHost()}},
			// Keep the pod unscheduled so no allocator races with the admission checks.
			SchedulingGates: []corev1.PodSchedulingGate{{Name: "example.com/admission-test"}},
		}}
		_, err := pods.Create(ctx, pod, metav1.CreateOptions{})
		gomega.Expect(err).To(gomega.HaveOccurred(), "creation with protected annotation %s must be rejected", key)
		gomega.Expect(err.Error()).To(gomega.ContainSubstring("must not be supplied on pod creation"), "creation with %s must be rejected by the OVN webhook", key)
		pod.Annotations = nil
		_, err = pods.Create(ctx, pod, metav1.CreateOptions{})
		framework.ExpectNoError(err, "create pod without protected annotations")
		patch := []byte(fmt.Sprintf(`{"metadata":{"annotations":{%q:"forged"}}}`, key))
		for _, subresource := range [][]string{nil, {"status"}} {
			_, err = pods.Patch(ctx, pod.Name, ktypes.MergePatchType, patch, metav1.PatchOptions{}, subresource...)
			gomega.Expect(err).To(gomega.HaveOccurred(), "patch of protected annotation %s via subresource %v must be rejected", key, subresource)
			gomega.Expect(err.Error()).To(gomega.ContainSubstring("not allowed to set"), "patch of %s via subresource %v must be rejected by the OVN webhook", key, subresource)
		}
		_, err = pods.Patch(ctx, pod.Name, ktypes.MergePatchType, []byte(`{"metadata":{"annotations":{"example.com/note":"allowed"}}}`), metav1.PatchOptions{})
		framework.ExpectNoError(err, "patch unrelated annotation on pod %s", pod.Name)
	},
		ginkgo.Entry("pod network allocation", OvnPodAnnotationName),
		ginkgo.Entry("DPU connection details", "k8s.ovn.org/dpu.connection-details"),
		ginkgo.Entry("DPU connection status", "k8s.ovn.org/dpu.connection-status"),
	)
})

// Keep these temporary Node objects out of the parallel suites.
var _ = ginkgo.Describe("Node chassis ID admission", ginkgo.Serial, func() {
	f := wrappedTestFramework("node-chassis-admission")
	ginkgo.It("accepts an unused chassis ID and rejects empty or duplicate first assignments", func(ctx ginkgo.SpecContext) {
		_, err := f.ClientSet.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx, "ovn-kubernetes-admission-webhook-node", metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			ginkgo.Skip("requires the OVN Node admission webhook")
		}
		framework.ExpectNoError(err, "read OVN Node admission webhook configuration")

		nodes := f.ClientSet.CoreV1().Nodes()
		newFixture := func() (*corev1.Node, kubernetes.Interface) {
			node, err := nodes.Create(ctx, &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "chassis-admission-"},
				Spec:       corev1.NodeSpec{Unschedulable: true},
			}, metav1.CreateOptions{})
			framework.ExpectNoError(err, "create temporary Node")
			ginkgo.DeferCleanup(func(ctx ginkgo.SpecContext) {
				err := nodes.Delete(ctx, node.Name, metav1.DeleteOptions{
					Preconditions: &metav1.Preconditions{UID: &node.UID},
				})
				if !apierrors.IsNotFound(err) {
					framework.ExpectNoError(err, "delete temporary Node %s", node.Name)
				}
			}, ginkgo.NodeTimeout(time.Minute))

			config := rest.CopyConfig(f.ClientConfig())
			config.Impersonate = rest.ImpersonationConfig{
				UserName: "system:ovn-node:" + node.Name,
				Groups:   []string{"system:ovn-nodes", "system:authenticated"},
			}
			client, err := kubernetes.NewForConfig(config)
			framework.ExpectNoError(err, "create OVN identity client for temporary Node %s", node.Name)
			return node, client
		}
		owner, ownerClient := newFixture()
		candidate, candidateClient := newFixture()
		patchChassisID := func(ctx context.Context, client kubernetes.Interface, nodeName, chassisID string, options metav1.PatchOptions) (*corev1.Node, error) {
			patch := []byte(fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, util.OvnNodeChassisID, chassisID))
			return client.CoreV1().Nodes().Patch(ctx, nodeName, ktypes.MergePatchType, patch, options, "status")
		}

		// Use the fixture UID as its chassis ID. Only this unique assignment
		// is persisted, so the webhook can observe it in its Node informer.
		ownerID := string(owner.UID)
		_, err = patchChassisID(ctx, ownerClient, owner.Name, ownerID, metav1.PatchOptions{})
		framework.ExpectNoError(err, "assign the temporary owner Node its chassis ID")

		dryRun := metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}}
		_, err = patchChassisID(ctx, candidateClient, candidate.Name, "", dryRun)
		gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(util.OvnNodeChassisID+" cannot be empty")),
			"the status webhook must reject an empty chassis ID")

		unusedID := string(candidate.UID)
		admitted, err := patchChassisID(ctx, candidateClient, candidate.Name, unusedID, dryRun)
		framework.ExpectNoError(err, "admit an unused chassis ID in dry-run")
		gomega.Expect(admitted.Annotations).To(gomega.HaveKeyWithValue(util.OvnNodeChassisID, unusedID))

		// The webhook sees the owner's assignment after its informer catches up.
		gomega.Eventually(ctx, func(ctx context.Context) error {
			_, err := patchChassisID(ctx, candidateClient, candidate.Name, ownerID, dryRun)
			return err
		}).WithTimeout(time.Minute).WithPolling(time.Second).Should(gomega.MatchError(gomega.ContainSubstring(
			fmt.Sprintf("chassis ID %q is already advertised by node %q", ownerID, owner.Name))),
			"the status webhook must reject an ID already assigned to another Node")

		current, err := nodes.Get(ctx, candidate.Name, metav1.GetOptions{})
		framework.ExpectNoError(err, "read temporary Node after dry-run requests")
		gomega.Expect(current.Annotations).NotTo(gomega.HaveKey(util.OvnNodeChassisID))
	}, ginkgo.SpecTimeout(2*time.Minute))
})

var _ = ginkgo.Describe("NAD network name admission", feature.NetworkSegmentation, func() {
	const nadName = "name-test"
	f := wrappedTestFramework("nad-name-admission")
	var nadClient nadclient.K8sCniCncfIoV1Interface

	ovnConfig := func(networkName string) string {
		return fmt.Sprintf(`{"cniVersion":"1.0.0","name":%q,"type":"ovn-k8s-cni-overlay","topology":"layer2","subnets":"10.200.0.0/16","role":"secondary","netAttachDefName":%q}`,
			networkName, f.Namespace.Name+"/"+nadName)
	}
	expectAdmission := func(err error, rejection, action string) {
		if rejection == "" {
			framework.ExpectNoError(err, "%s must be admitted", action)
			return
		}
		gomega.Expect(err).To(gomega.HaveOccurred(), "%s must be rejected", action)
		gomega.Expect(err.Error()).To(gomega.ContainSubstring(rejection), "%s must be rejected by the OVN webhook", action)
	}

	ginkgo.BeforeEach(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, err := f.ClientSet.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx, "ovn-kubernetes-admission-webhook-nad", metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			ginkgo.Skip("requires the OVN NAD admission webhook")
		}
		framework.ExpectNoError(err, "read OVN NAD admission webhook configuration")
		nadClient, err = nadclient.NewForConfig(f.ClientConfig())
		framework.ExpectNoError(err, "create NAD client")
	})

	// Requests are dry-run, so admission runs but no OVN network is created.
	ginkgo.DescribeTable("reserves user defined network names on creation and updates", func(networkName func(namespace string) string, rejection string) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		nads := nadClient.NetworkAttachmentDefinitions(f.Namespace.Name)
		name := networkName(f.Namespace.Name)
		dryRun := []string{metav1.DryRunAll}

		_, err := nads.Create(ctx, generateNetAttachDef(f.Namespace.Name, nadName, ovnConfig(name)), metav1.CreateOptions{DryRun: dryRun})
		expectAdmission(err, rejection, fmt.Sprintf("creation with network name %q", name))

		// A NAD of another CNI may use any name, until its config is changed to an OVN-Kubernetes one.
		foreignConfig := fmt.Sprintf(`{"cniVersion":"1.0.0","name":%q,"type":"bridge"}`, name)
		nad, err := nads.Create(ctx, generateNetAttachDef(f.Namespace.Name, nadName, foreignConfig), metav1.CreateOptions{})
		framework.ExpectNoError(err, "create NAD of another CNI with network name %q", name)
		nad.Spec.Config = ovnConfig(name)
		_, err = nads.Update(ctx, nad, metav1.UpdateOptions{DryRun: dryRun})
		expectAdmission(err, rejection, fmt.Sprintf("update to network name %q", name))
	},
		ginkgo.Entry("rejects a ClusterUserDefinedNetwork name",
			func(string) string { return "cluster_udn_test" }, "is reserved for ClusterUserDefinedNetwork"),
		ginkgo.Entry("rejects a UserDefinedNetwork name of another namespace",
			func(string) string { return "default_test" }, "is reserved for UserDefinedNetwork"),
		ginkgo.Entry("allows a UserDefinedNetwork name of its own namespace",
			func(namespace string) string { return namespace + "_test" }, ""),
		ginkgo.Entry("allows a name without a namespace prefix",
			func(string) string { return "test-network" }, ""),
	)
})

// These tests act as the ovnkube-node identity of a node, to check that a
// compromised node cannot claim network allocations it was not given.
var _ = ginkgo.Describe("Pod network annotation admission for ovnkube-node", func() {
	f := wrappedTestFramework("pod-network-node-admission")

	var (
		nodes *corev1.NodeList
		pod   *corev1.Pod
	)

	// patchAs sets the pod network annotation to podNetworks with the
	// ovnkube-node identity of nodeName. The request is a dry run: admission
	// decides on it, but the allocations of the running pod are never replaced.
	patchAs := func(ctx context.Context, nodeName, podNetworks string) error {
		config := rest.CopyConfig(f.ClientConfig())
		config.Impersonate = rest.ImpersonationConfig{
			UserName: "system:ovn-node:" + nodeName,
			Groups:   []string{"system:ovn-nodes", "system:authenticated"},
		}
		nodeClient, err := kubernetes.NewForConfig(config)
		framework.ExpectNoError(err, "create client for the ovnkube-node identity of %s", nodeName)
		patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]string{OvnPodAnnotationName: podNetworks}}})
		framework.ExpectNoError(err, "marshal patch")
		_, err = nodeClient.CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name, ktypes.MergePatchType, patch,
			metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}}, "status")
		return err
	}
	// podNetworks returns a pod network annotation with one entry, for the
	// given network. Any other entry of the pod is removed by the patch.
	podNetworks := func(network string, ip *net.IPNet, extra string) string {
		return fmt.Sprintf(`{%q:{"ip_addresses":[%q],"mac_address":"0a:58:0a:80:00:05"%s}}`, network, ip.String(), extra)
	}
	// addressIn returns an address of the default network subnet of the node,
	// in the IP family of the cluster's primary pod network.
	addressIn := func(node *corev1.Node) *net.IPNet {
		subnets, err := util.ParseNodeHostSubnetAnnotation(node, ovntypes.DefaultNetworkName)
		framework.ExpectNoError(err, "parse the subnets of node %s", node.Name)
		for _, subnet := range subnets {
			if utilnet.IsIPv6CIDR(subnet) != IsIPv6Cluster(f.ClientSet) {
				continue
			}
			ip := make(net.IP, len(subnet.IP))
			copy(ip, subnet.IP)
			ip[len(ip)-1] = 200
			return &net.IPNet{IP: ip, Mask: subnet.Mask}
		}
		framework.Failf("node %s has no default network subnet of the expected IP family: %v", node.Name, subnets)
		return nil
	}

	ginkgo.BeforeEach(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_, err := f.ClientSet.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx, "ovn-kubernetes-admission-webhook-pod", metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			ginkgo.Skip("requires the OVN pod admission webhook")
		}
		framework.ExpectNoError(err, "read OVN pod admission webhook configuration")

		nodes, err = e2enode.GetBoundedReadySchedulableNodes(ctx, f.ClientSet, 2)
		framework.ExpectNoError(err, "list nodes")
		if len(nodes.Items) < 2 {
			ginkgo.Skip("requires at least 2 nodes")
		}
		podSpec := e2epod.NewAgnhostPod(f.Namespace.Name, "annotation-test", nil, nil, nil)
		podSpec.Spec.NodeName = nodes.Items[0].Name
		pod = e2epod.NewPodClient(f).CreateSync(ctx, podSpec)
	})

	ginkgo.It("rejects default network addresses that do not belong to the node", func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		podNode, otherNode := &nodes.Items[0], &nodes.Items[1]

		ginkgo.By("claiming an address of another node's subnet as the pod's node")
		forged := podNetworks(ovntypes.DefaultNetworkName, addressIn(otherNode), "")
		err := patchAs(ctx, podNode.Name, forged)
		gomega.Expect(err).To(gomega.HaveOccurred(), "an address of node %s must be rejected for a pod on node %s", otherNode.Name, podNode.Name)
		gomega.Expect(err.Error()).To(gomega.ContainSubstring(fmt.Sprintf("does not belong to %s node", podNode.Name)))

		ginkgo.By("changing the pod as another node")
		err = patchAs(ctx, otherNode.Name, forged)
		gomega.Expect(err).To(gomega.HaveOccurred(), "node %s must not change a pod on node %s", otherNode.Name, podNode.Name)
		gomega.Expect(err.Error()).To(gomega.ContainSubstring("is not allowed to modify pods"))

		ginkgo.By("setting an address of its own subnet as the pod's node")
		framework.ExpectNoError(patchAs(ctx, podNode.Name, podNetworks(ovntypes.DefaultNetworkName, addressIn(podNode), "")), "an address of node %s must be admitted for its own pod", podNode.Name)
	})

	ginkgo.It("rejects entries of networks allocated by cluster manager", feature.NetworkSegmentation, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		podNode := &nodes.Items[0]

		ginkgo.By("creating a layer2 network")
		nads, err := nadclient.NewForConfig(f.ClientConfig())
		framework.ExpectNoError(err, "create NAD client")
		nad := generateNAD(newNetworkAttachmentConfig(networkAttachmentConfigParams{
			name:      "layer2-network",
			namespace: f.Namespace.Name,
			topology:  "layer2",
			cidr:      "10.200.0.0/16,fd00:200::/64",
		}), f.ClientSet)
		_, err = nads.NetworkAttachmentDefinitions(nad.Namespace).Create(ctx, nad, metav1.CreateOptions{})
		framework.ExpectNoError(err, "create NAD %s/%s", nad.Namespace, nad.Name)

		ginkgo.By("claiming an address and a tunnel key on that network as the pod's node")
		forged := podNetworks(nad.Namespace+"/"+nad.Name,
			&net.IPNet{IP: net.ParseIP("10.200.0.5"), Mask: net.CIDRMask(16, 32)}, `,"tunnel_id":5`)
		// The webhook learns about the new NAD asynchronously.
		gomega.Eventually(func() string {
			if err := patchAs(ctx, podNode.Name, forged); err != nil {
				return err.Error()
			}
			return "the forged entry was admitted"
		}).WithTimeout(time.Minute).WithPolling(2 * time.Second).Should(gomega.ContainSubstring("is allocated by cluster manager"))
	})
})
