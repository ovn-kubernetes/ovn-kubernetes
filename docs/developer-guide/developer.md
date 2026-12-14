---
description: Code conventions, patterns, and best practices for OVN-Kubernetes development.
---

# Developer Documentation

This file aims to have information that is useful to the people contributing to this repo.

## Generating ovsdb bindings using modelgen

In order to generate the latest NBDB and SBDB bindings, we have a tool called `modelgen`
which lives in the libovsdb repo: https://github.com/ovn-kubernetes/libovsdb#modelgen. It is a
[code generator](https://go.dev/blog/generate) that uses `pkg/nbdb/gen.go` and `pkg/sbdb/gen.go`
files to auto-generate the models and additional code like deep-copy methods.

In order to use this tool do the following:

```
$ cd go-controller/
$ make modelgen
curl -sSL https://raw.githubusercontent.com/ovn-org/ovn/${OVN_SCHEMA_VERSION}/ovn-nb.ovsschema -o pkg/nbdb/ovn-nb.ovsschema
curl -sSL https://raw.githubusercontent.com/ovn-org/ovn/${OVN_SCHEMA_VERSION}/ovn-sb.ovsschema -o pkg/sbdb/ovn-sb.ovsschema
hack/update-modelgen.sh
```

If there are new bindings then you should see the changes being generated in the `pkg/nbdb` and
`pkg/sbdb` parts of the repo. Include them and push a commit!

NOTE1: You have to pay attention to the version of the commit hash used to download the modelgen
client. While the client doesn't change too often it can also become outdated causing wrong
generations. So keep in mind to re-install modelgen with latest commits and change the hash
value in the `hack/update-modelgen.sh` file if you find it outdated.

NOTE2: From time to time we always bump our fedora version of OVN used by KinD. But we oftentimes
forget to update the `OVN_SCHEMA_VERSION` in our `Makefile` which is used to download the ovsdb schema.
If that version seems to be outdated, probably best to update that as well and re-generate the schema
bindings.

## Working with the local OVS database

Node, CNI, and hybrid-overlay code use the typed `pkg/vswitchd` models and
`pkg/libovsdb/ops` helpers to read and update the local OVS database. Pass the
component's OVS client to these helpers. OpenFlow operations and daemon control
commands still use `ovs-ofctl` and `ovs-appctl`.

An OVSDB transaction commits configuration before `ovs-vswitchd` necessarily
applies it. Use `TransactAndCheckAndWaitForVSwitchd` when the next step needs
the resulting Linux device or OVS port. CNI ADD instead waits for the interface's
`ovn-installed` readiness signal, which also covers OVN's flow installation.
Keep waits bounded and honor request cancellation where supported.
The wait-aware port deletion helper also waits for pending configuration when
the port is already absent, so retrying a canceled deletion wait remains safe.

CNI bandwidth changes are scoped to the current attachment. Repeating ADD with
a zero bandwidth limit removes that attachment's limit while preserving both
ingress and egress limits on other attachments in the sandbox. Cleanup checks
port and sandbox ownership before changing OVS or the host link, including
rollback after a rejected ADD.

Representor ADD and DEL serialize ownership and Linux link changes with a
per-interface file lock shared by the CNI processes and DPU controller. Lock
files live in `.<socket-name>.ovn-kubernetes-locks/` beside the local OVS Unix
socket, whose directory must be shared between these processes. Files remain
in place after unlocking to avoid creating competing locks on different inodes;
process exit releases the kernel lock. After acquiring it, read ownership from
OVS directly because another client's monitor may still show the old sandbox.
Release the lock before waiting for OVN flow installation.

If local CNI DEL cannot open the container namespace, it still cleans up
OVS ports and orphaned QoS but skips the conntrack flush. Another Pod may
already be using the IPs cached in `prevResult`. VFIO skips the namespace
lookup and retains its normal conntrack cleanup.

Local DEL treats a missing path or an unmounted namespace file as already
gone. It returns other open errors after host cleanup so the runtime can
retry. DPU-host device recovery accepts a missing path but returns an
error immediately if the file is unmounted or opening it otherwise fails.

If a secondary veth's container link is unavailable, local DEL looks up its
OVS interface by sandbox ID, container interface name, and base NAD name.
It skips ambiguous matches. For a secondary VF, local DEL uses the same
lookup to avoid relying on a replacement Pod's attachment order. It reads
`vf-netdev-name` only from a unique match. DPU-host DEL uses the Pod's
connection details for the matching sandbox when available. If the original
name is unknown when moving the VF back to the host, DEL tries the link
alias, then a placeholder derived from the sandbox ID and link index.

Default DEL first removes its own port, then sweeps the sandbox for
remaining ports. Multus calls it last even if a secondary DEL failed.
The sweep also covers the primary UDN, which has no separate DEL.

The default request's device ID describes only its own attachment. A
vhost-vDPA representor can lack VF metadata in OVS, so DEL checks the host
link type for unmarked ports. Local CNI attaches only veths and representors.
DEL deletes confirmed veths and brings down representors after verifying
ownership under the lock. If the link lookup fails, DEL limits cleanup to
OVS for that port. DEL finishes the scan before reporting OVS or locking
failures for retry.

VF cleanup reads the Interface directly under the representor lock. The OVS
monitor may be missing the Port or show an older Interface UUID. DEL retries
only if OVSDB confirms a same-named Port containing just that Interface.
This retry applies even to a Port on another bridge, such as `br-ex`.
DEL skips bond members.

Once the monitor shows the matching Port, DEL retries if `br-int` is missing.
If the monitor shows `br-int` without the Port, DEL checks both rows in one
OVSDB transaction. It skips cleanup only if `br-int` still excludes the Port
and the Port still has the same UUID, name, and sole Interface UUID.
Otherwise, DEL retries.

If representor lookup fails, DEL checks OVSDB for interfaces missed by
the monitor. Default DEL excludes rows already considered by the sweep
so a deliberately skipped port cannot block teardown. Secondary DEL
checks only its own container interface in the sandbox.

Periodic failed-ofport cleanup only removes same-named, single-interface pod
ports on `br-int` with sandbox, pod UID, and logical interface ownership metadata.
Bonds, administrator-owned ports, and ports on other bridges remain for their
owner to recover. The deletion transaction checks that the failed state and
ownership have not changed since the snapshot.

The unprivileged CNI shim creates a short-lived OVS client with monitors limited
to the tables and columns needed by ADD or DEL. ADD shares its client across
the default and primary user-defined network attachments; DPU-host requests
do not connect to local OVS. Close the client when the request finishes.

For unit tests, use `pkg/testing/libovsdb.NewOVSTestHarness` and seed related
Bridge, Port, and Interface rows. Tests that wait for `ovs-vswitchd` can use
`EmulateVSwitchdConfig`; call its returned stop function before cleaning up the
harness. It waits for the emulator to exit, but does not create Linux devices
or install flows. Use the existing netlink and OpenFlow test fixtures for those
effects.

## Generating CRD yamls using codegen

In order to generate the latest yaml files for a given CRD or to add a new CRD, once
the `types.go` has been created according to sig-apimachinery docs, the developer can run
`make codegen` to be able to generate all the clientgen, listers and informers for the new
CRD along with the deep-copy methods and actual yaml files which get created in `_output/crd`
folder and are copied over to `helm/ovn-kubernetes/crds` to then be used when creating a KinD cluster.

## Generating and Updating Mocks

Mocks for unit tests are auto-generated using [mockery](https://github.com/vektra/mockery)
and configured via `go-controller/.mockery.yaml`. To regenerate all mocks:

```bash
cd go-controller/
make mocksgen
```

### Mock file placement

Mock output locations are determined by `.mockery.yaml` — it is the single
source of truth. The default output is `pkg/testing/mocks/{{ '{{' }}.PackagePath{{ '}}' }}/`,
but packages can override this with a `dir` config entry to place mocks
elsewhere (e.g. `pkg/factory/mocks/`, `pkg/util/mocks/`).

### Adding a new mock

- If the package already has `all: true` in `.mockery.yaml`, new interfaces
  in that package are picked up automatically — no config change needed.
- Otherwise, add an entry for the new interface under the appropriate
  package in `.mockery.yaml`, then run `make mocksgen`.
- Do not run `mockery` manually — the config file is the source of truth.

## Level-Driven Controllers

### Background

OVN-Kubernetes has scale issues with network controllers today. We spin
up 1 network controller per UDN, which incurs heavy cost when handling
resource object events. The cost for example of unmarshaling a node
annotation can be O(n) where n is the number of UDN controllers that are
parsing the object.

The project is moving to shared controllers that handle a resource across
networks. Pods and nodes already use shared controllers. Namespace handling
is still per network.

Furthermore, as we move to per-resource, multi-network aware
controllers, each controller type needs to be able to get network
information. One obvious way to do this is to add a level-driven controller
for NADs in each main controller.
However, this too has a performance cost, because upon each NAD event,
each controller will need to parse the NAD. Since we already have
networkManager (NAD Controller), it is parsing and updating its cache
with the NAD. In order to solve this problem, NetworkManager has been
extended with a "RegisterNADReconciler" function, which is a callback that
controllers can register with NAD Controller to be informed when a NAD
event happens. Controllers can then query NAD Controller to access its
cache as the source of truth.
    
For example there is commonly used GetActiveNetworkForNamespace, and a
new API, GetPrimaryNADForNamespace is added in #5623, as well as
GetNetInfoForNADKey.
    
Controllers should be using the pkg/controller Reconciler framework to
implement their level-driven controllers, which are fed keys externally
from NAD Controller.

### Guidelines

We prefer level-driven controllers built with `pkg/controller/controller.go`. When adding a new controller:

- Use the shared controller framework rather than bespoke loops or per-network controllers.
- Design controllers to be User Defined Network (UDN) aware: a single controller instance should reconcile objects across all networks instead of spinning up one instance per network.
- If the controller is network-aware, do **not** create a separate NAD Controller, use a Reconciler.
- The network manager is the source of truth for NADs; register a lightweight, non-blocking handler via `RegisterNADReconciler` that will queue keys to the Reconciler.
- RegisterNADReconciler  **before** starting controller workers to avoid missing events during startup.
- For a concrete example, see `go-controller/pkg/ovn/controller/egressfirewall/egressfirewall.go`.

### Shared pod reconciliation

The controller in `pkg/controllers/pod` watches pods once for all registered
networks. Each event queues a pod key. Workers read the latest informer state,
so several updates can lead to a single reconcile. The controller queues
the default network, current attachments and any network with retained state.
If the primary network lookup or selection parsing fails, all registered
handlers can check the pod. A NAD change requeues scheduled, non-terminal
pods on the affected network, including pods that are already running.

Networks share the `pod-networks` annotation, so only one worker can reconcile
a given pod at a time. Work waiting on another network keeps its retry backoff.
Node reconciliation queues port repairs. The pod worker checks the port's UID
before marking it for repair.

Registration runs `SyncPods` on a snapshot of existing pods and buffers incoming
keys for that network. Other networks can keep processing pods. Once sync
succeeds, startup waits for one attempt per listed pod. Transient failures
remain queued for retry. Shutdown cancels the wait. Deregistration drains
in-flight calls before discarding the network's state.

Each network stores the last successfully reconciled pod and an independent
snapshot of its logical ports, including UUIDs, switches, addresses and network
ownership. Handlers retain partial setup separately. A failed attempt leaves
the applied snapshot intact so a retry or deletion can finish the work.
When the cluster manager or CNI allocates a pod's network annotation, the
controller waits for the pod update. Failures on other attachments still
trigger retries.

When the pod UID changes under the same name, the controller finishes cleanup
for the old UID and reads the informer again before setting up the replacement.
Cleanup checks port and IP ownership against the snapshot, pod annotations and
NBDB. If looking up related VM launchers fails, the controller retries the
lookup without repeating successful cleanup.

A nil desired pod in `ReconcilePod` can mean the pod left the network or was
deleted. Live edits to network selection remain
[unsupported](../features/multiple-networks/multi-homing.md#limitations).
Omitting a secondary NAD from the selection leaves its live port, IP reservation
and policy protection in place. A malformed selection triggers a configuration
event and preserves the applied state until a later update. At startup, sync
can still remove ports it cannot identify as expected.

#### Network policy membership

Policies track port UUIDs by pod. Temporary lookup failures preserve existing
protection and request a retry. Port creation adds the port to published
policies that select it and to their default-deny groups in the same NBDB
transaction. The controller records membership only after the transaction
succeeds.

Policy creation publishes its selector under the policy key lock before
listing existing pods. It adds ports in batches, keeping each pod's policy
and default-deny changes together. Concurrent pod updates wait for the
initial snapshot to finish. Release the namespace index lock before taking
policy locks. Acquire policy locks in sorted key order before the shared
default-deny lock.
