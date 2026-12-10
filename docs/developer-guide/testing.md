# Testing Guide

This page is for developers who add or change end-to-end (E2E) tests. It has a
recipe for each change:

- [Add a spec](#add-a-spec)
- [Fix a spec that no lane runs](#when-no-lane-runs-a-spec)
- [Add or change a lane](#add-or-change-a-lane)
- [Add a suite, or split a lane](#add-a-suite-or-split-a-lane)
- [Add a cluster setting](#add-a-cluster-setting)
- [Add a CI job](#add-a-ci-job)

To run tests on your machine, see the [Local Testing Guide](local_testing_guide.md).
To understand a CI failure, see the [CI Testing Guide](../ci/ci.md).

## How the pieces fit

| Word | Meaning | Where |
|---|---|---|
| **Spec** | One test | `test/e2e` |
| **Suite** | A group of specs that run together, chosen by label | `test/suites.yaml` |
| **Lane** | A KinD cluster with certain settings, and the suites that run on it | `test/profiles/<lane>.yaml` |
| **Job** | What runs in CI: a lane, or a part of one | `.github/workflows` |

`test/lane` is a small Go tool that reads the suites and lanes. CI and the `make`
targets on this page both use it, so a lane behaves the same in both. The
[Testing Reference](testing-reference.md) lists all lanes, suites and settings.

A lane runs a spec when:

1. one of its suites selects the spec by label;
2. the lane enables the features of the spec, such as `Feature:EVPN`, if
   `test/scripts/e2e-cp.sh` checks them;
3. the cluster has what the spec requires, such as `Requires:LocalGateway`;
4. the spec does not skip itself at run time.

## Add a spec

1. **Write it** in `test/e2e`, in the file of its feature. If it only checks what the
   API server accepts (defaults, validation or CEL rules), write a
   [CRD integration test](local_testing_guide.md#crd-integration-tests) instead,
   which needs no cluster.
2. **Label its feature.** The container of a feature has a label from
   `test/e2e/feature`, such as `feature.EgressIP`. Add a label there for a new
   feature. The label alone does not keep the specs off clusters without the feature:
   `test/scripts/e2e-cp.sh` checks only some of them. If the feature needs a setting,
   declare that in the next step.
3. **Declare what it requires,** if it does not work on every cluster, with a label
   from `test/e2e/requires`. It goes on a spec, a container or a table entry:

    ```go
    ginkgo.It("keeps the source IP", requires.LocalGateway, func() {
    ```

    Use `ginkgo.Skip()` only for what is known at run time. When it covers a whole
    container, put it in a `BeforeEach` before the framework of the container, so
    that no namespace is created for a skipped spec. A check that needs the client of
    the framework, such as one that counts the nodes, has to come after it.

4. **Add `ginkgo.Serial`** if it changes something that other specs use. Add the
   label `Disruptive` if it can leave a node broken. Those run only in the
   `disruptive` suite, which is the last one of a lane.
5. **Check which lanes run it.** This needs no cluster:

    ```shell
    make -C test find-lanes WHAT="keeps the source IP"
    ```

    If there is none, see the next section.

6. **Run it** on a local cluster, as the
   [Local Testing Guide](local_testing_guide.md) describes.

Some rules keep specs working everywhere they run:

- **Do not read a setting from the environment.** Other providers than KinD cannot
  answer that. See [Add a cluster setting](#add-a-cluster-setting).
- **Do not select specs by name** in a script or a workflow. A renamed spec would
  drop out silently.
- **Do not add a label to a spec that OpenShift runs.** Its test extension puts all
  labels into the name of a test, and runs only the names in its
  [list](https://github.com/openshift/ovn-kubernetes/blob/master/openshift/test/tests.go).

## When no lane runs a spec

CI fails in the job `e2e spec coverage and flakes` when no lane ran a spec, not
even once. Only the `e2e` jobs count, not the upgrade and conversion jobs. A spec that
skips itself on every lane counts as not run. To fix it:

1. **Find out why.** `make -C test find-lanes WHAT="<name>"` prints the lanes that
   select the spec. If there is one, the spec skips itself: its reason is in the
   report of that lane.
2. **Make a lane run it,** if you can: add the setting it needs to a lane, or the
   suite that selects it.
3. **Otherwise, list it** in `test/uncovered.yaml` with the reason, so a reviewer
   can decide. Start the reason with "Gap" if the spec should run one day.

The job also fails when a lane runs a spec that `test/uncovered.yaml` lists, so
the list stays right. It does not judge specs that did not run when a lane failed
before it reported all its suites. To repeat the check, download the
`e2e-reports-*` artifacts of a run:

```shell
reports=$(mktemp -d)   # a new directory, since the check reads every report in it
gh run download <run> -R ovn-kubernetes/ovn-kubernetes -p 'e2e-reports-*' -D "$reports"
ALL_PASSED=true make -C test check-coverage REPORTS="$reports"
```

Leave out `ALL_PASSED=true` if an `e2e` job of the run failed. With it, a missing report
is an error, as in CI.

## Add or change a lane

1. **Add a file** to `test/profiles`, or edit one. Its name is the name of the lane,
   its CI job `e2e (<name>)`, its artifacts and its reports.

    ```yaml
    # Say here why the lane exists, if it is not obvious.
    cluster:
      gateway-mode: local
      ip-family: dualstack
      multi-network: true
      no-overlay: true
      no-overlay-managed-routing: true
      no-overlay-outbound-snat: true
      route-advertisements: true
    suites: [no-overlay, serial, disruptive]
    ```

    - `cluster` has the settings of the cluster. `gateway-mode` and `ip-family` are
      required. See the [list of settings](testing-reference.md#cluster-settings).
    - `suites` are the suites the lane runs, in order. The lane stops at the first
      one that fails.
    - `split`, instead of `suites`, runs the lane as several jobs, each on a cluster
      of its own. It names a split in `test/suites.yaml`.

2. **Check it.** This needs no cluster, and CI does it too:

    ```shell
    make -C test check-lanes
    make -C test list-specs LANE=<lane>
    ```

    `check-lanes` fails when a name or a value is not valid, when a suite selects no
    spec on a lane, and when the jobs of a split miss a spec or run one twice.

    Neither `check-lanes` nor the job `e2e spec coverage and flakes` notices when a spec
    stops running on one of several lanes. When you change a profile or a suite, compare
    the output of `list-specs` before and after, for each lane it affects.

3. **Update the reference** with `make -C test update-reference`.

No change to a workflow is needed.

## Add a suite, or split a lane

Both are in `test/suites.yaml`, whose comments describe the fields.

- **Add a suite** under `suites`. It selects specs by label. Add it to the lanes that
  run it. Use `focus`, a list of regular expressions for the names of specs, only when
  a label is not possible. Escape characters such as `[`, or the expression may match
  other specs. `check-lanes` fails when one of them matches no spec.
- **Keep specs out of the other suites** by adding their label under `opt-in`. They
  then run only in suites that `include` the label.
- **Split a lane** that takes too long: give its suite `parts`, and list the parts as
  jobs under `splits`. Every lane that uses the split follows.

Then run `make -C test check-lanes update-reference`.

## Add a cluster setting

1. Make the KinD setup in `contrib` read a variable for it.
2. Add a line to `settings` in `test/lane/settings.go`, with the name of the setting
   in profiles and the variable.
3. If specs need to know it, add a `Config` constant in
   `test/e2e/deploymentconfig/api` and answer it for KinD in
   `test/e2e/deploymentconfig/configs/kind`. Specs then ask
   `deploymentconfig.Get().IsConfigurationEnabled()`.
4. If specs work only with the setting, or only without it, add a requirement in
   `test/e2e/requires`.
5. Update the reference with `make -C test update-reference`.

## Add a CI job

A new combination of settings and suites is a lane, and needs no job of its own. Add
a job only when something has to happen between the creation of the cluster and the
tests, as in an upgrade:

1. Add the name of the job to `ciJobs` in `test/lane/config.go`.
2. Add a profile with `ci-job: <name>`, as for any lane.
3. Add the job to the workflow. Use the job `ovn-upgrade-e2e` in
   `.github/workflows/test.yml` as an example. These commands do what is the same for
   every lane:

    | Command | What it does |
    |---|---|
    | `go -C test/lane run . matrix <name>` | Prints the job matrix |
    | `make -C test print-env LANE=<lane>` | Prints the environment, for `$GITHUB_ENV` |
    | `make -C test install-tools install-kind` | Installs the tools and creates the cluster |
    | `make -C test test-lane LANE=<lane>` | Runs the suites. `STAGE=<name>` keeps the reports of several runs apart |

## Test types

| Type | What it tests | Make target |
|------|--------------|-------------|
| Upstream Kubernetes E2E | Conformance and sig-network | `shard-conformance`, `shard-network` |
| OVN-Kubernetes E2E | The features in `test/e2e` | `control-plane` |
| CRD integration | What the API server accepts | `test-crd` |
| Conformance | The network policy API | `conformance` |
| Traffic flow | Traffic between many kinds of endpoints | `traffic-flow-tests` |
| Tools | `ovnkube-trace` | `tools` |

## Test images

Specs use the images in `test/e2e/deploymentconfig/configs/kind/kind.go`, through
`test/e2e/images`. The variables in its `init` function override them, for example
`AGNHOST_IMAGE`. Ask the maintainers before you add an image: downstream users have to
approve and mirror each one.
