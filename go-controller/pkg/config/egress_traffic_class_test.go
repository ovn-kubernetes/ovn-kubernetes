// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"testing"

	"github.com/urfave/cli/v2"
)

func TestTrafficClassRequiresEgressIP(t *testing.T) {
	for _, flag := range Flags {
		if boolean, ok := flag.(*cli.BoolFlag); ok {
			original := boolean.Value
			t.Cleanup(func() {
				if boolean.Value != original {
					t.Errorf("shared flag %s changed from %t to %t", boolean.Name, original, boolean.Value)
				}
			})
		}
	}
	for _, tc := range []struct {
		name        string
		args        []string
		env         string
		fileEnabled bool
		egressIP    bool
		enabled     bool
		wantError   bool
	}{
		{name: "default"},
		{name: "missing EgressIP", args: []string{"--enable-traffic-class"}, wantError: true},
		{name: "explicitly disabled EgressIP", args: []string{"--enable-traffic-class", "--enable-egress-ip=false"}, wantError: true},
		{name: "flag", args: []string{"--enable-traffic-class", "--enable-egress-ip"}, egressIP: true, enabled: true},
		{name: "deployment environment", args: []string{"--enable-egress-ip"}, env: "true", egressIP: true, enabled: true},
		{name: "explicitly disabled", args: []string{"--enable-traffic-class=false"}, env: "true"},
		{name: "configuration file", fileEnabled: true, egressIP: true, enabled: true},
		{name: "environment disables file setting", env: "false", fileEnabled: true, egressIP: true},
		{name: "flag disables file setting", args: []string{"--enable-traffic-class=false"}, fileEnabled: true, egressIP: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := PrepareTestConfig(); err != nil {
				t.Fatalf("prepare test config: %v", err)
			}
			t.Cleanup(func() { _ = PrepareTestConfig() })
			t.Setenv("OVN_TRAFFIC_CLASS_ENABLE", tc.env)
			// urfave/cli treats a present but empty boolean variable as explicit false.
			if tc.env == "" {
				if err := os.Unsetenv("OVN_TRAFFIC_CLASS_ENABLE"); err != nil {
					t.Fatalf("unset OVN_TRAFFIC_CLASS_ENABLE: %v", err)
				}
			}
			OVNKubernetesFeature.EnableEgressIP = false
			app := cli.NewApp()
			// cli mutates BoolFlag.Value when applying environment variables.
			for _, flag := range Flags {
				if boolean, ok := flag.(*cli.BoolFlag); ok {
					isolated := *boolean
					app.Flags = append(app.Flags, &isolated)
				} else {
					app.Flags = append(app.Flags, flag)
				}
			}
			app.Action = func(ctx *cli.Context) error {
				file := &config{OVNKubernetesFeature: savedOVNKubernetesFeature}
				if tc.fileEnabled {
					file.OVNKubernetesFeature.EnableEgressIP = true
					file.OVNKubernetesFeature.EnableTrafficClass = true
				}
				return buildOVNKubernetesFeatureConfig(ctx, &cliConfig, file)
			}
			err := app.Run(append([]string{"gate-test"}, tc.args...))
			if (err != nil) != tc.wantError {
				t.Fatalf("error = %v, want error %t", err, tc.wantError)
			}
			if !tc.wantError && (OVNKubernetesFeature.EnableTrafficClass != tc.enabled || OVNKubernetesFeature.EnableEgressIP != tc.egressIP) {
				t.Fatalf("gate=%t EgressIP=%t", OVNKubernetesFeature.EnableTrafficClass, OVNKubernetesFeature.EnableEgressIP)
			}
			if tc.wantError && OVNKubernetesFeature.EnableEgressIP {
				t.Fatal("TrafficClass implicitly enabled EgressIP")
			}
		})
	}
}
