// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"testing"
	"time"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
)

func TestOVSExporterMetricServerOptions(t *testing.T) {
	tests := []struct {
		name                string
		bindAddress         string
		intervalSeconds     int
		expectedBindAddress string
		expectedInterval    time.Duration
	}{
		{
			name:                "default bind address and custom interval",
			bindAddress:         "",
			intervalSeconds:     15,
			expectedBindAddress: "0.0.0.0:9310",
			expectedInterval:    15 * time.Second,
		},
		{
			name:                "custom bind address and zero interval uses default",
			bindAddress:         "127.0.0.1:9310",
			intervalSeconds:     0,
			expectedBindAddress: "127.0.0.1:9310",
			expectedInterval:    config.DefaultMetricsCollectionInterval,
		},
		{
			name:                "custom bind address and negative interval uses default",
			bindAddress:         "127.0.0.1:9310",
			intervalSeconds:     -1,
			expectedBindAddress: "127.0.0.1:9310",
			expectedInterval:    config.DefaultMetricsCollectionInterval,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			opts := ovsExporterMetricServerOptions(test.bindAddress, test.intervalSeconds, nil, nil)
			if opts.BindAddress != test.expectedBindAddress {
				t.Fatalf("expected bind address %q, got %q", test.expectedBindAddress, opts.BindAddress)
			}
			if opts.CollectionInterval != test.expectedInterval {
				t.Fatalf("expected collection interval %s, got %s", test.expectedInterval, opts.CollectionInterval)
			}
		})
	}
}
