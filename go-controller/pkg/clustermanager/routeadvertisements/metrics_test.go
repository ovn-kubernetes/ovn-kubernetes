// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package routeadvertisements

import (
	"context"
	"maps"
	"testing"
	"time"

	frrtypes "github.com/metallb/frr-k8s/api/v1beta1"
	"github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/metrics"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

func expectFRRMetrics(t *testing.T, ra string, configs, ipv4, ipv6 float64) {
	t.Helper()
	metrics.RegisterClusterManagerFunctional()
	for metric, want := range map[string]map[string]float64{
		"route_advertisement_frr_configurations":  {"": configs},
		"route_advertisement_advertised_prefixes": {"ipv4": ipv4, "ipv6": ipv6},
	} {
		name := prometheus.BuildFQName(types.MetricOvnkubeNamespace, types.MetricOvnkubeSubsystemClusterManager, metric)
		got := map[string]float64{}
		for _, sample := range ovntest.FindMetricFamily(name).GetMetric() {
			if ovntest.MetricLabelValue(sample.Label, "name") == ra {
				got[ovntest.MetricLabelValue(sample.Label, "family")] = sample.GetGauge().GetValue()
			}
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s for RA %s: got %v, want %v", metric, ra, got, want)
		}
	}
}

// controllerTotals returns the reconciles that succeeded, the FRRConfigurations
// deleted and the NADs updated by the controller over all RouteAdvertisements.
func controllerTotals(t *testing.T) (reconciles, deletes, nadUpdates float64) {
	t.Helper()
	metrics.RegisterClusterManagerFunctional()
	family := func(metric string) []*dto.Metric {
		return ovntest.FindMetricFamily(prometheus.BuildFQName(
			types.MetricOvnkubeNamespace, types.MetricOvnkubeSubsystemClusterManager, metric)).GetMetric()
	}
	for _, sample := range family("route_advertisement_controller_reconcile_duration_seconds") {
		if ovntest.MetricLabelValue(sample.Label, "result") == reconcileResultSuccess {
			reconciles = float64(sample.GetHistogram().GetSampleCount())
		}
	}
	for _, sample := range family("route_advertisement_controller_frr_configuration_processed_total") {
		if ovntest.MetricLabelValue(sample.Label, "op") == frrConfigOpDelete {
			deletes = sample.GetCounter().GetValue()
		}
	}
	for _, sample := range family("route_advertisement_controller_nad_updates_total") {
		nadUpdates = sample.GetCounter().GetValue()
	}
	return reconciles, deletes, nadUpdates
}

// Cleaning up after a deleted RouteAdvertisements is work too. It must show in
// the controller totals even though the resource's own series are removed.
func TestDeletedRouteAdvertisementCountsInControllerTotals(t *testing.T) {
	g := gomega.NewWithT(t)
	ctx := context.Background()
	tt := newFRRReconcileTest(t, g, "eth0", generatedFRRConfig("ovnk-generated-old", "node", true))
	err := tt.fakeClientset.RouteAdvertisementsClient.K8sV1().RouteAdvertisements().Delete(ctx, "ra", metav1.DeleteOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Eventually(func() bool {
		_, err := tt.c.raLister.Get("ra")
		return apierrors.IsNotFound(err)
	}, 5*time.Second).Should(gomega.BeTrue(), "the RouteAdvertisements must leave the cache")

	reconciles, deletes, nadUpdates := controllerTotals(t)
	g.Expect(tt.c.reconcile(ctx, "ra")).To(gomega.Succeed())
	gotReconciles, gotDeletes, gotNADUpdates := controllerTotals(t)

	g.Expect(tt.generatedConfigs("ra")).To(gomega.BeEmpty())
	g.Expect(gotReconciles-reconciles).To(gomega.BeEquivalentTo(1), "reconciles")
	g.Expect(gotDeletes-deletes).To(gomega.BeEquivalentTo(1), "deleted FRRConfigurations")
	g.Expect(gotNADUpdates-nadUpdates).To(gomega.BeEquivalentTo(1), "NAD updates")

	name := prometheus.BuildFQName(types.MetricOvnkubeNamespace, types.MetricOvnkubeSubsystemClusterManager,
		"route_advertisement_reconcile_duration_seconds")
	for _, sample := range ovntest.FindMetricFamily(name).GetMetric() {
		g.Expect(ovntest.MetricLabelValue(sample.Label, "name")).NotTo(gomega.Equal("ra"),
			"the deleted resource must not keep its own series")
	}
}

func TestCountAdvertisedPrefixes(t *testing.T) {
	config := func(routers ...frrtypes.Router) *frrtypes.FRRConfiguration {
		c := &frrtypes.FRRConfiguration{}
		c.Spec.BGP.Routers = routers
		return c
	}

	tests := []struct {
		name      string
		generated []*frrtypes.FRRConfiguration
		wantV4    int
		wantV6    int
	}{
		{
			name:      "no generated configurations",
			generated: nil,
		},
		{
			name:      "generated configuration with no routers",
			generated: []*frrtypes.FRRConfiguration{config()},
		},
		{
			name:      "router with no prefixes",
			generated: []*frrtypes.FRRConfiguration{config(frrtypes.Router{ASN: 1})},
		},
		{
			name: "one prefix per node, layer3 style",
			generated: []*frrtypes.FRRConfiguration{
				config(frrtypes.Router{ASN: 1, Prefixes: []string{"10.244.0.0/24"}}),
				config(frrtypes.Router{ASN: 1, Prefixes: []string{"10.244.1.0/24"}}),
				config(frrtypes.Router{ASN: 1, Prefixes: []string{"10.244.2.0/24"}}),
			},
			wantV4: 3,
		},
		{
			name: "same prefix from every node counts once, layer2 anycast style",
			generated: []*frrtypes.FRRConfiguration{
				config(frrtypes.Router{ASN: 1, Prefixes: []string{"10.210.0.0/16"}}),
				config(frrtypes.Router{ASN: 1, Prefixes: []string{"10.210.0.0/16"}}),
				config(frrtypes.Router{ASN: 1, Prefixes: []string{"10.210.0.0/16"}}),
			},
			wantV4: 1,
		},
		{
			name: "ipv6 only",
			generated: []*frrtypes.FRRConfiguration{
				config(frrtypes.Router{ASN: 1, Prefixes: []string{"fd01::/64", "fd02::/64"}}),
			},
			wantV6: 2,
		},
		{
			name: "dual stack is split by family",
			generated: []*frrtypes.FRRConfiguration{
				config(frrtypes.Router{ASN: 1, Prefixes: []string{"10.244.0.0/24", "fd01::/64"}}),
				config(frrtypes.Router{ASN: 1, Prefixes: []string{"10.244.1.0/24", "fd02::/64"}}),
			},
			wantV4: 2,
			wantV6: 2,
		},
		{
			name: "host routes, as advertised for EgressIPs and EVPN VTEPs",
			generated: []*frrtypes.FRRConfiguration{
				config(frrtypes.Router{ASN: 1, Prefixes: []string{"172.18.0.3/32", "fd00::3/128"}}),
			},
			wantV4: 1,
			wantV6: 1,
		},
		{
			name: "prefixes are counted across all routers of a configuration",
			generated: []*frrtypes.FRRConfiguration{
				config(
					frrtypes.Router{ASN: 1, Prefixes: []string{"172.18.0.3/32"}},
					frrtypes.Router{ASN: 1, VRF: "red", Prefixes: []string{"10.210.0.0/16"}},
				),
			},
			wantV4: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v4, v6 := countAdvertisedPrefixes(tt.generated)
			if v4 != tt.wantV4 || v6 != tt.wantV6 {
				t.Errorf("countAdvertisedPrefixes() = (v4=%d, v6=%d), want (v4=%d, v6=%d)",
					v4, v6, tt.wantV4, tt.wantV6)
			}
		})
	}
}
