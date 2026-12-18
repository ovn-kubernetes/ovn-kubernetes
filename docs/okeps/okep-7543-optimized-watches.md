# OKEP-7543: Optimized Node and Pod watches for interconnect

* Issue: [#7543](https://github.com/ovn-kubernetes/ovn-kubernetes/issues/7543)
* [Node and Pod CRD prototype](https://github.com/ovn-kubernetes/ovn-kubernetes/pull/7507)
* [Combined prototype and experiments](https://github.com/ovn-kubernetes/ovn-kubernetes/pull/7578)

## Problem Statement

Kubelets, operators and controllers update Node and Pod status, labels and
annotations throughout the life of a cluster. With one interconnect zone
per node, kube-apiserver sends the full object to every `ovnkube-node`.
Most workers need only a small set of remote fields for forwarding, network
policy and VM migration. The cost of each update grows with the number of
workers, even when the change has no effect on remote zones.

We propose **one `ICNodePeer` per Node and three active, in-memory Pod
relays** in a highly available deployment. Workers keep their local core
watches. Existing controllers, handlers, listers and indexes keep using
one shared informer per kind.

In a [600-listener comparison](#proof-of-concept-results) we launched
3,000 Pods with 20,000 already in the API. The combined design reduced
mean kube-apiserver CPU during creation by **62.8%** and the watch bytes
delivered to simulated workers over the launch job by **83.4%**.
The managers took on more work. Across kube-apiserver, etcd and all three
managers, mean CPU during creation fell **15.6%** and mean resident memory
rose **563 MiB**. In a separate relay failure test, all 197 affected
clients resumed without a new LIST.

## Goals

* Reduce the bytes and events kube-apiserver delivers to remote zones.
* Preserve the existing Node and Pod handler, lister and indexer interfaces
  so controllers can use the optimization without code changes.
* Support the normal node-first upgrade, including workers that start before
  the Node publisher or Pod relays are available.

## Non-Goals

* Eliminate the initial cluster-wide LIST or the need for remote state.
* Change the OVN datapath, network annotation formats or their writers.
* Introduce per-network watches or support multiple nodes per zone in the
  first implementation.

## Introduction

The watch factory already trims fields such as
`status.containerStatuses` before caching a Pod. By then kube-apiserver has
encoded the full object and sent it across the network. Filtering earlier
lets us skip a restart-count update altogether. If a label changes, any
NetworkPolicy selector may depend on it, so remote zones need an update.
Even then they can receive a much smaller object. Creation and deletion
still reach every zone.

The two resources have different lifecycles. A compact Node CR lets us
reuse Kubernetes storage, RBAC and watch recovery for one object per Node.
It also leaves room for typed network fields. Thousands of Pods can arrive
in minutes. Creating, updating and deleting a second API object for every
Pod would add writes to the same control plane we want to relieve. A relay
can derive the Pod view from Kubernetes and discard it on restart.

## User-Stories/Use-Cases

* As a cluster operator, I want to launch thousands of Pods without sending
  each intermediate container status update to every zone.
* As a controller author, I want a selector or chassis-ID lookup to find both
  local and remote objects without choosing a data source in my controller.
* As an operator upgrading the node DaemonSet, I want new workers to reconcile
  existing workloads while the old cluster manager is still running.

## Proposed Solution

**Change the source behind each shared informer.** In optimized mode the
watch factory combines two inputs in a custom `ListWatch` before client-go
updates its cache. Each worker gets one stream of Nodes and one of Pods.

| Worker informer | Core watch selected by kube-apiserver | Second input | Delivered object |
| --- | --- | --- | --- |
| Node | `metadata.name=<this node>` | All `ICNodePeer` objects from kube-apiserver | `*corev1.Node` |
| Pod | `spec.nodeName=<this node>` | All projected Pods from one relay | `*corev1.Pod` |

```mermaid
flowchart TB
    api["kube-apiserver"]
    api -->|Core Nodes| leader["Elected Node publisher"]
    leader -->|Write changed peers| peers["ICNodePeer API"]
    api -->|One Pod watch per relay| relays["Three active Pod relays"]
    subgraph worker["One worker"]
        nodes["Node ListWatch"] --> ni["Shared Node informer"]
        pods["Pod ListWatch"] --> pi["Shared Pod informer"]
        ni --> reads["Existing handlers, listers and indexes"]
        pi --> reads
    end
    peers -->|All peers| nodes
    api -->|Local Node| nodes
    api -->|Local Pods| pods
    relays -->|One direct connection| pods
```

Both secondary sources include local objects too. The full local object takes
precedence. Seeing a pending Pod bind locally lets the worker hand it over
to the local watch without reporting a deletion. The number of watches
per worker is independent of the number of user-defined networks (UDNs).

### Implementation Details

#### Why existing controllers work without changes

The worker watch factory registers constructors with `InformerFor` for the
core Node and Pod types before any consumer requests them. Each constructor
passes the custom `ListWatch` to `cache.NewSharedIndexInformer`. Its LIST
returns a `NodeList` or `PodList`. Its WATCH reconstructs remote Nodes
from peers and receives projected Pods already encoded as core Pods. The
usual informer transform, cache, indexes and handler dispatch follow.

* **Handlers.** `AddPodHandler`, `AddNodeHandler`, filtered handlers and
  `processExisting` still receive core objects. A handler registers once.
  Client-go delivers events to each registration in sequence. Neither
  underlying watch calls controller code directly.
* **Cache reads.** `GetPod`, `GetNode` and selector-based lists read the
  same indexer that drives events. For example, the CNI server can keep
  constructing `corev1listers.NewPodLister(factory.PodInformer().GetIndexer())`.
  There is no lookup in a second cache on a miss.
* **Custom indexes.** `GetNodesByChassisID` still calls `ByIndex` on the
  Node informer. A remote Node carries `k8s.ovn.org/node-chassis-id`, so the
  existing index function indexes it exactly as it does a local Node.

Suppose a Pod on worker B loses the label `role=db`. On worker A, the
source receives a projected `*corev1.Pod` from its relay with the original
namespace, name and UID. The informer updates its indexer. The address
set manager's `podNeedUpdate` detects the label change and
`reconcilePod` queues the affected address sets. When `reconcileAddressSet`
lists Pods matching `role=db` through its usual Pod lister, B's Pod drops
out of the result. The address set loses that IP without any of these
functions needing to know which watch delivered the update.

**The compatibility contract covers the fields consumers use.** Local
objects follow the normal core path, including the existing cache trimming.
Remote objects contain only the fields below. Omitted fields have Go zero
values, and changes confined to them generate no remote update. A controller
that starts reading another remote field must extend the projection and
its tests. Consumers must tolerate relists and coalesced updates.

#### Publishing Node changes

The elected cluster manager watches core Nodes and `ICNodePeer` objects.
After cache sync it reconciles the union of their keys, including peers
left by an interrupted run. Changes on either side enqueue the Node name.
The publisher creates a missing peer, updates only a changed spec or owner,
and deletes a stale peer with UID and resource-version preconditions. This
also repairs a peer that somebody edited or deleted. One peer carries all
networks for the Node. A change to one network rewrites that Node's peer.

#### Serving Pods from three cluster managers

Every cluster-manager replica can serve projected Pods, including those
that have not won leader election. Only the elected manager publishes
Node peers and runs the other leader-only controllers. In a three-replica
deployment, all three relays follow the same Pod collection independently.
Each can serve any zone. No relay needs to replicate state to another.

Each relay consumes an ordered Pod LIST/WATCH through a client-go reflector.
It builds its initial in-memory map from the complete snapshot and records
the **collection** resourceVersion. It starts serving only after installing
both. The leader's normal Pod informer remains separate. This costs one
additional upstream Pod watch on the leader and lets standbys keep only
projected Pods. Ordinary informer callbacks can reorder updates across Pods,
so their latest object version cannot safely identify a replay point.

For each event the relay compares the selected fields and source identity.
An irrelevant change advances its progress without producing a Pod update.
The relay encodes a changed Pod once and shares the protobuf frame among
readers. Concurrent LISTs can share one encoded snapshot. Encoding and
writing responses happen outside the lock that protects the Pod map.

Workers read the ready, non-terminating EndpointSlice addresses for a
headless Service in the OVN namespace. Each worker ranks them by rendezvous
hashing its node name with each address and connects directly to one
replica. This works before cluster DNS is available and requires no new VIP
or load balancer. Losing a replica moves the workers that selected it.
Watch renewal lets workers return to a recovered replica gradually.

#### Resolving events from two watches

The worker lists projected Pods first and local Pods second. It merges
by namespace and name, keeping the source UID and separate watch cursors.
A snapshot entry for a local Pod comes from the local list. The two
watches can deliver changes in either order.

An unscheduled VM launcher may already be in the cache through the relay.
When it binds to this worker, the filtered core watch reports an add. The
source emits an update for that UID. If the relay reports the binding
first, the pending entry stays until the full local Pod arrives. A delayed
event cannot overwrite a newer version of the same key.

A delete removes only the matching UID. The worker remembers a local
deletion until the relay confirms it so a delayed pending event cannot
recreate the launcher. If it cannot safely resolve a binding and deletion
or it exhausts that history, it rebuilds the snapshot. The Node source
retains its own UID and ownership checks.

#### Resuming a Pod watch after a failure

A worker keeps its cache and sends the version of its last complete relay
event or bookmark to another replica. A **WATCH** asks for changes after
that checkpoint followed by live events. A **LIST** downloads every current
projected Pod and establishes a new checkpoint. Only the latter requires
rebuilding the inventory.

For example, a worker disconnects at Pod version 105. A surviving relay
saw a deletion at 108 and a replacement at 115. If its history covers
105, it replays both events and registers the worker for live updates under
the same lock. If it restarted from a snapshot at 120, it has no record of
the deletion. Skipping the gap could leave a deleted Pod in the worker's
cache indefinitely.

* Keep a bounded history of projected changes. The oldest resumable version
  is the snapshot version or the last evicted change. The newest is the
  last fully processed source version. Version numbers can have gaps.
* A lagging replica waits briefly to catch up. A replica that cannot cover
  the cursor returns HTTP 410. A new upstream snapshot invalidates previous
  history and closes existing streams. The prototype retains 1,024 changes
  and waits up to two seconds per replica.
* Try the other replicas before relisting. If none can replay, refresh the
  projected inventory and the local filtered list. Reject an older snapshot
  that would roll back a failed resume. If no relay is usable, return to a
  cluster-wide core Pod watch. An expired local watch can independently
  require fresh snapshots.

#### Reads and writes

Remote projections are read-only cache entries. A reconstructed Node
carries the peer revision. A projected Pod carries a marked source version
so the worker can distinguish it from a full Pod. A controller must never
submit either projection as a full core object update. The shared
`PatchPodStatusAnnotations` helper recognizes a projected Pod, fetches the
live Pod, verifies its UID and the old values of the keys being changed,
and builds a conditional patch against the live object. A conflict triggers a retry. This preserves omitted
annotations and protects same-name replacements without changing callers.

### API Details

The proposed flag `--enable-optimized-watches` defaults to false. The
single-node-zone Helm setting `global.enableOptimizedWatches` configures
workers and managers for both gateway modes. The combined prototype
still has separate switches. The benchmark sets
`global.enableOptimizedWatches` for Nodes and `global.enablePodWatchRelay`
for Pods together, with `global.podWatchRelayAddress=discover`.

#### Node API

The only new custom resource is the cluster-scoped
`k8s.ovn.org/v1alpha1` `ICNodePeer`. It has the Node's name. Its `v1` Node
owner reference supplies the source UID for reconstruction and garbage
collection. Readers require a matching owner kind and name with a nonempty
UID. The peer's own UID never identifies the Node.

| Fields under `spec` | Meaning and validation |
| --- | --- |
| `created`, `deleting` | Required source creation time and optional deletion time. |
| `labels`, `annotations` | All Node labels for selectors and selected string annotations listed below. |
| `addresses`, `ready` | Address type/value pairs and optional Node Ready status (`True`, `False`, `Unknown`). |

The worker restores `spec.labels` and `spec.annotations` to the Node's
metadata before indexing it.

This `ICNodePeer` carries the chassis ID used by the existing Node index
and the subnet allocated to `worker-b` on the default network.

```yaml
apiVersion: k8s.ovn.org/v1alpha1
kind: ICNodePeer
metadata:
  name: worker-b
  ownerReferences:
    - apiVersion: v1
      kind: Node
      name: worker-b
      uid: 5c6df426-3fdb-4c69-9e16-13b1cce51f0a
spec:
  created: "2026-12-01T10:00:00Z"
  labels:
    kubernetes.io/hostname: worker-b
  annotations:
    k8s.ovn.org/node-chassis-id: 77526aeb-7b83-4f0f-94dd-ee03f6e9759f
    k8s.ovn.org/node-subnets: '{"default":["10.244.2.0/24"]}'
  addresses:
    - type: InternalIP
      address: 192.0.2.12
  ready: "True"
```

#### Pod relay API

The relay exposes a read-only, authenticated endpoint for all-namespace
LIST and WATCH. It returns a `v1.PodList` and streams `v1.Pod` watch events.
The objects live only in memory. There is no Pod CRD or new write path.
The prototype serves `GET /api/v1/pods` on the relay's HTTPS port 10443.
A protocol version must identify the field set and cursor format before
workers can switch between implementations.

| Fields in the projected Pod | Consumers |
| --- | --- |
| `metadata.namespace`, name, UID, timestamps and marked resource version | Identity, deletion, ordering and resumption. |
| `metadata.labels` and selected `metadata.annotations` | Policy selectors, network attachments, addressing and VM migration. |
| `spec.nodeName`, `hostNetwork`, `runtimeClassName` | Zone ownership, scheduling, host networking and runtime-specific handling. |
| `spec.containers[].ports` | Named ports, protocols and numbers for policy. |
| `status.phase`, `hostIP`, `podIP`, `podIPs` | Lifecycle, host addressing and dual-stack peer addresses. |
| `status.conditions` | Type, status and last transition time for Ready, Initialized and PodScheduled. |

This abbreviated relay response lets a remote controller select `app/db-0`
by `role=db`, add its IP to an address set and resolve the named port
`postgres` to TCP port 5432. The prefix on `resourceVersion` marks a partial
Pod. The number is the Kubernetes source version.

```yaml
apiVersion: v1
kind: Pod
metadata:
  namespace: app
  name: db-0
  uid: 977265e3-84f6-4da2-9965-4c4d8ab5746d
  resourceVersion: "relay.115"
  creationTimestamp: "2026-12-01T10:05:00Z"
  labels:
    role: db
  annotations:
    k8s.ovn.org/pod-networks: '{"default":{"ip_addresses":["10.244.2.7/24"],"mac_address":"0a:58:0a:f4:02:07"}}'
spec:
  nodeName: worker-b
  containers:
    - ports:
        - name: postgres
          protocol: TCP
          containerPort: 5432
status:
  phase: Running
  hostIP: 192.0.2.12
  podIP: 10.244.2.7
  podIPs:
    - ip: 10.244.2.7
  conditions:
    - type: Ready
      status: "True"
      lastTransitionTime: "2026-12-01T10:05:12Z"
```

#### Annotation and container fields

Both paths retain `k8s.ovn.org/` annotations. The Node publisher also
copies `cloud.network.openshift.io/egress-ipconfig`. The Pod relay includes
`k8s.v1.cni.cncf.io/` annotations, `v1.multus-cni.io/default-network`,
`tracing.k8s.io/traceparent`, `kubevirt.io/domain`,
`kubevirt.io/allow-pod-bridge-network-live-migration` and
`kubevirt.io/migration-target-ready-timestamp`. Network maps retain their
original JSON encoding so existing parsers can read local and remote objects.

The reconstructed Pod groups named ports into one synthetic container.
Consumers use the names, protocols and numbers. Container identity and
runtime status are omitted. Host-network Pods remain visible because an
external gateway policy can select one and use its readiness and IPs.

#### Discovery and trust

Workers need `list` and `watch` on `ICNodePeer`, `get` on the publisher
Lease and `list` on EndpointSlices in the OVN namespace. The network must
allow direct connections to the relay addresses.

Direct Pod relay access requires OVN node identity and a working node
certificate bootstrap. With `global.enableOvnKubeIdentity=false`, the
worker skips bootstrap and never requests that certificate. Leave the
relay disabled and use core Pod watches in these deployments, including
the [documented DPU setup](../installation/launching-ovn-kubernetes-with-dpu.md).
Workers can still use `ICNodePeer` independently.

Workers and relays authenticate each other with mutual TLS. Each worker
presents its existing OVN node client certificate. The relay verifies it
against the node certificate issuer and accepts only authorized OVN node
identities. That issuer may differ from the API server's serving CA.
Workers send no Kubernetes bearer token to the relay.

#### Relay serving certificates

For development and CI, the upstream Helm chart will follow the
[`ovnkube-identity` webhook pattern](https://github.com/ovn-kubernetes/ovn-kubernetes/blob/master/helm/ovn-kubernetes/charts/ovnkube-identity/templates/webhook.yaml#L2-L26).
Helm will generate a dedicated CA and use it to sign a serving certificate
for the relay Service. The webhook keeps its own certificate and key.
This requires no new Kubernetes CSR approver or signer.

* All three cluster managers mount the serving certificate and private
  key from the `ovn-pod-relay` TLS Secret.
* Workers receive only the public CA bundle through the
  `ovn-pod-relay-trust` ConfigMap. They verify the relay certificate
  against this bundle and the DNS name `ovn-pod-relay`, even when
  connecting directly to an EndpointSlice IP.

**The deployment platform owns serving certificate renewal and rotation.**
Helm does not renew the credentials it generates. In production, the
platform supplies the Secret and ConfigMap. The chart must preserve both
on upgrades. When changing CAs, the platform first ensures that all workers
trust both CAs, then replaces the serving certificate on each relay. It
removes the old CA once every relay serves the new certificate. The
platform coordinates reloads or rolling restarts so each process picks up
the new credentials. Node client certificate rotation is unchanged.

The prototype uses a self-signed serving certificate and assumes the
worker trust bundle is present at startup. To support worker-first upgrades,
workers mount the ConfigMap as an optional volume and continue using core
Pod watches until they can authenticate a relay.

### Testing Details

The following coverage is required before enabling the feature by default.

* **Unit tests** cover field selection, suppressed updates, chassis indexes,
  pending Pod binding in both orders, name reuse, guarded annotation patches,
  replay after a partial frame, missed deletes, lag and history eviction.
* **Integration tests** start workers before the CRD and relays exist. Test
  a partial Node inventory, Lease expiry, a relay rebuilding its snapshot,
  platform-managed certificate rotation, stale checkpoints and incompatible
  protocol versions. Verify that a worker can reconnect to any replica
  while old and new serving certificates coexist.
  Assert that switching preserves live objects and handler registrations.
* **End-to-end tests** cover remote L2 ports, policy membership, named ports,
  external gateways, dual stack, KubeVirt migration and worker-first upgrades.
  Check each worker's actual source for each kind and verify connectivity.
* **Scale tests** measure API and manager CPU, resident memory, bytes, Node
  peer writes, replay success and policy convergence. Exercise a cold start,
  failure during a burst, loss of all relays and recovery. Test the combined
  Node CRD and Pod relay design before enabling it by default.

#### Proof-of-concept results

We used 23 real KinD workers and 577 additional clients with independent
TLS connections. The clients consumed the watches of a worker with no local
Pods. Only the real workers ran OVN-Kubernetes controllers and informer caches.
The extra clients modeled watch delivery, excluding cold-start LISTs.
After preparing 750 dynamic L2 UDN namespaces with NetworkPolicies, each
launch trial requested 3,000 Pods in one wave without churn. All 3,000
were Ready together.

**Combined Node and Pod watches.** We ran the
[same build on two fresh clusters](https://github.com/ovn-kubernetes/ovn-kubernetes/actions/runs/50191578737).
Both had three managers and 20,000 scheduling-gated Pods with no running
containers. The [control](https://github.com/ovn-kubernetes/ovn-kubernetes/actions/runs/50191578737/job/154794464651)
used full Node and Pod watches. With [both optimizations enabled](https://github.com/ovn-kubernetes/ovn-kubernetes/actions/runs/50191578737/job/154794464746),
all 23 workers used Node peers and one of the three direct Pod relays.
We verified the watch sources and listener counts. No replica was stopped.

Each cell shows **off → on**. We sampled process CPU and RSS each second.
Steady state covers 60 seconds with all 600 listeners connected before
network preparation. Creation covers the first to last Pod creation
(385 seconds off and 375 on). RSS is mean resident memory in MiB.

| Process | Steady cores | Creation cores | Steady RSS | Creation RSS |
| --- | ---: | ---: | ---: | ---: |
| kube-apiserver | 0.089 → 0.089 | 3.286 → 1.224 | 1,633 → 1,474 | 2,265 → 2,221 |
| Three cluster managers | 0.001 → 0.023 | 0.622 → 2.006 | 387 → 938 | 743 → 1,346 |
| etcd | 0.024 → 0.031 | 0.279 → 0.303 | 222 → 226 | 330 → 333 |
| **Total of the above** | **0.114 → 0.142** | **4.187 → 3.533** | **2,243 → 2,638** | **3,337 → 3,900** |
| Per real worker controller | 0.004 → 0.003 | 0.204 → 0.194 | 337 → 301 | 632 → 571 |

Using unrounded samples, each manager averaged **184 MiB more** at steady
state and **201 MiB more** during creation. Each real worker controller
averaged **36 MiB less** and **61 MiB less**, respectively. The leader
used 1.16 cores during creation and the other managers used 0.45 and 0.40.
The simulated clients do not run controllers, so these results measure
worker costs on 23 hosts only.

Over the entire launch job (812 seconds off and 705 on), peak one-second
API CPU fell from **5.50 to 2.88 cores**. The 577 simulated clients
received **86.31 → 14.35 GB** of watch response bodies, including direct
relay data. Node and Node peer responses accounted for 212.36 → 1.59 MB.
Neither run had a simulated watch reconnect. The API server's encoded
watch counter for Pods, Nodes and Node peers across all clients fell from
90.78 to 1.64 GB. It excludes the traffic relays send directly. Each
configuration ran once and the elected manager ran on different hosts.
The comparison measures both changes together.

**Earlier alternatives.** [PR #7507](https://github.com/ovn-kubernetes/ovn-kubernetes/pull/7507)
compared full watches with CRDs for both kinds. The earlier tests on
[PR #7578](https://github.com/ovn-kubernetes/ovn-kubernetes/pull/7578)
compared Pod delivery paths with the full Node watch enabled. The eight
launch trials below had no 20,000-Pod background load. Creation took
365–369 seconds. Builds, Pod encodings and job durations differed. The
relay tests used a shared Pod informer on the leader. In the three-replica
runs the other managers also cached full Pods.

**CPU during Pod creation.** Runs for each design have equal weight.
CPU is the mean number of cores from first to last creation. Percentages
use the full-watch API server as the baseline.
The manager column includes all manager processes and their regular work.

| Design | Runs | API cores | API change | Leader cores | All manager cores | API + managers |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Full watches | 1 | 3.48 | — | 0.64 | 0.64 | 4.12 |
| Node and Pod CRDs | 1 | 2.66 | −23.6% | 0.70 | 0.70 | 3.36 |
| One relay via API aggregation | 2 | 2.65 | −23.7% | 1.28 | 1.28 | 3.93 |
| One direct relay | 2 | 1.23 | −64.7% | 2.00 | 2.00 | 3.23 |
| **Three direct relays** | **2** | **1.24** | **−64.4%** | **1.20** | **2.11** | **3.35** |

One direct relay used the least combined CPU. Moving to three reduced
the leader's mean CPU by **40%** and increased total manager CPU by
**5.5%**. Combined API and manager CPU was almost identical for two CRDs
and three direct relays. The reasons to prefer three relays are API server
headroom, no extra Pod CRD writes and tolerance of a single relay failure.

The API server measurements use one-second process counters. The first two
rows estimate manager CPU from Prometheus container samples. The relay runs
use process counters for both components. Small differences across these
methods are inconclusive. These totals exclude etcd and the workers.

**Individual runs.** The first two numeric columns use the creation interval
above. Peak API CPU is the highest one-second value over the launch job.
GB counts watch response bodies read by the 577 additional clients over
that job, excluding LISTs, TLS overhead, writes and the internal proxy hop.

| Trial | API cores | Manager cores | Peak API cores | Watch GB |
| --- | ---: | ---: | ---: | ---: |
| [Full watches](https://github.com/ovn-kubernetes/ovn-kubernetes/actions/runs/48818886299) | 3.478 | 0.637 | 5.09 | 84.58 |
| [Node and Pod CRDs](https://github.com/ovn-kubernetes/ovn-kubernetes/actions/runs/48818886299) | 2.658 | 0.701 | 4.28 | 22.11 |
| [Aggregation 1](https://github.com/ovn-kubernetes/ovn-kubernetes/actions/runs/50084367454) | 2.664 | 1.286 | 4.06 | 15.04 |
| [Aggregation 2](https://github.com/ovn-kubernetes/ovn-kubernetes/actions/runs/50095105422/attempts/2) | 2.644 | 1.270 | 4.53 | 15.05 |
| [One direct relay, run 1](https://github.com/ovn-kubernetes/ovn-kubernetes/actions/runs/50084367454) | 1.229 | 1.989 | 2.13 | 15.03 |
| [One direct relay, run 2](https://github.com/ovn-kubernetes/ovn-kubernetes/actions/runs/50095105422/attempts/1) | 1.224 | 2.019 | 2.07 | 15.02 |
| [Three direct relays, run 1](https://github.com/ovn-kubernetes/ovn-kubernetes/actions/runs/50117948716) | 1.236 | 2.110 | 2.37 | 15.00 |
| [Three direct relays, run 2](https://github.com/ovn-kubernetes/ovn-kubernetes/actions/runs/50128133076) | 1.239 | 2.117 | 2.69 | 15.04 |

An [aggregation attempt](https://github.com/ovn-kubernetes/ovn-kubernetes/actions/runs/50095105422/attempts/1)
had workers fall back to core watches. The comparison uses its successful
rerun. The earlier [two-CRD experiment](https://github.com/ovn-kubernetes/ovn-kubernetes/actions/runs/48818886299)
also measured encoded events across **all API clients**. Traffic fell from
88.96 to 24.25 GB (72.7%), peak API CPU fell 15.8%, and simulated watch
reconnects fell from 157 to zero. Direct relay traffic bypasses that API
counter, so the table uses client-side bytes across all designs.

**Memory during the 3,000-Pod launch.** Mean container RSS in MiB from
Prometheus samples between first and last creation is available for the
two-CRD comparison. Each of these jobs had one cluster manager. The
aggregation and direct relay launch jobs recorded CPU only.

| Process | Full watches | Two CRDs | Change |
| --- | ---: | ---: | ---: |
| kube-apiserver | 1,603 | 1,768 | +165 |
| Cluster manager | 315 | 323 | +8 |
| Worker controller, mean across 23 workers | 313.3 | 309.6 | −3.7 |

Changes use unrounded values. One pair of runs is insufficient to establish
a repeatable memory effect.

**Pod relay memory with 20,000 resident Pods.** We compared the
[original relays](https://github.com/ovn-kubernetes/ovn-kubernetes/actions/runs/50146041184)
with the [Pod resourceVersion implementation](https://github.com/ovn-kubernetes/ovn-kubernetes/actions/runs/50173153670).
Each run placed three managers on separate KinD nodes. The 20,000
scheduling-gated Pods had no running containers or kubelet status. Each
row shows mean process RSS in MiB over a 60-second steady window. Each
implementation had its own full-watch control at 23 workers.

| Implementation | Listeners | Leader | Other two managers | Total | Mean per manager |
| --- | ---: | ---: | ---: | ---: | ---: |
| Original control | 23 | 279 | 63 and 63 | 405 | 135 |
| Original relays | 23 | 380 | 295 and 293 | 968 | 323 |
| Original relays | 600 | 408 | 335 and 356 | 1,099 | 366 |
| Replay control | 23 | 281 | 63 and 63 | 407 | 136 |
| Relays with replay | 23 | 420 | 186 and 190 | 796 | 265 |
| Relays with replay | 600 | 481 | 248 and 251 | 979 | 326 |

At 23 workers the relays added **188 MiB per manager** in the original
test and **130 MiB** with replay, using unrounded samples. The mean
increase across these two implementations was 159 MiB. The revised relay
uses a dedicated reflector. The leader uses more memory, but the other
two managers no longer cache full Pods.

Adding 577 listeners cost another 43.5 MiB per manager in the original
test and 61.0 MiB with replay. At 600 listeners the revised managers
averaged **40 MiB less** than the originals. These two controls stopped
at 23 workers. The combined test above includes a 600-listener control
with both optimizations disabled.

**Failover during a 3,000-Pod burst.** Each original relay numbered
its own events. Switching replicas required a full projected Pod LIST.
The revised relays use the source Pod resourceVersion so a surviving
replica can replay missed events when its history covers the gap.

With 20,000 resident Pods and 600 listeners connected, we killed a
nonleader partway through creation. Both tests reached 3,000 Ready Pods.
The table counts only clients connected to the failed relay. Latency
runs from the kill request to opening a replacement WATCH.

| Measurement | Per-replica cursors | Pod resourceVersion |
| --- | ---: | ---: |
| Pods created at failure | 1,510 | 1,530 |
| Affected simulated listeners / real workers | 173 / 10 | 188 / 9 |
| Simulated listeners needing a new LIST | 173 of 173 | 0 of 188 |
| Relay LIST data to those listeners | 3.91 GB | 0 GB |
| Simulated listener p95 | 3.905 s | 2.336 s |
| Real worker p95 | 5.005 s | 0.849 s |
| Real workers falling back to core watches | 0 | 0 |

With replay, **all 197 affected clients resumed without a LIST**. All
577 simulated listeners produced the same digest of ordered workload
events through the 3,000th Pod addition. This checks agreement among
streams. Policy convergence on real workers still needs separate testing.
The earlier test measured LIST traffic only for the simulated clients.
Those bytes came from the relays and are separate from API watch traffic.

| Component | CPU in cores | Per-replica cursors | Pod resourceVersion |
| --- | --- | ---: | ---: |
| API server | Mean during creation | 1.232 | 1.248 |
| All managers | Mean during creation | 2.072 | 2.035 |
| API server | Mean in 60 s after failure | 1.072 | 1.195 |
| All managers | Mean in 60 s after failure | 1.983 | 1.835 |
| API server | Peak in 60 s after failure | 2.742 | 2.333 |
| All managers | Peak in 60 s after failure | 6.788 | 2.450 |

Mean CPU during creation changed little. The one-second peak across
managers during recovery fell **64%**. Each version ran once, the affected
groups differed in size and the killed replica returned to Ready after
83 seconds in the first run and 12 seconds in the second. CPU calculations
omit intervals spanning process restarts. These runs cannot isolate the
effect of replay alone.

**Churn.** The [two-CRD sweep](https://github.com/ovn-kubernetes/ovn-kubernetes/actions/runs/48708198211)
created 1,500 Pods and replaced 1,500. It measured total API CPU and encoded
API watch bytes across all clients. The break-even point depends on the
workload and does not establish a minimum cluster size for the relay.

| Listeners | Full CPU-seconds | Two-CRD CPU-seconds | CPU change | Full GB | Two-CRD GB |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 100 | 1,743 | 1,712 | −1.8% | 19.53 | 7.86 |
| 175 | 1,894 | 1,827 | −3.5% | 33.14 | 12.51 |
| 300 | 2,392 | 2,026 | −15.3% | 56.39 | 20.26 |
| 600 | 3,020 | 2,419 | −19.9% | 111.35 | 38.27 |

### Documentation Details

Document the flag, Node CRD, RBAC, serving credentials, firewall rules and
relay discovery in the deployment guide. Explain how to supply the
platform-managed TLS Secret and CA bundle and rotate them safely. Show how
to check the publisher Lease, the active watch mode per kind, relay lag
and recovery counters. Include the field contract in the developer guide
and generate the Node peer API reference from the typed definitions.

## Risks, Known Limitations and Mitigations

* **Stale data.** A publisher can renew its Lease with work still queued.
  A relay can also be reachable while its upstream watch is stalled. Track
  publication failures, queue age and watch progress. A production relay
  must stop advertising readiness and close streams if it can no longer
  establish freshness. Measure policy convergence during a failure.
* **Trust.** A forged peer or Pod response can affect forwarding and policy.
  Restrict writes to Node peers and the publisher Lease to the elected
  manager. Protect the relay keys, discovery data and trust bundle. Test
  unauthorized requests, rotation and expired certificates.
* **Recovery load.** If all relays fail together, many workers may return
  to core Pod watches at once. Bound replay history, disconnect slow
  clients, jitter retries and record relists separately from resumes.
  Measure the worst case with all three replicas unavailable.
* **Field drift.** An omitted field can silently look like a valid zero
  value. Test new remote dependencies against both sources and change the
  relevant protocol when earlier publishers cannot supply the new fields.

## OVN-Kubernetes Version Skew

The earliest proposed target is v1.6.0, subject to maintainer review.
An upgraded worker must run with the previous release's cluster manager
throughout the node rollout. The Node publisher advertises
`icnodepeer-v1alpha1` in its Lease. Relays must advertise compatible projection
and cursor semantics independently. Workers use core watches for a kind
when its protocol is missing or incompatible. The relay prototype still
needs version negotiation.

## Backwards Compatibility

Follow the [normal upgrade order](../design/upgrades.md#checklist-for-authors-and-reviewers)
of identity, nodes, then control plane. No new protected Node or Pod
annotations, webhook rules or datapath changes are required. Operators
install the Node CRD, permissions, Service and trust material through the
normal deployment process. Existing Helm installations include the Node
CRD in their CRD upgrade step.

1. **Start workers first.** Without the new control-plane components,
   workers can list and watch core objects for both kinds. They retry the
   optimized sources independently with backoff. No second worker rollout
   or external readiness script is needed.
2. **Verify the Node inventory.** After reconciling the initial queue, the
   Node publisher renews the `ovnkube-ic-peer-publisher` Lease in the OVN
   config namespace every 20 seconds. Renewal pauses while a failed key
   awaits repair. A worker with a fresh, compatible Lease compares the
   remote entries in the core and peer snapshots by key, source UID and
   projected fields. It rechecks the Lease before accepting a match. Missing,
   extra or stale peers keep the worker on core data. Failure detection can
   take the 90-second Lease lifetime plus the next periodic check.
3. **Verify the Pod source.** Require a compatible, authenticated relay
   with a complete snapshot. When switching from a core Pod watch, the
   snapshot must cover the worker's last core checkpoint. Otherwise a
   Pod already deleted on the core watch could reappear. Stay on core and
   retry if the relay is behind. This check is still needed for the
   prototype's transition from core to relay. The worker then lists local
   Pods and merges the two snapshots. The Node Lease is independent.
4. **Keep the informer.** On a switch the reflector replaces the inventory
   in the same cache and starts each watch at its own LIST version. A live
   key retains its UID. Handlers stay registered and may see updates on
   relist. Subsequent relay switches can resume from a Pod checkpoint.
5. **Roll back.** Disable the flag to select ordinary core informers.
   Retain core LIST/WATCH permissions throughout. Old Node peers are ignored
   and reconciled on re-enable. There is no Pod inventory to remove from
   etcd.

## Alternatives

* **Store an `ICPodPeer` alongside every Pod.** The
  [two-CRD prototype](https://github.com/ovn-kubernetes/ovn-kubernetes/pull/7507)
  reuses API server authentication, RBAC and watch history. It needs no
  new serving endpoint. It also writes every published Pod change to the
  API, adds a second object lifecycle and keeps kube-apiserver responsible
  for delivery to every zone. This remains an option where direct
  connectivity or serving certificate management is impractical.
* **Use API aggregation.** We tested an `APIService` that sends projected
  Pod requests through kube-apiserver to one in-memory relay. It avoids
  Pod CRD writes and gives workers one familiar API endpoint. The proxy
  still carries every watch response. With nearly identical client bytes,
  aggregation used 2.65 API cores versus 1.23 for one direct relay.
* **Run one direct relay.** This is the simplest direct deployment. A
  leader outage disconnects every worker, and one manager bears the whole
  cost of serving watches. Three direct replicas spread that load and
  keep serving during a single failure.
* **Filter in the worker.** Handler predicates and cache transforms reduce
  local work after kube-apiserver has sent the full event.
* **Watch only local objects.** Field selectors can restrict the set of
  objects. A local-only watch loses remote NetworkPolicy peers, remote L2
  ports and migration state.
* **Join two informer caches at the lister.** This would require a second
  solution for direct index access, initial sync and handler ordering.
  Combining events before one cache provides all three through client-go.
* **Use native field projection.** Kubernetes
  [KEP-6560](https://github.com/kubernetes/enhancements/pull/6562)
  proposes server-side field selection and suppression of irrelevant updates.
  Once supported Kubernetes versions can supply the required fields and
  event semantics, the watch factory could use that source behind the same
  flag and retire the Node publisher, Node CRD and Pod relays.

## Future work

If we keep the Node CRD long term, we could move selected network data
from `spec.annotations` into typed fields. For example, the publisher could
parse `k8s.ovn.org/node-subnets` once and populate an optional map keyed by
network name on `ICNodePeer`. A handler could then look up one network's
subnets without decoding the entire map.

Today the informer gives handlers core Nodes and Pods. To migrate handlers
one at a time, the watch factory could expose the typed data through a
shared accessor. It would still parse annotations for local objects, peers
from older publishers and Nodes received through fallback core watches.
The publisher could send both representations until all supported readers
can use the typed field. A later protocol version could then omit the
redundant annotation from the peer. The original Node and Pod annotations
would remain authoritative.

## References

* [Interconnect architecture](../design/architecture.md#interconnect-mode-architecture)
* [Direct relay implementation](https://github.com/trozet/ovn-kubernetes/tree/8a9864482ad217119ec052aafb1066af03f2f4ed/go-controller/pkg/podrelay) and [failure test](https://github.com/trozet/ovn-kubernetes/tree/8a9864482ad217119ec052aafb1066af03f2f4ed/contrib/perf/watch-fanout)
* [Original in-memory Pod relay proposal](https://github.com/kyrtapz/ovn-kubernetes/pull/16)
* [Combined watch factory](https://github.com/trozet/ovn-kubernetes/blob/f9645e73eb880fae4b829c3f80548b14d923c9f8/go-controller/pkg/factory/factory.go#L359-L461) and [benchmark](https://github.com/trozet/ovn-kubernetes/tree/f9645e73eb880fae4b829c3f80548b14d923c9f8/contrib/perf/watch-fanout)
* [Node peer prototype ListWatch and event handling](https://github.com/trozet/ovn-kubernetes/blob/f9645e73eb880fae4b829c3f80548b14d923c9f8/go-controller/pkg/peerstate/informer.go)
* [Address set manager update handling](https://github.com/ovn-kubernetes/ovn-kubernetes/blob/badfc93680e4ed8dde69cb55dfd1fa28b4c77c52/go-controller/pkg/ovn/addresssetmanager/addressset_manager.go#L438-L519) and [selector lookup](https://github.com/ovn-kubernetes/ovn-kubernetes/blob/badfc93680e4ed8dde69cb55dfd1fa28b4c77c52/go-controller/pkg/ovn/addresssetmanager/addressset_manager.go#L797-L858)
* [Worker-first integration test](https://github.com/ovn-kubernetes/ovn-kubernetes/blob/badfc93680e4ed8dde69cb55dfd1fa28b4c77c52/test/crd-integration/icpeer_test.go)
* [Two-CRD benchmark and reproduction instructions](https://github.com/ovn-kubernetes/ovn-kubernetes/blob/badfc93680e4ed8dde69cb55dfd1fa28b4c77c52/contrib/perf/README.md#measuring-worker-watch-fan-out)
