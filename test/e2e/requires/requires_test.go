// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package requires

import (
	"testing"

	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig/api"
)

// platform is a deployment config that only knows which settings are enabled.
type platform struct {
	api.DeploymentConfig
	enabled map[api.Config]bool
}

func (p platform) IsConfigurationEnabled(config api.Config) bool { return p.enabled[config] }

func TestLabelFilter(t *testing.T) {
	// Settings that some specs require, so that the cases show only the rest.
	settings := []api.Config{api.DynamicUDNAllocation, api.HybridOverlay, api.NetworkQoS, api.SNATMultipleGWsDisabled}
	for _, tc := range []struct {
		name, gateway string
		ipv4, ipv6    bool
		toggle        []api.Config // the opposite of the default
		filter, want  string
	}{
		{"shared IPv4", "shared", true, false, nil, "", "!(Requires:LocalGateway) && !(Requires:IPv6)"},
		{"shared dual-stack", "shared", true, true, nil, "", "!(Requires:LocalGateway) && !(Requires:NoIPv6)"},
		{"local IPv4", "local", true, false, nil, "", "!(Requires:IPv6)"},
		{"local IPv6", "local", false, true, nil, "", "!(Requires:NoIPv6) && !(Requires:NoIPv6InLocalGateway)"},
		{"families not declared", "local", false, false, nil, "", ""},
		{"with a filter", "local", true, false, nil, "a || b", "(a || b) && !(Requires:IPv6)"},
		{"advertised without overlay", "local", true, true, []api.Config{api.DefaultNetworkAdvertised, api.NoOverlay}, "",
			"!(Requires:NoIPv6) && !(Requires:NoIPv6InLocalGateway) && !(Requires:DefaultNetworkNotAdvertised) && !(Requires:Overlay)"},
		{"nothing optional", "shared", false, false, settings, "",
			"!(Requires:LocalGateway) && !(Requires:DynamicUDNAllocation) && !(Requires:HybridOverlay) && !(Requires:NetworkQoS) && !(Requires:NoSNATWithMultipleGateways)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OVN_GATEWAY_MODE", tc.gateway)
			enabled := map[api.Config]bool{api.PlatformIPv4: tc.ipv4, api.PlatformIPv6: tc.ipv6}
			for _, s := range settings {
				enabled[s] = true
			}
			for _, s := range tc.toggle {
				enabled[s] = !enabled[s]
			}
			deploymentconfig.Set(platform{enabled: enabled})
			if got := LabelFilter(tc.filter); got != tc.want {
				t.Errorf("got filter %q, want %q", got, tc.want)
			}
		})
	}
}
