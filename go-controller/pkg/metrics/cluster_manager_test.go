// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	ovntesting "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
)

// collectSeries returns the series of c, keeping only those that carry all the
// given labels.
func collectSeries(t *testing.T, c prometheus.Collector, labels prometheus.Labels) []*dto.Metric {
	t.Helper()
	ch := make(chan prometheus.Metric)
	go func() {
		c.Collect(ch)
		close(ch)
	}()
	var series []*dto.Metric
	for metric := range ch {
		m := &dto.Metric{}
		require.NoError(t, metric.Write(m))
		matches := true
		for name, value := range labels {
			matches = matches && ovntesting.MetricLabelValue(m.GetLabel(), name) == value
		}
		if matches {
			series = append(series, m)
		}
	}
	return series
}

func resetRouteAdvertisementMetrics() {
	metricRAReconcileDuration.Reset()
	metricRAFRRConfigurationProcessed.Reset()
	metricRANADUpdates.Reset()
	metricRAControllerReconcileDuration.Reset()
	metricRAControllerFRRConfigurationProcessed.Reset()
}

// The controller totals must keep the work done for a RouteAdvertisements that
// was deleted and recreated under the same name, while its own series restart.
func TestRouteAdvertisementControllerTotalsSurviveDeletion(t *testing.T) {
	resetRouteAdvertisementMetrics()
	t.Cleanup(resetRouteAdvertisementMetrics)
	nadUpdates := func() float64 {
		return collectSeries(t, metricRAControllerNADUpdates, nil)[0].GetCounter().GetValue()
	}
	// a plain counter cannot be reset, so compare against where it started
	nadUpdatesBefore := nadUpdates()

	record := func(name string) {
		RecordRouteAdvertisementFRRConfigurationProcess(name, "create")
		RecordRouteAdvertisementNADUpdate(name)
		RecordRouteAdvertisementReconcile(name, "success", 2*time.Second)
	}
	record("churned")
	record("idle")
	DeleteRouteAdvertisementMetrics("churned")

	churned := prometheus.Labels{"name": "churned"}
	require.Empty(t, collectSeries(t, metricRAReconcileDuration, churned))
	require.Empty(t, collectSeries(t, metricRAFRRConfigurationProcessed, churned))
	require.Empty(t, collectSeries(t, metricRANADUpdates, churned))

	record("churned")

	reconciles := collectSeries(t, metricRAControllerReconcileDuration, nil)
	require.Len(t, reconciles, 1, "both resources must share one series per result")
	require.Equal(t, "success", ovntesting.MetricLabelValue(reconciles[0].GetLabel(), "result"))
	require.EqualValues(t, 3, reconciles[0].GetHistogram().GetSampleCount())
	require.InDelta(t, 6, reconciles[0].GetHistogram().GetSampleSum(), 0.001)

	creates := collectSeries(t, metricRAControllerFRRConfigurationProcessed, nil)
	require.Len(t, creates, 1, "both resources must share one series per operation")
	require.Equal(t, "create", ovntesting.MetricLabelValue(creates[0].GetLabel(), "op"))
	require.InDelta(t, 3, creates[0].GetCounter().GetValue(), 0.001)

	require.InDelta(t, 3, nadUpdates()-nadUpdatesBefore, 0.001)

	restarted := collectSeries(t, metricRAFRRConfigurationProcessed, churned)
	require.Len(t, restarted, 1)
	require.InDelta(t, 1, restarted[0].GetCounter().GetValue(), 0.001)
}

// Outcomes and operations must stay apart in the totals: the share of unchanged
// writes is what shows wasted reconcile work.
func TestRouteAdvertisementControllerTotalsKeepResultAndOperation(t *testing.T) {
	resetRouteAdvertisementMetrics()
	t.Cleanup(resetRouteAdvertisementMetrics)

	RecordRouteAdvertisementReconcile("ra", "success", time.Second)
	RecordRouteAdvertisementReconcile("ra", "error", time.Second)
	RecordRouteAdvertisementFRRConfigurationProcess("ra", "create")
	RecordRouteAdvertisementFRRConfigurationProcess("ra", "unchanged")
	RecordRouteAdvertisementFRRConfigurationProcess("ra", "unchanged")

	for _, result := range []string{"success", "error"} {
		series := collectSeries(t, metricRAControllerReconcileDuration, prometheus.Labels{"result": result})
		require.Len(t, series, 1, result)
		require.EqualValues(t, 1, series[0].GetHistogram().GetSampleCount(), result)
	}
	for op, want := range map[string]float64{"create": 1, "unchanged": 2} {
		series := collectSeries(t, metricRAControllerFRRConfigurationProcessed, prometheus.Labels{"op": op})
		require.Len(t, series, 1, op)
		require.InDelta(t, want, series[0].GetCounter().GetValue(), 0.001, op)
	}
}

// Deleting a resource that never recorded anything must leave the totals alone.
func TestRouteAdvertisementControllerTotalsDeleteUnknown(t *testing.T) {
	resetRouteAdvertisementMetrics()
	t.Cleanup(resetRouteAdvertisementMetrics)

	RecordRouteAdvertisementReconcile("ra", "success", time.Second)
	DeleteRouteAdvertisementMetrics("unknown")

	require.Len(t, collectSeries(t, metricRAReconcileDuration, prometheus.Labels{"name": "ra"}), 1)
	require.Len(t, collectSeries(t, metricRAControllerReconcileDuration, nil), 1)
}
