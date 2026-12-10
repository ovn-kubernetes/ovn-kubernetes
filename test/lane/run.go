// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type runner struct {
	*config
	root  string
	lane  lane
	job   job
	focus string
	stage string
	out   io.Writer
	// extraEnv is what the cluster in use adds to the lane's environment.
	extraEnv map[string]string
}

// narrow keeps only one suite of the job, if name is set, and drops the suites
// that a focus cannot narrow.
func (r *runner) narrow(name string) error {
	suites := r.job.Suites
	if name != "" {
		if !slices.Contains(suites, name) {
			return fmt.Errorf("%s does not run suite %s, only %s", r.lane.jobName(r.job), name, strings.Join(suites, ", "))
		}
		suites = []string{name}
	}
	if r.focus != "" {
		suites = slices.DeleteFunc(slices.Clone(suites), func(ref string) bool {
			s, _, _ := r.suite(ref)
			return len(s.Commands) > 0
		})
		if len(suites) == 0 {
			return errors.New("WHAT narrows test/e2e suites only, and this run has none")
		}
		if len(suites) > 1 {
			return fmt.Errorf("WHAT needs SUITE, one of %s", strings.Join(suites, ", "))
		}
	}
	r.job.Suites = suites
	return nil
}

// test runs the suites in order and stops at the first that fails, since a
// later one may depend on the cluster state, as the disruptive suite does.
func (r *runner) test(ctx context.Context) error {
	for _, ref := range r.job.Suites {
		s, _, err := r.suite(ref)
		if err != nil {
			return err
		}
		fmt.Fprintf(r.out, "=== %s: suite %s ===\n", r.lane.jobName(r.job), ref)
		if err := r.runSuite(ctx, ref, s); err != nil {
			return fmt.Errorf("suite %s: %w", ref, err)
		}
	}
	return nil
}

func (r *runner) runSuite(ctx context.Context, ref string, s suite) error {
	minutes := s.Timeout
	if v := os.Getenv("TEST_TIMEOUT"); v != "" {
		n, err := strconv.Atoi(strings.TrimSuffix(v, "m"))
		if err != nil || n <= 0 {
			return fmt.Errorf("TEST_TIMEOUT must be a number of minutes, got %q", v)
		}
		minutes = n
	}
	// The suite reports when it times out itself. This stops one that hangs,
	// and leaves the suites after it their time.
	ctx, cancel := context.WithTimeout(ctx, time.Duration(minutes+suiteMargin/2)*time.Minute)
	defer cancel()

	name, part, _ := strings.Cut(ref, "/")
	env := r.env(r.lane, r.job)
	maps.Copy(env, r.extraEnv)
	env["TEST_TIMEOUT"] = strconv.Itoa(minutes)
	env["CONFORMANCE_TEST_TIMEOUT"] = strconv.Itoa(minutes)
	// Each suite, and each part of one, has its own directory, so that none
	// overwrites another's reports.
	env["E2E_REPORT_DIR"] = filepath.Join(r.root, "test", "_artifacts", "junit", r.stage, name, part)
	if r.stage != "" {
		env["JOB_NAME"] += "-" + r.stage
	}

	commands := s.Commands
	if len(commands) == 0 {
		env["SUITE"], env["WHAT"] = ref, r.focus
		commands = []string{"make -C test control-plane"}
	}
	for _, command := range commands {
		if err := r.shell(ctx, command, env); err != nil {
			return err
		}
	}
	return nil
}

// shell runs a command of a suite from the repository root. It runs in a process
// group of its own, so that a timeout or an interrupt reaches everything it
// started. It cannot read the terminal, so it must not ask for input.
func (r *runner) shell(ctx context.Context, command string, env map[string]string) error {
	cmd := r.command(ctx, command, env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		// Ginkgo prints its report when it is interrupted. A stopped process
		// has to continue to see the interrupt.
		group := -cmd.Process.Pid
		return errors.Join(syscall.Kill(group, syscall.SIGINT), syscall.Kill(group, syscall.SIGCONT))
	}
	err := run(ctx, cmd, command)
	if ctx.Err() != nil && cmd.Process != nil {
		// The command had its time to report. Stop what ignored the interrupt, so
		// that it does not go on using the cluster.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return err
}

// foreground runs a command that may ask for input on the terminal, as sudo
// does. Only the foreground process group can read the terminal, so the command
// stays in the group of this process. Ctrl-C reaches both.
func (r *runner) foreground(ctx context.Context, command string, env map[string]string) error {
	cmd := r.command(ctx, command, env)
	cmd.Stdin = os.Stdin
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGINT) }
	return run(ctx, cmd, command)
}

func (r *runner) command(ctx context.Context, command string, env map[string]string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "bash", "-c", command)
	cmd.Dir = r.root
	cmd.Env = childEnv(env)
	cmd.Stdout, cmd.Stderr = r.out, os.Stderr
	cmd.WaitDelay = suiteMargin / 2 * time.Minute
	return cmd
}

func run(ctx context.Context, cmd *exec.Cmd, command string) error {
	err := cmd.Run()
	switch {
	case err == nil:
		return nil
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return fmt.Errorf("%s: timed out", command)
	}
	return fmt.Errorf("%s: %w", command, err)
}

// childEnv is the current environment with env on top. It leaves out what only
// the lane tool reads, and the variables through which an outer make would pass
// its command line on to an inner one.
func childEnv(env map[string]string) []string {
	drop := []string{"SUITE", "WHAT", "LANE", "STAGE", "MAKEFLAGS", "MAKEOVERRIDES", "MFLAGS", "MAKELEVEL"}
	out := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		_, replaced := env[name]
		return replaced || slices.Contains(drop, name)
	})
	for _, name := range sortedKeys(env) {
		out = append(out, name+"="+env[name])
	}
	return out
}

// useCallersCluster runs the suites on the cluster of KUBECONFIG. Only the caller
// knows which image it has. Without OVN_IMAGE, specs assume one built from source.
func (r *runner) useCallersCluster() {
	r.extraEnv = map[string]string{"OVN_IMAGE": os.Getenv("OVN_IMAGE")}
}
