# Upgrades

This document describes how OVN-Kubernetes is expected to be upgraded in a
running cluster and what a code change must guarantee to be upgrade-safe.
OVN-Kubernetes is usually managed and upgraded by another operator, installed
by the platform or by the end user, or by platform-specific runbooks
with helm charts. That means that OVN-Kubernetes depends and implies
some of the platform's upgrade guarantees, which this document states
explicitly. Any tool that upgrades OVN-Kubernetes is expected to follow this
model, including the upstream operator proposed in
[OKEP-7136](https://github.com/ovn-kubernetes/ovn-kubernetes/pull/7137). Two past transitions, the move to interconnect
mode and the Layer2 transit router topology, are used as examples of
features that heavily depend on the upgrade model and the rules for upgrade-safe changes.

## The upgrade model

An upgrade moves a cluster from one OVN-Kubernetes release to the next one
while workload pods keep running. What is being replaced is the code running
in the OVN-Kubernetes pods and the manifests that deploy them; how those
manifests are delivered, whether through the Helm chart, a platform operator,
or hand-written YAML, is not part of the model. Workload traffic must keep
working for the whole duration of the upgrade, however long it takes: no step
may rely on the upgrade finishing quickly or on several components being
replaced at the same instant. The order in
which the components are replaced is fixed, see below, and the rest of this
document assumes it.

### Supported paths

* Upgrades are supported from release N to release N+1 only. Skipping a
  release is not supported: a cluster on N that needs N+2 goes through N+1
  and completes that upgrade first. Compatibility guarantees in this document
  are therefore stated for a one-release window.
* Downgrades are not supported. Once any component of release N+1 has run in a
  cluster, the cluster is considered to be on N+1, even if other components
  still run N. The new code may have converted persistent state, such as OVN
  database objects or annotations on Nodes, Pods and
  NetworkAttachmentDefinitions, into a form that release N code does not
  understand. This document calls such a conversion a state migration, and
  N+1 is not required to keep the converted state usable by N.
* Rollbacks are not supported for the same reason. An upgrade that fails
  midway is recovered by fixing the failure and completing the upgrade, not by
  returning the already upgraded components to N.
* Patch releases within the same minor version are not expected to contain
  state migrations, so skipping them is allowed.

### Components

* `ovnkube-control-plane` Deployment: the cluster-manager. It allocates
  cluster-wide identifiers (node subnets, node IDs, transit switch and router
  IPs, tunnel keys, network IDs), publishes them as annotations on Nodes and
  NetworkAttachmentDefinitions, and aggregates per-zone status onto CRDs. It
  never talks to an OVN database.
* `ovnkube-node` DaemonSet: one pod per node running the zone controller
  (`ovnkube-controller`, programming the node-local NB database), the node
  controller (gateway, OpenFlow, CNI server), `northd`, `ovn-controller`, and the
  local NB/SB databases. Each node is its own zone and owns its OVN state.
  In DPU deployments this role is split between a pod on the DPU and a pod on
  the DPU host. Both count as `ovnkube-node` in this document. The order
  between the two is TBD and not defined here.
* `ovnkube-identity`: the admission webhook restricting which annotations a
  node may write on its own Node object, and the approver for per-node
  certificate requests. It runs as a DaemonSet on control-plane nodes.

### Roll-out order: ovnkube-identity, ovnkube-node, then ovnkube-control-plane

The order is about OVN-Kubernetes components, not about node roles: every
node, control-plane nodes included, runs `ovnkube-node`. It applies to
upgrades only. On a fresh installation all components are deployed at once,
and nothing works until all of them are running.

The supported order is fixed: `ovnkube-identity` has to be fully upgraded first, 
then the `ovnkube-node` DaemonSet on every node, then `ovnkube-control-plane`. The
first `ovnkube-node` pod of the new release starts only once
`ovnkube-identity` has finished upgrading to the new release, and a new cluster-manager starts only once
every node runs the new release. Nodes are upgraded
according to the DaemonSet's `maxUnavailable` and upgraded and non-upgraded nodes 
can coexist for hours or days. Why identity is first, and how existing tooling
satisfies that step without enforcing it explicitly, is explained in
[ovnkube-identity goes first](#ovnkube-identity-goes-first).

Three reasons for fixing the order rather than supporting both:

* **One sequence is easier to get right and to test.** With an arbitrary
  order every change has to work for new nodes with an old cluster-manager and
  for old nodes with a new cluster-manager, and the test matrix has to cover
  both. With a fixed order there is one skew to reason about and one lane to
  run. The upstream upgrade job (`ovn-upgrade-e2e`) tests exactly that lane,
  see [Testing the upgrade order](#testing-the-upgrade-order).
* **It is the order that has been exercised in practice.** OpenShift's
  cluster-network-operator
  [upgrades `ovnkube-node` before the cluster-manager](https://github.com/openshift/cluster-network-operator/blob/17e59db90ad3d6fece3063077f8440904f06e53e/pkg/network/ovn_kubernetes.go#L1790-L1848):
  it holds the `ovnkube-control-plane` Deployment back until the
  `ovnkube-node` DaemonSet has finished rolling out. New `ovnkube-node` pods
  running against an old cluster-manager is therefore the combination that
  production upgrades have been hitting for years. This is about the two
  components, not about the order in which worker and control-plane machines
  are upgraded.
* **It lets the cluster-manager assume new nodes.** The cluster-manager is
  the component that publishes cluster-wide state: annotations and labels on
  Nodes and NetworkAttachmentDefinitions, CRD status, identifiers. When it
  starts on the new release every consumer of that state already runs the new
  release, so it can publish a new key, a new value shape or a new allocation
  scheme immediately, without a compatibility mode for old nodes and without
  waiting for a later release to switch. Only the opposite direction needs
  care: a new node must keep working with an old cluster-manager for the
  duration of the node roll, see the fallback rule below.

[OKEP-6943](https://github.com/ovn-kubernetes/ovn-kubernetes/pull/6950), which
raises the number of networks a cluster may hold, is the worked example of the
third point. Today the tunnel key of a network's transit switch is derived
arithmetically from its network ID by every `ovnkube-controller`; the OKEP moves
the key into a NAD annotation written by the cluster-manager together with the
ID, so that keys can come from an allocator instead of the ID. If the
cluster-manager could be upgraded first, an old controller would keep deriving
keys for networks the new cluster-manager had already given allocated keys, and
the two would disagree; avoiding that needed either two releases, an
operator restriction on creating networks during the upgrade, or a runtime
gate. With nodes first, every controller reads the annotation before the new
cluster-manager writes its first allocated key, and a new controller facing an
old cluster-manager simply derives the key as before because the NAD carries
an ID and no keys. The whole change fits in one release with a one-line
fallback.

The combinations that must work inside the one-release window are therefore:

* new `ovnkube-node` with old `ovnkube-control-plane`, for as long as the node
  roll takes,
* upgraded and non-upgraded nodes coexisting, with traffic between them
  working, for hours or days,
* new `ovnkube-identity` with everything else old.

In these combinations everything that worked on release N keeps working and
workload traffic is not interrupted. Functionality that is new in N+1 is not
required to work until the whole cluster is upgraded.

Planned removals are the exception. Deprecating a feature, removing an alpha
API, or moving users from one API to another may need user action or a
traffic interruption during the upgrade. Such exceptions are decided feature
by feature and are stated in the design of that change and in its release
notes.

Old `ovnkube-node` with new `ovnkube-control-plane` is not a supported
combination. A change may rely on it never occurring, and platforms that
upgrade the control plane before the nodes are outside this model.

### Testing the upgrade order

The `ovn-upgrade-e2e` job in `.github/workflows/test.yml` stops an upgrade
in the middle, with new nodes, one old node and an old cluster-manager, and
runs e2e against that mixed cluster. It runs on
every PR, once per gateway mode, against a kind cluster installed with the
Helm chart.

1. A kind cluster is installed from the PR's base branch with the base-branch
   image, with UserDefinedNetwork, ClusterNetworkConnect, UplinkState, multicast and MetalLB
   enabled so the e2e suites below have something to exercise.
2. **Stage `nodes-first`** (`test/scripts/staged-upgrade-ovn.sh nodes-first`):
   the `ovnkube-control-plane` Deployment is paused with `kubectl rollout
   pause`, then `helm upgrade` is run with the PR image. Helm rewrites every
   pod template; `ovnkube-identity` and the `ovnkube-node` DaemonSet roll, the
   paused Deployment keeps its old pods. One worker is held back on the old
   image: before the upgrade the old image is loaded into that node under the
   new image's tag, so the kubelet, with `imagePullPolicy: IfNotPresent`,
   starts the old code there while the DaemonSet reports a complete rollout.
   The script asserts that the held-back node runs a different image ID than
   the others. The cluster now has new nodes, one old node and an old
   cluster-manager, which are the two skews listed above.
3. e2e runs against that cluster: `shard-conformance`, a Network Segmentation
   subset (east/west across nodes, CUDN isolation, overlapping L2 CIDRs,
   services, node annotations, the UDN/CUDN CRD controllers) and a
   control-plane subset chosen for cluster-manager interaction (egress IP
   assignment and re-assignment, egress firewall, node-port and host-network
   services, session affinity, rolling updates, network policy hairpin and
   ICMP bypass).
4. **Stage `control-plane-last`** (`staged-upgrade-ovn.sh
   control-plane-last`): the real PR image is loaded into the held-back node
   and its DaemonSet pods are deleted so they restart on it; the script
   asserts a single image ID across all nodes. Then the Deployment is resumed
   and the new cluster-manager starts, with every node already new.
5. The same e2e suites run again against the fully upgraded cluster.

The `ovs-node` DaemonSet runs Open vSwitch as a container for development
clusters only. Running OVS as a container is not recommended, and managing the
OVS service is outside the scope of OVN-Kubernetes. Which OVS versions a
release of OVN-Kubernetes is compatible with is TBD and not covered by this
document. In the job, `ovs-node` is
pinned to `updateStrategy: OnDelete`: the chart has one image tag for every
component, and letting OVS restart under a running `ovnkube-node` tears down
the bridge state the old pod depends on. Stage `all`
performs a single `helm upgrade` with no hold-back, for local use. The job
does not test the unsupported direction, old nodes with a new cluster-manager,
and a PR may rely on that combination never occurring.

### ovnkube-identity goes first

The one component with a real ordering constraint is `ovnkube-identity`. It
serves the validating webhooks that check what the OVN-Kubernetes components
write. For example, the node webhook (`pkg/ovnwebhook/nodeadmission.go`)
rejects a request from an `ovnkube-node` unless it only touches its own Node
object, only changes annotations, and every changed key is on a hard-coded
allowlist.

The allowlists and validation rules of the webhooks are part of the release:
whenever a release adds an annotation that ovnkube-node writes, or a new
value shape for one, the new ovnkube-node depends on the new webhooks to
accept it.

The skews therefore are not symmetric:

* New `ovnkube-identity`, old `ovnkube-node`: harmless, as long as the new
  webhooks still accept everything the old release writes, see the removal
  rule below. The webhook allows keys nobody writes yet.
* Old `ovnkube-identity`, new `ovnkube-node`: the node's first write of a new
  annotation is denied, its startup sync fails, and it retries indefinitely
  without ever becoming healthy. The same applies to a new pod annotation
  written by ovnkube-node, and to a change in the certificate identity the
  approver checks.

The cluster-manager depends on `ovnkube-identity` in the same way. For
example, it writes the protected `k8s.ovn.org/pod-networks` annotation for
Layer2 networks. The pod webhook accepts that write because the
cluster-manager is listed with `--extra-allowed-user`, and the per-key rule
still validates the value. So a release in which the cluster-manager starts
writing a protected key, or a new value shape for one, needs the new
`ovnkube-identity` first, exactly like ovnkube-node does.

So `ovnkube-identity` must be running the new release before the first
`ovnkube-node` of that release starts, which is why it is the first step of
the order above. This is cheap to satisfy: the DaemonSet rolls with
`maxSurge: 100%` and `maxUnavailable: 0`, so a new pod is Ready on each
control-plane node before the old one is removed and the webhook never goes
unreachable. The upstream job and the OpenShift network operator do not enforce
this step explicitly. They apply the `ovnkube-identity` and `ovnkube-node`
upgrade in one pass and rely on identity finishing its rollout in seconds
while `ovnkube-node` rolls `maxUnavailable` nodes at a time. This can lead to
`ovnkube-node` failures if it starts before `ovnkube-identity` has finished
upgrading.

Removing a key from the allowlist has the opposite constraint. Identity may be
the first component upgraded, so for the whole roll-out the new webhook
validates writes from old `ovnkube-node` and old `ovnkube-control-plane` pods
that still set the key. Dropping it in the same release that stops writing it
would deny those writes and break the not-yet-upgraded pods. A key therefore
stays on the allowlist, with its per-key rule unchanged, for one release after
the last writer is removed, and is deleted in the release after that.

Making a per-key rule stricter follows the same constraint. If release N+1
moves a write from `ovnkube-node` to the cluster-manager, for example the pod
annotation of some topology, a webhook that rejects the node's write from
N+1 on would break pods on every node still running N, and the old
cluster-manager, which is upgraded last, would not write it either. The N+1
webhook therefore keeps accepting the old writer, and the stricter rule
arrives one release later.

### Two moments during an upgrade

There are two distinct points at which OVN-Kubernetes code
changes behaviour, and a change has to pick the right one:

1. **The ovnkube pod restarts with the new image.** Workload pods are
   still running and have established connections. Anything the new code does
   here must be transparent to those connections: adding objects, cleaning up
   stale ones, changing how new flows are created. Existing workload connections
   cannot be disrupted.
2. **The node has no workload pods.** On platforms that reboot nodes this
   happens after the drain; on others it may never happen automatically. This
   is the only moment at which traffic-affecting changes to existing
   topology, such as moving SNAT or re-attaching a gateway router, may be
   applied. Some changes may not be possible at all without this step and if
   so, the change must clearly document this requirement.

Relying on the node reboot is the exception, not an alternative to writing a
transparent migration. A change that needs it must be covered by an OKEP whose upgrade
section explains why a transparent migration is not possible and how nodes
that have not been drained behave on the new release until they are. A node
that is never drained never reaches this moment, so the old state has to keep
working for as long as the release that carries the migration supports it, and
completing the migration becomes a documented prerequisite of the release that
removes the old code. The
[Layer2 transit router topology](#example-layer2-transit-router-topology) is
the example.

## Rules for upgrade-safe changes

**Adjacent releases interoperate in the supported order.** Release N+1 of
`ovnkube-node` works with release N of the cluster-manager, release N+1 nodes
work alongside release N nodes, and release N+1 of `ovnkube-identity` works
with release N of everything. A release N+1 cluster-manager may assume release
N+1 nodes. Nothing older than N needs to be understood, and nothing needs to
remain readable by N once N+1 has run.
A change that cannot be made compatible in one step is split across two
releases: the first introduces the new behaviour while still understanding and
producing the old state, the next removes the old code path.

**New node or pod annotations are gated by the identity webhook.** Adding a key
that ovnkube-node or cluster-manager writes, means adding it to the webhook
allowlist in the same release, and ensuring the right upgrade order.
Removing a key, or making its rule stricter, is a two-release change: stop
writing it in one release, drop it from the allowlist or tighten the rule in
the next, so an upgraded webhook keeps accepting writes from components still
on the previous release.

**Fall back when the cluster-manager is older.** If ovnkube-node starts
needing data the new cluster-manager publishes, it must keep working with the
old logic for at least one release, because the cluster-manager is upgraded
after the nodes and the node roll can take days. The converse is not required:
the cluster-manager may publish state only new nodes understand from its first
start, since no old node is running by then. Nodes that join the cluster while
the upgrade is in progress are covered by the same rule: they get the
`ovnkube-node` DaemonSet's current pod template, so once the node roll has
started they run the new release, with no state left from release N, against
the old cluster-manager. Upgrade tooling must not start the new cluster-manager
while any node, including one added midway, still runs the old `ovnkube-node`.

The network ID migration illustrates this rule. Workers upgraded first and
looked for the ID only on the NAD. They could not start pods until the
cluster-manager migrated the ID. Commit `d5e8d2e8d` added a fallback to the
Node annotation. All supported upgrade sources now store network IDs on NADs,
so controllers no longer use that fallback. At startup, the cluster-manager
removes the legacy `k8s.ovn.org/network-ids` annotation from Nodes.

**Startup is a full, idempotent sync.** Every ovnkube-controller reconciles its
database against the desired state on start. Stale objects are recognised by
their `external_ids` and removed; one-shot migrations run inside this sync and
tolerate being interrupted and re-run. Examples: replacing the switch-based
drop ACL with a port-group ACL (`fd6110113`), moving `requested-chassis` from
chassis hostname to chassis ID (`3b1413382`), and reserving low tunnel keys
optimistically so pods that already hold them are skipped rather than broken
(`6f6575a2e`).

**Established connections survive a pod restart.** Restarting ovnkube-node,
`northd`, or `ovn-controller` must not re-SNAT, re-route, or re-key existing
flows. Changes that would do so are deferred to the no-workload moment.

**Transitional state is cleaned up.** Ports, routes, addresses, or
annotations added only to interoperate with older nodes are removed once every
node reports the new version, and that cleanup is part of the startup sync so
it runs even if the triggering event was missed.

**Upgrades should be tested.** Changes with any of the properties above need
coverage in `ovn-upgrade-e2e`, which upgrades a cluster from the base branch
to the PR image nodes first and runs e2e both with the control plane and one
node still on the base branch and after everything is upgraded (see
[Testing the upgrade order](#testing-the-upgrade-order)), plus unit tests
for the mixed-release decision logic. If the behaviour under test is not
covered by the suites the job runs, add the spec to the job's focus list.

## Example: the move to interconnect mode

Before interconnect, one `ovnkube-master` Deployment programmed a shared,
RAFT-replicated NB database and `ovnkube-node` only consumed the SB database.
The upgrade order was: `ovnkube-identity`, then the `ovnkube-node` DaemonSet,
then `ovnkube-db`, then `ovnkube-master`. Nodes went first because they were
passive consumers that had to tolerate an old master, and the master went last
so that one-shot database migrations ran once with every node already new.

Interconnect removed the shared database and moved its work into every node,
leaving the cluster-manager with allocation and status duties only. That
inverted the dependency: nodes no longer depend on a central database, but on
identifiers the cluster-manager hands out. It also removed the natural
serialisation point for migrations. Every node now migrates its own state on
restart, so the rules above about idempotent startup sync and evidence-based
detection replaced "run the migration once in the master". The version window
between nodes and the cluster-manager became the primary compatibility
concern, and the one the upstream upgrade job now holds the cluster in while
e2e runs (see [Testing the upgrade order](#testing-the-upgrade-order)).

The move itself was not transparent to traffic. East-west tunnels had to be
reconfigured when a node switched to interconnect, which interrupted traffic
briefly; the maximum disruption tolerated was 300ms. It did not require a node
restart.

## Example: Layer2 transit router topology

The primary Layer2 UDN topology was changed to attach each node's gateway
router to a per-node transit router instead of directly to the distributed
Layer2 switch ([OKEP-5094](../okeps/okep-5094-layer2-transit-router.md)). The
change moves management-port SNAT and changes which ports carry east-west
traffic, so it cannot be applied under running workloads. It exercises every
rule above.
The extra tricky part here is that when the node switches to the new topology,
all remote nodes must know that and upgrade their remote ports from switch
to the router. Each node was using `k8s.ovn.org/layer2-topology-version`
annotation for that.

* **Evidence-based detection.** The cluster-manager stays in legacy
  allocation mode if any node has legacy per-node Layer2 tunnel ID
  annotations without a topology version annotation; a fresh or fully
  migrated cluster uses the new topology immediately.
* **Right moment.** ovnkube-node reads its own
  `k8s.ovn.org/layer2-topology-version` annotation. Without it, it checks the
  local NB database for pod ports on primary Layer2 switches and only switches
  topology when there are none, which on rebooting platforms is right after
  the drain.
* **Older dependency fallback.** Before switching, the node also verifies the
  cluster-manager has started assigning tunnel keys on NADs. A new node under
  an old cluster-manager keeps the legacy topology and keeps working.
* **Versioned state.** The node sets the annotation to `2.0` after switching;
  the webhook forbids changing it to anything else.
* **Mixed-node interoperation.** An upgraded node keeps old nodes' `remote`
  gateway-router ports on its switch and adds temporary ports carrying the
  gateway router's MAC and a join-subnet address. The join subnet is the one
  network both topologies understand, so traffic that crosses the
  interconnect between an old and a new node, which is the egress IP and
  service ingress case, is steered onto it with host routes that always win
  longest-prefix match. Pod-to-pod traffic is unaffected because pod ports
  keep their tunnel keys. Other nodes watch for the annotation and replace
  the peer's switch remote port with a transit router remote port.
* **Cleanup and retention.** Once every node carries the annotation, the
  temporary ports and the old gateway-router switch ports, routes, and NATs
  are removed from the startup sync. The old topology code stays for at
  least one release so clusters can pass through the mixed state.
* **Undrained nodes.** Without a drain a node can stay on the legacy topology
  indefinitely. Upgrading to a release without the legacy code is then
  unsupported, but not blocked, so completing the migration first is a
  documented prerequisite, see
  [Primary Layer2 upgrade prerequisite](../features/user-defined-networks/user-defined-networks.md#primary-layer2-upgrade-prerequisite).
## Checklist for authors and reviewers

* Does the change alter state carrying traffic for running pods? That covers
  OVN objects and host-side state: OpenFlow on the external bridge, routes,
  nftables rules. If so, is it deferred to the no-workload moment or
  transparent to existing flows?
* Does an N+1 node still interoperate with N peers? Check everything one node
  consumes from another: remote ports, tunnel keys, transit switch and router
  configuration, and the node annotations that peers read. This skew lasts for
  the whole node roll.
* Does ovnkube-node need something new from the cluster-manager? Is there a
  fallback for nodes that run against the old cluster-manager during the node
  roll?
* Does the cluster-manager publish something only new nodes understand? That
  is allowed, but check that no node needs it before the cluster-manager is
  upgraded, and that the change does not depend on old nodes ever seeing it.
* Does ovnkube-node or the cluster-manager write a new node or pod annotation,
  or a new value shape for a protected one? Is it on the identity webhook
  allowlist? Does it stop writing one, or does the write move to another
  component? Is the key kept on the allowlist, with its rule unchanged, for
  one more release?
* Is legacy state detected from artifacts the old version left behind?
* Is the startup sync idempotent, including after a partial previous run?
* Is transitional state cleaned up, and does the cleanup run on restart?
* Is there `ovn-upgrade-e2e` coverage and a unit test for the mixed-version
  path?

## References

* [Architecture](architecture.md) for the interconnect component layout.
* [OKEP-5094: Primary UDN Layer2 topology improvements](../okeps/okep-5094-layer2-transit-router.md),
  sections "Rolling upgrade and traffic disruption" and "Upgrade Details".
* [OKEP-6943: Increase the MaxNetworks limit](https://github.com/ovn-kubernetes/ovn-kubernetes/pull/6950),
  the worked example of a cluster-manager change that relies on the node-first
  order.
* `test/scripts/staged-upgrade-ovn.sh` and the `ovn-upgrade-e2e` job in
  `.github/workflows/test.yml`, which implement the staged upgrade described
  in [Testing the upgrade order](#testing-the-upgrade-order).
