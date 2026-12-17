// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/monitor/api"
)

// invariantVerdict counts failed invariants independently of run and reporting errors.
func invariantVerdict(monitors []monitorReport) error {
	failures := 0
	for _, monitor := range monitors {
		for _, result := range monitor.Results {
			if invariantFailed(result) {
				failures++
			}
		}
	}
	if failures > 0 {
		return fmt.Errorf("failed invariants: %d", failures)
	}
	return nil
}

// invariantFailed treats missing evidence as a failure. A passing invariant
// must have at least one interval and every interval must be Met.
func invariantFailed(result api.Result) bool {
	if len(result.Intervals) == 0 {
		return true
	}
	for _, interval := range result.Intervals {
		if interval.State != api.Met {
			return true
		}
	}
	return false
}
