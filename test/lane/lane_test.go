// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const testSuites = `
opt-in:
- label: Disruptive
- label: Feature:NetworkSegmentation
  unless: Feature:RouteAdvertisements
suites:
  all:
    timeout: 100
    parts:
      a: {focus-file: a.go}
      b: {skip-file: a.go}
  netseg:
    labels: Feature:NetworkSegmentation || Feature:Uplink
    include: [Feature:NetworkSegmentation]
    procs: 3
    timeout: 50
  named:
    focus: [first, second]
    timeout: 20
  upstream:
    commands: [make upstream]
    tools: [ginkgo, e2e.test]
    timeout: 20
splits:
  halves:
  - name: a
    suites: [all/a]
  - name: b
    suites: [all/b, upstream]
`

const testCluster = "cluster: {gateway-mode: local, ip-family: ipv6, second-bridge: true, workers: 3}\n"

// load writes a suites file and profiles to a directory and loads them.
func load(t *testing.T, suites string, profiles map[string]string) (*config, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "profiles"), 0o755); err != nil {
		t.Fatalf("creating the profiles directory: %v", err)
	}
	files := map[string]string{"suites.yaml": suites}
	for name, content := range profiles {
		files[filepath.Join("profiles", name+".yaml")] = content
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}
	return loadConfig(dir)
}

func mustLoad(t *testing.T) *config {
	t.Helper()
	c, err := load(t, testSuites, map[string]string{
		"split": testCluster + "split: halves\n",
		"whole": testCluster + "suites: [netseg, upstream]\n",
		"later": "ci-job: upgrade\n" + testCluster + "suites: [named]\n",
	})
	if err != nil {
		t.Fatalf("loading a valid configuration: %v", err)
	}
	return c
}

// The files in the repository must load, whatever else changes.
func TestRepositoryConfig(t *testing.T) {
	if _, err := loadConfig(".."); err != nil {
		t.Fatalf("test/suites.yaml or test/profiles is not valid: %v", err)
	}
}

func TestInvalidConfig(t *testing.T) {
	valid := testCluster + "suites: [all]\n"
	for _, tc := range []struct {
		name, suites, profile, want string
	}{
		{"unknown profile key", testSuites, valid + "shards: 2\n", `unknown field "shards"`},
		{"repeated key", testSuites, valid + "suites: [netseg]\n", `"suites" already set`},
		{"unknown setting", testSuites, "cluster: {gateway-mode: local, ip-family: ipv4, evnp: true}\nsuites: [all]\n", "unknown cluster setting evnp"},
		{"missing setting", testSuites, "cluster: {gateway-mode: local}\nsuites: [all]\n", "cluster needs ip-family"},
		{"wrong value", testSuites, "cluster: {gateway-mode: lgw, ip-family: ipv4}\nsuites: [all]\n", "gateway-mode: want one of local, shared"},
		{"string for a boolean", testSuites, "cluster: {gateway-mode: local, ip-family: ipv4, evpn: \"yes\"}\nsuites: [all]\n", "evpn: want true or false"},
		{"zero workers", testSuites, "cluster: {gateway-mode: local, ip-family: ipv4, workers: 0}\nsuites: [all]\n", "workers: want a positive number"},
		{"unknown CI job", testSuites, valid + "ci-job: nightly\n", `unknown ci-job "nightly"`},
		{"performance lane with suites", testSuites, valid + "ci-job: performance\n", "has no suites and no split"},
		{"two focuses", strings.Replace(testSuites, "focus: [first, second]", "focus: [first]\n    parts: {p: {focus: x}}", 1), valid, "part p cannot have a focus"},
		{"unknown suite", testSuites, testCluster + "suites: [al]\n", `unknown suite "al"`},
		{"unknown part", testSuites, testCluster + "suites: [all/c]\n", `no part "c"`},
		{"unknown split", testSuites, testCluster + "split: thirds\n", `unknown split "thirds"`},
		{"suites and split", testSuites, valid + "split: halves\n", "either suites or a split"},
		{"nothing to run", testSuites, testCluster, "either suites or a split"},
		{"suite twice", testSuites, testCluster + "suites: [all, all]\n", "runs all twice"},
		{"part without a split", testSuites, testCluster + "suites: [all/a]\n", "all/a is a part of a suite"},
		{"too long", testSuites + "# \n", testCluster + "suites: [all, all/a, netseg]\n", "more than the 245"},
		{"no timeout", strings.Replace(testSuites, "tools: [ginkgo, e2e.test]\n    timeout: 20", "", 1), valid, "upstream: needs a timeout"},
		{"include that is not opt-in", strings.Replace(testSuites, "include: [Feature:NetworkSegmentation]", "include: [Slow]", 1), valid, "not an opt-in label"},
		{"split without jobs", testSuites + "  none: []\n", valid, "split none has no jobs"},
		{"split job without a name", strings.Replace(testSuites, "- name: b", "- name: a", 1), valid, "every job needs its own name"},
		{"commands that select specs", strings.Replace(testSuites, "commands: [make upstream]", "commands: [make upstream]\n    labels: Serial", 1), valid, "a suite with commands"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := load(t, tc.suites, map[string]string{"lane": tc.profile})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got error %v, want one with %q", err, tc.want)
			}
		})
	}
}

func TestMatrix(t *testing.T) {
	want := []matrixEntry{
		{Lane: "split", Job: "a", Ref: "split/a"},
		{Lane: "split", Job: "b", Ref: "split/b"},
		{Lane: "whole", Ref: "whole"},
	}
	if got := mustLoad(t).matrix(e2eJob)["include"]; !reflect.DeepEqual(got, want) {
		t.Errorf("got matrix %+v, want %+v", got, want)
	}
	want = []matrixEntry{{Lane: "later", Ref: "later"}}
	if got := mustLoad(t).matrix("upgrade")["include"]; !reflect.DeepEqual(got, want) {
		t.Errorf("got upgrade matrix %+v, want %+v", got, want)
	}
}

func TestFindAndEnv(t *testing.T) {
	c := mustLoad(t)
	l, j, err := c.find("split")
	if err != nil {
		t.Fatalf("finding a split lane: %v", err)
	}
	if want := []string{"all", "upstream"}; !reflect.DeepEqual(j.Suites, want) {
		t.Errorf("the whole lane runs %v, want %v", j.Suites, want)
	}
	l, j, err = c.find("split/b")
	if err != nil {
		t.Fatalf("finding a job: %v", err)
	}
	env := c.env(l, j)
	for name, want := range map[string]string{
		"JOB_NAME": "split-b", "E2E_RUN_TIMEOUT_MINUTES": "140",
		"OVN_GATEWAY_MODE": "local", "PLATFORM_IPV4_SUPPORT": "false", "PLATFORM_IPV6_SUPPORT": "true",
		"KIND_NUM_WORKER": "3", "ENABLE_EVPN": "false", "ADVERTISED_UDN_ISOLATION_MODE": "",
		"MULTI_POD_SUBNET": "true", "OVN_IMAGE": "ovn-daemonset-fedora:pr", "OVN_TEST_EX_GW_NETWORK": "xgw",
	} {
		if env[name] != want {
			t.Errorf("%s is %q, want %q", name, env[name], want)
		}
	}
	// The values of a lane must replace those of another one in the same shell.
	l.cluster["second-bridge"] = "false"
	env = c.env(l, j)
	for name, want := range map[string]string{"OVN_TEST_EX_GW_NETWORK": "", "OVN_ENABLE_EX_GW_NETWORK_BRIDGE": "false"} {
		if got, ok := env[name]; !ok || got != want {
			t.Errorf("with one bridge, %s is %q (set: %t), want %q", name, got, ok, want)
		}
	}
	for _, ref := range []string{"none", "split/c", "whole/a"} {
		if _, _, err := c.find(ref); err == nil {
			t.Errorf("finding %s succeeded", ref)
		}
	}
}

func TestLabelFilter(t *testing.T) {
	c := mustLoad(t)
	for ref, want := range map[string]string{
		"all":    "!(Disruptive) && !(Feature:NetworkSegmentation && !(Feature:RouteAdvertisements))",
		"netseg": "(Feature:NetworkSegmentation || Feature:Uplink) && !(Disruptive)",
	} {
		s, part, err := c.suite(ref)
		if err != nil {
			t.Fatalf("finding suite %s: %v", ref, err)
		}
		if got := c.labelFilter(s, part); got != want {
			t.Errorf("suite %s has filter %q, want %q", ref, got, want)
		}
	}
	if err := c.printSuite("upstream", &bytes.Buffer{}); err == nil {
		t.Error("a suite with commands printed a selection")
	}
}

func TestFocus(t *testing.T) {
	c := mustLoad(t)
	var out bytes.Buffer
	if err := c.printSuite("named", &out); err != nil || !strings.Contains(out.String(), "SUITE_FOCUS=first|second\n") {
		t.Errorf("got error %v and output %q, want both names in the focus", err, out.String())
	}
	all := []*listing{
		{ref: "named", specs: []string{"the first spec\tx.go:1", "another\tsecond.go:2"}},
		{ref: "all", specs: []string{"the second spec\tx.go:3"}},
	}
	errs := c.unmatchedFocus(all)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), `matches "second"`) {
		t.Errorf("got errors %v, want one for the entry that matches only a file and another suite", errs)
	}
	all = append(all, &listing{ref: "named", specs: []string{"the second spec\tx.go:3"}})
	if errs := c.unmatchedFocus(all); len(errs) != 0 {
		t.Errorf("got errors %v for entries that match on different lanes", errs)
	}
}

func TestNarrow(t *testing.T) {
	c := mustLoad(t)
	for _, tc := range []struct {
		name, suite, focus string
		suites, want       []string
		err                string
	}{
		{"everything", "", "", []string{"all", "upstream"}, []string{"all", "upstream"}, ""},
		{"one suite", "upstream", "", []string{"all", "upstream"}, []string{"upstream"}, ""},
		{"focus drops commands", "", "x", []string{"all", "upstream"}, []string{"all"}, ""},
		{"suite of another lane", "netseg", "", []string{"all"}, nil, "does not run suite netseg"},
		{"focus on commands", "upstream", "x", []string{"all", "upstream"}, nil, "test/e2e suites only"},
		{"ambiguous focus", "", "x", []string{"all", "netseg"}, nil, "WHAT needs SUITE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runner{config: c, job: job{Suites: tc.suites}, focus: tc.focus}
			err := r.narrow(tc.suite)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Errorf("got error %v, want one with %q", err, tc.err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(r.job.Suites, tc.want) {
				t.Errorf("got suites %v and error %v, want %v", r.job.Suites, err, tc.want)
			}
		})
	}
}

func TestShell(t *testing.T) {
	t.Setenv("WHAT", "from outside")
	t.Setenv("MAKEFLAGS", "-- WHAT=from-make")
	var out bytes.Buffer
	r := runner{root: t.TempDir(), out: &out}
	if err := r.shell(context.Background(), `echo "[$WHAT][$MAKEFLAGS][$SUITE]"`, map[string]string{"SUITE": "all/a"}); err != nil {
		t.Fatalf("running a command: %v", err)
	}
	if got, want := out.String(), "[][][all/a]\n"; got != want {
		t.Errorf("the command saw %q, want %q", got, want)
	}
	if err := r.shell(context.Background(), "exit 3", nil); err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Errorf("a failing command returned %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := r.shell(ctx, "sleep 60 | cat", nil); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("a command past its timeout returned %v", err)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("a command past its timeout ran for %v", took)
	}
}

// A stopped process, such as one that reads the terminal from the background,
// handles an interrupt only after it continues.
func TestShellStopsStoppedProcess(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	r := runner{root: t.TempDir(), out: io.Discard}
	start := time.Now()
	if err := r.shell(ctx, "sleep 60 & kill -STOP 0; wait", nil); err == nil {
		t.Error("a stopped command succeeded")
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("a stopped command ran for %v", took)
	}
}

// A process that ignores the interrupt must not go on using the cluster.
func TestShellLeavesNothingRunning(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	dir := t.TempDir()
	r := runner{root: dir, out: os.Stdout}
	if err := r.shell(ctx, `(trap "" INT; exec sleep 60) > /dev/null 2>&1 & echo $! > pid; wait`, nil); err == nil {
		t.Error("a command past its timeout succeeded")
	}
	data, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatalf("reading the process ID: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("parsing the process ID: %v", err)
	}
	for deadline := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a process that ignores the interrupt still runs")
		}
	}
}

// The kind setup runs sudo, which asks for a password on the terminal.
func TestSetupCommandReadsTerminal(t *testing.T) {
	if os.Getenv("LANE_TEST_TERMINAL") != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		r := runner{root: t.TempDir(), out: os.Stdout}
		if err := r.foreground(ctx, `read -r line < /dev/tty && echo "read [$line]"`, nil); err != nil {
			t.Errorf("reading the terminal: %v", err)
		}
		return
	}
	script, err := exec.LookPath("script")
	if err != nil {
		t.Skip("needs the script command for a terminal")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// script runs this test again with a terminal of its own.
	cmd := exec.CommandContext(ctx, script, "-qec", os.Args[0]+" -test.run=TestSetupCommandReadsTerminal", os.DevNull)
	cmd.Env = append(os.Environ(), "LANE_TEST_TERMINAL=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("opening the input of script: %v", err)
	}
	defer stdin.Close()
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting script: %v", err)
	}
	if _, err := io.WriteString(stdin, "password\n"); err != nil {
		t.Fatalf("typing on the terminal: %v", err)
	}
	if err := cmd.Wait(); err != nil || !strings.Contains(out.String(), "read [password]") {
		t.Errorf("got error %v and output %q, want the typed line", err, out.String())
	}
}

func TestSelectedSpecsAndDifference(t *testing.T) {
	specs, err := selectedSpecs([]byte(`[{"SpecReports":[
		{"LeafNodeType":"It","State":"passed","ContainerHierarchyTexts":["A","b"],"LeafNodeText":"c","LeafNodeLocation":{"FileName":"/x/a.go","LineNumber":7}},
		{"LeafNodeType":"It","State":"skipped","LeafNodeText":"not selected"},
		{"LeafNodeType":"BeforeSuite","State":"passed"}]}]`))
	if want := []string{"A b c\ta.go:7"}; err != nil || !reflect.DeepEqual(specs, want) {
		t.Errorf("got specs %v and error %v, want %v", specs, err, want)
	}
	if _, err := selectedSpecs([]byte("not json")); err == nil {
		t.Error("a broken report was read")
	}
	missing, extra := difference([]string{"x", "x", "y"}, []string{"x", "z", "y", "y"})
	if want := []string{"x"}; !reflect.DeepEqual(missing, want) {
		t.Errorf("missing is %v, want %v", missing, want)
	}
	if want := []string{"y", "z"}; !reflect.DeepEqual(extra, want) {
		t.Errorf("extra is %v, want %v", extra, want)
	}
}

func TestCheckTools(t *testing.T) {
	c := mustLoad(t)
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	install := func(tools ...string) {
		for _, tool := range tools {
			if err := os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatalf("writing %s: %v", tool, err)
			}
		}
	}
	install("kubectl")
	e2e := runner{config: c, job: job{Suites: []string{"all"}}}
	if err := e2e.checkTools(); err == nil || !strings.Contains(err.Error(), "missing helm, kind: install them with 'make -C test install-tools'") {
		t.Errorf("without helm and kind, got error %v", err)
	}
	install("helm", "kind")
	if err := e2e.checkTools(); err != nil {
		t.Errorf("with the tools of a test/e2e suite, got error %v", err)
	}
	upstream := runner{config: c, job: job{Suites: []string{"all", "upstream"}}}
	if err := upstream.checkTools(); err == nil || !strings.Contains(err.Error(), "missing e2e.test, ginkgo") {
		t.Errorf("without the tools of an upstream suite, got error %v", err)
	}
}

func TestClusterReuse(t *testing.T) {
	for createdFor, want := range map[string]string{
		"": "", "lane": "", "other": "created for lane other", provisioning + "lane": "did not finish",
	} {
		err := reusable(createdFor, "lane")
		if (err == nil) != (want == "") || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("a cluster marked %q: got error %v, want %q", createdFor, err, want)
		}
	}
	registry := map[string]string{"OVN_IMAGE_FAMILY": "fedora", "KIND_LOCAL_REGISTRY": "true"}
	plain := map[string]string{"OVN_IMAGE_FAMILY": "ubuntu"}
	for _, tc := range []struct {
		image string
		env   map[string]string
		want  string
	}{
		{"local", plain, "localhost/ovn-daemonset-ubuntu:dev"},
		{"local", registry, "localhost:5000/ovn-daemonset-fedora:latest"},
		{"ovn:pr", registry, "localhost:5000/ovn:pr"},
		{"quay.io/ovn:pr", registry, "quay.io/ovn:pr"},
		{"ovn:pr", plain, "ovn:pr"},
	} {
		if got := deployedImage(tc.image, tc.env); got != tc.want {
			t.Errorf("image %s deploys as %s, want %s", tc.image, got, tc.want)
		}
	}
}

// installCommands puts shell scripts before the real commands in PATH.
func installCommands(t *testing.T, scripts map[string]string) {
	t.Helper()
	bin := t.TempDir()
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestEnsureCluster(t *testing.T) {
	state := t.TempDir()
	t.Setenv("STATE", state)
	t.Setenv("KUBECONFIG", filepath.Join(state, "mine"))
	t.Setenv("OCI_BIN", "docker")
	installCommands(t, map[string]string{
		"helm": "", "kubectl": "",
		"kind": `[ "$1" != get ] || [ ! -e "$STATE/node" ] || echo ovn`,
		// There is no image of a pull request, only the node of the cluster.
		"docker": `[ "$1" = inspect ] && cat "$STATE/node"`,
		"make":   `echo first > "$STATE/node"; echo "$KUBECONFIG" > "$STATE/kubeconfig"`,
	})
	c := mustLoad(t)
	root := t.TempDir()
	ensure := func(lane string) (string, map[string]string, error) {
		l, j, err := c.find(lane)
		if err != nil {
			t.Fatalf("finding lane %s: %v", lane, err)
		}
		j.Suites = []string{"all"}
		var out bytes.Buffer
		r := runner{config: c, root: root, lane: l, job: j, out: &out}
		err = r.ensureCluster(context.Background())
		return out.String(), r.extraEnv, err
	}

	_, env, err := ensure("split")
	if err != nil {
		t.Fatalf("creating the cluster: %v", err)
	}
	kubeconfig := filepath.Join(root, "test", "_artifacts", "kind-ovn.kubeconfig")
	used, err := os.ReadFile(filepath.Join(state, "kubeconfig"))
	if err != nil {
		t.Fatalf("reading the kubeconfig the setup used: %v", err)
	}
	if got := strings.TrimSpace(string(used)); got != kubeconfig || env["KUBECONFIG"] != kubeconfig {
		t.Errorf("the setup used kubeconfig %s and the suites %s, want %s", got, env["KUBECONFIG"], kubeconfig)
	}
	if out, _, err := ensure("split"); err != nil || strings.Contains(out, "did not create") {
		t.Errorf("reusing the cluster: got error %v and output %q", err, out)
	}
	if _, _, err := ensure("whole"); err == nil || !strings.Contains(err.Error(), "created for lane split") {
		t.Errorf("using the cluster of another lane: got error %v", err)
	}

	// Someone deletes the cluster and creates another one with the same name.
	if err := os.WriteFile(filepath.Join(state, "node"), []byte("second\n"), 0o644); err != nil {
		t.Fatalf("replacing the cluster: %v", err)
	}
	for _, lane := range []string{"split", "whole"} {
		if out, _, err := ensure(lane); err != nil || !strings.Contains(out, "did not create") {
			t.Errorf("using a replaced cluster for %s: got error %v and output %q", lane, err, out)
		}
	}
}

func TestListPassesFocus(t *testing.T) {
	root := t.TempDir()
	scripts := filepath.Join(root, "test", "scripts")
	if err := os.MkdirAll(scripts, 0o755); err != nil {
		t.Fatalf("creating the scripts directory: %v", err)
	}
	script := "#!/bin/sh\n" + `echo "[{\"SpecReports\":[{\"LeafNodeType\":\"It\",\"State\":\"passed\",\"LeafNodeText\":\"$*\"}]}]" > "$E2E_REPORT_DIR/report.json"` + "\n"
	if err := os.WriteFile(filepath.Join(scripts, "e2e-cp.sh"), []byte(script), 0o755); err != nil {
		t.Fatalf("writing the script: %v", err)
	}
	l := &lister{root: root, dir: t.TempDir()}
	specs, err := l.list(context.Background(), map[string]string{}, "all", "two words")
	if err != nil || len(specs) != 1 || !strings.HasPrefix(specs[0], "two words\t") {
		t.Errorf("got specs %q and error %v, want the focus as the argument of the script", specs, err)
	}
}

func TestReportDirectories(t *testing.T) {
	c, err := load(t, `
suites:
  one:
    timeout: 1
    parts:
      a: {focus-file: a.go}
      b: {skip-file: a.go}
  two: {timeout: 1, commands: ["true"]}
splits:
  both:
  - name: all
    suites: [one/a, one/b, two]
`, map[string]string{"lane": testCluster + "split: both\n"})
	if err != nil {
		t.Fatalf("loading the configuration: %v", err)
	}
	l, j, err := c.find("lane/all")
	if err != nil {
		t.Fatalf("finding the job: %v", err)
	}
	root := t.TempDir()
	for _, ref := range j.Suites {
		var out bytes.Buffer
		r := runner{config: c, root: root, lane: l, job: j, out: &out}
		show := suite{Commands: []string{`echo "${E2E_REPORT_DIR#*/junit/}"`}, Timeout: 1}
		if err := r.runSuite(context.Background(), ref, show); err != nil {
			t.Fatalf("running %s: %v", ref, err)
		}
		if got := strings.TrimSpace(out.String()); got != ref {
			t.Errorf("%s got the report directory %q, want its own", ref, got)
		}
	}
}

func TestCallersImage(t *testing.T) {
	c := mustLoad(t)
	l, j, err := c.find("whole")
	if err != nil {
		t.Fatalf("finding a lane: %v", err)
	}
	for _, image := range []string{"", "mine:dev"} {
		t.Setenv("OVN_IMAGE", image)
		var out bytes.Buffer
		r := runner{config: c, root: t.TempDir(), lane: l, job: j, out: &out}
		r.useCallersCluster()
		if err := r.runSuite(context.Background(), "upstream", suite{Commands: []string{`echo "image=$OVN_IMAGE"`}, Timeout: 1}); err != nil {
			t.Fatalf("running a suite: %v", err)
		}
		if want := "image=" + image + "\n"; out.String() != want {
			t.Errorf("the suite printed %q, want %q", out.String(), want)
		}
	}
}

func TestReference(t *testing.T) {
	var out bytes.Buffer
	mustLoad(t).printReference(&out)
	for _, want := range []string{
		"### CI job e2e\n\n2 lanes in 3 jobs.",
		"| `split` | local | ipv6 | `workers=3`, `second-bridge` | a: `all/a`<br>b: `all/b`, `upstream` |",
		"| `whole` | local | ipv6 | `workers=3`, `second-bridge` | `netseg`, `upstream` |",
		"| `netseg` | `Feature:NetworkSegmentation \\|\\| Feature:Uplink` | `Feature:NetworkSegmentation` | 3 | 50 |",
		"| `named` | 2 names |",
		"| `upstream` | `make upstream` |  |  | 20 |",
		"- `Feature:NetworkSegmentation`, unless the spec also has `Feature:RouteAdvertisements`",
		"| `multi-pod-subnet` | `true`, `false` | `true` | `MULTI_POD_SUBNET` |",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the reference lacks %q", want)
		}
	}
}
