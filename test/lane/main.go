// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

// The lane tool turns the profiles in test/profiles and the suites in
// test/suites.yaml into CI jobs and test runs. CI and local runs both use it, so
// a lane behaves the same in both. See test/profiles/README.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const usage = `Usage: lane <command> [argument]

  lanes               list the lanes
  reference           print docs/developer-guide/testing-reference.md
  matrix <ci-job>     print the matrix of a CI job as JSON: e2e, upgrade,
                      dualstack-conversion or performance
  env <lane>[/<job>]  print the environment of a lane, as NAME=value lines
  specs <lane>[/<job>]
                      list the specs a lane selects, without a cluster: suite,
                      spec name and location, separated by tabs
  run <lane>[/<job>]  run a lane on the kind cluster "ovn", creating it if needed
  test <lane>[/<job>] run the suites of a lane on the cluster of KUBECONFIG
  check               check all profiles and suites, that each lane selects specs,
                      and that each split runs every spec of its lane once
  which <regexp>      print the lanes and jobs that select the matching specs
  coverage <directory>
                      compare the specs that ran in CI, from the e2e-reports-*
                      artifacts of a run, with test/uncovered.yaml
  suite <suite>[/<part>]
                      print what a suite selects, for test/scripts/e2e-cp.sh

run, test and specs take SUITE, one suite of the lane, and WHAT, a Ginkgo focus,
from the environment. test also takes STAGE, which keeps the reports of several
runs of a lane apart. With ALL_PASSED=true, coverage fails when a report is missing.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := execute(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func execute(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("no command\n\n" + usage)
	}
	command, args := args[0], args[1:]
	takesArg := map[string]bool{
		"lanes": false, "check": false, "reference": false, "matrix": true,
		"env": true, "specs": true, "run": true, "test": true, "suite": true, "coverage": true, "which": true,
	}
	needsArg, ok := takesArg[command]
	if !ok {
		return fmt.Errorf("unknown command %q\n\n%s", command, usage)
	}
	if needsArg != (len(args) == 1) || len(args) > 1 {
		return errors.New("wrong arguments\n\n" + usage)
	}

	root, err := findRoot()
	if err != nil {
		return err
	}
	c, err := loadConfig(filepath.Join(root, "test"))
	if err != nil {
		return err
	}
	switch command {
	case "lanes":
		for _, l := range c.lanes {
			fmt.Fprintln(out, l.name)
		}
		return nil
	case "reference":
		c.printReference(out)
		return nil
	case "matrix":
		if !slices.Contains(ciJobs, args[0]) {
			return fmt.Errorf("unknown CI job %q, want one of %s", args[0], strings.Join(ciJobs, ", "))
		}
		return json.NewEncoder(out).Encode(c.matrix(args[0]))
	case "check":
		return c.check(ctx, root, out)
	case "suite":
		return c.printSuite(args[0], out)
	case "which":
		return c.printLanesOf(ctx, root, args[0], out)
	case "coverage":
		return c.checkCoverage(filepath.Join(root, "test"), args[0], os.Getenv("ALL_PASSED") == "true", out)
	}

	l, j, err := c.find(args[0])
	if err != nil {
		return err
	}
	if command == "env" {
		printEnv(out, c.env(l, j))
		return nil
	}
	r := runner{config: c, root: root, lane: l, job: j, focus: os.Getenv("WHAT"), stage: os.Getenv("STAGE"), out: out}
	if err := r.narrow(os.Getenv("SUITE")); err != nil {
		return err
	}
	switch command {
	case "specs":
		return r.printSpecs(ctx)
	case "run":
		if l.ciJob != e2eJob {
			return fmt.Errorf("lane %s needs the steps of the CI job %s in .github/workflows, which the lane tool does not have", l.name, l.ciJob)
		}
		if err := r.ensureCluster(ctx); err != nil {
			return err
		}
	case "test":
		r.useCallersCluster()
	}
	return r.test(ctx)
}

// findRoot returns the repository root, from any directory below it.
func findRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "test", "suites.yaml")); err == nil {
			return d, nil
		}
		if d == filepath.Dir(d) {
			return "", fmt.Errorf("%s is not in the ovn-kubernetes repository", dir)
		}
	}
}

// lanesOf returns the lanes that a CI job runs.
func (c *config) lanesOf(ciJob string) []lane {
	return slices.DeleteFunc(slices.Clone(c.lanes), func(l lane) bool { return l.ciJob != ciJob })
}

// matrixEntry is one job of a matrix in .github/workflows/test.yml.
type matrixEntry struct {
	Lane string `json:"lane"`
	Job  string `json:"job,omitempty"`
	// Ref is the job as the lane tool takes it, and is the name of the CI job.
	Ref string `json:"ref"`
}

func (c *config) matrix(ciJob string) map[string][]matrixEntry {
	var include []matrixEntry
	for _, l := range c.lanesOf(ciJob) {
		for _, j := range l.jobs {
			include = append(include, matrixEntry{Lane: l.name, Job: j.Name, Ref: l.ref(j)})
		}
	}
	return map[string][]matrixEntry{"include": include}
}

func printEnv(out io.Writer, env map[string]string) {
	for _, name := range sortedKeys(env) {
		fmt.Fprintf(out, "%s=%s\n", name, env[name])
	}
}

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

func names[V any](m map[string]V) string {
	return strings.Join(sortedKeys(m), ", ")
}
