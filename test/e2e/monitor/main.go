// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

// Command e2e-monitor manages a background process that runs end-to-end monitors.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	_ "github.com/ovn-kubernetes/ovn-kubernetes/test/e2e" // Register the monitors defined in e2e.
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/monitor/api"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/monitor/registry"
)

// main reports command failures to the calling shell.
func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

const usage = "Usage: e2e-monitor list [flags] | start --kubeconfig path [flags] | stop [--report-dir dir] | summary [--report-dir dir]"

// start launches this private command with an inherited readiness pipe.
const collectCommand = "collect"

// run dispatches commands without requiring cluster access for list or stop.
func run(args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	action := args[0]
	switch action {
	case "-h", "--help":
		fmt.Println(usage)
		return nil
	case "--list":
		action = "list"
	}

	opts, err := parseFlags(action, args[1:])
	if err != nil {
		return err
	}
	switch action {
	case "stop":
		return stop(opts.reportDir)
	case "summary":
		return printSummary(opts.reportDir)
	}

	selected := selectMonitors(opts.name, opts.label)
	if len(selected) == 0 {
		return fmt.Errorf("no monitors match name %q and label %q", opts.name, opts.label)
	}
	if action == "list" {
		printMonitors(selected)
		return nil
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if action == "start" {
		printMonitors(selected)
		return start(ctx, opts.reportDir, args[1:])
	}
	// Only the child process created by start runs the monitors.
	return collect(ctx, opts, selected)
}

type options struct {
	reportDir  string
	kubeconfig string
	name       string
	label      string
}

// parseFlags accepts only the flags supported by the requested command.
func parseFlags(action string, args []string) (options, error) {
	flags := flag.NewFlagSet("e2e-monitor "+action, flag.ExitOnError)
	var opts options
	if action != "list" {
		flags.StringVar(&opts.reportDir, "report-dir", "monitor-reports", "Directory identifying this run and its reports")
	}
	switch action {
	case "list", "start", collectCommand:
		flags.StringVar(&opts.name, "monitor", "", "Select a monitor by exact name")
		flags.StringVar(&opts.label, "label", "", "Select monitors with this label, e.g. Feature:Service")
		if action != "list" {
			flags.StringVar(&opts.kubeconfig, "kubeconfig", "", "Required `path` to the cluster kubeconfig")
		}
	case "stop", "summary":
		// These commands only need the report directory.
	default:
		return opts, fmt.Errorf("unknown command %q\n%s", action, usage)
	}
	flags.Parse(args)
	if flags.NArg() != 0 {
		return opts, fmt.Errorf("unexpected argument %q\n%s", flags.Arg(0), usage)
	}
	if (action == "start" || action == collectCommand) && opts.kubeconfig == "" {
		return opts, errors.New("start requires --kubeconfig with a non-empty file path")
	}
	return opts, nil
}

// selectMonitors ignores empty filters and selects all monitors when both
// are empty. When both are set, the name and label must both match exactly.
func selectMonitors(name, label string) []api.MonitorDefinition {
	var selected []api.MonitorDefinition
	for _, m := range registry.Monitors() {
		if name != "" && m.Name != name {
			continue
		}
		if label != "" && !slices.Contains(m.Labels, label) {
			continue
		}
		selected = append(selected, m)
	}
	return selected
}

// printMonitors shows the names and labels available for filtering.
func printMonitors(selected []api.MonitorDefinition) {
	for _, m := range selected {
		fmt.Printf("%s [%s]\n", m.Name, strings.Join(m.Labels, ", "))
	}
}
