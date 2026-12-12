// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

// Package api defines the lifecycle of end-to-end monitors.
//
// Implement monitors in package e2e alongside the feature's tests, using
// the file name test/e2e/<feature>_monitor.go.
//
//   - A [MonitorDefinition] describes a monitor so runners can select it before setup.
//   - A [Monitor] observes one or more invariants over time.
//   - An invariant is a property that must hold throughout the observation window.
//   - A [Result] records the outcome of evaluating one invariant.
//   - An [Interval] marks a period when the invariant held, was violated,
//     or could not be evaluated.
package api

import (
	"context"
	"time"

	"k8s.io/client-go/rest"
)

// MonitorDefinition lets runners list and filter monitors without creating workloads.
type MonitorDefinition struct {
	// Name identifies the monitor across runs.
	Name string

	// Labels apply to every result produced by the monitor.
	Labels []string

	// New creates a monitor for each run so observations from one run
	// cannot affect another.
	New func() Monitor
}

// Monitor checks feature behavior throughout a run.
// The runner calls Setup, Run and Validate on the same instance.
type Monitor interface {
	// Setup prepares workloads and verifies the baseline.
	// A nil error means the probes are active. On failure, Setup
	// must release any resources it created.
	Setup(ctx context.Context, config *rest.Config) error

	// Run collects and retains observations for Validate. It returns nil
	// on cancellation or an error if collection cannot continue.
	// Run releases the resources created by a successful Setup.
	Run(ctx context.Context) error

	// Validate returns one result per invariant after Run returns.
	// It returns an error if it cannot complete the evaluation.
	Validate(ctx context.Context) ([]Result, error)
}

// Result records the outcome of evaluating a single invariant.
type Result struct {
	// Name identifies the invariant across test runs.
	Name string

	// Intervals cover the entire observation window in chronological order.
	// Include healthy periods and mark gaps in evidence as Unknown.
	Intervals []Interval
}

// State describes whether an invariant held during an interval.
type State string

const (
	Met   State = "met"
	Unmet State = "unmet"
	// Unknown means there was insufficient evidence to evaluate the invariant.
	Unknown State = "unknown"
)

// Interval groups consecutive observations with the same state and reason.
// From and To are equal for an instantaneous event.
type Interval struct {
	From  time.Time
	To    time.Time
	State State

	// Reason is a short identifier for the condition, such as "ConnectionTimeout".
	Reason string

	// Message provides diagnostic details about this occurrence.
	Message string
}
