// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kubectl/pkg/util/podutils"
	"k8s.io/kubernetes/test/e2e/framework"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"

	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig"
)

// The fixture has a private filesystem so a simulated restart cannot affect
// the node's real CNI config or socket.
const cniReadinessFixture = `
from pathlib import Path
import socket
import subprocess
import sys

conf = Path("/etc/cni/net.d/10-ovn-kubernetes.conf")
conf.parent.mkdir(parents=True, exist_ok=True)
conf.write_text('{"cniVersion":"1.1.0","name":"ovn-kubernetes","type":"ovn-k8s-cni-overlay"}')
sock = Path("/var/run/ovn-kubernetes/cni/ovn-cni-server.sock")
sock.parent.mkdir(parents=True, exist_ok=True)

def expect_probe_failure(message):
    result = subprocess.run(sys.argv[1:], capture_output=True, text=True, timeout=10)
    output = result.stdout + result.stderr
    if result.returncode == 0 or message not in output:
        raise RuntimeError(f"expected {message!r}, got exit {result.returncode}: {output}")

with socket.socket(socket.AF_UNIX) as server:
    server.bind(str(sock))
# Closing the server leaves a socket file, as an abrupt restart can.
expect_probe_failure("connection refused")

sock.unlink()
with socket.socket(socket.AF_UNIX) as server:
    server.bind(str(sock))
    server.listen()
    # Leave connections unanswered so the probe has to enforce its deadline.
    expect_probe_failure("CNI STATUS timed out")
`

var _ = ginkgo.Describe("OVN-Kubernetes node CNI readiness", func() {
	f := wrappedTestFramework("node-cni-readiness")

	ginkgo.It("requires a responding CNI server even when the CNI config exists", ginkgo.SpecTimeout(2*time.Minute), func(ctx ginkgo.SpecContext) {
		ginkgo.By("Running the configured readiness probe on a Ready ovnkube-node Pod")
		namespace := deploymentconfig.Get().OVNKubernetesNamespace()
		nodes, err := f.ClientSet.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
			LabelSelector: "app=ovnkube-node",
		})
		framework.ExpectNoError(err, "listing ovnkube-node Pods")
		var node *corev1.Pod
		for i := range nodes.Items {
			if podutils.IsPodReady(&nodes.Items[i]) {
				node = &nodes.Items[i]
				break
			}
		}
		gomega.Expect(node).NotTo(gomega.BeNil(), "no Ready ovnkube-node Pod")
		containerName := getNodeContainerName()
		var nodeContainer *corev1.Container
		for i := range node.Spec.Containers {
			if node.Spec.Containers[i].Name == containerName {
				nodeContainer = &node.Spec.Containers[i]
				break
			}
		}
		gomega.Expect(nodeContainer).NotTo(gomega.BeNil(), "missing %s container", containerName)
		gomega.Expect(nodeContainer.ReadinessProbe).NotTo(gomega.BeNil())
		gomega.Expect(nodeContainer.ReadinessProbe.Exec).NotTo(gomega.BeNil())
		probe := nodeContainer.ReadinessProbe.Exec.Command
		_, stderr, err := e2epod.Exec(f.TContext(ctx), e2epod.ExecOptions{
			Command:       probe,
			Namespace:     namespace,
			PodName:       node.Name,
			ContainerName: containerName,
			CaptureStdout: true,
			CaptureStderr: true,
		})
		framework.ExpectNoError(err, "readiness probe failed on a Ready Pod: %s", stderr)

		ginkgo.By("Checking a stale socket and an unresponsive listener in an isolated Pod")
		fixture := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "cni-readiness"},
			Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers: []corev1.Container{{
					Name:            "probe",
					Image:           nodeContainer.Image,
					ImagePullPolicy: nodeContainer.ImagePullPolicy,
					Command:         append([]string{"python3", "-c", cniReadinessFixture}, probe...),
				}},
			},
		}
		fixture, err = f.ClientSet.CoreV1().Pods(f.Namespace.Name).Create(ctx, fixture, metav1.CreateOptions{})
		framework.ExpectNoError(err, "creating the readiness fixture")
		err = e2epod.WaitForPodSuccessInNamespace(ctx, f.ClientSet, fixture.Name, f.Namespace.Name)
		if err != nil {
			logs, logErr := e2epod.GetPodLogs(ctx, f.ClientSet, f.Namespace.Name, fixture.Name, "probe")
			framework.Logf("Readiness fixture logs: %s (log retrieval error: %v)", logs, logErr)
		}
		framework.ExpectNoError(err, "the fixture should reject both unavailable CNI servers")
	})
})
