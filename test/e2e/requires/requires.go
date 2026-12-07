// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

// Package requires has the labels with which a spec, a table entry or a container
// declares the cluster it needs:
//
//	ginkgo.It("keeps the source IP", requires.LocalGateway, func() {
//
// A spec whose requirements the cluster does not meet is filtered out on our
// lanes, so that a dry run lists exactly what a lane runs, and skipped
// everywhere else. Use ginkgo.Skip only for what is known at run time.
package requires

import (
	"fmt"
	"os"
	"strings"

	"github.com/onsi/ginkgo/v2"

	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig/api"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/label"
)

const prefix = "Requires"

type requirement struct {
	label  string
	needs  string
	metNow func() bool
}

var requirements []requirement

var (
	// LocalGateway is for specs of the local gateway mode.
	LocalGateway = add("LocalGateway", "local gateway mode", localGateway)

	// IPv6 is for specs that need a platform with IPv6, alone or in dual-stack.
	// It is also met when the platform does not say which families it has.
	IPv6 = add("IPv6", "a platform with IPv6", func() bool { return ipv6() || !enabled(api.PlatformIPv4) })

	// NoIPv6 is for specs that are not ready for a platform with IPv6, dual-stack
	// included.
	// Skip tests which are not IPv6 ready yet (see description of https://github.com/ovn-kubernetes/ovn-kubernetes/pull/2276)
	// (Note that netflow v5 is IPv4 only)
	// NOTE: Some of these tests that check connectivity to internet cannot be run.
	// See https://github.com/actions/runner-images/issues/668#issuecomment-1480921915 for details
	// There were some past efforts to re-enable some of these skipped tests, but that never happened and they are
	// still failing v6 lane: https://github.com/ovn-kubernetes/ovn-kubernetes/pull/2505,
	// https://github.com/ovn-kubernetes/ovn-kubernetes/pull/2524, https://github.com/ovn-kubernetes/ovn-kubernetes/pull/2287; so
	// going to skip them again.
	// TODO: Fix metalLB integration with KIND on IPV6 in LGW mode and enable those service tests.See
	// https://github.com/ovn-kubernetes/ovn-kubernetes/issues/4131 for details.
	// TODO: Fix EIP tests. See https://github.com/ovn-kubernetes/ovn-kubernetes/issues/4130 for details.
	// TODO: Fix MTU tests. See https://github.com/ovn-kubernetes/ovn-kubernetes/issues/4160 for details.
	NoIPv6 = add("NoIPv6", "a platform without IPv6", func() bool { return !ipv6() })

	// NoIPv6InLocalGateway is for specs that work with IPv6 in shared gateway
	// mode only. See https://github.com/ovn-kubernetes/ovn-kubernetes/labels/ci-ipv6.
	NoIPv6InLocalGateway = add("NoIPv6InLocalGateway", "shared gateway mode or a platform without IPv6",
		func() bool { return !localGateway() || !ipv6() })
)

// The other requirements are settings of the deployment.
var (
	// DefaultNetworkNotAdvertised is for specs that do not work when the default
	// network is advertised over BGP, for example because they expect the node IP
	// as the source of egress traffic.
	DefaultNetworkNotAdvertised = add("DefaultNetworkNotAdvertised", "a default network that is not advertised",
		func() bool { return !enabled(api.DefaultNetworkAdvertised) })

	// DynamicUDNAllocation is for specs of dynamic allocation of user defined networks.
	DynamicUDNAllocation = add("DynamicUDNAllocation", "dynamic UDN allocation",
		func() bool { return enabled(api.DynamicUDNAllocation) })

	// HybridOverlay is for specs of the hybrid overlay.
	HybridOverlay = add("HybridOverlay", "the hybrid overlay", func() bool { return enabled(api.HybridOverlay) })

	// NetworkQoS is for specs that use NetworkQoS.
	NetworkQoS = add("NetworkQoS", "NetworkQoS", func() bool { return enabled(api.NetworkQoS) })

	// NoSNATWithMultipleGateways is for specs that expect the pod IP as the source
	// of traffic through several external gateways.
	NoSNATWithMultipleGateways = add("NoSNATWithMultipleGateways", "pods with multiple external gateways that are not SNATed",
		func() bool { return enabled(api.SNATMultipleGWsDisabled) })

	// Overlay is for specs of the encapsulation of the default network.
	Overlay = add("Overlay", "a default network with an overlay", func() bool { return !enabled(api.NoOverlay) })
)

func add(name, needs string, met func() bool) ginkgo.Labels {
	labels := label.New(prefix, name).GinkgoLabel()
	requirements = append(requirements, requirement{label: labels[0], needs: needs, metNow: met})
	return labels
}

func enabled(config api.Config) bool { return deploymentconfig.Get().IsConfigurationEnabled(config) }

func ipv6() bool { return enabled(api.PlatformIPv6) }

// localGateway reads the environment because not every provider answers it
// through the deployment config yet.
func localGateway() bool { return os.Getenv("OVN_GATEWAY_MODE") == "local" }

// SkipUnlessMet skips the current spec when the cluster does not meet one of its
// requirements. The suite runs it before everything else, so no setup or
// cleanup of the spec runs.
func SkipUnlessMet() {
	for _, l := range ginkgo.CurrentSpecReport().Labels() {
		for _, r := range requirements {
			if l == r.label && !r.metNow() {
				ginkgo.Skip("needs " + r.needs)
			}
		}
	}
}

// LabelFilter adds the requirements the cluster does not meet to a Ginkgo label
// filter.
func LabelFilter(filter string) string {
	var terms []string
	if filter != "" {
		terms = append(terms, "("+filter+")")
	}
	for _, r := range requirements {
		if !r.metNow() {
			terms = append(terms, fmt.Sprintf("!(%s)", r.label))
		}
	}
	return strings.Join(terms, " && ")
}
