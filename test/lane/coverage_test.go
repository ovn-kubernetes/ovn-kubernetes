// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// report is a Ginkgo report of a suite with the given label filter, with specs
// "a" in state a and "b" in state b, both labeled.
func report(filter, a, b string, special ...string) string {
	reasons := "[]"
	if len(special) > 0 {
		reasons = fmt.Sprintf("[%q]", special[0])
	}
	spec := `{"LeafNodeType":"It","State":%q,"NumAttempts":2,"ContainerHierarchyTexts":["Suite",""],"LeafNodeText":%q,
		"LeafNodeLabels":["Feature:X"],"LeafNodeLocation":{"FileName":"/src/x.go","LineNumber":1}}`
	return fmt.Sprintf(`[{"SpecialSuiteFailureReasons":%s,"SuiteConfig":{"LabelFilter":%q},"SpecReports":[%s,%s]}]`,
		reasons, filter, fmt.Sprintf(spec, a, "a"), fmt.Sprintf(spec, b, "b"))
}

func TestCoverage(t *testing.T) {
	c := mustLoad(t)
	const listB = "uncovered:\n- reason: no hardware\n  specs: ['x.go: Suite b']\n"
	// The jobs of mustLoad run one test/e2e suite each.
	complete := map[string]string{
		"split-a": report("a", "passed", "skipped"),
		"split-b": report("b", "skipped", "skipped"),
		"whole":   report("c", "skipped", "pending"),
	}
	with := func(job, content string) map[string]string {
		out := map[string]string{}
		for k, v := range complete {
			out[k] = v
		}
		if out[job] = content; content == "" {
			delete(out, job)
		}
		return out
	}
	for _, tc := range []struct {
		name, list string
		reports    map[string]string
		allPassed  bool
		want       string // in the error, empty for success
		summary    string
	}{
		{"listed", listB, complete, true, "", "| 2 | 1 | 1 | 0 |"},
		{"not listed", "uncovered: []\n", complete, false, "no lane runs it: x.go: Suite b", "- x.go: Suite b"},
		{"failed specs ran", listB, with("split-a", report("a", "failed", "skipped")), false, "", "| 2 | 1 | 1 | 0 |"},
		{"listed but runs", listB, with("whole", report("c", "skipped", "passed")), false, "a lane runs it, remove it", ""},
		{"listed but gone", "uncovered:\n- {reason: r, specs: ['x.go: Suite b', 'x.go: Suite c']}\n", complete, false, "there is no such spec", ""},
		{"listed twice", "uncovered:\n- {reason: r, specs: ['x.go: Suite b', 'x.go: Suite b']}\n", complete, false, "listed twice", ""},
		{"no reason", "uncovered:\n- specs: ['x.go: Suite b']\n", complete, false, "needs a reason", ""},
		{"missing report of a failed lane", "uncovered: []\n", with("whole", ""), false, "", "did not report all their suites: whole"},
		{"missing report though all passed", listB, with("whole", ""), true, "every job passed, but", ""},
		{"timed out", "uncovered: []\n", with("whole", report("c", "passed", "skipped", "Suite Timeout Elapsed")), false, "", "did not report all their suites: whole"},
		{"broken report", listB, with("whole", "not json"), false, "whole_report.json", ""},
		{"retried", listB, complete, true, "", "| split-a | 2 | Suite a |"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "uncovered.yaml"), []byte(tc.list), 0o644); err != nil {
				t.Fatalf("writing the list: %v", err)
			}
			reports := filepath.Join(dir, "reports")
			for job, content := range tc.reports {
				// Artifacts are in directories of their own.
				if err := os.MkdirAll(filepath.Join(reports, job), 0o755); err != nil {
					t.Fatalf("creating a report directory: %v", err)
				}
				if err := os.WriteFile(filepath.Join(reports, job, job+"_report.json"), []byte(content), 0o644); err != nil {
					t.Fatalf("writing a report: %v", err)
				}
			}
			var out bytes.Buffer
			err := c.checkCoverage(dir, reports, tc.allPassed, &out)
			if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("got error %v, want %q", err, tc.want)
			}
			if !strings.Contains(out.String(), tc.summary) {
				t.Errorf("got summary\n%s\nwant it to have %q", out.String(), tc.summary)
			}
		})
	}
}

// The list in the repository must load, with a reason for each group.
func TestRepositoryUncovered(t *testing.T) {
	var list uncoveredFile
	if err := readYAML("../uncovered.yaml", &list); err != nil {
		t.Fatalf("test/uncovered.yaml is not valid: %v", err)
	}
	for _, group := range list.Uncovered {
		if group.Reason == "" || len(group.Specs) == 0 {
			t.Errorf("a group needs a reason and specs: %+v", group)
		}
	}
}
