// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package egressip

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/workqueue"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
)

var _ = ginkgo.Describe("onPodUpdate", func() {
	var c *Controller

	ginkgo.BeforeEach(func() {
		c = &Controller{
			podQueue: workqueue.NewTypedRateLimitingQueueWithConfig(
				controller.DefaultRateLimiter[*corev1.Pod](),
				workqueue.TypedRateLimitingQueueConfig[*corev1.Pod]{Name: "eippods"},
			),
		}
		ginkgo.DeferCleanup(c.podQueue.ShutDown)
	})

	newPod := func(phase corev1.PodPhase, podIP string, labels map[string]string) *corev1.Pod {
		pod := newPodWithLabels(namespace1, pod1Name, node1Name, podIP, labels)
		pod.Status.Phase = phase
		return &pod
	}

	ginkgo.DescribeTable("queues the pod only if egress IP config may be affected",
		func(old, updated *corev1.Pod, expectedQueueLen int) {
			c.onPodUpdate(old, updated)
			gomega.Expect(c.podQueue.Len()).Should(gomega.Equal(expectedQueueLen),
				"unexpected work queue length after onPodUpdate for pod %s (phase %s -> %s)",
				updated.Name, old.Status.Phase, updated.Status.Phase)
		},
		ginkgo.Entry("ignores a phase change that does not complete the pod",
			newPod(corev1.PodPending, pod1IPv4, nil), newPod(corev1.PodRunning, pod1IPv4, nil), 0),
		ginkgo.Entry("queues on labels change",
			newPod(corev1.PodRunning, pod1IPv4, nil), newPod(corev1.PodRunning, pod1IPv4, egressPodLabel), 1),
		ginkgo.Entry("queues on pod IPs change",
			newPod(corev1.PodRunning, "", nil), newPod(corev1.PodRunning, pod1IPv4, nil), 1),
		ginkgo.Entry("queues when the pod succeeds",
			newPod(corev1.PodRunning, pod1IPv4, nil), newPod(corev1.PodSucceeded, pod1IPv4, nil), 1),
		ginkgo.Entry("queues when the pod fails",
			newPod(corev1.PodRunning, pod1IPv4, nil), newPod(corev1.PodFailed, pod1IPv4, nil), 1),
	)
})
