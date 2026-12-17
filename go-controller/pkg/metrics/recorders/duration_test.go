// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package recorders

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakeclientgo "k8s.io/client-go/kubernetes/fake"

	"github.com/ovn-kubernetes/libovsdb/client"

	egressfirewallfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressfirewall/v1/apis/clientset/versioned/fake"
	egressipfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1/apis/clientset/versioned/fake"
	egressqosfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressqos/v1/apis/clientset/versioned/fake"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kube"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/metrics/mocks"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func setHvCfg(nbClient client.Client, hvCfg int, hvCfgTimestamp time.Time) {
	nbGlobal := nbdb.NBGlobal{}
	nbGlobalResp, err := libovsdbops.GetNBGlobal(nbClient, &nbGlobal)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	nbGlobalResp.HvCfg = hvCfg
	nbGlobalResp.HvCfgTimestamp = int(hvCfgTimestamp.UnixMilli())
	ops, err := nbClient.Where(nbGlobalResp).Update(nbGlobalResp, &nbGlobalResp.HvCfg, &nbGlobalResp.HvCfgTimestamp)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(ops).To(gomega.HaveLen(1))
	_, err = libovsdbops.TransactAndCheck(nbClient, ops)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
}

func getKubeClient(nodeCount int) *kube.Kube {
	var nodes []corev1.Node
	for i := 0; i < nodeCount; i++ {
		nodes = append(nodes, corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("nodeName-%d", i),
			},
		})
	}
	kubeFakeClient := fakeclientgo.NewSimpleClientset(&corev1.NodeList{Items: nodes})
	return &kube.Kube{KClient: kubeFakeClient}
}

func setupOvn(nbData libovsdbtest.TestSetup) (client.Client, client.Client, *libovsdbtest.Context) {
	nbClient, sbClient, cleanup, err := libovsdbtest.NewNBSBTestHarness(nbData)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	return sbClient, nbClient, cleanup
}

var _ = ginkgo.Describe("Config Duration Operations", func() {
	var (
		instance       *ConfigDurationRecorder
		wf             *factory.WatchFactory
		nbClient       client.Client
		stop           chan struct{}
		testNamespaceA = "testnamespacea"
		testPodNameA   = "testpoda"
		testNamespaceB = "testnamespaceb"
		testPodNameB   = "testpodb"
	)

	ginkgo.BeforeEach(func() {
		cdr = nil
		instance = GetConfigDurationRecorder()
		k := getKubeClient(1)
		egressFirewallFakeClient := &egressfirewallfake.Clientset{}
		egressIPFakeClient := &egressipfake.Clientset{}
		egressQoSFakeClient := &egressqosfake.Clientset{}
		fakeClient := &util.OVNClientset{
			KubeClient:           k.KClient,
			EgressIPClient:       egressIPFakeClient,
			EgressFirewallClient: egressFirewallFakeClient,
			EgressQoSClient:      egressQoSFakeClient,
		}

		var err error
		wf, err = factory.NewOVNKubeControllerWatchFactory(fakeClient.GetOVNKubeControllerClientset(), "test-node")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		ginkgo.DeferCleanup(wf.Shutdown)
		err = wf.Start()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		stop = make(chan struct{})
		ginkgo.DeferCleanup(func() { close(stop) })
		var cleanup *libovsdbtest.Context
		_, nbClient, cleanup = setupOvn(libovsdbtest.TestSetup{
			NBData: []libovsdbtest.TestData{&nbdb.NBGlobal{UUID: "cd-op-uuid"}}})
		ginkgo.DeferCleanup(cleanup.Cleanup)
	})

	ginkgo.Context("Runtime", func() {
		ginkgo.It("records correctly", func() {
			instance.Run(nbClient, wf, 0, time.Millisecond, stop)
			histoMock := mocks.NewHistogramVecMock()
			metricNetworkProgramming = histoMock
			startTimestamp, ok := instance.Start("pod", testNamespaceA, testPodNameA)
			gomega.Expect(ok).To(gomega.BeTrue())
			gomega.Expect(startTimestamp.IsZero()).Should(gomega.BeFalse())
			endTimestamp := instance.End("pod", testNamespaceA, testPodNameA)
			var histoValue float64
			gomega.Eventually(func() bool {
				select {
				case histoValue = <-histoMock.GetCh():
					return true
				default:
					return false
				}
			}).Should(gomega.BeTrue())
			delta := endTimestamp.Sub(startTimestamp).Seconds()
			gomega.Expect(math.Round(histoValue)).Should(gomega.BeNumerically("==", math.Round(delta)))
			histoMock.Cleanup()
		})

		ginkgo.It("records correctly with OVN latency", func() {
			instance.Run(nbClient, wf, 0, time.Millisecond, stop)
			histoMock := mocks.NewHistogramVecMock()
			metricNetworkProgramming = histoMock
			startTimestamp, ok := instance.Start("pod", testNamespaceA, testPodNameA)
			gomega.Expect(ok).To(gomega.BeTrue())
			gomega.Expect(startTimestamp.IsZero()).Should(gomega.BeFalse())
			ops, txOkCallback, startOVNTimestamp, err := instance.AddOVN(nbClient, "pod", testNamespaceA, testPodNameA)
			gomega.Expect(ops).Should(gomega.HaveLen(1))
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
			_, err = libovsdbops.TransactAndCheck(nbClient, ops)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			txOkCallback()
			endTimestamp := instance.End("pod", testNamespaceA, testPodNameA)
			endOVNTimestamp := startOVNTimestamp.Add(10 * time.Second)
			setHvCfg(nbClient, 1, endOVNTimestamp)
			delta := endOVNTimestamp.Sub(startOVNTimestamp).Seconds() + endTimestamp.Sub(startTimestamp).Seconds()
			var histoValue float64
			gomega.Eventually(func() bool {
				select {
				case histoValue = <-histoMock.GetCh():
					return true
				default:
					return false
				}
			}).Should(gomega.BeTrue())
			gomega.Expect(math.Round(histoValue)).Should(gomega.BeNumerically("==", math.Round(delta)))
			histoMock.Cleanup()
		})

		ginkgo.It("records multiple different objs including adding OVN latency", func() {
			instance.Run(nbClient, wf, 0, time.Millisecond, stop)
			histoMock := mocks.NewHistogramVecMock()
			metricNetworkProgramming = histoMock
			// recording 1
			startTimestamp, ok := instance.Start("pod", testNamespaceA, testPodNameA)
			gomega.Expect(ok).To(gomega.BeTrue())
			gomega.Expect(startTimestamp.IsZero()).Should(gomega.BeFalse())
			ops, txOkCallback, startOVNTimestamp, err := instance.AddOVN(nbClient, "pod", testNamespaceA, testPodNameA)
			gomega.Expect(ops).Should(gomega.HaveLen(1))
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
			_, err = libovsdbops.TransactAndCheck(nbClient, ops)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			txOkCallback()
			endTimestamp := instance.End("pod", testNamespaceA, testPodNameA)
			endOVNTimestamp := startOVNTimestamp.Add(10 * time.Second)
			setHvCfg(nbClient, 1, endOVNTimestamp)
			deltaFirstObj := endOVNTimestamp.Sub(startOVNTimestamp).Seconds() + endTimestamp.Sub(startTimestamp).Seconds()
			// recording 2 with different obj
			startTimestamp, ok = instance.Start("networkpolicy", testNamespaceB, testPodNameB)
			gomega.Expect(ok).To(gomega.BeTrue())
			gomega.Expect(startTimestamp.IsZero()).Should(gomega.BeFalse())
			ops, txOkCallback, startOVNTimestamp, err = instance.AddOVN(nbClient, "networkpolicy", testNamespaceB, testPodNameB)
			gomega.Expect(ops).Should(gomega.HaveLen(1))
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
			_, err = libovsdbops.TransactAndCheck(nbClient, ops)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			txOkCallback()
			endTimestamp = instance.End("networkpolicy", testNamespaceB, testPodNameB)
			// The recorder ignores an hv_cfg update that carries the timestamp of the
			// previous one, and both recordings can start within the same millisecond.
			endOVNTimestamp = startOVNTimestamp.Add(11 * time.Second)
			setHvCfg(nbClient, 2, endOVNTimestamp)
			deltaSecondObj := endOVNTimestamp.Sub(startOVNTimestamp).Seconds() + endTimestamp.Sub(startTimestamp).Seconds()
			var histoValue float64
			gomega.Eventually(func() bool {
				if len(histoMock.GetCh()) != 2 {
					return false
				}
				var tmp float64
				for i := 0; i < 2; i++ {
					select {
					case tmp = <-histoMock.GetCh():
						histoValue += tmp
					default:
						return false
					}
				}
				return true
			}).Should(gomega.BeTrue())
			gomega.Expect(math.Round(histoValue)).Should(gomega.BeNumerically("==", math.Round(deltaFirstObj+deltaSecondObj)))
			histoMock.Cleanup()
		})

		ginkgo.It("denies recording when no start called", func() {
			instance.Run(nbClient, wf, 0, time.Millisecond, stop)
			ops, _, _, _ := instance.AddOVN(nbClient, "pod", testNamespaceA, testPodNameA)
			gomega.Expect(ops).Should(gomega.BeEmpty())
		})

		ginkgo.It("allows multiple addOVN records for the same obj", func() {
			instance.Run(nbClient, wf, 0, time.Millisecond, stop)
			histoMock := mocks.NewHistogramVecMock()
			metricNetworkProgramming = histoMock
			// recording 1
			startTimestamp, ok := instance.Start("pod", testNamespaceA, testPodNameA)
			gomega.Expect(ok).To(gomega.BeTrue())
			gomega.Expect(startTimestamp.IsZero()).Should(gomega.BeFalse())
			// first addOVN
			ops, txOkCallback, firstStartOVNTimestamp, err := instance.AddOVN(nbClient, "pod", testNamespaceA, testPodNameA)
			gomega.Expect(ops).Should(gomega.HaveLen(1))
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
			_, err = libovsdbops.TransactAndCheck(nbClient, ops)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			txOkCallback()
			// second addOVN
			ops, txOkCallback, secondStartOVNTimestamp, err := instance.AddOVN(nbClient, "pod", testNamespaceA, testPodNameA)
			gomega.Expect(ops).Should(gomega.HaveLen(1))
			gomega.Expect(err).ShouldNot(gomega.HaveOccurred())
			_, err = libovsdbops.TransactAndCheck(nbClient, ops)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			txOkCallback()
			endTimestamp := instance.End("pod", testNamespaceA, testPodNameA)
			endOVNTimestamp := secondStartOVNTimestamp.Add(10 * time.Second)
			setHvCfg(nbClient, 2, endOVNTimestamp)
			firstOVNDelta := endOVNTimestamp.Sub(firstStartOVNTimestamp).Seconds()
			secondOVNDelta := endOVNTimestamp.Sub(secondStartOVNTimestamp).Seconds()
			delta := endTimestamp.Sub(startTimestamp).Seconds() + firstOVNDelta + secondOVNDelta
			var histoValue float64
			gomega.Eventually(func() bool {
				if len(histoMock.GetCh()) != 1 {
					return false
				}
				select {
				case histoValue = <-histoMock.GetCh():
					return true
				default:
					return false
				}
			}).Should(gomega.BeTrue())
			gomega.Expect(math.Round(histoValue)).Should(gomega.BeNumerically("==", math.Round(delta)))
			histoMock.Cleanup()
		})
	})
})

func TestRemoveOVNMeasurements(t *testing.T) {
	const (
		key   = "pod/ns/name"
		hvCfg = 10
	)
	tests := []struct {
		name string
		// nbCfg of each OVN measurement before the removal
		nbCfgs []int
		// nbCfg of the OVN measurements expected after the removal
		expectedNbCfgs []int
		expectKey      bool
	}{
		{name: "single entry removed", nbCfgs: []int{10}},
		{name: "all of two removed", nbCfgs: []int{9, 10}},
		{name: "all of three removed", nbCfgs: []int{8, 9, 10}},
		{name: "first of three removed", nbCfgs: []int{10, 11, 12}, expectedNbCfgs: []int{11, 12}, expectKey: true},
		{name: "middle of three removed", nbCfgs: []int{11, 10, 12}, expectedNbCfgs: []int{11, 12}, expectKey: true},
		{name: "first and last of three removed", nbCfgs: []int{9, 11, 10}, expectedNbCfgs: []int{11}, expectKey: true},
		{name: "none removed", nbCfgs: []int{11, 12}, expectedNbCfgs: []int{11, 12}, expectKey: true},
		{name: "no OVN measurements", expectKey: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			m := measurement{kind: "pod"}
			for _, nbCfg := range tt.nbCfgs {
				m.ovnMeasurements = append(m.ovnMeasurements, ovnMeasurement{nbCfg: nbCfg})
			}
			measurements := map[string]measurement{key: m}

			removeOVNMeasurements(measurements, hvCfg)

			got, ok := measurements[key]
			g.Expect(ok).To(gomega.Equal(tt.expectKey), "unexpected presence of the measurement in the map")
			var gotNbCfgs []int
			for _, ovnM := range got.ovnMeasurements {
				gotNbCfgs = append(gotNbCfgs, ovnM.nbCfg)
			}
			g.Expect(gotNbCfgs).To(gomega.ConsistOf(tt.expectedNbCfgs), "unexpected OVN measurements kept")
		})
	}
}

func TestRemoveOVNMeasurementsMultipleObjects(t *testing.T) {
	g := gomega.NewWithT(t)
	const hvCfg = 10
	start := time.Now()
	end := start.Add(time.Second)
	kept := ovnMeasurement{startTimestamp: start, endTimestamp: end, complete: true, nbCfg: 11}
	newMeasurement := func(ovnMeasurements ...ovnMeasurement) measurement {
		return measurement{
			kind:            "pod",
			startTimestamp:  start,
			endTimestamp:    end,
			end:             true,
			expiresAt:       end,
			ovnMeasurements: ovnMeasurements,
		}
	}
	measurements := map[string]measurement{
		"pod/ns/all-stale":    newMeasurement(ovnMeasurement{nbCfg: 9}, ovnMeasurement{nbCfg: 10}),
		"pod/ns/partly-stale": newMeasurement(ovnMeasurement{nbCfg: 9}, kept, ovnMeasurement{nbCfg: 10}),
		"pod/ns/none-stale":   newMeasurement(kept),
	}

	removeOVNMeasurements(measurements, hvCfg)

	g.Expect(measurements).To(gomega.Equal(map[string]measurement{
		"pod/ns/partly-stale": newMeasurement(kept),
		"pod/ns/none-stale":   newMeasurement(kept),
	}), "unexpected measurements after the removal")
}
