# AGENTS.md — OVN-Kubernetes

Project context for AI coding agents. See [agents.md](https://agents.md/) for the open standard.

## Project Overview

OVN-Kubernetes is a network plugin written according to CNI Spec that provides
networking for Kubernetes clusters with Open Virtual Network (OVN) and
Open vSwitch (OVS) at its core.

| Feature | Description |
|---------|-------------|
| Pod Networking | Pod-to-pod connectivity via OVN logical switches and routers |
| IPAM | IP address management for pods and networks |
| Services | Kubernetes Services implemented as OVN load balancers |
| Endpoint Slices | Scalable endpoint tracking for services |
| NetworkPolicy | Kubernetes NetworkPolicy enforcement via OVN ACLs |
| AdminNetworkPolicy | Cluster-scoped network policy (ANP/BANP) |
| EgressIP | Source IP control for egress traffic |
| EgressFirewall | Egress traffic filtering rules |
| EgressService | Egress traffic routing through services |
| EgressQoS | QoS marking on egress traffic |
| Multi-Egress Gateway | Egress traffic via multiple gateway nodes |
| User Defined Networks | Multi-network support, network segmentation (UDN) |
| Cluster Network Connect | Connecting isolated User Defined Networks together for controlled inter-UDN connectivity |
| Multi-Homing | Pods attached to multiple networks |
| DPU/SmartNIC Offload | Hardware acceleration via OVS offload |
| Multicast | IGMP snooping and relay via OVN |
| NetworkQoS | DSCP marking and traffic shaping |
| BGP | Route advertisements and peering |
| EVPN | Ethernet VPN integration |
| No-Overlay | Direct pod routing using BGP-learned routes, without encapsulation |
| KubeVirt | VM live migration and persistent IPs support |
| Hybrid Overlay | Mixed Windows/Linux clusters via VXLAN |

## Repository Layout

```text
go-controller/        # Main Go codebase — feature implementations, component code, ovnkube binaries, CRDs, libovsdb models, observability library, hybrid-overlay
test/e2e/             # End-to-end Ginkgo tests covering all features (network policy, egress, UDN, KubeVirt, BGP, etc.)
test/crd-integration/ # CRD integration tests (defaulting, validation, CEL) — run via envtest, no KinD cluster needed
dist/                 # Container images (Dockerfiles) and deployment YAML manifests
helm/                 # Helm charts for deploying ovn-kubernetes
docs/                 # mkdocs source for ovn-kubernetes.io — OKEPs, feature docs, design docs, developer, installation guides
contrib/              # KinD cluster scripts, local deployment helpers (kind.sh), and development tooling
LICENSES/             # License and third-party package licensing information
```

## Build and Test

```bash
cd go-controller/
make build          # Build ovnkube binaries
make lint           # Format and lint Go code (required before PR)
make test           # Run unit tests
```

E2E tests run via CI on KinD clusters. See `test/e2e/` for Ginkgo test suites.
To run E2E locally, first set up a KinD cluster using `contrib/kind.sh`, then run the tests.
See `docs/developer-guide/local_testing_guide.md` for more details.

When adding E2E tests or changing their selection requirements, verify that at
least one CI lane actually executes each new or affected spec. Trace the lane
in `.github/workflows/` through `test/Makefile` and `test/scripts/` to the test:
check suite selection, focus/skip expressions, feature labels, `Serial` and
`PARALLEL` handling, cluster feature flags, and runtime skip prerequisites.
A lane that only runs Kubernetes conformance tests does not cover specs in
`test/e2e/`. If no suitable lane selects the spec with its prerequisites enabled,
update CI wiring as part of the change or explicitly report the coverage gap.
Record the lane and selection evidence in the validation summary. Compilation,
a green unrelated job, or a focused dry-run alone does not prove CI execution.
When CI results are available, check logs or reports for the specific spec and
confirm it ran rather than being skipped. If execution is still pending or
unavailable, state that limitation instead of claiming the test ran in CI.

CRD admission tests (defaulting, validation, CEL rules) belong in `test/crd-integration/`,
not in `test/e2e/`. They run against a real API server via envtest — no cluster needed.
Run with `make test-crd` from `test/`. See
[`go-controller/pkg/crd/AGENTS.md`](go-controller/pkg/crd/AGENTS.md) for when they are
required, and `docs/developer-guide/local_testing_guide.md#crd-integration-tests` for how
to run and add new tests.

Changes under `test/` are exempt from requirements to add unit tests. Do not
request or add unit tests for code in this directory, including test helpers,
image configuration, deployment configuration, and infrastructure providers.
Validate changes with the existing builds and relevant test suites as appropriate,
and preserve coverage of existing scenarios. If a PR also changes product code
outside `test/`, the usual test requirements still apply to those product changes.

### Test organization and reuse

Before adding a test, inspect existing coverage of the behavior. Prefer extending
an existing test or adding a named table case when the setup, lifecycle, and
assertions fit naturally. Balance reuse with clear failures and readable tests.

- Give independent scenarios fresh state and descriptive names. Sequential
  steps are useful for one lifecycle, such as failure followed by recovery.
- Use a separate test when the behavior needs a distinct setup, lifecycle, or
  synchronization strategy. Split tests that accumulate unrelated assertions,
  many mode flags, or conditional setup just to accommodate additional cases.
- Extract small test-only helpers for repeated setup, cache waits, and result
  reads. Keep the scenario's important inputs, failure trigger, and behavioral
  assertions visible. Avoid building a generic test framework for a few cases.
- Preserve distinct failure reasons, ordering constraints, and recovery checks
  when consolidating. If several invalid inputs are present, assert which one
  caused the failure so one cannot mask another. Judge the result by useful
  coverage and clarity, rather than test count or line count alone.

## Key Conventions

See `CONTRIBUTING.md` for full details:
- [Commit message guidelines](CONTRIBUTING.md#commit-message-guidelines)
- [Pull request checklist](CONTRIBUTING.md#pull-request-checklist)
- [Sign your commits (DCO)](CONTRIBUTING.md#sign-your-commits)
- [AI guidelines](CONTRIBUTING.md#ai-guidelines)

### Production invariants and test setup

Do not add nil checks, fallback paths, optional callbacks, or other production
hooks for states excluded by the supported initialization flow, call chain,
or API contract. Establish whether a condition is reachable in production
before adding defensive handling. Keep checks for genuinely optional inputs,
external data, and reachable lifecycle or error conditions.

Do not weaken production invariants or silently skip required work just to let
unit tests use partially initialized objects or avoid the normal test harness.
Use existing fixtures, fakes, and harnesses to construct valid objects, and keep
test-only helpers in test files. New production injection points or abstractions
must have a design justification beyond making a particular test easier to write.

### Code comment style

Write comments as short, plain-language explanations for a maintainer who
has not followed the PR discussion.

- Explain the intent, invariant, or dependency that is difficult to infer
  from the code. For interacting events or state transitions, describe what
  changed, what must be preserved or removed, and why ordering matters.
- Use a small concrete scenario when it makes a corner case clearer, such
  as two networks sharing a VRF or a node recovering after an uplink change.
  Connect the scenario to the consequence the code prevents.
- Put the overall contract and lifecycle at the function boundary; put a
  branch-specific explanation next to the surprising decision. Explain
  serialized fields and formats when their meaning is not obvious.
- Be selective. Prefer improving an existing comment over adding another.
  Do not narrate obvious operations, paraphrase variable names, repeat the
  same explanation at several levels, or comment every branch.
- Check explanations against the current implementation. Describe its real
  guarantees and limitations, not intended behavior or PR history. Keep
  comments current when the behavior changes.

Example:

```go
// Blue also advertises through red's VRF. Removing red's network must
// remove red's prefixes while keeping the router and imports used by blue.
```

This is more useful than `// Remove stale configuration` above a delete loop.

## Upgrades

Clusters are upgraded one release at a time while workloads keep running, in a
fixed order: `ovnkube-identity`, then `ovnkube-node` on every node, then
`ovnkube-control-plane`. See `docs/design/upgrades.md` for the model and rules.

When a change touches state that outlives a pod restart or is shared between
components, go through the
[checklist for authors and reviewers](docs/design/upgrades.md#checklist-for-authors-and-reviewers).
This includes OVN database objects, host-side OpenFlow, routes and nftables
rules, annotations on Nodes, Pods and NetworkAttachmentDefinitions, and the
identity webhook rules.

## OKEPs (Enhancement Proposals)

New features require an OKEP in `docs/okeps/`. See `docs/okeps/okep-4368-template.md` for the
template. OKEPs must have an associated GitHub issue, cover all template sections and update
`mkdocs.yml`.

## Architecture Notes

The OVN-Kubernetes plugin watches the Kubernetes API. It acts on the generated Kubernetes
cluster events by creating and configuring the corresponding OVN logical constructs in the
OVN database for those events. OVN (which is an abstraction on top of Open vSwitch) converts
these logical constructs into logical flows in its database and programs the OpenFlow flows
on the node, which enables networking on a Kubernetes cluster.

See [Architecture](docs/design/architecture.md) for component details (ovnkube-control-plane,
ovnkube-node, ovs-node pods and their containers).

### Gateway Modes

OVN-Kubernetes supports two gateway modes that affect how traffic enters and
leaves the cluster:
- **Local gateway (lgw)** — Traffic leaving the pod to go outside the cluster leaves the OVN stack
  and enters the host networking stack via the management port (mp-X) and then based on routes on
  the host, it either leaves via breth0/primary node NIC or via other interfaces on the host. This
  mode uses nftables to implement a lot of the service traffic and since traffic leaves the OVN/OVS
  datapath, it is not hardware offloadable.
- **Shared gateway (sgw)** — Traffic leaving the pod to go outside the cluster stays within the
  OVN/OVS datapath. It goes from the pod through the OVN logical switch, to the Gateway Router
  (GR), and out via the OVS bridge (breth0) directly. This mode is hardware offloadable to DPUs/SmartNICs.

To determine which mode a cluster is using, check the `k8s.ovn.org/l3-gateway-config`
annotation on any node — the `mode` field will be `"local"` or `"shared"`.
Shared gateway is the default.

## Docs

### Website validation

The website has no unit test suite. Do not request unit, regression, or E2E
tests, or introduce a test framework, for documentation or website infrastructure
changes. This includes documentation content, `mkdocs.yml` navigation/configuration,
website assets/templates, documentation dependencies, and website build/deployment
scripts or workflows, including fixes to website behavior. Validate with the existing
documentation build and manual preview/link checks as appropriate. If a PR also
changes product code, the usual test requirements still apply to those code changes.

### API Reference
```bash
make -C docs/ generate-api-reference  # Generating API reference docs
```
Should be created when new CRD is introduced, or updated upon CRD changes.


