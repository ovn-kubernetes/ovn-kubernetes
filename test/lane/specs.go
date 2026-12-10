// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// dryRunKubeconfig satisfies the suite, which only checks that the current
// context is a kind one. A dry run does not connect to the server.
const dryRunKubeconfig = `apiVersion: v1
kind: Config
clusters:
- cluster: {server: "https://127.0.0.1:1"}
  name: kind-ovn
contexts:
- context: {cluster: kind-ovn, user: kind-ovn}
  name: kind-ovn
current-context: kind-ovn
users:
- name: kind-ovn
  user: {token: dry-run}
`

// printSuite prints the selection of a suite for test/scripts/e2e-cp.sh, which
// adds the filters that depend on the features of the cluster.
func (c *config) printSuite(ref string, out io.Writer) error {
	s, part, err := c.suite(ref)
	if err != nil {
		return err
	}
	if len(s.Commands) > 0 {
		return fmt.Errorf("suite %s runs commands, not test/e2e specs", ref)
	}
	printEnv(out, map[string]string{
		"SUITE_LABELS":     c.labelFilter(s, part),
		"SUITE_FOCUS":      cmp.Or(part.Focus, strings.Join(s.Focus, "|")),
		"SUITE_SKIP":       part.Skip,
		"SUITE_FOCUS_FILE": part.FocusFile,
		"SUITE_SKIP_FILE":  part.SkipFile,
		"SUITE_PROCS":      strconv.Itoa(max(s.Procs, 1)),
		"SUITE_TIMEOUT":    strconv.Itoa(s.Timeout),
	})
	return nil
}

// labelFilter joins the labels a suite and its part select with the opt-in
// labels the suite does not include.
func (c *config) labelFilter(s suite, part selection) string {
	var terms []string
	for _, labels := range []string{s.Labels, part.Labels} {
		if labels != "" {
			terms = append(terms, "("+labels+")")
		}
	}
	for _, o := range c.OptIn {
		switch {
		case slices.Contains(s.Include, o.Label):
		case o.Unless != "":
			terms = append(terms, fmt.Sprintf("!(%s && !(%s))", o.Label, o.Unless))
		default:
			terms = append(terms, fmt.Sprintf("!(%s)", o.Label))
		}
	}
	return strings.Join(terms, " && ")
}

// lister lists specs with a Ginkgo dry run. It builds the test binary once.
type lister struct {
	root, dir string
}

func newLister(ctx context.Context, root string) (*lister, error) {
	dir, err := os.MkdirTemp("", "lane-specs-")
	if err != nil {
		return nil, err
	}
	l := &lister{root: root, dir: dir}
	build := exec.CommandContext(ctx, "go", "test", "-c", "-o", filepath.Join(dir, "e2e.test"), ".")
	build.Dir = filepath.Join(root, "test", "e2e")
	if out, err := build.CombinedOutput(); err != nil {
		l.close()
		return nil, fmt.Errorf("building test/e2e: %w\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(dir, "kubeconfig"), []byte(dryRunKubeconfig), 0o600); err != nil {
		l.close()
		return nil, err
	}
	return l, nil
}

func (l *lister) close() { os.RemoveAll(l.dir) }

// list returns the specs a suite selects on a lane, each as its name and its
// location, separated by a tab. Two specs may have the same name.
func (l *lister) list(ctx context.Context, env map[string]string, ref, focus string) ([]string, error) {
	reports, err := os.MkdirTemp(l.dir, "reports-")
	if err != nil {
		return nil, err
	}
	env = maps.Clone(env)
	maps.Copy(env, map[string]string{
		"DRY_RUN": "true", "E2E_TEST_BINARY": filepath.Join(l.dir, "e2e.test"),
		"KUBECONFIG":     filepath.Join(l.dir, "kubeconfig"),
		"SUITE":          ref,
		"E2E_REPORT_DIR": reports, "E2E_REPORT_PREFIX": "",
	})
	cmd := exec.CommandContext(ctx, "./scripts/e2e-cp.sh", focus)
	cmd.Dir = filepath.Join(l.root, "test")
	cmd.Env = childEnv(env)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("listing the specs of %s: %w\n%s", ref, err, lastLines(out, 30))
	}
	data, err := os.ReadFile(filepath.Join(reports, "report.json"))
	if err != nil {
		return nil, err
	}
	return selectedSpecs(data)
}

// selectedSpecs reads a Ginkgo JSON report of a dry run, where a selected spec
// is reported as passed.
func selectedSpecs(report []byte) ([]string, error) {
	var suites []struct {
		SpecReports []struct {
			LeafNodeType, LeafNodeText, State string
			ContainerHierarchyTexts           []string
			LeafNodeLocation                  struct {
				FileName   string
				LineNumber int
			}
		}
	}
	if err := json.Unmarshal(report, &suites); err != nil {
		return nil, fmt.Errorf("reading the Ginkgo report: %w", err)
	}
	var specs []string
	for _, s := range suites {
		for _, r := range s.SpecReports {
			if r.LeafNodeType == "It" && r.State == "passed" {
				name := specName(r.ContainerHierarchyTexts, r.LeafNodeText)
				specs = append(specs, fmt.Sprintf("%s\t%s:%d", name, filepath.Base(r.LeafNodeLocation.FileName), r.LeafNodeLocation.LineNumber))
			}
		}
	}
	return specs, nil
}

// specName is the full text of a spec, as Ginkgo matches it against a focus.
func specName(containers []string, leaf string) string {
	texts := append(slices.Clone(containers), leaf)
	return strings.Join(slices.DeleteFunc(texts, func(s string) bool { return s == "" }), " ")
}

func (r runner) printSpecs(ctx context.Context) error {
	l, err := newLister(ctx, r.root)
	if err != nil {
		return err
	}
	defer l.close()
	for _, ref := range r.job.Suites {
		s, _, _ := r.suite(ref)
		if len(s.Commands) > 0 {
			fmt.Fprintf(os.Stderr, "%s runs no test/e2e specs\n", ref)
			continue
		}
		specs, err := l.list(ctx, r.env(r.lane, r.job), ref, r.focus)
		if err != nil {
			return err
		}
		for _, spec := range specs {
			fmt.Fprintf(r.out, "%s\t%s\n", ref, spec)
		}
	}
	return nil
}

// listing is the specs that a suite selects in a job of a lane.
type listing struct {
	lane  lane
	job   job
	ref   string
	specs []string
	err   error
}

// listAll lists the specs of the given jobs of every lane.
func (c *config) listAll(ctx context.Context, root string, jobs func(lane) []job) ([]*listing, error) {
	l, err := newLister(ctx, root)
	if err != nil {
		return nil, err
	}
	defer l.close()

	var all []*listing
	for _, lane := range c.lanes {
		for _, j := range jobs(lane) {
			for _, ref := range j.Suites {
				if s, _, _ := c.suite(ref); len(s.Commands) == 0 {
					all = append(all, &listing{lane: lane, job: j, ref: ref})
				}
			}
		}
	}
	var wg sync.WaitGroup
	// Half the CPUs, since each listing loads the whole suite into memory.
	slots := make(chan struct{}, max(runtime.NumCPU()/2, 1))
	for _, li := range all {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			li.specs, li.err = l.list(ctx, c.env(li.lane, li.job), li.ref, "")
		})
	}
	wg.Wait()
	return all, nil
}

// printLanesOf prints the jobs that select the specs whose name matches a
// regular expression. It fails when no lane selects one.
func (c *config) printLanesOf(ctx context.Context, root, pattern string, out io.Writer) error {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return err
	}
	all, err := c.listAll(ctx, root, func(l lane) []job { return l.jobs })
	if err != nil {
		return err
	}
	found := false
	for _, li := range all {
		if li.err != nil {
			return li.err
		}
		for _, spec := range li.specs {
			if name, _, _ := strings.Cut(spec, "\t"); re.MatchString(name) {
				found = true
				fmt.Fprintf(out, "%s\t%s\t%s\n", li.lane.ref(li.job), li.ref, spec)
			}
		}
	}
	if !found {
		return fmt.Errorf("no lane selects a spec that matches %q", pattern)
	}
	return nil
}

// check lists the specs of every lane, whole and by job, and compares them.
// loadConfig has validated the files already. A suite that selects no spec
// fails its listing.
func (c *config) check(ctx context.Context, root string, out io.Writer) error {
	all, err := c.listAll(ctx, root, func(l lane) []job {
		if l.jobs[0].Name == "" {
			return l.jobs
		}
		return append([]job{l.whole()}, l.jobs...)
	})
	if err != nil {
		return err
	}

	errs := c.unmatchedFocus(all)
	for _, lane := range c.lanes {
		var whole, split []string
		for _, li := range all {
			switch {
			case li.lane.name != lane.name:
			case li.err != nil:
				errs = append(errs, fmt.Errorf("lane %s: %w", lane.jobName(li.job), li.err))
			case li.job.Name == "":
				whole = append(whole, li.specs...)
			default:
				split = append(split, li.specs...)
			}
		}
		if !slices.ContainsFunc(all, func(li *listing) bool { return li.lane.name == lane.name }) {
			fmt.Fprintf(out, "%s: runs no test/e2e suite\n", lane.name)
			continue
		}
		fmt.Fprintf(out, "%s: %d specs\n", lane.name, len(whole))
		if lane.jobs[0].Name == "" {
			continue
		}
		missing, extra := difference(whole, split)
		for _, spec := range missing {
			errs = append(errs, fmt.Errorf("lane %s: no job runs %s", lane.name, spec))
		}
		for _, spec := range extra {
			errs = append(errs, fmt.Errorf("lane %s: more than one job runs %s", lane.name, spec))
		}
	}
	return errors.Join(errs...)
}

// unmatchedFocus finds the entries in the focus of a suite that select no spec on
// any lane. One lane may not support the specs of an entry, so each entry has to
// match on one of the lanes that run the suite.
func (c *config) unmatchedFocus(all []*listing) []error {
	var errs []error
	for _, name := range sortedKeys(c.Suites) {
		var specs []string
		for _, li := range all {
			if suiteName, _, _ := strings.Cut(li.ref, "/"); suiteName == name {
				specs = append(specs, li.specs...)
			}
		}
		for _, focus := range c.Suites[name].Focus {
			re, err := regexp.Compile(focus)
			if err != nil {
				errs = append(errs, fmt.Errorf("suite %s: %w", name, err))
				continue
			}
			if !slices.ContainsFunc(specs, func(spec string) bool {
				specName, _, _ := strings.Cut(spec, "\t")
				return re.MatchString(specName)
			}) {
				errs = append(errs, fmt.Errorf("suite %s: no lane has a spec that matches %q in its focus", name, focus))
			}
		}
	}
	return errs
}

// difference returns what is only in a and only in b, counting repeated items.
func difference(a, b []string) (onlyA, onlyB []string) {
	count := map[string]int{}
	for _, s := range a {
		count[s]++
	}
	for _, s := range b {
		count[s]--
	}
	for _, s := range sortedKeys(count) {
		for n := count[s]; n > 0; n-- {
			onlyA = append(onlyA, s)
		}
		for n := count[s]; n < 0; n++ {
			onlyB = append(onlyB, s)
		}
	}
	return onlyA, onlyB
}

func lastLines(b []byte, n int) []byte {
	lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
	return bytes.Join(lines[max(0, len(lines)-n):], []byte("\n"))
}
