---
description: Store NetworkPolicy address sets as CIDRs instead of one entry per pod IP, to cut OpenFlow flows and ovn-controller memory.
---

# OKEP-7620: CIDR Aggregation of Pod Selector Address Sets

* Issue: [#7620](https://github.com/ovn-kubernetes/ovn-kubernetes/issues/7620)

## Problem Statement

Every NetworkPolicy peer becomes an OVN address set with one entry per pod IP.
On every node, `ovn-controller` turns each entry into OpenFlow flows, once for
every ACL that uses the set. In large clusters this adds up to hundreds of
thousands of flows and hundreds of megabytes of `ovn-controller` memory per
node, even though most of those pod IPs are consecutive and could be written
as a handful of CIDRs.

## Goals

* Write fewer entries into pod selector address sets. This means fewer
  Northbound and Southbound rows, fewer OpenFlow flows and less
  `ovn-controller` memory.
* Match exactly the same packets as today. Every ACL must allow and deny
  the same traffic.
* Change nothing in the NetworkPolicy API, the ACL matches or the OVN schema.
  Only what is stored in the address sets changes.
* Keep it optional: a config flag, off by default, that can be turned on or
  off on a running cluster.

## Non-Goals

* Merging address sets for selectors that mean the same thing but are written
  differently, or sharing sets between AdminNetworkPolicy rules. That is a
  separate improvement (see [Alternatives](#alternatives)).
* Changing how pod IPs are allocated to make aggregation work better.
* Aggregating other address sets, such as those used by EgressIP, EgressQoS,
  NetworkQoS or external gateways. Those sets are updated one IP at a time,
  and aggregation would break that.
* Changing how OVN itself stores or compiles address sets.

## Introduction

### How a policy peer turns into flows

Take a policy that allows ingress from every pod in the cluster:

```yaml
ingress:
- from:
  - namespaceSelector: {}
```

OVN-Kubernetes puts the IP of every selected pod into an OVN `Address_Set`,
say `$a123`, and writes ACLs that refer to it:

```text
ip4.src == $a123 && outport == @policy_pg && tcp.dst == 80
```

`ovn-controller` compiles this into a "conjunctive" match. It needs one
OpenFlow flow per address set entry, one per port in the port group and one
per port match. The address set is almost always the largest part. Each ACL
that uses the set pays for its entries again, so as a rule of thumb:

```text
flows ≈ (entries in the set) × (ACLs that use the set) × (a small constant)
```

In the measurement below, 20,000 entries used by 3 ACLs added about 120,000
flows on the node, roughly two per entry per ACL.

### Why the pod IPs compress well

Each node hands out pod IPs from its own subnet, in order. Pods that start
together on a node get neighbouring IPs, for example `10.128.1.4`,
`10.128.1.5`, `10.128.1.6` and `10.128.1.7`. Today these are four entries.
Written as a CIDR they are one: `10.128.1.4/30`.

OVN already accepts CIDRs in an address set, and turns each CIDR into a single
flow. OVN-Kubernetes simply does not use this for pod selector sets yet.

### What the address set manager does today

The address set manager (`go-controller/pkg/ovn/addresssetmanager`) owns the
address sets for NetworkPolicy peers and for namespace multicast. Policies
with the same peer selector already share one set. Whenever a pod, namespace
or node changes, the manager rebuilds the full list of IPs from its informer
caches and writes the whole list with `SetAddresses`. It never adds or
removes a single IP. This is what makes aggregation safe: every write starts
from scratch, so a CIDR can be split or merged freely on the next update.

### Measurements

We loaded the same address set into real OVN 26.09 and OVS (dummy datapath,
in a container, no Kubernetes) in both forms. The set held 20,000 pod IPs,
200 pods on each of 100 node subnets, and was used by 3 ACLs on a port group
with 4 local ports.

| | Entries in the set | OpenFlow flows added | `ovn-controller` memory added |
|---|---|---|---|
| One entry per pod IP (today) | 20,000 | 120,107 | 171 MB |
| CIDRs (this proposal) | 1,000 | 6,107 | 10 MB |

How much you gain depends on where the selected pods are. For the same 100
nodes and 20,000 pods:

| Placement | Entries today | Entries with CIDRs |
|---|---|---|
| Each namespace's pods packed onto their own nodes | 40,000 | 2,000 |
| Every namespace spread over every node: one set per namespace | 20,000 | 20,000 (no gain) |
| Every namespace spread over every node: one cluster-wide set | 20,000 | 1,000 |
| After 20% of the pods were deleted at random | 16,021 | 7,144 |

## User-Stories/Use-Cases

**Story 1: Namespace-wide peers in a large cluster**

As a cluster admin with thousands of pods, I want policies that allow traffic
from whole namespaces not to cost one OpenFlow flow per pod on every node,
so that `ovn-controller` memory and recompute time stay low as the cluster
grows.

**Story 2: Large batch and AI jobs**

As a platform operator who runs jobs of several thousand pods that are
scheduled together, I want starting a job not to add hundreds of thousands of
flows on every node.

## Proposed Solution

When the flag is on, the address set manager rewrites the list of pod IPs
into the shortest list of IPs and CIDRs that covers exactly the same
addresses, just before writing it to the Northbound database.

The key rule: **a CIDR is used only if every address in it is a selected pod
IP.** No address is ever added or dropped.

An example. Pods at `.4`, `.5`, `.6`, `.7` and `.9` are selected. The pod at
`.8` belongs to another namespace and is not.

| Step | Selected IPs | Stored in the address set |
|---|---|---|
| Start | .4 .5 .6 .7 .9 | `10.128.1.4/30`, `10.128.1.9` |
| Pod at .5 is deleted | .4 .6 .7 .9 | `10.128.1.4`, `10.128.1.6/31`, `10.128.1.9` |

`.8` is never covered, because the pod there is not selected.

### API Details

There is no change to any CRD or Kubernetes API.

There is one new boolean option, **off by default**:

| Where you set it | Name |
|---|---|
| ovnkube command line | `--enable-address-set-cidr-aggregation` |
| Config file, `[ovnkubernetesfeature]` section | `enable-address-set-cidr-aggregation` |
| `ovnkube.sh` environment variable | `OVN_ADDRESS_SET_CIDR_AGGREGATION` |
| Helm (single-node-zone charts) | `global.enableAddressSetCIDRAggregation` |
| `contrib/kind.sh` | `--address-set-cidr-aggregation` |

Only `ovnkube-controller` reads it. The cluster manager and the node side
are not affected.

### Implementation Details

The change is small and has two parts.

**1. A helper that turns IPs into CIDRs.**
`util.AggregateAddressesToCIDRs(addresses []string) []string` in
`go-controller/pkg/util/cidr_aggregate.go`, built on Go's `net/netip`:

1. Parse each entry. Anything that is not a plain IP is passed through
   unchanged.
2. Sort the IPs and remove duplicates.
3. Split them into runs of consecutive addresses.
4. Cover each run from its first address with the largest CIDR that is
   aligned there and fits inside the run. Repeat until the run is used up.
   A CIDR of a single address is written as a plain IP.

IPv4 and IPv6 are handled the same way and are never mixed in one CIDR.
For 50,000 IPs this takes about 1.7 ms and allocates about 7 MB.

**2. One call in the address set manager.**
`reconcileAddressSet` in
`go-controller/pkg/ovn/addresssetmanager/addressset_manager.go` calls the
helper right before `SetAddresses`, only when the flag is on. That is the
only place the manager writes these sets.

What this affects:

* NetworkPolicy peer sets (pod selector and namespace selector) and namespace
  multicast sets, for the default network and for user-defined networks.
* It does not affect the cluster node IPs set, which the manager also owns
  (used by EgressIP, EgressService and route advertisements). That set is
  written by a separate code path.

What stays the same:

* ACL matches, port groups and the OVN schema.
* Local and shared gateway modes behave the same; address sets are used the
  same way in both.

Turning the flag on or off and restarting `ovnkube-controller` rewrites every
managed set in the new form during the initial sync.

### Testing Details

* **Unit tests**
    * `go-controller/pkg/util/cidr_aggregate_test.go`: table tests for a
      single IP, aligned and unaligned runs, duplicates, IPv6, the end of the
      IPv4 range, and dual stack with non-IP entries. A randomized test checks
      that the output always covers exactly the input addresses.
    * `go-controller/pkg/ovn/addresssetmanager/addressset_manager_test.go`:
      with the flag on, a set holds exactly the selected pods as CIDRs, and
      deleting a pod splits the CIDR on the next update.
    * The existing NetworkPolicy and multicast suites run unchanged with the
      flag off. To add: run them with the flag on too, comparing the addresses
      a set covers rather than its literal entries.
* **OVN-only scale check**: the container setup used for the measurements
  above (OVS with the dummy datapath and OVN, no Kubernetes) can be added as
  a script under `contrib/`, so anyone can reproduce the entry, flow and
  memory numbers.
* **E2E tests (kind)**: run the existing NetworkPolicy and multicast suites
  with `--address-set-cidr-aggregation`, as a new lane or a variant of an
  existing one. Add a test that scales a deployment up and down under a
  namespace-wide policy and checks after each step that only selected pods
  get through, including a new pod whose IP falls inside a range that used to
  be a CIDR.
* **Scale tests**: a run at 10,000–50,000 pods with the flag on and off.
  Record address set entries in NB and SB, flow counts
  (`ovs-ofctl dump-flows br-int | wc -l`) on a few nodes, `ovn-controller`
  memory and recompute time, `ovnkube-controller` CPU and memory, and how
  long policies take to apply during pod churn.
* **Cross-feature tests**: multicast, user-defined networks (layer 2 and
  layer 3), multi-network policies and dual stack.
* **Upgrade tests**: `ovn-upgrade-e2e` with the flag on before and after the
  upgrade, plus a downgrade run (see
  [Backwards Compatibility](#backwards-compatibility)).

### Documentation Details

* Describe the option in the configuration docs and on the NetworkPolicy
  feature page, including the note that address sets may show CIDRs instead
  of single pod IPs when it is on.
* Add this OKEP to `mkdocs.yml`.

## Risks, Known Limitations and Mitigations

**Downgrading with the flag on.** An older version does not expect CIDRs in
these sets.

* Mitigation: turn the flag off, let `ovnkube-controller` rewrite the sets,
  then downgrade.
* Older versions should clean up on their own: since v1.3 the manager
  rewrites every set in full when it starts, and v1.2 recreated each set
  empty and re-added its pods. The downgrade test must confirm this before we
  rely on it.

**Tools that look for single pod IPs.** Anything that searches an address set
for an exact pod IP, such as a debugging script that greps the Northbound
database, will not find it once that IP is inside a CIDR.

* No production code in OVN-Kubernetes reads these sets back.
  `EnsureAddressSet` only gives callers the set's name, to use in ACL
  matches. Only unit tests look at the contents.
* Mitigation: the flag is off by default. Document the behaviour so users can
  check their own tooling before turning it on.
* Code must never add or remove a single IP on a set that holds CIDRs:
  removing `10.128.1.5` from a set that holds `10.128.1.4/30` does nothing,
  and the address would stay allowed. The manager owns its sets and always
  rewrites them in full. A comment at the call site states this rule.

**Multicast sets change too.** Namespace multicast sets belong to the same
manager, so they are aggregated as well. Multicast ACLs use the set the same
way NetworkPolicy does, so the behaviour is identical, but the multicast tests
must also run with the flag on.

**The gain depends on where pods land.** A set whose pods are mixed with other
pods on every node does not shrink. As pods come and go, free IPs scatter and
runs get shorter: 20,000 freshly packed IPs become 1,000 entries, but after
20% random deletes 16,021 IPs still need 7,144. In the worst case, with no
neighbouring IPs at all, the set is written exactly as today. It never gets
bigger.

**Updates that send only the changes.** If address set updates later move to
sending only what changed, the difference must be taken between the
aggregated lists. Then one pod can change several entries. For example,
deleting `.5` from `10.128.1.4/30` removes one entry and adds two
(`10.128.1.4` and `10.128.1.6/31`). Only the run of consecutive IPs around
the pod can change, so the update stays small: usually a few entries, and at
most about 64 for IPv4 or 256 for IPv6.

**The cost of aggregating.** About 1.7 ms and 7 MB of allocations for 50,000
IPs, paid each time a large set changes. This is small next to the database
write that follows, but the scale test should confirm `ovnkube-controller`
CPU use with the flag on.

**No new security exposure.** The output never covers an address that is not
in the input, and the randomized unit test checks this. Reused IPs behave as
they do today: a deleted pod's IP leaves the set on the next update, with the
same delay as now.

## OVN-Kubernetes Version Skew

Planned for the release after v1.4, as an option that is off by default.
The exact release is to be confirmed against the repository milestones.

Rollout plan:

1. **Alpha (first release):** off by default. Unit tests, plus a kind lane
   that runs the NetworkPolicy and multicast tests with the flag on.
2. **Beta:** scale results from a 10,000–50,000 pod run posted on the tracking
   issue, upgrade and downgrade tests in CI, and no correctness bugs for one
   release. Consider turning it on by default in kind.
3. **GA:** on by default after a release in which beta users ran with it on
   and the downgrade path is covered. The flag stays so it can be turned off
   for debugging.

## Backwards Compatibility

* No API change. The datapath matches the same packets.
* Upgrades: the flag only changes what `ovnkube-controller` writes into
  Northbound address sets it already owns. Going through the
  [upgrade checklist](../design/upgrades.md#checklist-for-authors-and-reviewers):
    * **Traffic for running pods:** the set's entries change, but the
      addresses it covers do not, so traffic is not affected.
      `ovn-controller` swaps the flows for the changed entries.
    * **New nodes next to old nodes:** each zone's address sets live in its
      own Northbound database and are not read by other nodes, so a mixed
      node roll does not matter.
    * **Cluster manager:** nothing new is needed from it or published by it,
      and no annotations are added.
    * **Startup sync:** every update recomputes the list from scratch, so it
      is idempotent.
* Downgrades: turn the flag off first. See
  [Risks](#risks-known-limitations-and-mitigations).
* E2E tests: existing tests do not change. New coverage runs the existing
  suites with the flag on.

## Alternatives

**Port groups for peers.** A port group only contains the ports of the local
zone, but NetworkPolicy peers include pods on every other node. Port groups
therefore cannot replace peer address sets in interconnect mode. They do fit
sets that only ever hold local pods, such as the EgressQoS and NetworkQoS
source sets. That is a separate, smaller change.

**Sharing more address sets.** NetworkPolicies with the same peer selector
already share one set. Selectors that mean the same thing but are written
differently (`matchLabels` versus `matchExpressions`, or an explicit
`kubernetes.io/metadata.name` namespace selector) still get their own copies,
and every AdminNetworkPolicy rule gets its own set. Sharing them removes
duplicate sets, but does not make the largest set smaller, and that is what
drives the flow count. It can be done alongside this proposal.

**Using each node's subnet.** When every pod on a node is selected, the set
could hold the node's subnet instead of its pods. This gives the same result
as aggregation in the best case, but needs special handling when only some
pods on a node are selected, and would briefly cover the wrong addresses
while pods start and stop. Exact aggregation handles this case anyway: a fully
selected `/24` becomes one entry.

**Aggregating in OVN.** `ovn-controller` could merge neighbouring entries
itself while compiling an address set. That would help every user of OVN,
but it needs an OVN change and still stores one entry per IP in the
Northbound and Southbound databases. It can be pursued upstream separately.

## References

* [OVN Northbound schema, Address_Set table](https://www.ovn.org/support/dist-docs/ovn-nb.5.html)
* [Upgrades](../design/upgrades.md)
* A working prototype (flag, helper, unit tests, and dist, helm and kind
  wiring) exists and can be posted as a separate PR.

The text of this proposal was refined for readability with
[Claude Code](https://claude.com/claude-code).
