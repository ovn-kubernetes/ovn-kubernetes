// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package pod

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/metrics"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/metrics/recorders"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

type metricRetryPodHandler struct {
	fakePodHandler
	recorder *metrics.PodRecorder
	failed   bool
	retrying chan struct{}
	resume   chan struct{}
}

func (h *metricRetryPodHandler) ReconcilePod(ctx context.Context, oldPod, newPod *corev1.Pod, state interface{}) (interface{}, error) {
	if newPod != nil {
		h.recorder.AddLSP(newPod.UID, &util.DefaultNetInfo{})
		if !h.failed {
			h.failed = true
			return nil, errors.New("setup failed after committing the LSP")
		}
		if h.reconcileCalls == 0 {
			close(h.retrying)
			select {
			case <-h.resume:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	return h.fakePodHandler.ReconcilePod(ctx, oldPod, newPod, state)
}

func podHistogram(t *testing.T, name string) (uint64, float64) {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err, "gather pod metrics")
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.Metric {
			matchesPod := true
			for _, label := range metric.Label {
				if label.GetName() == "kind" && label.GetValue() != "pod" {
					matchesPod = false
				}
			}
			if !matchesPod {
				continue
			}
			histogram := metric.GetHistogram()
			return histogram.GetSampleCount(), histogram.GetSampleSum()
		}
	}
	return 0, 0
}

func TestPodMetricsIncludeQueueWaitAndPreserveCreationAcrossRetries(t *testing.T) {
	// The configuration recorder is process-wide and has no reset API. Run
	// this lifecycle in a child so later tests cannot use a stopped recorder.
	const helperEnv = "OVNK_TEST_POD_METRICS_PROCESS"
	if os.Getenv(helperEnv) != "1" {
		executable, err := os.Executable()
		require.NoError(t, err, "find the metrics test executable")
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, executable, "-test.run=^"+t.Name()+"$", "-test.timeout=45s")
		cmd.Env = append(os.Environ(), helperEnv+"=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "run isolated pod metrics lifecycle: %s", output)
		return
	}
	// Use real recorders and their cache subscriptions without making DB transactions.
	nbClient, sbClient, cleanup, err := libovsdbtest.NewNBSBTestHarness(libovsdbtest.TestSetup{})
	require.NoError(t, err, "create metrics database harness")
	t.Cleanup(cleanup.Cleanup)

	t.Run("queued pod lifecycle", func(t *testing.T) {
		const (
			creationMetric = "ovnkube_controller_pod_first_seen_lsp_created_duration_seconds"
			durationMetric = "ovnkube_controller_network_programming_duration_seconds"
		)
		c, wf, kubeClient := newPodControllerWithWatchFactory(t)
		c.networkManager = podNetworkManager{primary: "ns/udn", networks: map[string]string{"ns/udn": "udn"}}
		require.NoError(t, wf.Start(), "start pod informer")
		stopMetrics := make(chan struct{})
		defer func() {
			c.Stop()
			close(stopMetrics)
		}()
		c.podRecorder.Run(sbClient, stopMetrics)
		recorders.GetConfigDurationRecorder().Run(nbClient, wf, 0, time.Second, stopMetrics)
		require.NoError(t, c.Start(), "start pod worker")
		beforeCreationCount, beforeCreationSum := podHistogram(t, creationMetric)
		beforeDurationCount, beforeDurationSum := podHistogram(t, durationMetric)
		g := gomega.NewWithT(t)
		waitForCount := func(name string, count uint64) {
			t.Helper()
			g.Eventually(func() uint64 {
				got, _ := podHistogram(t, name)
				return got
			}, 3*time.Second).Should(gomega.Equal(count), "wait for %s samples", name)
		}
		waitForObservation := func(version string) {
			t.Helper()
			g.Eventually(func() string {
				c.stateMu.RLock()
				defer c.stateMu.RUnlock()
				entry := c.entries["ns/pod"]["udn"]
				if entry == nil || entry.lastSeen == nil {
					return ""
				}
				return entry.lastSeen.ResourceVersion
			}, time.Second).Should(gomega.Equal(version), "wait for informer observation")
		}
		_, err := c.RegisterNetworkController(context.Background(), &fakePodHandler{
			netName: "udn", expect: map[string]bool{"ns/pod": true},
		})
		require.NoError(t, err, "register UDN before default-network bootstrap")

		handler := &metricRetryPodHandler{
			fakePodHandler: fakePodHandler{
				netName: types.DefaultNetworkName, expect: map[string]bool{"ns/pod": true},
				syncStarted: make(chan struct{}), syncContinue: make(chan struct{}),
			},
			recorder: c.podRecorder,
			retrying: make(chan struct{}),
			resume:   make(chan struct{}),
		}
		registered := make(chan error, 1)
		finishSync := finishPodOperation(t, handler.syncContinue, registered, "metrics network bootstrap")
		defer finishSync()
		go func() {
			_, err := c.RegisterNetworkController(context.Background(), handler)
			registered <- err
		}()
		waitForPodHandler(t, handler.syncStarted, registered, "metrics network registration")
		pod := newPod("ns", "pod", "first")
		pod.ResourceVersion = "1"
		_, err = kubeClient.CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
		require.NoError(t, err, "observe pod while network bootstrap is blocked")
		waitForObservation("1")
		_, started := recorders.GetConfigDurationRecorder().Start("pod", pod.Namespace, pod.Name)
		require.False(t, started, "informer delivery must start timing before any default-network reconcile")
		observedAt := time.Now()

		// Hold bootstrap while two observations coalesce. The measured duration
		// must include this queue delay, not merely the eventual handler work.
		<-time.After(200 * time.Millisecond)
		pod = pod.DeepCopy()
		pod.ResourceVersion = "2"
		_, err = kubeClient.CoreV1().Pods(pod.Namespace).Update(context.Background(), pod, metav1.UpdateOptions{})
		require.NoError(t, err, "coalesce an update without restarting the sample")
		waitForObservation("2")
		<-time.After(200 * time.Millisecond)
		queueWait := time.Since(observedAt).Seconds()
		finishSync()
		g.Eventually(handler.retrying, 3*time.Second).Should(gomega.BeClosed())
		require.NotNil(t, c.pendingPodDuration("ns/pod").pod, "failed setup keeps the original sample pending")
		_, started = recorders.GetConfigDurationRecorder().Start("pod", pod.Namespace, pod.Name)
		require.False(t, started, "the first attempt must not end the recorder sample")
		close(handler.resume)
		waitForCount(durationMetric, beforeDurationCount+1)
		waitForCount(creationMetric, beforeCreationCount+1)
		creationCount, creationSum := podHistogram(t, creationMetric)
		require.Equal(t, beforeCreationCount+1, creationCount, "one creation sample per UID despite setup retry")
		require.GreaterOrEqual(t, creationSum-beforeCreationSum, queueWait, "creation latency includes the original queue wait")
		durationCount, durationSum := podHistogram(t, durationMetric)
		require.Equal(t, beforeDurationCount+1, durationCount, "coalesced updates and retries share one sample")
		require.GreaterOrEqual(t, durationSum-beforeDurationSum, queueWait, "configuration latency includes queue wait")

		pod = pod.DeepCopy()
		pod.ResourceVersion = "3"
		_, err = kubeClient.CoreV1().Pods(pod.Namespace).Update(context.Background(), pod, metav1.UpdateOptions{})
		require.NoError(t, err, "observe a later update of the same UID")
		waitForCount(durationMetric, beforeDurationCount+2)
		creationCount, _ = podHistogram(t, creationMetric)
		require.Equal(t, beforeCreationCount+1, creationCount, "updates must not restart creation tracking")
		durationCount, _ = podHistogram(t, durationMetric)
		require.Equal(t, beforeDurationCount+2, durationCount, "later events can start a new configuration sample")

		// The informer translates a UID-changing update into delete/add callbacks.
		// The replacement still needs its own creation sample.
		pod = pod.DeepCopy()
		pod.UID, pod.ResourceVersion = "replacement", "4"
		require.NoError(t, kubeClient.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), pod, pod.Namespace), "replace the informer pod UID")
		waitForCount(durationMetric, beforeDurationCount+3)
		waitForCount(creationMetric, beforeCreationCount+2)
		c.Stop()
		creationCount, _ = podHistogram(t, creationMetric)
		require.Equal(t, beforeCreationCount+2, creationCount, "replacement UID starts a separate creation sample")
		require.Equal(t, 1, handler.deleteCalls, "replacement retires the previous pod")
		require.True(t, handler.failed, "exercise failure after LSP programming")
		require.GreaterOrEqual(t, handler.reconcileCalls, 3, "setup, update, and replacement must complete")
		testPodDurationWaitsForLatestObservation(t)
		testPodDurationIgnoresRetiredLookup(t)
	})
}

func testPodDurationWaitsForLatestObservation(t *testing.T) {
	t.Helper()
	for _, replacement := range []bool{false, true} {
		name := "update during measured attempt"
		if replacement {
			name = "replacement during unmeasured replay"
		}
		t.Run(name, func(t *testing.T) {
			const metric = "ovnkube_controller_network_programming_duration_seconds"
			pod := newPod("ns", "pod", "first")
			pod.ResourceVersion = "1"
			c, wf, _ := newPodControllerWithWatchFactory(t, pod)
			require.NoError(t, wf.Start(), "start pod informer")
			beforeCount, _ := podHistogram(t, metric)
			if !replacement {
				c.podNeedsUpdate(nil, pod)
			}
			handler := &fakePodHandler{
				netName: types.DefaultNetworkName, expect: map[string]bool{"ns/pod": true},
				reconcileStarted: make(chan struct{}), reconcileContinue: make(chan struct{}),
			}
			finished := make(chan error, 1)
			finish := finishPodOperation(t, handler.reconcileContinue, finished, "the older measured pod attempt")
			defer finish()
			go func() {
				finished <- c.reconcileForTest(handler, "ns/pod")
			}()
			waitForPodHandler(t, handler.reconcileStarted, finished, "measured pod reconciliation")
			updated := pod.DeepCopy()
			updated.ResourceVersion = "2"
			if replacement {
				updated.UID = "replacement"
			}
			require.NoError(t, wf.PodCoreInformer().Informer().GetStore().Update(updated), "publish the newer pod snapshot")
			c.podNeedsUpdate(pod, updated)
			finish()
			g := gomega.NewWithT(t)
			g.Expect(c.pendingPodDuration("ns/pod").pod).To(gomega.Equal(updated), "the older attempt must leave the latest observation pending")
			require.NoError(t, c.reconcileForTest(handler, "ns/pod"), "apply the newer observation")
			g.Eventually(func() uint64 {
				count, _ := podHistogram(t, metric)
				return count
			}, 3*time.Second).Should(gomega.Equal(beforeCount+1), "the latest successful attempt completes the pending sample")
		})
	}
}

func testPodDurationIgnoresRetiredLookup(t *testing.T) {
	t.Helper()
	const metric = "ovnkube_controller_network_programming_duration_seconds"
	old := newPod("ns", "retired", "old")
	replacement := newPod("ns", "retired", "replacement")
	c := newPodControllerForTest(t, replacement)
	lookupErr := fmt.Errorf("retired launcher's related lookup failed")
	handler := &fakePodHandler{
		netName: types.DefaultNetworkName, expect: map[string]bool{"ns/retired": true}, relatedErr: lookupErr,
	}
	c.markApplied(handler.netName, "ns/retired", old, "old-state")
	beforeCount, _ := podHistogram(t, metric)
	c.podNeedsUpdate(old, replacement)
	require.ErrorIs(t, c.reconcileForTest(handler, "ns/retired"), lookupErr,
		"retain the old launcher's related lookup retry after successful replacement setup")
	require.Equal(t, 1, handler.reconcileCalls, "apply the replacement despite the retired lookup failure")
	gomega.NewWithT(t).Eventually(func() uint64 {
		count, _ := podHistogram(t, metric)
		return count
	}, time.Second).Should(gomega.Equal(beforeCount+1), "record successful replacement setup without waiting for the old lookup")
}
