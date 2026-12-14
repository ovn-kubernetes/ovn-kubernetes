# CI Tests

For CI, OVN-Kubernetes runs the
[Kubernetes E2E tests](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-testing/e2e-tests.md)
and some [locally defined](https://github.com/ovn-kubernetes/ovn-kubernetes/tree/master/test/e2e) tests. 
[GitHub Actions](https://help.github.com/en/actions)
are used to run a subset of the Kubernetes E2E tests on each pull request. The
local workflow that controls the test run is located in
[ovn-kubernetes/.github/workflows/test.yml](https://github.com/ovn-kubernetes/ovn-kubernetes/blob/master/.github/workflows/test.yml).

For pull requests that only change documentation (`docs/**`, Markdown files,
`mkdocs.yml`, or `.github/ISSUE_TEMPLATE/**`), a lightweight file check runs and
skips the build, lint, and test jobs. This lets the required `Build-PR` check report
as skipped instead of remaining pending because the entire workflow was skipped.
Scheduled, manual, and merge-group runs still run the full suite.

The following tasks are performed:

- Build OVN-Kubernetes
- Run a matrix of End-To-End Tests using KinD
- Ensure that documentation builds successfully

The full matrix of e2e tests, one lane per profile in
[test/profiles](https://github.com/ovn-kubernetes/ovn-kubernetes/tree/master/test/profiles),
are also run periodically (twice daily) using an OVN-Kubernetes build based on the currently merged code base.

## CI fails: what do I do?

Some tests are known to be flaky, see [`kind/ci-flake` issues.](https://github.com/ovn-kubernetes/ovn-kubernetes/issues?q=is%3Aissue%20state%3Aopen%20label%3Akind%2Fci-flake)
At the end of your failed test run, you will see something like:

```
Summarizing 1 Failure:
  [FAIL] e2e egress firewall policy validation with external containers [It] Should validate the egress firewall policy functionality for allowed IP
  /home/runner/work/ovn-kubernetes/ovn-kubernetes/test/e2e/egress_firewall.go:130
```
then search for "e2e egress firewall policy validation" in the open issues. 

If you find an issue that matches your failure, update the issue with your job link. 
If the issue doesn't exist, it either means the failure is introduced in your PR or it is a new flake. 
Try to run the same test locally multiple times, and if doesn't fail, report a new flake.
Reporting a new flake is fairly straightforward, but you can use already open issues as an example.
It may also be useful sometimes to search through the closed issues to see if the flake was reported
previously and (not really) fixed, then reopening it with the new job failure.

Only after following these steps ^, you can comment `/retest-failed` on your PR to trigger a retest of the failed tests.
A rocket emoji reaction on your comment should appear when the retest is triggered.

Before running this command, please reference existing or newly opened issues to justify the retest request.

### Download E2E JUnit reports

From the pull request's **Checks** tab, open the GitHub Actions workflow run.
Under **Summary → Artifacts**, download the `junit-*` artifact for the job
and run attempt you're investigating. Reports are collected from the E2E
matrix, OVN upgrade, and IPv4-to-dual-stack conversion jobs.

Inside the archive, reports are grouped by suite. For example,
`network-segmentation/` and `cluster-network-connect/` contain reports from
separate runs of the same Make target. Upgrade reports are grouped first by
stage, such as `nodes-first/network-segmentation/` and
`control-plane-last/network-segmentation/`.

The upload step collects any JUnit XML written before a test failure. If no
XML was written (for example, setup failed or the job only ran traffic flow
tests), there is no artifact. If you expected a report, check the job's
**Upload E2E JUnit reports** step for upload errors.

## What CI runs

| Job | What it does |
|---|---|
| `e2e matrix` | Builds the list of jobs from `test/profiles` |
| `e2e lanes` | Checks the lanes without a cluster |
| `e2e (<lane>)`, `e2e (<lane>/<job>)` | Creates the cluster of a lane and runs its suites |
| `Upgrade OVN … (<lane>/<job>)` | Creates a cluster from the base branch, upgrades it to the pull request in two stages, and runs the suites after each |
| `e2e-dual-conversion` | Converts an IPv4 cluster to dual-stack and runs the suites |
| `e2e spec coverage and flakes` | Fails when no lane ran a spec, and lists the specs that passed only on retry |

The [Testing Reference](../developer-guide/testing-reference.md) lists the lanes and
their suites. The [Testing Guide](../developer-guide/testing.md) describes how to change
them, and what to do
[when no lane runs a spec](../developer-guide/testing.md#when-no-lane-runs-a-spec). The
[Local Testing Guide](../developer-guide/local_testing_guide.md) describes how to run a
lane on your machine.

The suites run two kinds of specs:

- **Upstream Kubernetes specs**, with the `shard-%` targets of `test/Makefile`.
  `shard-network` runs those that match `[sig-network]`, and `shard-conformance` also
  those that match `[Conformance]`. `test/scripts/e2e-kind.sh` has the list of those we
  skip.
- **The specs in `test/e2e`**, with the `control-plane` target.

Every lane uploads its JUnit XML as a `junit-*` artifact. The `e2e` jobs also upload the
Ginkgo JSON reports of their `test/e2e` suites as `e2e-reports-*` artifacts, which the
coverage job reads. The upgrade and conversion jobs do not, and the upstream suites write
no JSON reports, so the coverage job does not count the specs they run.

# CRD Integration Tests

Tests from
[`test/crd-integration/`](https://github.com/ovn-kubernetes/ovn-kubernetes/tree/master/test/crd-integration)
verify **CRD admission behaviour** against a real kube-apiserver via
[envtest](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/envtest), with
no KinD cluster required.  Because they are lightweight, they run as a step in
the `Test-PR` unit-test job rather than in a dedicated lane.  See the
[Local Testing Guide](../developer-guide/local_testing_guide.md#crd-integration-tests)
for prerequisites, how to run them, and how to add new tests.

## What belongs here

These tests are the intended home for **CRD admission behaviour** that can
be verified without live pod networking:

- **Defaulting** — fields with `+kubebuilder:default` markers are filled in
  correctly when absent from a user's YAML
- **Validation** — `+kubebuilder:validation` constraints reject invalid objects
- **CEL rules** — `+kubebuilder:validation:XValidation` expressions behave as
  specified

Do **not** add these to `test/e2e/`.  The E2E suite requires a full KinD
cluster; CRD admission tests do not.  Adding them to the E2E suite makes them
slower, harder to run locally, and harder to iterate on.
`test/crd-integration/testscenario/` is the home for schema-only scenarios.

# Conformance Tests

We have a conformance test suite that can be invoked using the `make conformance` command.
Currently we run the `TestNetworkPolicyV2Conformance` tests there. The actual tests are
defined in https://github.com/kubernetes-sigs/network-policy-api/tree/master/conformance
and then invoked from this repo. Any changes to the tests first have to be submitted
upstream to `network-policy-api` repo and then brought downstream into the ovn-kubernetes repo
through version bump.

# Documentation Build Check

To catch any potential documentation build breakages which would prevent any docs changes
from being deployed to our GitHub Pages [site](https://github.com/ovn-kubernetes/ovn-kubernetes). The build check will produce the
html docs and will be available in the job artifacts for review. There is a link printed
in the job run logs inside the step "Upload Artifact". Download and unzip that locally 
to view the resulting docs after they are built to see what would be deployed to github
pages.
