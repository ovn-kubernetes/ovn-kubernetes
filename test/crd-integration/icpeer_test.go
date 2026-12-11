// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package crdintegration

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	api "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1"
	peers "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/icpeer/v1alpha1/apis/clientset/versioned"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/peerstate"
)

// Start readers before the API exists. Exercise the live handoff and downgrade
// with the same informers and event handlers for the entire rollout.
func TestICPeerWorkerFirst(t *testing.T) {
	server := &envtest.Environment{}
	cfg, err := server.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Stop(); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	k := kubernetes.NewForConfigOrDie(cfg)
	c := peers.NewForConfigOrDie(cfg)
	ns := "default"
	if _, err := k.CoreV1().ServiceAccounts(ns).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default"}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	for _, name := range []string{"local", "remote"} {
		meta := metav1.ObjectMeta{Name: name, Annotations: map[string]string{"example.org/noise": "initial", "k8s.ovn.org/zone-name": name}}
		if _, err := k.CoreV1().Nodes().Create(ctx, &corev1.Node{ObjectMeta: meta}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := k.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{ObjectMeta: meta, Spec: corev1.PodSpec{NodeName: name, Containers: []corev1.Container{{Name: "app", Image: "registry.k8s.io/pause:3.10"}}}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	nodeReader := peerstate.NewNodeInformer(k, c, "local", ns, 0)
	podReader := peerstate.NewPodInformer(k, c, "local", ns, 0)
	var deletes atomic.Int32
	var observed [2]atomic.Value
	const barrier = "example.org/handler-stage"
	for i, reader := range []cache.SharedIndexInformer{nodeReader, podReader} {
		_, err := reader.AddEventHandler(cache.ResourceEventHandlerFuncs{
			DeleteFunc: func(interface{}) { deletes.Add(1) },
			UpdateFunc: func(_, obj interface{}) {
				o := obj.(metav1.Object)
				if o.GetName() == "local" {
					observed[i].Store(o.GetAnnotations()[barrier])
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		go reader.RunWithContext(ctx)
	}
	check := func(stage string, projected bool) {
		t.Helper()
		err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 75*time.Second, true, func(context.Context) (bool, error) {
			if !nodeReader.HasSynced() || !podReader.HasSynced() {
				return false, nil
			}
			for _, name := range []string{"local", "remote"} {
				node, ok, err := nodeReader.GetIndexer().GetByKey(name)
				if err != nil || !ok {
					return false, err
				}
				pod, ok, err := podReader.GetIndexer().GetByKey(ns + "/" + name)
				if err != nil || !ok {
					return false, err
				}
				wantFull := name == "local" || !projected
				for _, o := range []metav1.Object{node.(*corev1.Node), pod.(*corev1.Pod)} {
					if o.GetAnnotations()["k8s.ovn.org/zone-name"] != name {
						return false, nil
					}
					if (o.GetAnnotations()["example.org/noise"] != "") != wantFull {
						return false, nil
					}
				}
			}
			return true, nil
		})
		if err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
		// These local updates follow the handoff on each handler's queue.
		// Once both callbacks see them, any earlier deletes have been counted.
		patch, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{"annotations": map[string]string{barrier: stage}}})
		if err != nil {
			t.Fatalf("encoding %s handler barrier: %v", stage, err)
		}
		if _, err := k.CoreV1().Nodes().Patch(ctx, "local", types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
			t.Fatalf("patching Node barrier for %s: %v", stage, err)
		}
		if _, err := k.CoreV1().Pods(ns).Patch(ctx, "local", types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
			t.Fatalf("patching Pod barrier for %s: %v", stage, err)
		}
		if err := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 10*time.Second, true, func(context.Context) (bool, error) {
			return observed[0].Load() == stage && observed[1].Load() == stage, nil
		}); err != nil {
			t.Fatalf("waiting for %s handler barriers: %v", stage, err)
		}
		if n := deletes.Load(); n != 0 {
			t.Fatalf("%s: %d spurious deletes during handoff", stage, n)
		}
	}
	check("worker ready before CRDs or publisher", false)
	_, err = envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{Paths: []string{filepath.Join(crdDir(), "k8s.ovn.org_icnodepeers.yaml"), filepath.Join(crdDir(), "k8s.ovn.org_icpodpeers.yaml")}})
	if err != nil {
		t.Fatal(err)
	}
	nc := c.K8sV1alpha1().ICNodePeers()
	_, err = nc.Create(ctx, &api.ICNodePeer{ObjectMeta: metav1.ObjectMeta{Name: "invalid"}, Spec: &api.ICNodePeerSpec{Ready: ptr.To(corev1.ConditionStatus("invalid")), Created: metav1.Now()}}, metav1.CreateOptions{})
	if !apierrors.IsInvalid(err) {
		t.Fatalf("expected invalid ready status, got %v", err)
	}
	for _, tc := range []struct {
		name  string
		spec  api.ICPodPeerSpec
		valid bool
	}{
		{"empty phase and dual stack", api.ICPodPeerSpec{PodIPs: []string{"10.0.0.1", "fd00::1"}}, true},
		{"explicit hostNetwork false", api.ICPodPeerSpec{HostNetwork: ptr.To(false)}, true},
		{"explicit empty IP", api.ICPodPeerSpec{PodIP: ptr.To("")}, true},
		{"oversized node name", api.ICPodPeerSpec{NodeName: strings.Repeat("x", 254)}, false},
		{"oversized port name", api.ICPodPeerSpec{Ports: []api.NamedPort{{Name: strings.Repeat("x", 16), Protocol: "TCP", Port: 80}}}, false},
		{"invalid phase", api.ICPodPeerSpec{Phase: ptr.To(corev1.PodPhase("invalid"))}, false},
		{"invalid condition", api.ICPodPeerSpec{Conditions: []api.PeerPodCondition{{Type: corev1.PodReady, Status: "invalid"}}}, false},
		{"invalid port", api.ICPodPeerSpec{Ports: []api.NamedPort{{Name: "web", Protocol: "TCP", Port: 70000}}}, false},
		{"invalid protocol", api.ICPodPeerSpec{Ports: []api.NamedPort{{Name: "web", Protocol: "TC", Port: 80}}}, false},
		{"more than two Pod IPs", api.ICPodPeerSpec{PodIPs: []string{"10.0.0.1", "fd00::1", "10.0.0.2"}}, false},
	} {
		tc.spec.Created = metav1.Now()
		admitted, err := c.K8sV1alpha1().ICPodPeers(ns).Create(ctx, &api.ICPodPeer{ObjectMeta: metav1.ObjectMeta{Name: "probe"}, Spec: tc.spec}, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		if tc.valid && err != nil || !tc.valid && !apierrors.IsInvalid(err) {
			t.Fatalf("admission for %s: %v", tc.name, err)
		}
		if tc.valid && (!ptr.Equal(admitted.Spec.HostNetwork, tc.spec.HostNetwork) || !ptr.Equal(admitted.Spec.PodIP, tc.spec.PodIP)) {
			t.Fatalf("%s: admission changed optional field presence", tc.name)
		}
	}

	// A fresh Lease can outlive a rebuilt or partially restored CRD. A newly
	// starting worker must still read the current core identities.
	leases := k.CoordinationV1().Leases(ns)
	now := metav1.NowMicro()
	if _, err := leases.Create(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: "ovnkube-ic-peer-publisher"}, Spec: coordinationv1.LeaseSpec{HolderIdentity: ptr.To("icpeer-v1alpha1"), RenewTime: &now}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := nc.Create(ctx, &api.ICNodePeer{ObjectMeta: metav1.ObjectMeta{Name: "remote", OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: "remote", UID: "retired"}}}, Spec: &api.ICNodePeerSpec{Created: metav1.Now()}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	probeCtx, stopProbe := context.WithCancel(ctx)
	coldNodes := peerstate.NewNodeInformer(k, c, "local", ns, 0)
	coldPods := peerstate.NewPodInformer(k, c, "local", ns, 0)
	go coldNodes.RunWithContext(probeCtx)
	go coldPods.RunWithContext(probeCtx)
	synced := cache.WaitForCacheSync(probeCtx.Done(), coldNodes.HasSynced, coldPods.HasSynced)
	stopProbe()
	if !synced {
		t.Fatal("partial peer inventory blocked worker startup")
	}
	for _, entry := range []struct {
		inf cache.SharedIndexInformer
		key string
	}{{coldNodes, "remote"}, {coldPods, ns + "/remote"}} {
		o, ok, err := entry.inf.GetIndexer().GetByKey(entry.key)
		if err != nil || !ok || o.(metav1.Object).GetAnnotations()["example.org/noise"] != "initial" {
			t.Fatalf("partial inventory replaced %s: %v", entry.key, err)
		}
	}

	pubCtx, stop := context.WithCancel(ctx)
	defer stop()
	nodes := coreinformers.NewNodeInformer(k, 0, cache.Indexers{})
	pods := coreinformers.NewPodInformer(k, metav1.NamespaceAll, 0, cache.Indexers{})
	go nodes.RunWithContext(pubCtx)
	go pods.RunWithContext(pubCtx)
	done := make(chan error, 1)
	go func() { done <- peerstate.Publish(pubCtx, nodes, pods, c, k, ns) }()
	check("automatic handoff to both peer streams", true)
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Advance the Lease to an expired state without waiting out its full TTL.
	l, err := leases.Get(ctx, "ovnkube-ic-peer-publisher", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	l.Spec.RenewTime = &metav1.MicroTime{Time: time.Now().Add(-3 * time.Minute)}
	if _, err = leases.Update(ctx, l, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	check("core watches restored after publisher downgrade", false)
}
