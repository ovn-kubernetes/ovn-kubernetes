// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"testing"

	frrapi "github.com/metallb/frr-k8s/api/v1beta1"
	frrlisters "github.com/metallb/frr-k8s/pkg/client/listers/api/v1beta1"
	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	controllerutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controller"
	ralisters "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/routeadvertisements/v1/apis/listers/routeadvertisements/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

// TestNodeEvents checks which RAs a node change reconciles. A change that
// returns true regenerates every RA through the node controller; otherwise
// only the RAs in wantQueued are reconciled.
func TestNodeEvents(t *testing.T) {
	node := func(labels map[string]string, subnets string) *corev1.Node {
		return (&testNode{Name: "node", Labels: labels, SubnetsAnnotation: subnets}).Node()
	}
	base := node(map[string]string{"zone": "a"}, `{"default":"1.1.0.0/24"}`)
	withLabels := func(labels map[string]string) *corev1.Node {
		updated := base.DeepCopy()
		updated.Labels = map[string]string{corev1.LabelHostname: "node"}
		for k, v := range labels {
			updated.Labels[k] = v
		}
		return updated
	}

	tests := []struct {
		name          string
		old, new      *corev1.Node
		evpn          bool
		wantReconcile bool
		wantQueued    []string
	}{
		{
			name: "a label no selector reads changes nothing",
			old:  base, new: withLabels(map[string]string{"zone": "a", "unrelated": "x"}),
		},
		{
			name: "a label that moves the node into an RA's selection queues only that RA",
			old:  base, new: withLabels(map[string]string{"zone": "a", "role": "egress"}),
			wantQueued: []string{"Reconcile:egress"},
		},
		{
			name: "a label that moves the node out of an RA's selection queues only that RA",
			old:  withLabels(map[string]string{"zone": "a", "role": "egress"}), new: base,
			wantQueued: []string{"Reconcile:egress"},
		},
		{
			name: "a label that changes a peering template's selection regenerates every RA",
			old:  base, new: withLabels(map[string]string{"zone": "b"}),
			wantReconcile: true,
		},
		{
			name: "a hostname change regenerates every RA, since hostnames can collide across nodes",
			old:  base, new: func() *corev1.Node { n := base.DeepCopy(); n.Labels[corev1.LabelHostname] = "other"; return n }(),
			wantReconcile: true,
		},
		{
			name: "a subnet change queues the RAs selecting the node",
			old:  base, new: node(map[string]string{"zone": "a"}, `{"default":"1.1.1.0/24"}`),
			wantQueued: []string{"Reconcile:pods"},
		},
		{
			name: "an address change queues the RAs selecting the node",
			old:  base, new: func() *corev1.Node {
				n := base.DeepCopy()
				n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.0.2.10"}}
				return n
			}(),
			wantQueued: []string{"Reconcile:pods"},
		},
		{
			name: "a VTEP change regenerates every RA, since VTEP claims span nodes",
			old:  base, new: func() *corev1.Node {
				n := base.DeepCopy()
				n.Annotations[util.OVNNodeVTEPs] = `{"vtep":{"ips":["100.64.0.1"]}}`
				return n
			}(),
			wantReconcile: true,
		},
		{
			name: "with EVPN enabled any relevant change regenerates every RA",
			old:  base, new: node(map[string]string{"zone": "a"}, `{"default":"1.1.1.0/24"}`),
			evpn:          true,
			wantReconcile: true,
		},
		{
			name: "an unrelated update changes nothing",
			old:  base, new: func() *corev1.Node {
				n := base.DeepCopy()
				n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
				return n
			}(),
		},
		{name: "an added node regenerates every RA", new: base, wantReconcile: true},
		{name: "a deleted node regenerates every RA", old: base, wantReconcile: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			previous := config.OVNKubernetesFeature.EnableEVPN
			t.Cleanup(func() { config.OVNKubernetesFeature.EnableEVPN = previous })
			config.OVNKubernetesFeature.EnableEVPN = tt.evpn

			raIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			for _, ra := range []*testRA{
				{Name: "pods", AdvertisePods: true},
				{Name: "egress", AdvertiseEgressIPs: true, NodeSelector: map[string]string{"role": "egress"}},
			} {
				g.Expect(raIndexer.Add(ra.RouteAdvertisements())).To(gomega.Succeed())
			}
			frrIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, factory.FRRConfigurationIndexers())
			template := (&testFRRConfig{Name: "zone-a", Namespace: "frr", NodeSelector: map[string]string{"zone": "a"}}).FRRConfiguration()
			g.Expect(frrIndexer.Add(template)).To(gomega.Succeed())
			// A generated configuration selects its node by hostname; the
			// hostname check covers it, so it must not count as a template.
			generated := &frrapi.FRRConfiguration{}
			generated.Name, generated.Namespace = generateName+"abc", "frr"
			generated.Labels = map[string]string{types.OvnRouteAdvertisementsKey: "pods"}
			generated.Spec.NodeSelector.MatchLabels = map[string]string{corev1.LabelHostname: "node", "unrelated": "x"}
			g.Expect(frrIndexer.Add(generated)).To(gomega.Succeed())

			queue := &controllerutil.FakeController{}
			c := &Controller{
				raLister:     ralisters.NewRouteAdvertisementsLister(raIndexer),
				frrLister:    frrlisters.NewFRRConfigurationLister(frrIndexer),
				raController: queue,
			}
			g.Expect(c.nodeNeedsUpdate(tt.old, tt.new)).To(gomega.Equal(tt.wantReconcile), "whether every RA is regenerated")
			if tt.wantQueued == nil {
				g.Expect(queue.Reconciles).To(gomega.BeEmpty(), "no RA is queued directly")
			} else {
				g.Expect(queue.Reconciles).To(gomega.ConsistOf(tt.wantQueued), "the RAs queued directly")
			}
		})
	}
}
