// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// uncoveredFile is test/uncovered.yaml: the specs that no lane runs, by reason.
type uncoveredFile struct {
	Uncovered []struct {
		Reason string   `json:"reason"`
		Specs  []string `json:"specs"`
	} `json:"uncovered"`
}

// coverage is what the Ginkgo JSON reports of a CI run say about the specs. A
// spec is "<file>: <name>". Its labels are not part of the name, so adding one
// does not change it.
type coverage struct {
	// specs has every spec, and whether some lane ran it.
	specs map[string]bool
	// retried has the specs that passed only on a retry, as table rows.
	retried []string
	// suites has the selections each job reported, complete ones only.
	suites map[string]map[string]bool
}

// readCoverage reads the reports of all the lanes below dir.
func readCoverage(dir string) (*coverage, error) {
	cov := &coverage{specs: map[string]bool{}, suites: map[string]map[string]bool{}}
	err := filepath.WalkDir(dir, func(file string, entry fs.DirEntry, err error) error {
		jobName, isReport := strings.CutSuffix(filepath.Base(file), "_report.json")
		if err != nil || entry.IsDir() || !isReport {
			return err
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		if err := cov.add(jobName, data); err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		return nil
	})
	slices.Sort(cov.retried)
	return cov, err
}

func (cov *coverage) add(jobName string, report []byte) error {
	var suites []struct {
		SpecialSuiteFailureReasons []string
		SuiteConfig                struct {
			LabelFilter                                      string
			FocusStrings, SkipStrings, FocusFiles, SkipFiles []string
		}
		SpecReports []struct {
			LeafNodeType, LeafNodeText, State string
			ContainerHierarchyTexts           []string
			LeafNodeLocation                  struct{ FileName string }
			NumAttempts                       int
		}
	}
	if err := json.Unmarshal(report, &suites); err != nil {
		return fmt.Errorf("reading the Ginkgo report: %w", err)
	}
	for _, s := range suites {
		// A suite that timed out or was interrupted did not get to all its
		// specs, so it says nothing about the ones it did not run.
		if len(s.SpecialSuiteFailureReasons) == 0 {
			if cov.suites[jobName] == nil {
				cov.suites[jobName] = map[string]bool{}
			}
			cov.suites[jobName][fmt.Sprint(s.SuiteConfig)] = true
		}
		for _, r := range s.SpecReports {
			if r.LeafNodeType != "It" {
				continue
			}
			name := specName(r.ContainerHierarchyTexts, r.LeafNodeText)
			spec := filepath.Base(r.LeafNodeLocation.FileName) + ": " + name
			ran := r.State != "skipped" && r.State != "pending"
			cov.specs[spec] = cov.specs[spec] || ran
			if r.State == "passed" && r.NumAttempts > 1 {
				cov.retried = append(cov.retried, fmt.Sprintf("| %s | %d | %s |", jobName, r.NumAttempts, strings.ReplaceAll(name, "|", `\|`)))
			}
		}
	}
	return nil
}

// missingReports returns the jobs that did not report all their suites. Each of
// the test/e2e suites of a job has its own selection.
func (c *config) missingReports(cov *coverage) []string {
	var missing []string
	for _, l := range c.lanesOf(e2eJob) {
		for _, j := range l.jobs {
			want := 0
			for _, ref := range j.Suites {
				if s, _, _ := c.suite(ref); len(s.Commands) == 0 {
					want++
				}
			}
			if len(cov.suites[l.jobName(j)]) < want {
				missing = append(missing, l.jobName(j))
			}
		}
	}
	return missing
}

// checkCoverage compares the specs that no lane ran with test/uncovered.yaml,
// and writes a Markdown summary. When reports are missing, a spec may have run
// in a job that did not report, so a spec that ran nowhere is not an error then,
// unless the caller knows that every job passed.
func (c *config) checkCoverage(testDir, reports string, allPassed bool, out io.Writer) error {
	var list uncoveredFile
	listFile := filepath.Join(testDir, "uncovered.yaml")
	if err := readYAML(listFile, &list); err != nil {
		return err
	}
	cov, err := readCoverage(reports)
	if err != nil {
		return err
	}
	missing := c.missingReports(cov)

	var errs []error
	if allPassed && len(missing) > 0 {
		errs = append(errs, fmt.Errorf("every job passed, but these did not report all their suites: %s", strings.Join(missing, ", ")))
	}
	listed := map[string]bool{}
	for _, group := range list.Uncovered {
		if group.Reason == "" {
			errs = append(errs, fmt.Errorf("%s: every group needs a reason", listFile))
		}
		for _, spec := range group.Specs {
			ran, exists := cov.specs[spec]
			switch {
			case listed[spec]:
				errs = append(errs, fmt.Errorf("listed twice in test/uncovered.yaml: %s", spec))
			case ran:
				errs = append(errs, fmt.Errorf("a lane runs it, remove it from test/uncovered.yaml: %s", spec))
			case !exists && len(missing) == 0:
				errs = append(errs, fmt.Errorf("there is no such spec, remove it from test/uncovered.yaml: %s", spec))
			}
			listed[spec] = true
		}
	}
	var notRun []string
	ran := 0
	for _, spec := range sortedKeys(cov.specs) {
		switch {
		case cov.specs[spec]:
			ran++
		case !listed[spec]:
			notRun = append(notRun, spec)
		}
	}
	if len(missing) == 0 {
		for _, spec := range notRun {
			errs = append(errs, fmt.Errorf("no lane runs it: %s", spec))
		}
	}

	fmt.Fprintf(out, "## e2e spec coverage\n\n| Specs | Run by a lane | Run by none, listed | Run by none, not listed |\n|---|---|---|---|\n")
	fmt.Fprintf(out, "| %d | %d | %d | %d |\n", len(cov.specs), ran, len(cov.specs)-ran-len(notRun), len(notRun))
	if len(missing) > 0 {
		fmt.Fprintf(out, "\nThe specs that no lane runs are not checked, because these jobs did not report all their suites: %s.\n", strings.Join(missing, ", "))
	}
	if len(notRun) > 0 {
		fmt.Fprintf(out, "\n### Specs that no lane ran\n\n- %s\n", strings.Join(notRun, "\n- "))
	}
	if len(cov.retried) > 0 {
		fmt.Fprintf(out, "\n### Specs that passed only on retry\n\n| Job | Attempts | Spec |\n|---|---|---|\n%s\n", strings.Join(cov.retried, "\n"))
	}
	if len(errs) > 0 {
		errs = append(errs, errors.New("see \"When no lane runs a spec\" in docs/developer-guide/testing.md"))
	}
	return errors.Join(errs...)
}
