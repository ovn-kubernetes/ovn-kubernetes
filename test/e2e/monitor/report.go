// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2/reporters"

	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/monitor/api"
)

// The JSON timeline and JUnit cases describe the same observation window.
type runReport struct {
	Start    time.Time
	End      time.Time
	Monitors []monitorReport
	Error    string `json:",omitempty"`
}

// write prints the invariant verdicts and attempts both reports even if one fails.
func (r runReport) write(out io.Writer, dir string) error {
	suite := r.junitSuite()
	for _, test := range suite.TestCases {
		if test.Error == nil {
			fmt.Fprintf(out, "%s: %s\n%s", test.Status, test.Name, test.SystemOut)
		}
	}

	return errors.Join(r.writeTimeline(dir), writeJUnit(dir, suite))
}

// writeTimeline saves all recorded intervals, including gaps in evidence.
func (r runReport) writeTimeline(dir string) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding monitor intervals: %w", err)
	}
	return os.WriteFile(filepath.Join(dir, "intervals.json"), data, 0644)
}

// writeJUnit writes the monitor suite and its totals as JUnit XML.
func writeJUnit(dir string, suite reporters.JUnitTestSuite) error {
	junit := reporters.JUnitTestSuites{
		Tests:      suite.Tests,
		Failures:   suite.Failures,
		Errors:     suite.Errors,
		Time:       suite.Time,
		TestSuites: []reporters.JUnitTestSuite{suite},
	}
	data, err := xml.MarshalIndent(junit, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding monitor JUnit: %w", err)
	}
	return os.WriteFile(filepath.Join(dir, "junit_monitor.xml"), data, 0644)
}

// junitSuite records lifecycle errors separately from invariant failures.
func (r runReport) junitSuite() reporters.JUnitTestSuite {
	suite := reporters.JUnitTestSuite{
		Name:      "OVN-Kubernetes end-to-end monitors",
		Timestamp: r.Start.Format(time.RFC3339Nano),
		Time:      r.End.Sub(r.Start).Seconds(),
	}
	incomplete := r.Error != ""
	if incomplete {
		suite.Errors++
		suite.TestCases = append(suite.TestCases, reporters.JUnitTestCase{
			Name:   "Monitor run",
			Status: "error",
			Error:  &reporters.JUnitError{Message: r.Error},
		})
	}
	for _, monitor := range r.Monitors {
		for _, result := range monitor.Results {
			test := invariantCase(monitor, result, incomplete)
			if test.Failure != nil {
				suite.Failures++
			}
			if test.Skipped != nil {
				suite.Skipped++
			}
			suite.TestCases = append(suite.TestCases, test)
		}
	}
	suite.Tests = len(suite.TestCases)
	return suite
}

// invariantCase preserves failures even when a run is incomplete.
func invariantCase(monitor monitorReport, result api.Result, incomplete bool) reporters.JUnitTestCase {
	test := reporters.JUnitTestCase{Classname: monitor.Name, Name: result.Name, Status: "passed"}
	if len(monitor.Labels) > 0 {
		test.Name += " [" + strings.Join(monitor.Labels, ", ") + "]"
	}
	test.SystemOut = formatIntervals(result.Intervals)
	if n := len(result.Intervals); n > 0 {
		test.Time = result.Intervals[n-1].To.Sub(result.Intervals[0].From).Seconds()
	}

	switch {
	case invariantFailed(result):
		test.Status = "failed"
		test.Failure = &reporters.JUnitFailure{Message: "Invariant failed or observations missing", Description: test.SystemOut}
	case incomplete:
		// A healthy partial observation cannot establish that the invariant held throughout the run.
		test.Status = "skipped"
		test.Skipped = &reporters.JUnitSkipped{Message: "Monitor run incomplete"}
	}
	return test
}

// formatIntervals renders the same timeline for the console and JUnit.
func formatIntervals(intervals []api.Interval) string {
	if len(intervals) == 0 {
		return "No intervals recorded\n"
	}
	var log strings.Builder
	for _, interval := range intervals {
		from := interval.From.Format(time.RFC3339Nano)
		to := interval.To.Format(time.RFC3339Nano)
		details := strings.TrimSpace(interval.Reason + " " + interval.Message)
		fmt.Fprintf(&log, "%s to %s  %s  %s\n", from, to, interval.State, details)
	}
	return log.String()
}
