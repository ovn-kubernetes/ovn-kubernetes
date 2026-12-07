// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// setting is a key under "cluster" in a profile and the variable it sets, which
// the kind setup in contrib and the specs read.
type setting struct {
	name string
	env  string
	// values a string setting takes. A setting without values is a boolean,
	// false unless the profile sets it.
	values   []string
	required bool
	number   bool
	// on is for a boolean that is true unless the profile sets it.
	on bool
}

// settings are all the cluster settings a profile can have. To add one, add a
// line here. contrib/kind-helm.sh describes what each one does, and the kind
// setup rejects combinations that do not work.
var settings = []setting{
	{name: "gateway-mode", env: "OVN_GATEWAY_MODE", values: []string{"local", "shared"}, required: true},
	// Sets PLATFORM_IPV4_SUPPORT and PLATFORM_IPV6_SUPPORT.
	{name: "ip-family", values: []string{"ipv4", "ipv6", "dualstack"}, required: true},
	// Also sets the image, see imageEnv.
	{name: "image-family", env: "OVN_IMAGE_FAMILY", values: []string{"fedora", "ubuntu"}},
	{name: "workers", env: "KIND_NUM_WORKER", number: true},
	{name: "advertised-udn-isolation-mode", env: "ADVERTISED_UDN_ISOLATION_MODE", values: []string{"strict", "loose"}},

	{name: "advertise-default-network", env: "ADVERTISE_DEFAULT_NETWORK"},
	{name: "cni-plugins", env: "KIND_INSTALL_PLUGINS"},
	{name: "disable-forwarding", env: "OVN_DISABLE_FORWARDING"},
	{name: "disable-snat-multiple-gws", env: "OVN_DISABLE_SNAT_MULTIPLE_GWS"},
	{name: "disable-udn-arp-ndp-flood", env: "DISABLE_UDN_ARP_NDP_FLOOD"},
	{name: "dns-name-resolver", env: "OVN_ENABLE_DNSNAMERESOLVER"},
	// For test/scripts/e2e-kind.sh, which leaves out specs that fail after a
	// conversion.
	{name: "dualstack-conversion", env: "DUALSTACK_CONVERSION"},
	{name: "dummy-gateway-bridge", env: "OVN_DUMMY_GATEWAY_BRIDGE"},
	{name: "dynamic-udn-allocation", env: "DYNAMIC_UDN_ALLOCATION"},
	{name: "empty-lb-events", env: "OVN_EMPTY_LB_EVENTS"},
	{name: "evpn", env: "ENABLE_EVPN"},
	{name: "hybrid-overlay", env: "OVN_HYBRID_OVERLAY_ENABLE"},
	{name: "kubevirt", env: "KIND_INSTALL_KUBEVIRT"},
	{name: "local-registry", env: "KIND_LOCAL_REGISTRY"},
	{name: "metallb", env: "KIND_INSTALL_METALLB"},
	{name: "multi-network", env: "ENABLE_MULTI_NET"},
	{name: "multi-pod-subnet", env: "MULTI_POD_SUBNET", on: true},
	{name: "multicast", env: "OVN_MULTICAST_ENABLE"},
	{name: "network-connect", env: "ENABLE_NETWORK_CONNECT"},
	{name: "network-qos", env: "OVN_NETWORK_QOS_ENABLE"},
	{name: "network-segmentation", env: "ENABLE_NETWORK_SEGMENTATION"},
	{name: "no-overlay", env: "ENABLE_NO_OVERLAY"},
	{name: "no-overlay-managed-routing", env: "ENABLE_NO_OVERLAY_MANAGED_ROUTING"},
	{name: "no-overlay-outbound-snat", env: "ENABLE_NO_OVERLAY_OUTBOUND_SNAT"},
	{name: "observability", env: "OVN_OBSERV_ENABLE"},
	{name: "preconfigured-udn-addresses", env: "ENABLE_PRE_CONF_UDN_ADDR"},
	{name: "route-advertisements", env: "ENABLE_ROUTE_ADVERTISEMENTS"},
	// Also sets the external gateway network of the second bridge.
	{name: "second-bridge", env: "OVN_SECOND_BRIDGE"},
	{name: "unprivileged", env: "OVN_UNPRIVILEGED_MODE"},
	{name: "uplink", env: "ENABLE_UPLINK"},
}

// laneEnv is what every lane sets.
var laneEnv = map[string]string{
	"KIND_ALLOW_SYSTEM_WRITES":  "true",
	"KIND_CLUSTER_NAME":         clusterName,
	"KIND_INSTALL_INGRESS":      "true",
	"OVN_ENABLE_PERSISTENT_IPS": "true",
	// The upstream suites run on several Ginkgo workers.
	"PARALLEL": "true",
}

// clusterSettings validates the cluster section of a profile and returns a
// value for every setting.
func clusterSettings(given map[string]any) (map[string]string, error) {
	var errs []error
	known := map[string]bool{}
	out := map[string]string{}
	for _, s := range settings {
		known[s.name] = true
		v, ok := given[s.name]
		if !ok {
			if s.required {
				errs = append(errs, fmt.Errorf("cluster needs %s, one of %s", s.name, strings.Join(s.values, ", ")))
			}
			if s.values == nil && !s.number {
				out[s.name] = strconv.FormatBool(s.on)
			}
			continue
		}
		value, err := s.parse(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("cluster setting %s: %w", s.name, err))
			continue
		}
		out[s.name] = value
	}
	for _, name := range slices.Sorted(maps.Keys(given)) {
		if !known[name] {
			errs = append(errs, fmt.Errorf("unknown cluster setting %s", name))
		}
	}
	return out, errors.Join(errs...)
}

func (s setting) parse(v any) (string, error) {
	switch {
	case s.number:
		if n, ok := v.(float64); ok && n > 0 && n == float64(int(n)) {
			return strconv.Itoa(int(n)), nil
		}
		return "", fmt.Errorf("want a positive number, got %v", v)
	case s.values != nil:
		if str, ok := v.(string); ok && slices.Contains(s.values, str) {
			return str, nil
		}
		return "", fmt.Errorf("want one of %s, got %v", strings.Join(s.values, ", "), v)
	default:
		if b, ok := v.(bool); ok {
			return strconv.FormatBool(b), nil
		}
		return "", fmt.Errorf("want true or false, got %v", v)
	}
}

// env returns the variables of a lane's job: the cluster settings and what CI
// reads.
func (c *config) env(l lane, j job) map[string]string {
	out := maps.Clone(laneEnv)
	for _, s := range settings {
		if s.env != "" {
			out[s.env] = l.cluster[s.name]
		}
	}
	family := l.cluster["ip-family"]
	out["PLATFORM_IPV4_SUPPORT"] = strconv.FormatBool(family != "ipv6")
	out["PLATFORM_IPV6_SUPPORT"] = strconv.FormatBool(family != "ipv4")
	maps.Copy(out, imageEnv(l.cluster["image-family"]))
	// Always set, so that they replace those of another lane in the same shell.
	out["OVN_TEST_EX_GW_NETWORK"] = ""
	out["OVN_ENABLE_EX_GW_NETWORK_BRIDGE"] = "false"
	if l.cluster["second-bridge"] == "true" {
		// Must sort after the network "kind", hence "xgw".
		out["OVN_TEST_EX_GW_NETWORK"] = "xgw"
		out["OVN_ENABLE_EX_GW_NETWORK_BRIDGE"] = "true"
	}
	out["JOB_NAME"] = l.jobName(j)
	out["E2E_RUN_TIMEOUT_MINUTES"] = strconv.Itoa(c.runMinutes(j))
	return out
}

// imageEnv names the image of the pull request, and the CI artifact that
// carries it, for an image family.
func imageEnv(family string) map[string]string {
	if family == "ubuntu" {
		return map[string]string{
			"OVN_IMAGE_FAMILY":      "ubuntu",
			"OVN_IMAGE":             "ovn-daemonset-ubuntu:pr",
			"CI_E2E_IMAGE_ARTIFACT": "test-image-pr-ubuntu",
			"CI_E2E_IMAGE_TAR":      "image-pr-ubuntu.tar",
		}
	}
	return map[string]string{
		"OVN_IMAGE_FAMILY":      "fedora",
		"OVN_IMAGE":             "ovn-daemonset-fedora:pr",
		"CI_E2E_IMAGE_ARTIFACT": "test-image-pr",
		"CI_E2E_IMAGE_TAR":      "image-pr.tar",
	}
}
