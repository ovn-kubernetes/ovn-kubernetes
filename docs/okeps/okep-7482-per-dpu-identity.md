# OKEP-7482: Per-DPU identity for OVN-Kubernetes

* Issue: [#7482](https://github.com/ovn-kubernetes/ovn-kubernetes/issues/7482)

## Problem Statement

In a split DPU deployment, each DPU runs OVN-Kubernetes on behalf of one worker in the host cluster.
The installation guide gives DPUs a shared host-cluster service account. With that credential, the host API
server cannot tell which DPU sent a request or enforce which worker's networking data it may change.

## Goals

- Give the host agent and the remote DPU workload distinct permissions in the host cluster.
- Let the host establish which physical DPU is attached to it. Use that binding to authorize DPU writes
  to Nodes, Pods, UplinkStates and DPU health Leases.
- Support operators who already issue signed workload identities through SPIFFE/SPIRE. Define the
  information OVN-Kubernetes needs so that a future credential type can use the same authorization rules.

## Non-Goals

The operator owns the identity provider, hardware enrollment, credential delivery and rotation, and the host
API server's trust configuration. A future proposal can address enrollment with X.509 client certificates.
This proposal covers the trusted, two-cluster DPU architecture.

## Introduction

In the host cluster, kubelet calls the host's OVN-Kubernetes CNI to set up a Pod. On a worker with a
DPU, the host agent records the Pod's connection details. The OVN workload in the DPU cluster watches
the host API server, configures the corresponding port in Open vSwitch and reports the connection status
on the Pod. Both agents therefore need to write to the same host API. Each has a different job.

The DPU's local OVS setting `host-k8s-nodename` tells it which worker to serve. The API server needs
independent evidence to authorize its writes. This proposal combines two statements from different sources.
The host agent reports “the card attached to worker-a has serial abc123.” A trusted issuer attests “this
credential belongs to the OVN workload on the DPU with serial abc123.” The host API server authenticates
the second statement. OVN-Kubernetes checks it against the first before admitting a write.

## User-Stories/Use-Cases

- As a host-cluster operator, I want the DPU attached to worker-a to report connection status on a Pod
  scheduled on worker-a. If that DPU is accidentally configured to serve worker-b, the same write to
  a Pod on worker-b should be rejected, even though both DPUs belong to the same workload group.
- As an operator replacing a DPU, I want the host to discover the new card at startup. Once the new
  binding is published, the replacement has permission to configure networking and the old identity loses authority
  over the covered resources on that worker.

## Proposed Solution

### API Details

The proposal adds one Node annotation and two opt-in Helm settings. It uses existing Kubernetes APIs.

| Interface | Meaning |
| --- | --- |
| Node annotation `k8s.ovn.org/dpu-serial` | Hardware serial of the attached DPU, expressed as one or more lowercase ASCII letters or digits. Omit the annotation until the host discovers the card. |
| Host setting `ovnkube-node-dpu-host.publishDPUSerial` | Defaults to `false`. Enables the host agent's `--publish-dpu-serial` option. Enabling it requires host certificate identity. |
| Host-cluster setting `global.dpuWorkloadGroup` | Defaults to an empty string. A configured value names one exact Kubernetes group, binds it to the remote DPU role and sets `--extra-allowed-dpu-group` on the identity webhook. It requires the identity webhook to be enabled and deployed. An empty value selects service-account authentication for the remote DPU role. |
| Admission request `userInfo.extra["k8s.ovn.org/dpu-serial"]` | For the initial credential path, the host API server supplies exactly one canonical serial from the verified identity. The webhook also requires exact membership in the configured group. |

For example, after authenticating the OVN workload on a DPU, the host API server sends the
following user information to the admission webhook.

```yaml
username: spiffe://example.org/dpu/abc123/ovnkube-node
groups:
  - ovn:dpu
  - system:authenticated
extra:
  k8s.ovn.org/dpu-serial:
    - abc123
```

The operator configures three parts of this example.

- **Trust domain.** `example.org` names the SPIFFE trust domain whose workload identities the host
  cluster accepts.
- **Subject format.** Within that domain, the operator chooses `/dpu/<serial>/ovnkube-node` as the
  naming pattern for the OVN workload. Each DPU's signed identity contains its own hardware serial
  in that position. The host API server extracts `abc123` from this verified subject and passes it
  to the webhook in `extra`.
- **Dedicated group.** The operator configures the host API server to assign `ovn:dpu` to verified
  workloads matching that pattern and sets `global.dpuWorkloadGroup` to the same name. DPUs share
  the group, and the webhook uses each DPU's serial to identify its bound host. Kubernetes adds
  `system:authenticated` automatically for authenticated callers.

#### First credential option: operator-managed SPIFFE/SPIRE

SPIFFE defines the workload identity. SPIRE is one way to verify the device and workload and issue that
identity. The operator must ensure that only the OVN workload on the enrolled DPU can obtain a credential
for that DPU's serial. A serial is an identifier that others can read. Knowing it is insufficient evidence
for enrollment.

The operator delivers a short-lived signed token for the host API to the DPU workload and rotates it.
There are two ways to supply that token.

- **Use the JWT-SVID directly.** The Kubernetes JWT authenticator requires an `iss` claim, which is
  optional in a JWT-SVID. Set `jwt_issuer` on the SPIRE Server to the same HTTPS URL configured as
  `issuer.url` in the host API server's `AuthenticationConfiguration`. Make the OIDC discovery document
  and public signing keys available to the API server. The document must identify the same issuer and
  give the URL for its keys in `jwks_uri`. SPIRE's OIDC Discovery Provider can serve both.
- **Use a token exchange.** If SPIRE issues JWT-SVIDs without `iss`, an operator-managed exchange can
  verify the SVID and issue a token for the host API that preserves the verified device and workload
  identity. Configure the host API server to trust the exchange's issuer.

For either path, the API server must validate the signature, issuer, audience and lifetime, then
validate the whole workload subject before mapping it to a username, the dedicated group and one
serial. For instance, the mapping
above accepts the OVN workload identity in the operator's DPU trust domain. Assigning that group to every
workload in the trust domain would give unrelated workloads DPU permissions.

OVN-Kubernetes consumes the rotating token through the existing `global.dpuHostClusterK8sTokenFile`
setting. The operator makes the file available to the container and supplies the host API endpoint and CA.
The OVN-Kubernetes chart has no dependency on a SPIRE server, agent or particular injector. An operator
can verify the mapping with `kubectl auth whoami -o yaml` against the host API using the DPU credential.

### Implementation Details

#### Separate the two writers

Give the DPU-host agent and the remote DPU workload separate roles and bindings in the host cluster.
Keep the existing full-mode node identity. The host agent bootstraps with its local kubelet credential
and obtains a certificate for `system:ovn-node-dpu-host:<node>` in `system:ovn-node-dpu-hosts`.
The CSR approver checks that the requesting kubelet owns the named Node. Renewal uses the host certificate.

The service account that runs the DPU Pod belongs to the DPU cluster. Its local API token can be left
unmounted. Startup and explicit cleanup must both use the credential and CA for the **host** API server.
Grant each agent only the API permissions it needs to carry out its responsibilities for the enabled features.

#### Publish the binding

Kubelet registers the Node without a DPU serial. Only the authenticated host agent may add, change or
remove the serial on its own existing Node. Extend the host control plane's Node annotation ownership
policy to enforce this rule on both `nodes` and `nodes/status`, even when the identity webhook is
disabled. Other writers can continue to report ordinary status while preserving the serial.

When publication is enabled, the host agent resolves its gateway interface and reads the serial from
the read-only PCI Vital Product Data. For a virtual function it reads the parent physical function.
Use the `DPUOps` interface for serial discovery so the simulator can supply a test serial.
Normalize the hardware value to lowercase, compare it with the stored annotation, and patch
`nodes/status` only when they differ. Use the Node resource version and retry on conflict.

The hardware is read once per host-agent startup. Replacing a physical card requires shutting down the
host. If discovery fails, the agent attempts to clear a stale binding and reports a startup failure.
A recreated Node has a new UID and starts without the serial annotation, even if it reuses the worker
name. If the DPU-host agent starts again, it republishes the binding. If the agent is still running
from before the deletion and the annotation is missing, restart the DPU-host agent on that worker.
Admission rejects protected DPU writes for that host until the agent republishes the serial.

#### Authorize the object and the fields

Kubernetes RBAC grants the verbs that each agent needs. For callers in the DPU workload group, the
API server sends each covered write to a dedicated validating webhook to check the DPU's serial.
For Nodes, Pods and UplinkStates, the webhook also checks which fields the caller may write.

| Resource | How admission identifies the host | What the agents may change |
| --- | --- | --- |
| Node | For a DPU update, compare the authenticated serial with the serial on the **stored** Node. The host certificate names its own Node. | The host publishes its binding and host-side networking annotations. The DPU writes its gateway, encapsulation and chassis annotations, subject to existing value checks. Neither agent can use its networking permissions to change arbitrary Node status. |
| Pod | For a DPU update, read the current Node named by the **stored** Pod's `spec.nodeName`. The Pod must already be scheduled there. For a host-agent update, the `/pod` webhook requires the node name in the host certificate to match `spec.nodeName` on both the stored and proposed Pod. | The host writes connection details and the DHCP entry for a selected secondary localnet attachment. The DPU writes connection status and its own network entries. Each preserves entries owned by the other agent or cluster manager. |
| UplinkState | Read the Node named by `spec.nodeName` on create and by the stored object's `spec.nodeName` on update or delete. Validate the canonical name for the Uplink and Node. | The owning host and its bound DPU can maintain their UplinkState. Preserve the existing rules for immutable identity fields, owner references, finalizers and garbage collection. |
| DPU health Lease | For every Lease create or update from the DPU group in the host cluster's OVN namespace, `/dpu/lease` takes the host Node name from the request name `ovn-dpu-<host-node-name>`. It reads that Node and checks the DPU's serial against the current binding. | The DPU can create or update its bound host's heartbeat. The webhook rejects other Lease names and heartbeats for other hosts. The host agent uses its own credentials to initialize and monitor its Lease. |

When either agent updates the Pod's `k8s.ovn.org/pod-networks` annotation, the webhook compares the
old and new entries to verify that the agent preserved fields owned by other writers. It rejects
malformed data, including JSON `null`, because it needs a JSON object to compare the entries.

**Example of a host reporting a DHCP lease**

Suppose a Pod requests a secondary attachment named `blue`.
When the host agent reports the lease, the webhook checks that the stored Pod requested `blue` and
that its NetworkAttachmentDefinition (NAD) configures a secondary localnet network with DHCP. If the
Pod requested `blue` twice, the webhook checks which attachment the entry refers to. The host can
record the lease for that attachment. If the same update also changes an address allocated by the
cluster manager on another network, the webhook rejects the entire update.

The DPU routes use `failurePolicy: Fail`. A missing binding, a failed Node lookup, a missing or
ambiguous serial, or a serial mismatch denies the request. This applies to status-only updates and
to Pods running the identity webhook itself. Keep the existing bootstrap exemption for the DaemonSet
controller and kubelet so they can restore the webhook when all replicas are down. Existing full-mode
UplinkState update and delete checks continue to run inside the API server. These ownership decisions
use Kubernetes objects and apply independently of local or shared gateway mode.

### Testing Details

- **Unit tests** cover certificate bootstrap and renewal, PCI discovery through a physical or virtual
  function, serial normalization, and conflict retries. Admission tests cover the allowed writers,
  repeated NAD selections and malformed annotations.
- **API tests** use a real API server and a test signing key to exercise JWT validation, claim mapping,
  RBAC and admission together. Test two signed identities in the same group with different serials.
  Check status-only writes, webhook downtime and binding replacement. For health Leases, verify that
  the bound DPU can create and renew its heartbeat, that a peer cannot do either, and that the bound
  DPU cannot create an unrelated Lease in the OVN namespace. With the DPU webhook unavailable, verify
  that DPU writes fail and the host agent can still initialize its Lease. Render the full, DPU-host
  and DPU Helm profiles with identity both enabled and disabled where supported.
- **End-to-end and cross-feature tests** extend the two-cluster DPU simulator lane with distinct device
  serials and credentials. Bring up a Pod, exercise localnet DHCP and UplinkState, and verify that the
  second DPU cannot update the first worker's objects. Exercise Node deletion and re-registration,
  token rotation and webhook recovery. Keep the existing full-mode and service-account scenarios.

### Documentation Details

Update the DPU installation guide with the host and DPU cluster settings, an example JWT mapping,
credential-file delivery requirements, and the migration sequence below. Extend the node identity
guide with the writer rules and examples of diagnosing a rejected request. An operator should be able
to compare the authenticated group and serial with the host's Node annotation without exposing a token.

## Risks, Known Limitations and Mitigations

- **Who can vouch for the hardware.** This design trusts the host to report its attachment and the
  issuer to enroll the correct workload. Each canonical serial must identify one DPU and be bound to
  one host in the cluster. A compromised host could publish another DPU's serial on its own Node.
  That would authorize the genuine DPU on the misreporting host. The host would still need the other
  DPU's credential to act as that DPU. Admission checks the target Node only. Operators should verify
  uniqueness before enabling enforcement and when moving cards.
- **Replacement and retirement.** A serial change affects subsequent admission checks once the new
  binding is stored. If the host cannot contact the API server to clear an old binding, it can remain
  usable. Retire the old workload's credentials and verify the new binding before returning the worker
  to service. A stolen bearer token can be used until it expires or the API server stops accepting it.
- **Heartbeat availability.** When DPU health monitoring is enabled, a webhook outage prevents the
  DPU from renewing its Lease. If the Lease expires, the host CNI rejects `ADD` requests and reports
  the DPU as unavailable on `STATUS`.
- **Other permissions.** DPUs watch resources across the host cluster. Operators must also account
  for any additional RBAC bindings they grant to these identities.
- **Hardware support.** Each host records the hardware serial of one attached DPU on its Node.
  The host must be able to read that serial in a supported format. Supporting multiple independently
  managed DPUs on the same host would require a future enhancement to record each DPU's serial and
  define which networking data each DPU may update.

## OVN-Kubernetes Version Skew

This feature targets a future OVN-Kubernetes version. Install the new host control-plane policy and
webhook before enabling per-DPU credentials. Dedicated DPU webhook paths make mixed-version behavior
predictable: an old replica cannot serve the new path, so the API server rejects that write during
rollout. Wait for all replicas and for the admission configuration on every host API server before
assigning the workload group to DPUs.

## Backwards Compatibility

Serial publication and per-DPU credentials are opt-in. Full-mode nodes keep their existing certificate
format and admission rules. Once the host cluster installs the admission policy, only the DPU-host
agent may set or change `k8s.ovn.org/dpu-serial` on its own registered Node. This rule also applies
when serial publication is disabled. If any Nodes already have this annotation, verify that each value
matches the attached DPU before enabling per-DPU authorization. The proposal changes API authorization
and leaves packet forwarding unchanged.

Schedule a maintenance window when migrating DPUs that use the shared service account. After the
identity webhook is enabled, those DPUs may be unable to report Pod connection status until they
switch to their individual credentials.

1. Install the split roles. If keeping service-account authentication, provision the dedicated DPU
   account's host-cluster credential before retiring the old shared node account credential.
2. Enable host certificates and serial publication. Verify the serial on every participating host
   against inventory and check for duplicates.
3. Configure the single DPU group and deploy its RBAC bindings and validating webhooks. Once every
   API server enforces the rules, enable the issuer mapping, deliver the individual credentials and
   verify that each DPU can update its own host. Remove the former shared credential and its obsolete grants.
4. For rollback, first withdraw group authorization or remove the DPU role bindings and account for
   still-valid credentials. Restore the intended service-account configuration in the maintenance window
   before removing the admission rules that protected the group.

## Alternatives

**Authorize DPUs by group membership alone.** The webhook could allow members of `ovn:dpu` to update
specific fields, such as Pod connection status. This would allow any DPU in the group to report
connection status for a Pod on any worker.

**Future option: an X.509 client certificate for each DPU.** Operators without SPIFFE/SPIRE could use
a signed client certificate whose subject Common Name identifies the DPU by its hardware serial. For
example, the Common Name could be `abc123`, or a reserved form such as `ovn-dpu:abc123` to avoid
username collisions. A renewed certificate for that DPU would still carry `abc123` in its Common Name.
The webhook would compare that hardware serial with `k8s.ovn.org/dpu-serial` on the host Node.
The Organization would identify the dedicated DPU group. The host API server would verify the
certificate through its trusted client CA and expose the Common Name as
`userInfo.username` and the Organization as a group. Kubernetes' client certificate authenticator
does not automatically populate the serial extra used by the JWT path. A future implementation would
need to recognize the chosen certificate username convention within that group and pass the resulting
serial to the same host and field ownership checks. The operator would have to reserve that username
and group combination across all authenticators that the API server trusts. A JWT with a missing
serial must still fail its own checks.

One enrollment design would have the DPU generate its private key locally and sign a certificate
signing request (CSR). The host would verify that the specific public key belongs to its attached
device and endorse that request for the current Node UID. A challenge exchanged through a VF is one
suggestion. Its hardware support and its ability to bind a fresh response to that exact key still
need validation. A CSR approver could then verify the endorsement, serial, requested group and
client usages. A signer trusted by the host API server would issue the certificate. A serial written
in a CSR alone cannot establish which device generated the key. Device enrollment, client certificate
issuance and renewal, and support for this username format are potential future work.

## References

- [Launching OVN-Kubernetes with DPUs](../installation/launching-ovn-kubernetes-with-dpu.md)
- [OVN-Kubernetes node identity](../features/infrastructure-security-controls/node-identity.md)
- [DPU gateway interface selection](../features/hardware-offload/dpu-gateway-interface.md)
- [OKEP-5674, DPU Healthcheck](okep-5674-dpu-healthcheck.md)
- [Kubernetes authentication and credential mapping](https://kubernetes.io/docs/reference/access-authn-authz/authentication/)
- [Kubernetes certificate signing requests](https://kubernetes.io/docs/reference/access-authn-authz/certificate-signing-requests/)
- [SPIFFE JWT-SVID specification](https://github.com/spiffe/spiffe/blob/main/standards/JWT-SVID.md)
- [SPIRE Server configuration](https://github.com/spiffe/spire/blob/main/doc/spire_server.md)
- [SPIRE OIDC Discovery Provider](https://github.com/spiffe/spire/blob/main/support/oidc-discovery-provider/README.md)
