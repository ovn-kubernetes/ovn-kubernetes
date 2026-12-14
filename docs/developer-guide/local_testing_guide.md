# Running CI Locally

This section describes how to run CI tests on a local machine. This may be
useful for expanding the CI test coverage or testing a private fix before
creating a pull request. To add or change tests, see the [Testing Guide](testing.md).

## Prerequisites

- A Linux host (amd64 or arm64) with about 20 GB of free disk space. A cluster with two
  workers and a build of the test suite together need about 10 GB of memory.
- Docker, or Podman with `skopeo`. With Podman, export
  `KIND_EXPERIMENTAL_PROVIDER=podman` before creating the cluster; see
  [Launching OVN-Kubernetes on KIND](../installation/launching-ovn-kubernetes-on-kind.md).
- Go, in the version of `go-controller/go.mod`.
- `jq`, and `jinjanate` from the `jinjanator` Python package
  (`pipx install "jinjanator[yaml]"`).
- `kind`, `kubectl` and `helm`. The upstream suites also need `e2e.test` and `ginkgo`.

Install the last group in the versions CI uses with this command. It needs `sudo` and
replaces the ones in `/usr/local/bin`, so run it once, and again when CI moves to other
versions:

```shell
make -C test install-tools
```

## Run a CI lane

A lane is a cluster with certain settings and the suites that run on it, as in CI:

```shell
make -C test list-lanes
make -C test list-specs LANE=<lane>   # list the specs it selects, without a cluster
make -C test print-env LANE=<lane>    # print the settings of its cluster
make -C test run-lane LANE=<lane>     # create the cluster and run the suites
```

A CI job named `e2e (bgp-local-dualstack-dns/rest)` is
`LANE=bgp-local-dualstack-dns/rest`. Without the last part, `LANE` is the whole lane,
which can take longer than the timeout of a suite when CI splits it. Run one of its jobs,
or set `TEST_TIMEOUT=<minutes>`. To run less, add:

- `SUITE=<suite>`, one suite of the lane;
- `WHAT="<text>"`, a regular expression for the names of `test/e2e` specs. It needs
  `SUITE` when the lane has more than one such suite. It does not work with a suite, or a
  part of one, that has a `focus` in `test/suites.yaml`, such as `dualstack-conversion`.

For example:

```shell
make -C test run-lane LANE=bgp-managed-local-dualstack SUITE=no-overlay WHAT="managed mode"
```

`list-specs` does not execute specs, so it includes those that skip themselves at run
time. It does not list the upstream suites.

`run-lane` creates the KinD cluster `ovn`, and records which lane it is for:

- **The same lane,** or another of its jobs, reuses the cluster.
- **A different lane** stops, since the cluster settings differ. Delete the cluster
  with `kind delete cluster --name ovn` first.
- **A setup that did not finish** also stops until the cluster is deleted.
- **A cluster created some other way** is used with a warning, because its settings may
  not match.

The cluster uses the image `ovn-daemonset-fedora:pr`, or the Ubuntu one, if it is loaded,
and one built from your source tree otherwise. A reused cluster keeps the image it was
created with. Its kubeconfig is `test/_artifacts/kind-ovn.kubeconfig`, and your own
`KUBECONFIG` is not touched.

Four kinds of lanes differ:

- The **upgrade** and **dual-stack conversion** lanes need the steps of their CI job.
  Follow those, and run the suites on the cluster of `KUBECONFIG` with
  `make -C test test-lane LANE=<lane>`.
- The lanes with **`advertise-default-network`** need NAT on the host for pods to reach
  the internet. CI adds the `iptables` rules in the step "Set up environment" of the job
  `e2e`, and `run-lane` does not. Add them yourself, with the interface of your default
  route instead of `eth0`, if a spec needs it.
- The **performance** lanes have no suites. `print-env` prints their cluster settings.
- The **traffic flow** lane uses the workspace `/mnt/runner`, which has to be writable.
  Before a repeat run, delete the cluster and
  `/mnt/runner/kubernetes-traffic-flow-tests`.

## Run specs on your own cluster

For a cluster with other settings than a lane, export its variables, create it and run a
suite. The [reference](testing-reference.md#cluster-settings) lists the variables. Keep
them exported for the tests, which read them too:

```shell
export OVN_GATEWAY_MODE=shared
export PLATFORM_IPV4_SUPPORT=true
export PLATFORM_IPV6_SUPPORT=false
export OVN_ENABLE_PERSISTENT_IPS=true
export OVN_MULTICAST_ENABLE=true
make -C test install-kind
make -C test control-plane WHAT="should be able to send multicast UDP traffic between nodes"
```

To start from the settings of a lane instead:

```shell
set -a; source <(make -s -C test print-env LANE=<lane>); set +a
unset OVN_IMAGE
```

`print-env` sets `OVN_IMAGE` to the image that CI builds. Without it, `install-kind` builds
one from your source tree, and the tests expect that one. To use another image, set
`OVN_IMAGE` to its name, for the setup and the tests.

- **`SUITE`** picks a suite from `test/suites.yaml`. Without it, `control-plane` runs all
  the specs that are not opt-in. A spec of an opt-in suite, such as KubeVirt or External
  Gateway, needs `SUITE`, also with `WHAT`.
- **`TEST_TIMEOUT=<minutes>`** and **`GINKGO_PROCS=<n>`** override the timeout and the
  number of Ginkgo workers of the suite.
- **The `disruptive` suite** stops nodes, and can leave a node broken. Run it last, and
  only on a cluster you can delete.

The setup writes the kubeconfig to `~/ovn.conf`, and the tests use it, unless
`KUBECONFIG` is set. The setup replaces the file that `KUBECONFIG` names.
`contrib/kind-helm.sh` creates the cluster, and has more options.

## Run upstream Kubernetes specs

These targets use the cluster of `KUBECONFIG`, or of `~/ovn.conf`. They skip the specs that
do not fit the IP families in `PLATFORM_IPV4_SUPPORT` and `PLATFORM_IPV6_SUPPORT`. Both are
`false` by default, which skips the dual-stack specs, so export them as for the setup. On
the cluster of `run-lane`, take both from the lane:

```shell
set -a; source <(make -s -C test print-env LANE=<lane>); set +a
export KUBECONFIG=$PWD/test/_artifacts/kind-ovn.kubeconfig
```

Then run the specs:

```shell
make -C test shard-conformance
make -C test shard-network
make -C test shard-test WHAT="should enforce egress policy allowing traffic to a server in a different namespace"
```

The specs are in
[kubernetes/test/e2e](https://github.com/kubernetes/kubernetes/tree/master/test/e2e).
`test/scripts/e2e-kind.sh` has the list of those we skip. `make -C test conformance` runs
the network policy API suite, with the timeout `CONFORMANCE_TEST_TIMEOUT=<minutes>`.

## CRD Integration Tests

CRD integration tests live in `test/crd-integration/` and run against a real
kube-apiserver + etcd started by [envtest](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/envtest).
They verify CRD admission behaviour — defaulting, validation, and CEL rules —
without requiring a full KinD cluster.

Schema-only scenarios that do not need live pod networking live in
`test/crd-integration/testscenario/`.

### Prerequisites

No cluster is needed.  `setup-envtest` downloads the required kube-apiserver
and etcd binaries automatically on the first run.

Go 1.26+ must be on `$PATH` (same requirement as the rest of the project).

### Running the CRD integration tests

```bash
cd $REPO/test
make test-crd
```

To pin a specific Kubernetes API version for the embedded API server:

```bash
make test-crd ENVTEST_K8S_VERSION=1.37.0
```

### Running a single CRD integration test

`go test -run` matches against the Go test function name (`TestCRDIntegration`),
not the Ginkgo `It` description.  Use Ginkgo's `--focus` flag after `--` to
filter by description:

```bash
cd $REPO/test/crd-integration
KUBEBUILDER_ASSETS="$(go tool setup-envtest \
    use 1.37.0 --bin-dir /tmp/envtest-bin -p path)" \
  go test -v ./... -- --focus "fills in the egress-assignable default"
```

### Adding new CRD integration tests

All CRDs share a single Ginkgo suite. `suite_test.go` is the one bootstrap: its
`BeforeSuite` points `envtest.Environment.CRDDirectoryPaths` at
`helm/ovn-kubernetes/crds/` so every committed CRD manifest is loaded
automatically, and it registers the CRD schemes the suite exercises.

1. Register its types in the scheme in `suite_test.go`, e.g.
   `utilruntime.Must(egressipv1.AddToScheme(scheme))`.
2. Add a `test/crd-integration/<feature>_test.go` with a top-level Ginkgo
   `Describe` for that CRD.
