// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"k8s.io/kubernetes/test/e2e/framework"
	e2eskipper "k8s.io/kubernetes/test/e2e/framework/skipper"

	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/feature"
)

const (
	dpuHostAddressRepairPoll           = 2 * time.Second
	dpuHostAddressRepairRequestTimeout = 15 * time.Second
	dpuHostAddressRepairSetupTimeout   = time.Minute
	dpuHostAddressRepairTimeout        = 2 * time.Minute
	dpuHostAddressRepairTestTimeout    = 3 * time.Minute
	dpuHostAddressRepairCleanupTimeout = 30 * time.Second
	dpuHostCIDRsAnnotation             = "k8s.ovn.org/host-cidrs"
)

var _ = ginkgo.Describe("DPU host address annotation repair", feature.DPU, ginkgo.Serial, func() {
	f := wrappedTestFramework("dpu-host-address-annotation-repair")

	var (
		hostNodeName                 string
		hostCIDRs                    string
		primaryDPUHostAddr           string
		primaryDPUHostAddrWasRemoved bool
	)

	ginkgo.BeforeEach(func(ctx context.Context) {
		hostNodeName = ""
		hostCIDRs, primaryDPUHostAddr = "", ""
		primaryDPUHostAddrWasRemoved = false

		setupCtx, cancel := context.WithTimeout(ctx, dpuHostAddressRepairSetupTimeout)
		defer cancel()

		node, err := firstSchedulableDPUHostNode(setupCtx, f.ClientSet)
		framework.ExpectNoError(err, "failed to list DPU host nodes")
		if node == nil {
			e2eskipper.Skipf("no schedulable DPU host node found")
		}
		hostNodeName = node.Name
		var ok bool
		hostCIDRs, ok = node.Annotations[dpuHostCIDRsAnnotation]
		gomega.Expect(ok).To(gomega.BeTrue(), "expected host-cidrs on DPU host node %s", hostNodeName)
		primaryDPUHostAddr, ok = node.Annotations[uplinkDPUHostAddrAnnotation]
		gomega.Expect(ok).To(gomega.BeTrue(), "expected %s on DPU host node %s", uplinkDPUHostAddrAnnotation, hostNodeName)
	})

	ginkgo.AfterEach(func(ctx context.Context) {
		if !primaryDPUHostAddrWasRemoved {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dpuHostAddressRepairCleanupTimeout)
		defer cancel()
		err := restoreDPUHostNodeAnnotationIfUnchanged(cleanupCtx, f.ClientSet, hostNodeName, hostCIDRs, primaryDPUHostAddr)
		framework.ExpectNoError(err, "failed to restore %s on DPU host node %s", uplinkDPUHostAddrAnnotation, hostNodeName)
	})

	ginkgo.It("restores a deleted primary DPU host address without restarting the host node agent", func(ctx context.Context) {
		testCtx, cancel := context.WithTimeout(ctx, dpuHostAddressRepairTestTimeout)
		defer cancel()

		ovnNamespace := deploymentconfig.Get().OVNKubernetesNamespace()
		hostPod := dpuHostNodeAgentPod(testCtx, f.ClientSet, ovnNamespace, hostNodeName)
		hostPodRestarts := podTotalRestarts(&hostPod)

		ginkgo.By(fmt.Sprintf("removing %s while leaving host-cidrs unchanged", uplinkDPUHostAddrAnnotation))
		primaryDPUHostAddrWasRemoved = true
		deletedNode, err := removeDPUHostAddressAnnotation(testCtx, f.ClientSet, hostNodeName, hostCIDRs, primaryDPUHostAddr)
		if isDefinitiveAPIRejection(err) {
			primaryDPUHostAddrWasRemoved = false
		}
		framework.ExpectNoError(err, "failed to remove %s from DPU host node %s", uplinkDPUHostAddrAnnotation, hostNodeName)
		_, found := deletedNode.Annotations[uplinkDPUHostAddrAnnotation]
		gomega.Expect(found).To(gomega.BeFalse(), "expected %s to be absent after removal", uplinkDPUHostAddrAnnotation)
		gomega.Expect(deletedNode.Annotations[dpuHostCIDRsAnnotation]).To(gomega.Equal(hostCIDRs), "host-cidrs changed during the test")

		ginkgo.By("waiting for periodic address reconciliation to restore the annotation")
		gomega.Eventually(testCtx, func() error {
			node, err := getDPUHostNode(testCtx, f.ClientSet, hostNodeName)
			if err != nil {
				return err
			}
			if got := node.Annotations[dpuHostCIDRsAnnotation]; got != hostCIDRs {
				return gomega.StopTrying(fmt.Sprintf("host-cidrs changed from %q to %q", hostCIDRs, got))
			}
			if got := node.Annotations[uplinkDPUHostAddrAnnotation]; got != primaryDPUHostAddr {
				return fmt.Errorf("%s is %q, expected %q", uplinkDPUHostAddrAnnotation, got, primaryDPUHostAddr)
			}
			return nil
		}).WithTimeout(dpuHostAddressRepairTimeout).WithPolling(dpuHostAddressRepairPoll).Should(gomega.Succeed(),
			"expected periodic reconciliation to restore %s without changing host-cidrs", uplinkDPUHostAddrAnnotation)

		repairedHostPod := dpuHostNodeAgentPod(testCtx, f.ClientSet, ovnNamespace, hostNodeName)
		gomega.Expect(repairedHostPod.UID).To(gomega.Equal(hostPod.UID), "DPU host ovnkube-node pod was replaced")
		gomega.Expect(podTotalRestarts(&repairedHostPod)).To(gomega.Equal(hostPodRestarts), "DPU host ovnkube-node restarted")
	})
})

func firstSchedulableDPUHostNode(ctx context.Context, client kubernetes.Interface) (*corev1.Node, error) {
	requestCtx, cancel := context.WithTimeout(ctx, dpuHostAddressRepairRequestTimeout)
	defer cancel()
	nodes, err := client.CoreV1().Nodes().List(requestCtx, metav1.ListOptions{LabelSelector: uplinkDPUHostNodeLabel})
	if err != nil {
		return nil, err
	}
	for i := range nodes.Items {
		if isSchedulableDPUHostNode(&nodes.Items[i]) {
			return &nodes.Items[i], nil
		}
	}
	return nil, nil
}

func getDPUHostNode(ctx context.Context, client kubernetes.Interface, nodeName string) (*corev1.Node, error) {
	requestCtx, cancel := context.WithTimeout(ctx, dpuHostAddressRepairRequestTimeout)
	defer cancel()
	return client.CoreV1().Nodes().Get(requestCtx, nodeName, metav1.GetOptions{})
}

func dpuHostNodeAgentPod(ctx context.Context, client kubernetes.Interface, namespace, nodeName string) corev1.Pod {
	requestCtx, cancel := context.WithTimeout(ctx, dpuHostAddressRepairRequestTimeout)
	defer cancel()
	pods, err := client.CoreV1().Pods(namespace).List(requestCtx, metav1.ListOptions{
		LabelSelector: "app=ovnkube-node-dpu-host",
		FieldSelector: "spec.nodeName=" + nodeName,
	})
	framework.ExpectNoError(err, "failed to list DPU host ovnkube-node pods on %s", nodeName)
	gomega.Expect(pods.Items).To(gomega.HaveLen(1), "expected one DPU host ovnkube-node pod on %s", nodeName)
	return pods.Items[0]
}

func removeDPUHostAddressAnnotation(ctx context.Context, client kubernetes.Interface, nodeName, hostCIDRs, primaryDPUHostAddr string) (*corev1.Node, error) {
	primaryAddressPath := annotationJSONPointerPath(uplinkDPUHostAddrAnnotation)
	patchBytes, err := json.Marshal([]map[string]interface{}{
		{"op": "test", "path": annotationJSONPointerPath(dpuHostCIDRsAnnotation), "value": hostCIDRs},
		{"op": "test", "path": primaryAddressPath, "value": primaryDPUHostAddr},
		{"op": "remove", "path": primaryAddressPath},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to encode annotation removal patch: %w", err)
	}
	requestCtx, cancel := context.WithTimeout(ctx, dpuHostAddressRepairRequestTimeout)
	defer cancel()
	return client.CoreV1().Nodes().Patch(requestCtx, nodeName, types.JSONPatchType, patchBytes, metav1.PatchOptions{})
}

func annotationJSONPointerPath(annotation string) string {
	escaped := strings.ReplaceAll(strings.ReplaceAll(annotation, "~", "~0"), "/", "~1")
	return "/metadata/annotations/" + escaped
}

func isDefinitiveAPIRejection(err error) bool {
	var statusErr apierrors.APIStatus
	return errors.As(err, &statusErr) && statusErr.Status().Code >= 400 && statusErr.Status().Code < 500
}

func restoreDPUHostNodeAnnotationIfUnchanged(ctx context.Context, client kubernetes.Interface, nodeName, hostCIDRs, primaryDPUHostAddr string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		node, err := getDPUHostNode(ctx, client, nodeName)
		if err != nil {
			return err
		}
		if cidrs, found := node.Annotations[dpuHostCIDRsAnnotation]; !found || cidrs != hostCIDRs {
			return nil
		}
		if _, found := node.Annotations[uplinkDPUHostAddrAnnotation]; found {
			return nil
		}

		node.Annotations[uplinkDPUHostAddrAnnotation] = primaryDPUHostAddr
		requestCtx, cancel := context.WithTimeout(ctx, dpuHostAddressRepairRequestTimeout)
		defer cancel()
		_, err = client.CoreV1().Nodes().Update(requestCtx, node, metav1.UpdateOptions{})
		return err
	})
}
