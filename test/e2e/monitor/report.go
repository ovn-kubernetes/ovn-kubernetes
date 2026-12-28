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

const timelineFile = "intervals.json"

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
	return os.WriteFile(filepath.Join(dir, timelineFile), data, 0644)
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

// printSummary renders a saved timeline as Markdown on stdout.
// Invariant failures appear in the report and do not cause a command error.
func printSummary(dir string) error {
	path := filepath.Join(dir, timelineFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading monitor timeline %q: %w", path, err)
	}
	var report runReport
	if err := json.Unmarshal(data, &report); err != nil {
		return fmt.Errorf("decoding monitor timeline %q: %w", path, err)
	}
	if report.Start.IsZero() || report.End.IsZero() {
		return fmt.Errorf("monitor timeline %q is missing the run start or end time", path)
	}

	_, err = fmt.Print(report.summary())
	return err
}

// summary counts each invariant once in the headline, even when several
// intervals in the table explain the same failure.
func (r runReport) summary() string {
	incomplete := r.Error != ""
	var passed, failed, skipped int
	var issues summaryTable
	for _, monitor := range r.Monitors {
		for _, result := range monitor.Results {
			switch {
			case invariantFailed(result):
				failed++
				issues.addFailures(monitor.Name, result)
			case incomplete:
				skipped++
			default:
				passed++
			}
		}
	}

	var out strings.Builder
	fmt.Fprintf(&out, "**%d passed · %d failed · %d skipped**\n\n", passed, failed, skipped)
	fmt.Fprintf(&out, "%s – %s UTC\n\n", r.Start.UTC().Format(time.DateTime), r.End.UTC().Format(time.DateTime))
	if incomplete {
		fmt.Fprintf(&out, "**Monitor run incomplete** %s\n\n", summaryText(r.Error))
	}
	issues.writeMarkdown(&out)
	return out.String()
}

const maxSummaryRows = 20

type summaryTable struct {
	rows  strings.Builder
	total int
}

// addFailures records each violation or gap for one invariant. An invariant
// with no recorded intervals contributes one missing observation.
func (t *summaryTable) addFailures(monitor string, result api.Result) {
	name := summaryText(monitor) + "<br>" + summaryText(result.Name)
	if len(result.Intervals) == 0 {
		t.addIssue(name, nil)
		return
	}
	for _, interval := range result.Intervals {
		if interval.State != api.Met {
			t.addIssue(name, &interval)
		}
	}
}

// addIssue keeps counting issues for the footer after the table fills up.
// A nil interval means the invariant had no observations.
func (t *summaryTable) addIssue(name string, interval *api.Interval) {
	t.total++
	if t.total > maxSummaryRows {
		return
	}
	if interval == nil {
		fmt.Fprintf(&t.rows, "| %s | Missing | — | — | — | No intervals recorded |\n", name)
		return
	}

	const clock = "15:04:05.000"
	start := interval.From.UTC().Round(time.Millisecond).Format(clock)
	end := interval.To.UTC().Round(time.Millisecond).Format(clock)
	duration := interval.To.Sub(interval.From).Round(time.Millisecond)
	fmt.Fprintf(&t.rows, "| %s | %s | %s | %s | %s | %s |\n",
		name, summaryText(string(interval.State)), start, end, duration, summaryText(interval.Reason))
}

// writeMarkdown omits empty tables and points readers to the full
// timeline when some issues do not fit in the summary.
func (t *summaryTable) writeMarkdown(out *strings.Builder) {
	if t.total == 0 {
		return
	}
	fmt.Fprintln(out, "| Monitor and invariant | State | Start (UTC) | End (UTC) | Duration | Reason |")
	fmt.Fprintln(out, "| --- | --- | --- | --- | ---: | --- |")
	out.WriteString(t.rows.String())
	if t.total > maxSummaryRows {
		fmt.Fprintf(out, "\nShowing %d of %d issues. See `%s` for the full timeline.\n", maxSummaryRows, t.total, timelineFile)
	}
}

var summaryEscaper = strings.NewReplacer(
	"&", "&amp;",
	"<", "&lt;",
	">", "&gt;",
	"|", "&#124;",
	"`", "&#96;",
	"[", "&#91;",
)

// summaryText keeps monitor text on one line and escapes table delimiters
// so the text stays in a single Markdown cell.
func summaryText(text string) string {
	return summaryEscaper.Replace(strings.Join(strings.Fields(text), " "))
}
