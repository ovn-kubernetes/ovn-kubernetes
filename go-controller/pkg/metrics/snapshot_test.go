// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
)

var _ = ginkgo.Describe("snapshotCollector", func() {
	var (
		registry *prometheus.Registry
		snapshot *snapshotCollector
		flows    *prometheus.GaugeVec
		ports    prometheus.Gauge
		waits    prometheus.Counter
	)

	const timestampName = "test_metrics_last_collection_timestamp_seconds"
	const durationName = "test_group_metrics_collection_duration_seconds"

	// scrapeAll returns the value of every series in the registry, keyed by the
	// metric name followed by its label values.
	scrapeAll := func() map[string]float64 {
		families, err := registry.Gather()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		values := map[string]float64{}
		for _, family := range families {
			for _, metric := range family.GetMetric() {
				key := family.GetName()
				for _, label := range metric.GetLabel() {
					key += "/" + label.GetValue()
				}
				if metric.GetCounter() != nil {
					values[key] = metric.GetCounter().GetValue()
				} else {
					values[key] = metric.GetGauge().GetValue()
				}
			}
		}
		return values
	}

	// scrape leaves out the collection timestamp, which differs on every refresh.
	scrape := func() map[string]float64 {
		values := scrapeAll()
		delete(values, timestampName)
		return values
	}

	// scrapeDuration returns the number of collections recorded in the duration
	// histogram and the sum of their durations.
	scrapeDuration := func() (uint64, float64) {
		families, err := registry.Gather()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		for _, family := range families {
			if family.GetName() == durationName {
				histogram := family.GetMetric()[0].GetHistogram()
				return histogram.GetSampleCount(), histogram.GetSampleSum()
			}
		}
		return 0, 0
	}

	ginkgo.BeforeEach(func() {
		registry = prometheus.NewRegistry()
		snapshot = newSnapshotCollector("test", "test")
		flows = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_flows"}, []string{"bridge"})
		ports = prometheus.NewGauge(prometheus.GaugeOpts{Name: "test_ports"})
		waits = prometheus.NewCounter(prometheus.CounterOpts{Name: "test_waits_total"})
		snapshot.MustRegister(flows, ports)
		gomega.Expect(snapshot.Register(waits)).To(gomega.Succeed())
		registry.MustRegister(snapshot)
	})

	ginkgo.It("exposes nothing before the first refresh", func() {
		flows.WithLabelValues("br-int").Set(10)
		ports.Set(2)

		gomega.Expect(scrapeAll()).To(gomega.BeEmpty())
	})

	ginkgo.It("reports when the snapshot was taken", func() {
		start := float64(time.Now().UnixNano()) / float64(time.Second)
		snapshot.refresh()
		first := scrapeAll()[timestampName]
		gomega.Expect(first).To(gomega.BeNumerically(">=", start))

		// The timestamp belongs to the snapshot and does not move between refreshes.
		gomega.Expect(scrapeAll()[timestampName]).To(gomega.Equal(first))

		time.Sleep(time.Millisecond)
		snapshot.refresh()
		gomega.Expect(scrapeAll()[timestampName]).To(gomega.BeNumerically(">", first))
	})

	ginkgo.It("publishes a collection duration with the values of the same collection", func() {
		const updateTime = 20 * time.Millisecond
		duration := newCollectionDuration("test", "group", "test")
		snapshot.MustRegister(duration)

		timeCollection(duration, func() {
			ports.Set(2)
			time.Sleep(updateTime)
		})
		// Nothing is visible until the snapshot is refreshed.
		count, _ := scrapeDuration()
		gomega.Expect(count).To(gomega.BeZero())

		snapshot.refresh()
		count, sum := scrapeDuration()
		gomega.Expect(count).To(gomega.Equal(uint64(1)))
		gomega.Expect(sum).To(gomega.BeNumerically(">=", updateTime.Seconds()))
		gomega.Expect(scrapeAll()).To(gomega.HaveKeyWithValue("test_ports", float64(2)))

		timeCollection(duration, func() { time.Sleep(updateTime) })
		snapshot.refresh()
		count, sum = scrapeDuration()
		gomega.Expect(count).To(gomega.Equal(uint64(2)))
		gomega.Expect(sum).To(gomega.BeNumerically(">=", 2*updateTime.Seconds()))
	})

	ginkgo.It("exposes the values of the wrapped collectors after a refresh", func() {
		flows.WithLabelValues("br-int").Set(10)
		flows.WithLabelValues("breth0").Set(20)
		ports.Set(2)
		waits.Add(3)
		snapshot.refresh()

		gomega.Expect(scrape()).To(gomega.Equal(map[string]float64{
			"test_flows/br-int": 10,
			"test_flows/breth0": 20,
			"test_ports":        2,
			"test_waits_total":  3,
		}))
	})

	ginkgo.It("keeps the previous snapshot until the next refresh", func() {
		flows.WithLabelValues("br-int").Set(10)
		ports.Set(2)
		snapshot.refresh()
		before := scrape()

		// A collection cycle that is half way through its updates.
		flows.WithLabelValues("br-int").Set(11)
		flows.WithLabelValues("breth0").Set(20)
		waits.Inc()
		gomega.Expect(scrape()).To(gomega.Equal(before))

		ports.Set(3)
		snapshot.refresh()
		gomega.Expect(scrape()).To(gomega.Equal(map[string]float64{
			"test_flows/br-int": 11,
			"test_flows/breth0": 20,
			"test_ports":        3,
			"test_waits_total":  1,
		}))
	})
})
