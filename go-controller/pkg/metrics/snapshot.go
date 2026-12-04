// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	prometheusclient "github.com/prometheus/client_model/go"
)

// snapshotCollector publishes the metrics of a group of collectors as one
// immutable snapshot. The collection loop updates the wrapped collectors and
// then calls refresh, which swaps the snapshot in a single step. A scrape
// therefore sees the values of one complete collection cycle, never a cycle
// that is half way through its updates. Every snapshot carries the time it
// was taken, so that timestamp always matches the values exported with it.
//
// It implements prometheus.Registerer so the existing register functions can
// add their collectors to it instead of to the scraped registry.
type snapshotCollector struct {
	sources  []prometheus.Collector
	snapshot atomic.Pointer[[]prometheus.Metric]
	// lastCollection describes the metric that reports when the snapshot was taken.
	lastCollection *prometheus.Desc
}

func newSnapshotCollector(namespace, component string) *snapshotCollector {
	return &snapshotCollector{
		lastCollection: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "", "metrics_last_collection_timestamp_seconds"),
			"The timestamp of the last completed collection of "+component+" metrics. "+
				"It does not change when a collection cycle fails to complete.",
			nil, nil),
	}
}

func (c *snapshotCollector) Register(collector prometheus.Collector) error {
	c.sources = append(c.sources, collector)
	return nil
}

func (c *snapshotCollector) MustRegister(collectors ...prometheus.Collector) {
	c.sources = append(c.sources, collectors...)
}

func (c *snapshotCollector) Unregister(prometheus.Collector) bool {
	return false
}

func (c *snapshotCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.lastCollection
	for _, source := range c.sources {
		source.Describe(ch)
	}
}

func (c *snapshotCollector) Collect(ch chan<- prometheus.Metric) {
	snapshot := c.snapshot.Load()
	if snapshot == nil {
		return
	}
	for _, metric := range *snapshot {
		ch <- metric
	}
}

// refresh replaces the published snapshot with the current values of the
// wrapped collectors.
func (c *snapshotCollector) refresh() {
	var snapshot []prometheus.Metric
	for _, source := range c.sources {
		ch := make(chan prometheus.Metric)
		go func() {
			defer close(ch)
			source.Collect(ch)
		}()
		for metric := range ch {
			snapshot = append(snapshot, freezeMetric(metric))
		}
	}
	now := float64(time.Now().UnixNano()) / float64(time.Second)
	snapshot = append(snapshot, prometheus.MustNewConstMetric(c.lastCollection, prometheus.GaugeValue, now))
	c.snapshot.Store(&snapshot)
}

// frozenMetric holds the value a metric had when the snapshot was taken.
type frozenMetric struct {
	desc  *prometheus.Desc
	value *prometheusclient.Metric
}

func freezeMetric(metric prometheus.Metric) prometheus.Metric {
	value := &prometheusclient.Metric{}
	if err := metric.Write(value); err != nil {
		// Only an invalid metric fails to write, and it never changes.
		return metric
	}
	return &frozenMetric{desc: metric.Desc(), value: value}
}

func (m *frozenMetric) Desc() *prometheus.Desc {
	return m.desc
}

func (m *frozenMetric) Write(out *prometheusclient.Metric) error {
	out.Label = m.value.Label
	out.Gauge = m.value.Gauge
	out.Counter = m.value.Counter
	out.Summary = m.value.Summary
	out.Untyped = m.value.Untyped
	out.Histogram = m.value.Histogram
	out.TimestampMs = m.value.TimestampMs
	return nil
}
