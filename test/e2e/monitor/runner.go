// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	"k8s.io/client-go/rest"

	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/monitor/api"
)

// monitorReport groups the invariants evaluated by one monitor.
type monitorReport struct {
	Name    string
	Labels  []string
	Results []api.Result
}

type activeMonitor struct {
	monitor api.Monitor
	report  monitorReport
	runErr  error
}

// runMonitors sets up monitors in parallel and calls waitForStop once all
// baselines are healthy. After collection stops, it waits for cleanup and
// validates every monitor that started, even if the run ended early.
// Reports follow the order of the supplied definitions.
func runMonitors(
	ctx context.Context,
	config *rest.Config,
	definitions []api.MonitorDefinition,
	waitForStop func(context.Context) error,
) ([]monitorReport, error) {
	if len(definitions) == 0 {
		return nil, errors.New("no monitors selected")
	}

	collectionCtx, stopCollection := context.WithCancel(ctx)
	defer stopCollection()
	var collectors sync.WaitGroup
	active, ready, runErr := startMonitors(collectionCtx, config, definitions, &collectors)
	if ready {
		runErr = waitForStop(ctx)
	}

	stopCollection()
	collectors.Wait()

	runErr = errors.Join(runErr, ctx.Err())
	reports, validationErr := validateMonitors(ctx, active)
	return reports, errors.Join(runErr, validationErr)
}

// startMonitors starts collection as each setup succeeds. A collector can
// exit early even when all setups succeed, so readiness depends on both.
// The caller must stop and wait for all started collectors before validation.
func startMonitors(
	collectionCtx context.Context,
	config *rest.Config,
	definitions []api.MonitorDefinition,
	collectors *sync.WaitGroup,
) ([]*activeMonitor, bool, error) {
	// An early collector exit cancels readiness and any pending setups.
	// Wait cancels setupCtx even on success, so check readinessCtx after
	// Wait and keep collectors running on their parent collectionCtx.
	readinessCtx, cancelReadiness := context.WithCancel(collectionCtx)
	defer cancelReadiness()
	setups, setupCtx := errgroup.WithContext(readinessCtx)

	active := make([]*activeMonitor, len(definitions))
	for i, def := range definitions {
		monitorConfig := rest.CopyConfig(config)
		setups.Go(func() error {
			monitor := def.New()
			if err := monitor.Setup(setupCtx, monitorConfig); err != nil {
				return fmt.Errorf("setting up monitor %q: %w", def.Name, err)
			}

			// Run owns cleanup, even if another monitor failed during setup.
			m := &activeMonitor{
				monitor: monitor,
				report:  monitorReport{Name: def.Name, Labels: def.Labels},
			}
			active[i] = m
			collectors.Go(func() { m.collect(collectionCtx, cancelReadiness) })
			return nil
		})
	}

	setupErr := setups.Wait()
	ready := setupErr == nil && readinessCtx.Err() == nil
	return active, ready, setupErr
}

// collect records the monitor error and cancels any pending setup on early exit.
func (m *activeMonitor) collect(ctx context.Context, cancelReadiness context.CancelFunc) {
	m.runErr = m.monitor.Run(ctx)
	if ctx.Err() != nil {
		return
	}
	if m.runErr == nil {
		m.runErr = errors.New("collector exited before cancellation")
	}
	cancelReadiness()
}

// validateMonitors evaluates every monitor that completed setup, including
// those whose collection failed.
func validateMonitors(ctx context.Context, active []*activeMonitor) ([]monitorReport, error) {
	// Allow validation to finish even when the caller canceled monitoring.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()

	var reports []monitorReport
	var errs []error
	for _, m := range active {
		if m == nil {
			// Setup failed or was canceled before this monitor started.
			continue
		}
		if m.runErr != nil {
			errs = append(errs, fmt.Errorf("running monitor %q: %w", m.report.Name, m.runErr))
		}
		results, err := m.monitor.Validate(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("validating monitor %q: %w", m.report.Name, err))
		} else if len(results) == 0 {
			errs = append(errs, fmt.Errorf("monitor %q returned no results", m.report.Name))
		}
		m.report.Results = results
		reports = append(reports, m.report)
	}
	return reports, errors.Join(errs...)
}
