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
Release the lock before waiting for OVN flow installation. Ordinary veth
attachments do not use these locks.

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

To fix this scale problem, the project has started to move to single
controller instances that are aware of all UDNs. Therefore, handling and
parsing of resource objects are done once. A few controllers have
already moved in this direction, and the remaining components that are
within a UDN controller (such as pod, node, namespace) will be migrated
incrementally.
    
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

### Pod reconciliation and applied state

The default and user-defined network controllers route pod events through
`ReconcilePod`. The shared pod controller schedules the work. Add and update
passes derive required work from the current pod and the controller's applied
logical-port state, rather than relying only on the preceding event.

`GetPodState` retains an independent snapshot of each applied port's UUID,
logical switch, addresses, and network ownership for deletion retries. Cleanup
uses that snapshot, pod annotations, and NBDB when needed. Before deleting UDN
resources for a reused pod name, the controller checks the current pod UID and
port ownership. It preserves replacement-owned resources and collects errors
from independent cleanup steps so a retry can finish the remaining work.

Policies record port UUIDs per pod. Reconciliation compares these records with
selectors, zone placement, and current port state. Temporary cache misses retain
existing protection and request a retry. Creating a port also adds it to the
already-published policies selecting it, including their default-deny groups, in
the same NBDB transaction. Policy records and logical-port cache state are
published only after that transaction succeeds. Policy locks are acquired in
sorted key order before the shared default-deny lock; the namespace-index lock
must not be held while acquiring policy locks. Policy creation publishes its
index entry under its own key lock before bootstrapping existing pods.

Live changes to the network-selection annotation remain unsupported, as described
in the [multi-homing limitations](../features/multiple-networks/multi-homing.md#limitations).
Removing a NAD from that annotation does not prove that its interface or port
has been removed. If the pod remains eligible and still matches the policy,
removing the NAD selection alone does not remove protection from its recorded
LSP. This does not provide hot-unplug or change CNI/IPAM ownership.

### Shared pod reconciliation

`pkg/controllers/pod` watches pods once and queues work for registered network
handlers. Workers read the latest pod from the informer; events are notifications
to reconcile, not an ordered list of operations to replay. Work is keyed by pod
and network, but execution is serialized by pod key across networks because all
attachments share the pod-networks annotation. Network registration and
deregistration also serialize by network name.

The shared controller and its OVN handlers preserve these invariants:

- **Applied state advances only on success.** Each network retains the last
  successfully reconciled pod and the handler's teardown state. A failed attempt
  keeps those snapshots; handlers retain incomplete port state separately so a
  retry or deletion can finish partially completed work. Informer objects are
  read-only and must not be used as mutable applied-state storage.
- **Replacement is teardown followed by setup.** A different UID at the same
  namespace/name does not overwrite the old generation's state. Teardown must
  finish first, and OVN cleanup checks ownership before touching a replacement's
  logical port or releasing its IP reservation.
- **Leaving a network is not Kubernetes deletion.** `ReconcilePod` receives a nil
  desired pod for both cases. A live pod can later reattach to the same network;
  handlers must not infer pod lifecycle completion from that argument alone.
- **Retries retain cleanup information.** The latest observed pod and bootstrap
  snapshot provide teardown inputs even if setup never succeeded. A successful
  teardown is not repeated merely because requeueing related pods failed.
  Independent networks still receive related-pod work when another lookup fails.
- **Startup is a barrier, not proof of convergence.** Registration seeds pod
  state and runs `SyncPods` before allowing that network's workers to proceed.
  The initial-attempt barrier closes after every listed pod has been attempted,
  including failures; failed keys remain on the retry queue. Deregistration stops
  new work and drains in-flight calls before forgetting the network's state.
- **Ambiguous configuration preserves applied attachments.** A malformed UDN
  attachment selection produces a configuration event rather than deleting
  existing ports based on an incomplete desired set. A later relevant update
  triggers another reconcile. Operational failures remain retryable.

This removes per-network pod event handlers, coalesces repeated events, and gives
setup, update, and teardown a common retry model. It also avoids replaying completed
cleanup and preserves state needed to recover from partial failures. It does not
serialize pod work with namespace reconciliation or make multi-transaction OVN
programming atomic.
