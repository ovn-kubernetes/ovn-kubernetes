// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

const (
	// suiteMargin is how long, in minutes, a suite may take after its own
	// timeout to print its report, before it is killed.
	suiteMargin = 10
	// maxRunMinutes is what the timeout of the e2e job in
	// .github/workflows/test.yml leaves for the suites of a job.
	maxRunMinutes = 245
)

// e2eJob is the job of .github/workflows/test.yml that runs a lane as it is:
// create the cluster, run the suites.
const e2eJob = "e2e"

// ciJobs are the CI jobs that run lanes. The others have steps of their own
// between the cluster setup and the suites, so "lane run" cannot run their lanes.
var ciJobs = []string{e2eJob, "upgrade", "dualstack-conversion", performanceJob}

// performanceJob is in .github/workflows/performance-test.yml. It runs its own
// workloads, so its lanes have cluster settings only.
const performanceJob = "performance"

// suitesFile is test/suites.yaml, which documents the fields.
type suitesFile struct {
	OptIn  []optIn          `json:"opt-in"`
	Suites map[string]suite `json:"suites"`
	Splits map[string][]job `json:"splits"`
}

type optIn struct {
	Label  string `json:"label"`
	Unless string `json:"unless"`
}

type suite struct {
	selection
	// Focus narrows the labels to specs with these names. Every entry has to
	// match one on some lane, so that a renamed spec does not drop out.
	Focus    []string             `json:"focus"`
	Include  []string             `json:"include"`
	Procs    int                  `json:"procs"`
	Timeout  int                  `json:"timeout"`
	Commands []string             `json:"commands"`
	Tools    []string             `json:"tools"`
	Parts    map[string]selection `json:"parts"`
}

// selection narrows the specs of test/e2e with Ginkgo's filters.
type selection struct {
	Labels    string `json:"labels"`
	Focus     string `json:"focus"`
	Skip      string `json:"skip"`
	FocusFile string `json:"focus-file"`
	SkipFile  string `json:"skip-file"`
}

// job is one CI job of a lane. A lane without a split has one job, unnamed.
type job struct {
	Name   string   `json:"name"`
	Suites []string `json:"suites"`
}

// profile is a file in test/profiles.
type profile struct {
	CIJob   string         `json:"ci-job"`
	Cluster map[string]any `json:"cluster"`
	Suites  []string       `json:"suites"`
	Split   string         `json:"split"`
}

type lane struct {
	name    string
	ciJob   string
	cluster map[string]string
	jobs    []job
}

type config struct {
	suitesFile
	lanes []lane
}

// loadConfig reads and validates the suites and profiles in testDir. It reports
// every problem it finds, not only the first.
func loadConfig(testDir string) (*config, error) {
	c := &config{}
	if err := readYAML(filepath.Join(testDir, "suites.yaml"), &c.suitesFile); err != nil {
		return nil, err
	}
	errs := c.validateSuites()

	files, err := filepath.Glob(filepath.Join(testDir, "profiles", "*.yaml"))
	if err != nil {
		return nil, fmt.Errorf("listing the profiles in %s: %w", testDir, err)
	}
	if len(files) == 0 {
		errs = append(errs, fmt.Errorf("no profiles in %s", filepath.Join(testDir, "profiles")))
	}
	for _, file := range files {
		l, err := c.loadLane(file)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		c.lanes = append(c.lanes, l)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return c, nil
}

// readYAML rejects unknown and repeated keys, so a typo cannot drop a setting.
func readYAML(file string, into any) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	if err := yaml.UnmarshalStrict(data, into); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	return nil
}

func (c *config) loadLane(file string) (lane, error) {
	var p profile
	if err := readYAML(file, &p); err != nil {
		return lane{}, err
	}
	l := lane{name: strings.TrimSuffix(filepath.Base(file), ".yaml"), ciJob: cmp.Or(p.CIJob, e2eJob)}

	var errs []error
	if !slices.Contains(ciJobs, l.ciJob) {
		errs = append(errs, fmt.Errorf("unknown ci-job %q, want one of %s", l.ciJob, strings.Join(ciJobs, ", ")))
	}
	cluster, err := clusterSettings(p.Cluster)
	if err != nil {
		errs = append(errs, err)
	}
	l.cluster = cluster

	switch {
	case l.ciJob == performanceJob:
		if p.Split != "" || len(p.Suites) > 0 {
			errs = append(errs, errors.New("a performance lane has no suites and no split"))
		}
		l.jobs = []job{{}}
	case (p.Split == "") == (len(p.Suites) == 0):
		errs = append(errs, errors.New("needs either suites or a split"))
	case p.Split != "":
		jobs, ok := c.Splits[p.Split]
		if !ok {
			errs = append(errs, fmt.Errorf("unknown split %q, want one of %s", p.Split, names(c.Splits)))
		}
		l.jobs = jobs
	default:
		l.jobs = []job{{Suites: p.Suites}}
		errs = append(errs, c.validateJob(l.jobs[0])...)
		// Without a split, a lane runs whole suites.
		for _, ref := range p.Suites {
			if strings.Contains(ref, "/") {
				errs = append(errs, fmt.Errorf("%s is a part of a suite, which only a split can run", ref))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return lane{}, fmt.Errorf("%s: %w", file, err)
	}
	return l, nil
}

func (c *config) validateSuites() []error {
	var errs []error
	for _, name := range sortedKeys(c.Suites) {
		s := c.Suites[name]
		fail := func(format string, args ...any) {
			errs = append(errs, fmt.Errorf("suite %s: %s", name, fmt.Sprintf(format, args...)))
		}
		if s.Timeout <= 0 {
			fail("needs a timeout in minutes")
		}
		if len(s.Commands) > 0 && (s.selection != selection{} || len(s.Focus) > 0 || len(s.Include) > 0 || s.Procs != 0 || len(s.Parts) > 0) {
			fail("a suite with commands selects no specs, so it takes only timeout and tools")
		}
		if (s.selection != selection{Labels: s.Labels}) {
			fail("selects specs by labels and focus only; skip and file filters are for parts")
		}
		for _, label := range s.Include {
			if !slices.ContainsFunc(c.OptIn, func(o optIn) bool { return o.Label == label }) {
				fail("includes %s, which is not an opt-in label", label)
			}
		}
		for _, part := range sortedKeys(s.Parts) {
			if (s.Parts[part] == selection{}) {
				fail("part %s has no filter", part)
			}
			if len(s.Focus) > 0 && s.Parts[part].Focus != "" {
				// Ginkgo runs the specs that match either of two focuses.
				fail("part %s cannot have a focus, since the suite has one", part)
			}
		}
	}
	for _, name := range sortedKeys(c.Splits) {
		if len(c.Splits[name]) == 0 {
			// Its lanes would have no jobs, and drop out of CI.
			errs = append(errs, fmt.Errorf("split %s has no jobs", name))
		}
		seen := map[string]bool{}
		for _, j := range c.Splits[name] {
			if j.Name == "" || seen[j.Name] {
				errs = append(errs, fmt.Errorf("split %s: every job needs its own name, got %q", name, j.Name))
			}
			seen[j.Name] = true
			for _, err := range c.validateJob(j) {
				errs = append(errs, fmt.Errorf("split %s, job %s: %w", name, j.Name, err))
			}
		}
	}
	return errs
}

func (c *config) validateJob(j job) []error {
	var errs []error
	if len(j.Suites) == 0 {
		errs = append(errs, errors.New("runs no suite"))
	}
	seen := map[string]bool{}
	for _, ref := range j.Suites {
		if seen[ref] {
			errs = append(errs, fmt.Errorf("runs %s twice", ref))
		}
		seen[ref] = true
		if _, _, err := c.suite(ref); err != nil {
			errs = append(errs, err)
		}
	}
	if total := c.runMinutes(j); total > maxRunMinutes {
		errs = append(errs, fmt.Errorf("its suites may take %d minutes, more than the %d the e2e job allows", total, maxRunMinutes))
	}
	return errs
}

// suite resolves "<suite>" or "<suite>/<part>". The part is empty without one.
func (c *config) suite(ref string) (suite, selection, error) {
	name, part, hasPart := strings.Cut(ref, "/")
	s, ok := c.Suites[name]
	if !ok {
		return suite{}, selection{}, fmt.Errorf("unknown suite %q, want one of %s", name, names(c.Suites))
	}
	if !hasPart {
		return s, selection{}, nil
	}
	p, ok := s.Parts[part]
	if !ok {
		return suite{}, selection{}, fmt.Errorf("suite %s has no part %q, want one of %s", name, part, names(s.Parts))
	}
	return s, p, nil
}

// runMinutes is the longest the suites of a job may take.
func (c *config) runMinutes(j job) int {
	total := 0
	for _, ref := range j.Suites {
		if s, _, err := c.suite(ref); err == nil {
			total += s.Timeout + suiteMargin
		}
	}
	return total
}

// find resolves "<lane>" or "<lane>/<job>". Without a job, it returns the whole
// lane as one job that runs each of its suites, unsplit.
func (c *config) find(ref string) (lane, job, error) {
	name, jobName, hasJob := strings.Cut(ref, "/")
	i := slices.IndexFunc(c.lanes, func(l lane) bool { return l.name == name })
	if i < 0 {
		return lane{}, job{}, fmt.Errorf("no lane %q: there is no test/profiles/%s.yaml", name, name)
	}
	l := c.lanes[i]
	if !hasJob {
		return l, l.whole(), nil
	}
	for _, j := range l.jobs {
		if j.Name == jobName {
			return l, j, nil
		}
	}
	return lane{}, job{}, fmt.Errorf("lane %s has no job %q", name, jobName)
}

func (l lane) whole() job {
	var whole job
	for _, j := range l.jobs {
		for _, ref := range j.Suites {
			name, _, _ := strings.Cut(ref, "/")
			if !slices.Contains(whole.Suites, name) {
				whole.Suites = append(whole.Suites, name)
			}
		}
	}
	return whole
}

// ref is a job as the commands take it, "<lane>" or "<lane>/<job>".
func (l lane) ref(j job) string {
	if j.Name == "" {
		return l.name
	}
	return l.name + "/" + j.Name
}

// jobName names a job's reports and artifacts.
func (l lane) jobName(j job) string {
	if j.Name == "" {
		return l.name
	}
	return l.name + "-" + j.Name
}
