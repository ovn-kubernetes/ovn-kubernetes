# Compact remote Node and Pod watches (proof of concept)

In a single-node interconnect zone, each worker needs the full Kubernetes objects for its own node and pods. It also needs information about other zones for forwarding, policy and VM migration. Watching every core Node and Pod makes the API server deliver unrelated status and annotation updates to every worker.

This opt-in experiment publishes one cluster-scoped `ICNodePeer` per Node and one namespaced `ICPodPeer` per Pod, including pending Pods. The cluster-manager leader uses its existing core informers and writes a peer only when its projected data or source owner changes. Workers expose a single standard Node informer and a single standard Pod informer to existing consumers. Their handlers, listers and indexes continue to receive core API types. Locally owned objects come from core watches filtered by `metadata.name` or `spec.nodeName`. The peer stream includes local assignments so a worker can distinguish a pending launcher binding locally from its deletion.

## Trying it

Set `global.enableOptimizedWatches=true` in the single-node-zone Helm values. The default is false. The corresponding binary flag is `--enable-optimized-watches` on the cluster manager and workers. The flag controls how workers watch remote Nodes and Pods. A future implementation could use native Kubernetes field views behind the same flag. Include the two peer CRDs in the deployment's normal CRD installation or upgrade process. Helm installs manifests under `crds/` on a fresh install; an existing release needs those new manifests applied as part of its CRD update. The CRDs, cluster manager, workers and RBAC may arrive in any order. No preflight inventory check or second worker rollout is required.

## Starting and switching watches

1. An upgraded worker serves its core informer inventory immediately if the publisher is absent, its Lease is expired, or the peer inventory cannot be read. This also works when neither CRD exists.
2. After the elected cluster manager reconciles the initial Node and Pod queues, it renews the namespaced `ovnkube-ic-peer-publisher` Lease every 20 seconds. If either writer has a failed key awaiting reconciliation, renewal pauses. A persistent write failure lets the Lease expire. Renewal resumes once both writers have repaired their failed keys. Workers check the Lease periodically with jitter.
3. Before switching a resource, a worker compares paginated core and peer snapshots. Every remote namespace/name, owner UID and projected field must match, with no extra remote peers. This catches same-name replacements and partial or stale inventories even with a fresh Lease. The peer list has a shared 30-second deadline across all pages. The worker checks the Lease again before switching. The core stream continues to serve changes between attempts. A failed comparison backs off up to five minutes before jitter.
4. A successful handoff replaces the existing informer's inventory and resumes each watch at its own list revision. Registered handlers keep the same cache key and UID for a live object across the handoff. Workers can switch Nodes and Pods independently. A stale publisher Lease (90 seconds) returns the worker to a full core snapshot at its next availability check. If the API server denies a peer watch when it opens or reconnects, the worker relists core objects and retries cutover with backoff. Setting the feature off on a worker uses its ordinary core informers directly.

Cold start and recovery currently pay for a full core LIST per kind. The proof of concept deliberately pays that cost to verify coverage; the savings are in steady-state watch traffic. A busy cluster can stay on core watches longer if the two snapshots keep differing. During publisher failure, existing peer readers can lag until Lease expiry and their next check.

## Data and ownership

Remote peers carry the source identity, labels and selected annotations. Node peers include host addresses and Ready status. Pod peers include assignment, phase, addresses, relevant conditions, named container ports and VM migration annotations. OVN network annotation values keep their original encoding for existing controller parsers. An annotation write based on a projected Pod fetches and checks the live Pod and its UID before applying the change.

The cluster manager is the trusted writer. Grant workers read access and restrict peer writes, including wildcard grants in tenant namespaces. Deleting or tampering with an individual peer after handoff can temporarily affect forwarding or policy before reconciliation. The Lease and initial coverage check protect the upgrade handoff; they are not continuous per-object verification.

## Reproducing the checks

From `test/`, `make test-crd` runs the worker-first test on a real API server and etcd. The test starts both worker informers before installing either CRD, starts the publisher, observes the live switch, expires the publisher Lease, and verifies that both informers return to full objects without spurious deletes. The normal Go tests under `pkg/peerstate` exercise incomplete inventory, stale labels, owner replacement and pending Pod binding.

To measure deliveries with a disposable API server, use the envtest binaries downloaded by that target. Run from `test/crd-integration/`.

```sh
export KUBEBUILDER_ASSETS="$(go tool setup-envtest use 1.37.0 --bin-dir "$PWD/../_artifacts/envtest-bin" -p path)"
go test -run '^$' -bench '^BenchmarkICPeerPodWatch$' -benchtime=3000x -count=1
```

In one Kubernetes 1.37 run, each of 3,000 scheduled Pods had a 4 KiB unrelated annotation. One full reader and one peer reader observed the same create burst and subsequent unrelated annotation edits. The comparison used uncompressed API response bodies, protobuf for core Pods, and a final label edit to confirm publication after the noise burst.

| Response bytes per operation, one remote worker | Full reader | Peer reader |
| --- | ---: | ---: |
| Create a Pod | 5,080 | 800 |
| Update an unrelated annotation | 5,131 | 0.29 |

The fractional noise result is the final projected label update amortized over 3,000 edits. Publisher requests, etcd writes, and aggregate API-server CPU were outside these measurements. The experiment exercises API delivery and informer correctness. End-to-end OVN forwarding and live migration need separate validation.

[API reference](../api-reference/ic-peer-api-spec.md)
