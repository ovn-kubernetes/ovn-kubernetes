// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/metrics"
)

const multiNetworkPolicyCountMetric = "ovnkube_controller_multi_network_policies"

// metricsTestingT is the part of testing.T that readMultiNetworkPolicyCount uses, so Ginkgo specs
// can call it with ginkgo.GinkgoT().
type metricsTestingT interface {
	Helper()
	Fatalf(format string, args ...any)
}

// readMultiNetworkPolicyCount reads the gauge as a scrape would. It registers the gauge on the
// default registry the first time, as the controller manager does when multi-network policies
// are enabled.
func readMultiNetworkPolicyCount(t metricsTestingT) float64 {
	t.Helper()
	func() {
		defer func() {
			if r := recover(); r != nil {
				var alreadyRegistered prometheus.AlreadyRegisteredError
				if err, ok := r.(error); !ok || !errors.As(err, &alreadyRegistered) {
					panic(r)
				}
			}
		}()
		metrics.RegisterMultiNetworkPolicyCount()
	}()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gathering metrics: %v", err)
	}
	for _, family := range families {
		if family.GetName() == multiNetworkPolicyCountMetric {
			return family.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatalf("metric %s is not registered", multiNetworkPolicyCountMetric)
	return 0
}

// TestMultiNetworkPolicyCountTracksProgrammedPolicies checks that the multi_network_policies
// gauge counts each policy once per network controller that programmed it: repeated adds count
// once, deletes on a controller that never programmed the policy change nothing, network
// cleanup uncounts whatever that controller still holds, and a cleaned-up controller counts
// nothing more.
func TestMultiNetworkPolicyCountTracksProgrammedPolicies(t *testing.T) {
	blue, red := &BaseUserDefinedNetworkController{}, &BaseUserDefinedNetworkController{}
	// The gauge is shared by the whole test binary: if a check below fails, still take back
	// what these controllers counted.
	t.Cleanup(func() {
		blue.forgetProgrammedMultiPolicies()
		red.forgetProgrammedMultiPolicies()
	})
	start := readMultiNetworkPolicyCount(t)
	expectCount := func(step string, want float64) {
		t.Helper()
		if got := readMultiNetworkPolicyCount(t) - start; got != want {
			t.Fatalf("%s: got %v programmed policies, want %v", step, got, want)
		}
	}

	blue.recordMultiPolicyProgrammed("ns1/deny-all")
	blue.recordMultiPolicyProgrammed("ns1/deny-all")
	expectCount("a retried add on one network", 1)

	blue.recordMultiPolicyProgrammed("ns1/allow-dns")
	red.recordMultiPolicyProgrammed("ns1/deny-all")
	expectCount("a second policy, and the first on a second network", 3)

	red.recordMultiPolicyRemoved("ns1/allow-dns")
	expectCount("a delete on a network that never programmed the policy", 3)

	blue.recordMultiPolicyRemoved("ns1/deny-all")
	blue.recordMultiPolicyRemoved("ns1/deny-all")
	expectCount("a repeated delete", 2)

	blue.forgetProgrammedMultiPolicies()
	blue.forgetProgrammedMultiPolicies()
	expectCount("a repeated cleanup of the first network", 1)

	blue.recordMultiPolicyProgrammed("ns1/allow-dns")
	expectCount("an add that finishes after cleanup of its network", 1)

	red.forgetProgrammedMultiPolicies()
	expectCount("cleanup of both networks", 0)
}
