// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package peerstate

import (
	"context"
	"testing"

	virt "kubevirt.io/api/core/v1"

	corev1 "k8s.io/api/core/v1"
	equality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	peerfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1/apis/clientset/versioned/fake"
)

func TestPodPeerReconciliation(t *testing.T) {
	ctx := context.Background()
	pods := cache.NewStore(cache.MetaNamespaceKeyFunc)
	peers := cache.NewStore(cache.MetaNamespaceKeyFunc)
	clients := peerfake.NewSimpleClientset()
	client := clients.K8sV1alpha1().ICPodPeers("games")
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "launcher", Namespace: "games", UID: "seat-a",
		Labels: map[string]string{"pool": "a"}, Annotations: map[string]string{"kubevirt.io/unrelated": "a"}},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Ports: []corev1.ContainerPort{{Name: "https", ContainerPort: 443}}}}},
		Status: corev1.PodStatus{PodIP: "10.2.0.1", PodIPs: []corev1.PodIP{{IP: "10.2.0.1"}}, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	key := "games/launcher"
	sync := func() {
		t.Helper()
		if err := syncPodPeer(ctx, key, pods, peers, client); err != nil {
			t.Fatalf("reconcile %s: %v", key, err)
		}
	}
	if err := pods.Add(pod); err != nil {
		t.Fatalf("store core Pod %s: %v", key, err)
	}
	pod.Spec.NodeName = "worker-a"
	sync()
	old, err := client.Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get initial peer %s: %v", key, err)
	}
	if err = peers.Add(old); err != nil {
		t.Fatalf("store peer %s: %v", key, err)
	}
	got, err := asPod(old)
	if err != nil {
		t.Fatalf("decode initial peer %s: %v", key, err)
	}
	if got.UID != pod.UID || got.Spec.NodeName != "worker-a" || got.Status.PodIP != pod.Status.PodIP || got.Spec.Containers[0].Ports[0].Name != "https" || got.Annotations["kubevirt.io/unrelated"] != "" {
		t.Fatalf("incomplete projection: %#v", got)
	}
	clients.ClearActions()
	pod.Annotations["kubevirt.io/unrelated"] = "b"
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{RestartCount: 2}}
	sync()
	if len(clients.Actions()) != 0 {
		t.Fatal("wrote a peer for unrelated Pod churn")
	}
	pod.Labels["pool"] = "b"
	pod.Annotations[virt.MigrationTargetReadyTimestamp] = "ready"
	pod.Annotations["k8s.ovn.org/pod-networks"] = "{}"
	pod.Status.Phase = corev1.PodSucceeded
	sync()
	next, err := client.Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get updated peer %s: %v", key, err)
	}
	got, err = asPod(next)
	if err != nil {
		t.Fatalf("decode updated peer %s: %v", key, err)
	}
	if got.Labels["pool"] != "b" || got.Annotations[virt.MigrationTargetReadyTimestamp] != "ready" || got.Status.Phase != corev1.PodSucceeded || !equality.Semantic.DeepEqual(desiredPodPeer(got).Spec, next.Spec) {
		t.Fatal("lost remote update")
	}
}
