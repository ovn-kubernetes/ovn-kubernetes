# E2E lanes

A lane is a KinD cluster with certain settings and the test suites that run on it.
Each file here is a profile, which defines one lane of our CI. The suites are defined
in [`test/suites.yaml`](../suites.yaml).

- **Add or change a lane:** see the
  [Testing Guide](../../docs/developer-guide/testing.md#add-or-change-a-lane).
- **Run a lane on your machine:** see the
  [Local Testing Guide](../../docs/developer-guide/local_testing_guide.md#run-a-ci-lane).
- **See all lanes, suites and settings:** see the
  [Testing Reference](../../docs/developer-guide/testing-reference.md).

Check a change with `make -C test check-lanes`, which needs no cluster, and update the
reference with `make -C test update-reference`.
