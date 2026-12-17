// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/monitor/api"
)

const socketName = "monitor.sock"

// The collector replies to start over a pipe and to stop over the socket.
// EOF alone cannot distinguish successful completion from a crashed collector.
type collectorResponse struct {
	Output string
	Error  string
}

// sendResponse sends the collector output and any error in a single reply.
func sendResponse(w io.Writer, output string, err error) error {
	reply := collectorResponse{Output: output}
	if err != nil {
		reply.Error = err.Error()
	}
	if err := json.NewEncoder(w).Encode(reply); err != nil {
		return fmt.Errorf("sending collector response: %w", err)
	}
	return nil
}

// receiveResponse prints the collector output and returns its verdict.
func receiveResponse(r io.Reader) error {
	var reply collectorResponse
	if err := json.NewDecoder(r).Decode(&reply); err != nil {
		return fmt.Errorf("reading collector response: %w", err)
	}
	fmt.Print(reply.Output)
	if reply.Error != "" {
		return errors.New(reply.Error)
	}
	return nil
}

// start launches a detached collector and waits for all monitor baselines.
func start(ctx context.Context, dir string, args []string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("creating monitor directory: %w", err)
	}
	logPath := filepath.Join(dir, "monitor.log")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("opening monitor log: %w", err)
	}
	defer log.Close()
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locating monitor executable: %w", err)
	}

	// A later shell will issue stop. Leave no terminal or CI step pipes
	// attached to the collector after the readiness handshake.
	cmd := exec.Command(exe, append([]string{collectCommand}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout, cmd.Stderr = log, log
	readinessReader, readinessWriter, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("opening monitor readiness pipe: %w", err)
	}
	defer readinessReader.Close()
	cmd.ExtraFiles = []*os.File{readinessWriter}
	err = cmd.Start()
	readinessWriter.Close()
	if err != nil {
		return fmt.Errorf("starting monitor process: %w", err)
	}
	stopInterruptHandler := context.AfterFunc(ctx, func() { _ = cmd.Process.Signal(syscall.SIGTERM) })
	defer stopInterruptHandler()
	if err := receiveResponse(readinessReader); err != nil {
		_ = cmd.Wait()
		return fmt.Errorf("starting monitors (see %s): %w", logPath, err)
	}
	return cmd.Process.Release()
}

// Connecting to the socket requests a stop. The collector replies with the verdict.
func stop(dir string) error {
	// Use a relative socket name even in deeply nested CI workspaces.
	if err := os.Chdir(dir); err != nil {
		return fmt.Errorf("opening monitor directory: %w", err)
	}
	conn, err := net.DialTimeout("unix", socketName, 5*time.Second)
	if err != nil {
		return fmt.Errorf("connecting to monitors in %q: %w", dir, err)
	}
	defer conn.Close()
	return receiveResponse(conn)
}

// The collector replies to start when all probes are ready. It holds the
// stop connection open until it can return the final verdict.
type collector struct {
	startPipe  *os.File
	listener   *net.UnixListener
	stopClient net.Conn
}

// collect replies to start on setup failure or to stop after a completed run.
func collect(ctx context.Context, opts options, selected []api.MonitorDefinition) error {
	// Cmd.ExtraFiles starts at descriptor 3, separate from monitor log output.
	c := collector{startPipe: os.NewFile(3, "readiness")}
	var output strings.Builder
	err := c.run(ctx, opts, selected, io.MultiWriter(os.Stderr, &output))

	switch {
	case c.startPipe != nil:
		// Setup failed before start received its readiness notification.
		defer c.startPipe.Close()
		return errors.Join(err, sendResponse(c.startPipe, "", err))
	case c.stopClient != nil:
		defer c.stopClient.Close()
		return errors.Join(err, sendResponse(c.stopClient, output.String(), err))
	default:
		// A signal interrupted collection before a stop request arrived.
		return err
	}
}

// run reserves the report directory for the entire monitor lifecycle.
func (c *collector) run(ctx context.Context, opts options, selected []api.MonitorDefinition, out io.Writer) error {
	config, err := buildConfig(opts.kubeconfig)
	if err != nil {
		return fmt.Errorf("building Kubernetes client configuration for monitors: %w", err)
	}
	if err := os.Chdir(opts.reportDir); err != nil {
		return fmt.Errorf("opening monitor directory: %w", err)
	}
	// Reserve the directory before setup and release it after writing both
	// reports, so a second run cannot overwrite an active run's results.
	c.listener, err = net.ListenUnix("unix", &net.UnixAddr{Name: socketName, Net: "unix"})
	if err != nil {
		return fmt.Errorf("opening monitor socket in %q: %w", opts.reportDir, err)
	}
	defer c.listener.Close()

	started := time.Now().UTC()
	monitors, runErr := runMonitors(ctx, config, selected, c.waitForStop)
	report := runReport{Start: started, End: time.Now().UTC(), Monitors: monitors}
	if runErr != nil {
		report.Error = runErr.Error()
	}

	// Preserve invariant failures and observations even when the run ended early.
	verdictErr := invariantVerdict(report.Monitors)
	reportErr := report.write(out, ".")
	return errors.Join(runErr, verdictErr, reportErr)
}

// waitForStop signals readiness and waits for a stop request or cancellation.
func (c *collector) waitForStop(ctx context.Context) error {
	if err := sendResponse(c.startPipe, "Monitors ready\n", nil); err != nil {
		return fmt.Errorf("notifying start that all monitor probes are ready: %w", err)
	}
	c.startPipe.Close()
	c.startPipe = nil

	// Wake Accept on cancellation without releasing the report directory.
	stopAcceptCancellation := context.AfterFunc(ctx, func() { _ = c.listener.SetDeadline(time.Now()) })
	defer stopAcceptCancellation()
	client, err := c.listener.Accept()
	if err != nil {
		if ctx.Err() != nil {
			return nil // The runner records cancellation.
		}
		return fmt.Errorf("waiting for stop: %w", err)
	}
	c.stopClient = client
	return nil
}
