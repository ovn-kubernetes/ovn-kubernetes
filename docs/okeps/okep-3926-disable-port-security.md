---
description: Disable MAC spoof protection on secondary networks for nested virtualization and NFV.
---

# OKEP-3926: Disable MAC Spoof Protection on Secondary Networks

* Issue: [#3926](https://github.com/ovn-kubernetes/ovn-kubernetes/issues/3926)

## Problem Statement

OVN-Kubernetes enforces port security on logical switch ports as follows:

- **Primary network**: MAC and IP anti-spoofing protection is always enabled on all ports.
- **Secondary networks**: MAC anti-spoofing protection is always enabled on all ports. IP
  anti-spoofing protection is enabled when IPAM is active and disabled when `ipam.mode` is
  `Disabled` (since no IPs are assigned).

There is currently no way to disable MAC-level port security on secondary networks. This
prevents legitimate use cases where traffic from multiple MAC addresses must traverse a
single OVN logical switch port, such as nested virtualization or NFV workloads. The bridge
CNI already supports `macspoofchk` for secondary networks, but OVN secondary networks lack
equivalent capability, forcing users who need this flexibility to choose alternative network
backends.

## Goals

- Provide a per-network configuration option to disable MAC spoof protection on IPAM less OVN
  secondary networks on layer2 and localnet topologies to achieve feature parity with the bridge
  CNI's `macspoofchk` capability.
- Enable unknown MAC address delivery.
- Avoid using ARP/NDP flooding as much as possible when MAC spoof protection is disabled.
- Support configuration through the NAD JSON, UserDefinedNetwork (UDN) and
  ClusterUserDefinedNetwork (CUDN) CRD APIs only.

## Non-Goals

- Disabling MAC spoof protection on the default cluster network - or any namespace primary
  network. The security implications of removing MAC/IP spoofing protection on the cluster's
  primary network are too significant.
- Per-pod granularity for MAC spoof protection settings. The configuration knob is per-network;
  all pods attached to a given network share the same MAC spoof protection posture.
- Layer3 topology support. Layer3 uses router-based forwarding where port security has different
  semantics and the concept of "unknown L2 addresses" does not apply.
- Replacing or modifying the existing `ipam.mode: Disabled` behavior, which already disables
  IP-level port security as a side effect.
- Replacing or modifying the existing `ipam.mode: Enabled` behavior, which already enables
  IP-level port security as a side effect.
- MAC learning or dynamic FDB management at the OVN-Kubernetes level; OVN manages its own FDB
  natively.

## Future Goals

- **Per-attachment MAC spoof protection granularity**, probably added via a new `WorkloadOptOut`
  mode. MAC spoof protection stays enabled by default on the network, but individual pods may
  opt out. The admin controls whether the network permits overrides; the annotation is the
  per-pod opt-in signal. This follows the two-level model proven by OpenStack Neutron.
- **Per-pod allowed MAC addresses**, probably via an `AllowList` mode. This will allow workloads
  to declare additional permitted MAC addresses without fully disabling MAC spoof protection.
- Both extensions are non-breaking enum additions to the existing `MACSecurityConfig` struct.

## Introduction

### OVN Port Security

In OVN, every `Logical_Switch_Port` has a `port_security` column. When populated, it restricts
traffic in two ways:

1. **Ingress (into the logical switch from the workload attached port)**: Only frames whose
   source MAC address (and optionally source IP) match the `port_security` entry are accepted.
   All other frames are dropped.
2. **Egress (from the logical switch to the workload attached port)**: Only frames whose
   destination MAC matches the `port_security` entry are delivered.

OVN-Kubernetes currently sets `port_security` to `"<MAC> <IP1> <IP2>..."` for every pod's LSP,
matching the pod's assigned MAC and IP addresses. This effectively prevents pods from sending or
receiving traffic with any other MAC or IP identity — a sensible default for most workloads.

However, this default breaks scenarios where a single pod legitimately needs to handle traffic
with multiple MAC addresses, such as when the pod runs a hypervisor that bridges traffic from
nested virtual machines.

### The `unknown` Address Keyword

OVN supports an `unknown` keyword in the `addresses` column of a Logical Switch Port. When a
logical switch processes a unicast Ethernet frame whose destination MAC address is not found in
any port's `addresses` column, it delivers the frame to every port whose `addresses` include
`unknown`.

This mechanism is essential for nested virtualization: the hypervisor inside the pod bridges
traffic from VMs whose MAC addresses are not known to OVN. Without `unknown`, unicast frames
destined for those VM MAC addresses would be silently dropped by the logical switch.

### FDB Lookup for unknown MAC Addresses

For frames destined to unknown MAC address (destination MAC not matching port MAC),
OVN uses the Forwarding Database (FDB) before flooding the frame to all `unknown` ports:
- If a MAC-to-port association exists, the frame is sent the associated port.
- If no association exists, the frame is sent to all `unknown` ports (flooding).

### Existing Port Security Behavior with IPAM Disabled

The `IPAMConfig` in the UDN/CUDN CRD API already documents:

> *"By disabling IPAM, IP port security will also be disabled for interfaces attached to this network."*

When `ipam.mode` is set to `Disabled`, OVN-Kubernetes assigns only MAC addresses and provides
layer 2 communication. Since no IP addresses are assigned, IP-level port security cannot be
enforced. However, **MAC-level port security remains active**: the LSP still restricts traffic
to the assigned MAC address. The feature proposed in this OKEP goes further by also disabling
MAC-level port security and enabling `unknown` address handling.

`macSecurity.mode: Disabled` requires `ipam.mode: Disabled`.

### Bridge CNI Parity

The [bridge CNI plugin](https://www.cni.dev/plugins/current/main/bridge/) supports a
`macspoofchk` boolean in the NAD configuration. When set to `false`, nftables/iptables rules
that prevent MAC spoofing are not installed, allowing pods to send traffic with arbitrary source
MAC addresses.

OVN-Kubernetes secondary networks should offer equivalent functionality. Users who currently use
the bridge CNI solely because of `macspoofchk` support should be able to migrate to OVN secondary
networks without losing this capability.

## User-Stories/Use-Cases

### Definition of personas
- **Admin** - the cluster administrator who creates and manages secondary networks.
- **User** - a non-admin user who deploys workloads on secondary networks.
- **VM operator** - an administrator or user running virtual machines via KubeVirt.

### Story 1: KubeVirt Nested Virtualization with Bridged Networking

As a VM operator running [KubeVirt](https://kubevirt.io/), I want to disable MAC spoof
protection on a secondary OVN layer2 network so that VMs running inside VMs can use bridged
networking with their own MAC addresses, enabling those nested VMs to communicate directly on the
L2 segment.

**Example scenario:** A KubeVirt VM is in turn running virtualization workloads. Without disabling
MAC spoof protection, OVN drops the frame because the nested VM source MAC does not match the
outer VM LSP's `port_security` entry. With MAC spoof protection disabled, the frame is accepted
and forwarded on the logical switch.

Additionally, other pods (or VMs) on the same L2 network need to send unicast traffic to the nested
VM. Without `unknown` in the addresses column, the logical switch has no port to deliver these
frames to, since the nested VM's MAC is not in any port's `addresses`. With `unknown` addresses and
FDB lookups, the switch learns the association between the nested VM's MAC and the hosting pod's
LSP, and delivers subsequent unicast frames directly.

### Story 2: Network Function Virtualization (NFV)

As a network engineer deploying virtual network functions (VNFs) in Kubernetes, I want to run
firewalls, load balancers, or routers on a secondary OVN network that need to forward traffic
with different source and destination MAC addresses, so that the VNF can operate as a transparent
L2 bridge or as a router performing MAC rewriting.

**Example scenario:** A pair of VMs runs keepalived for high availability on a secondary OVN
layer2 network. The active VM owns a virtual IP and virtual MAC address (e.g., a VRRP/CARP MAC
`00:00:5e:00:01:XX`). It sends gratuitous ARPs and responds to traffic using the virtual MAC.
Port security would drop these frames because the virtual MAC does not match the VM pod's
assigned MAC.

### Story 3: Lab and Test Environment L2 Flexibility

As a developer running a test lab in Kubernetes, I want to attach pods to an OVN layer2
secondary network without MAC restrictions so that I can test L2 protocols (LACP, STP, LLDP, or
custom discovery protocols) that require sending and receiving frames with arbitrary MAC
addresses.

### Story 4: Multi-VM Bridged Networking with Unicast Reachability

As a VM operator, I want multiple VMs behind a single pod's OVN port to be individually
reachable by their MAC addresses on the layer2 network, so that other workloads on the same
network can send unicast traffic to specific VMs without flooding.

**Example scenario:** A pod runs three VMs, each with a distinct MAC address. Another pod on the
same L2 secondary network sends a unicast frame to one of those VMs by MAC.
OVN uses the FDB and learns the MAC-to-port association and delivers the frame directly to the hosting
pod's LSP, rather than flooding it to all `unknown` ports on the switch.

### Story 5: VM Bridging Between Localnet and Layer2 Overlay Networks

As a VM operator, I want to run a VM that acts as a network bridge between an OVN localnet
secondary network and an OVN layer2 overlay secondary network, forwarding traffic between the
two segments. The bridging VM has interfaces on both networks and relays frames with MAC
addresses that differ from its own assigned MACs. Without disabling MAC spoof protection, the
relayed frames are dropped on both networks because their source MACs don't match the VM pod's
LSP `port_security` entries.

## Proposed Solution

### Summary

Introduce a per-network `macSecurity` configuration sub-struct with a `mode` enum
discriminator that, when set to `Disabled`:

1. Leaves the `port_security` column empty on all LSPs attached to the network.
2. Appends `unknown` to the `addresses` column of each LSP.

The `macSecurity` sub-struct with a `mode` enum discriminator follows the established CRD
pattern used by `VLANConfig` (mode + sub-struct) and `IPAMConfig` (mode + lifecycle).

### API Details

#### NAD JSON Configuration

Add one field to the `NetConf` struct:

```json
{
    "cniVersion": "0.3.1",
    "type": "ovn-k8s-cni-overlay",
    "netAttachDefName": "kubevirt/nested-virt-net",
    "topology": "layer2",
    "name": "nested-virt-net",
    "macSecurityMode": "Disabled"
}
```

The field is optional and defaults to `"Enabled"` (MAC spoof protection enabled, preserving
current behavior). It accepts the values `"Enabled"` and `"Disabled"`. It is valid on `layer2`
and `localnet` topologies only, requires `ipam.mode` to be `Disabled` (i.e., subnets must not be
specified), and the network role must be `"secondary"`. Setting it on a `layer3` topology or
with IPAM enabled results in a validation error.

#### user-defined network CRDs

Add a `macSecurity` sub-struct with a `mode` enum discriminator to `Layer2Config` in both
the UserDefinedNetwork and ClusterUserDefinedNetwork CRD APIs, and to `LocalnetConfig`
in the CUDN CRD API. Localnet topology remains CUDN-only. This follows the pattern established by
[OKEP-5085](okep-5085-localnet-api.md) for extending the CUDN CRD and the discriminated
union pattern used by `VLANConfig` and `IPAMConfig`.

**Layer2 examples:**

```yaml
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: kubevirt-l2-net
spec:
  namespaceSelector:
    matchLabels:
      purpose: kubevirt
  network:
    topology: Layer2
    layer2:
      role: Secondary
      ipam:
        mode: Disabled
      macSecurity:
        mode: Disabled
```

```yaml
apiVersion: k8s.ovn.org/v1
kind: UserDefinedNetwork
metadata:
  name: kubevirt-l2-net
  namespace: blue
spec:
  topology: Layer2
  layer2:
    role: Secondary
    ipam:
      mode: Disabled
    macSecurity:
      mode: Disabled
```

**Localnet example:**

```yaml
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: provider-net
spec:
  namespaceSelector:
    matchLabels:
      tenant: blue
  network:
    topology: Localnet
    localnet:
      role: Secondary
      physicalNetworkName: physnet1
      ipam:
        mode: Disabled
      macSecurity:
        mode: Disabled
```

#### CRD Field Definition

New type definitions:

```go
// MACSecurityMode defines the MAC spoof protection enforcement mode for logical switch ports.
// +kubebuilder:validation:Enum=Enabled;Disabled
type MACSecurityMode string

const (
	// MACSecurityModeEnabled restricts traffic on logical switch ports to the assigned
	// MAC (and IP, when IPAM is enabled) addresses. This is the default behavior.
	MACSecurityModeEnabled MACSecurityMode = "Enabled"

	// MACSecurityModeDisabled removes MAC spoof protection restrictions and enables unknown MAC
	// address handling via the OVN `unknown` address keyword.
	MACSecurityModeDisabled MACSecurityMode = "Disabled"
)

// MACSecurityConfig configures MAC spoof protection behavior on logical switch ports attached
// to this network.
// +union
type MACSecurityConfig struct {
	// Mode controls the MAC spoof protection enforcement posture.
	// `Enabled` (default) restricts traffic to assigned addresses.
	// `Disabled` removes all MAC spoof protection restrictions and enables unknown MAC address
	// handling for nested virtualization and NFV use cases.
	// Only `Disabled` requires ipam.mode to be Disabled.
	// +kubebuilder:default=Enabled
	// +kubebuilder:validation:Required
	// +required
	// +unionDiscriminator
	Mode MACSecurityMode `json:"mode"`
}
```

For both `Layer2Config` and `LocalnetConfig`:

```go
// MACSecurity configures MAC spoof protection behavior on logical switch ports attached to this
// network. When omitted, MAC spoof protection defaults to Enabled (the current default behavior).
// Only applicable to Secondary role networks on UserDefinedNetwork and
// ClusterUserDefinedNetwork resources, for their supported topologies.
// +optional
MACSecurity *MACSecurityConfig `json:"macSecurity,omitempty"`
```

#### CRD Validation Rules

The following CEL validations should be added for both UDN and CUDN resources, for their
supported topologies:

- `macSecurity.mode: Disabled` is only allowed when `role` is `Secondary`:
  ```text
  rule: "!has(self.macSecurity) || self.macSecurity.mode != 'Disabled' || self.role == 'Secondary'"
  message: "macSecurity.mode Disabled is only supported for Secondary networks"
  ```

- `macSecurity.mode: Disabled` requires `ipam.mode` to be `Disabled`:
  ```text
  rule: "!has(self.macSecurity) || self.macSecurity.mode != 'Disabled' || (has(self.ipam) && has(self.ipam.mode) && self.ipam.mode == 'Disabled')"
  message: "macSecurity.mode Disabled requires ipam.mode to be Disabled"
  ```

- `macSecurity.mode` is immutable after creation (changing MAC spoof protection on a live
  network requires reconfiguring all existing LSPs; this can be relaxed in a future iteration):
  ```text
  rule: "!has(oldSelf.macSecurity) || (has(self.macSecurity) && oldSelf.macSecurity.mode == self.macSecurity.mode)"
  message: "macSecurity.mode is immutable after creation"
  ```

  > **Note:** The existing CRD definitions already enforce full immutability at the parent
  > struct level (`self == oldSelf` on `Layer2Config` and `LocalnetConfig`). The per-field
  > CEL rule above provides defense-in-depth and will become the primary constraint if
  > parent-level immutability is relaxed in a future iteration to allow other fields to be
  > updated independently.

#### NAD Generation from CRD

The user-defined resource controller that generates NADs from CRD specs must translate the
`macSecurity.mode` field to the NAD JSON config `macSecurityMode` field, following the
same pattern used for other fields like `physicalNetworkName`, `allowPersistentIPs`, etc.
When `macSecurity` is omitted in the CRD, the NAD should either omit `macSecurityMode`
or set it to `"Enabled"` (both are equivalent).

#### Interaction with IPAM Mode

| IPAM Mode  | macSecurity.mode    | MAC Port Security | Unknown Addresses | Notes                                |
|------------|---------------------|-------------------|-------------------|--------------------------------------|
| `Disabled` | `Enabled` (default) | Enabled           | Disabled          | MAC-only security, no IPs assigned   |
| `Disabled` | `Disabled`          | Disabled          | Enabled           | Full L2 flexibility, no restrictions |

#### Future: Per-Attachment MAC Spoof Protection

The `MACSecurityMode` enum is intentionally extensible. A future `WorkloadOptOut` mode is
the anticipated path for per-attachment MAC spoof protection granularity, following the
two-level model proven by OpenStack Neutron where a network-level default can be overridden
per port.

With `macSecurity.mode: WorkloadOptOut`, MAC spoof protection remains enabled by default on
all LSPs attached to the network, but individual pods may opt out via a pod annotation (e.g.,
`k8s.ovn.org/mac-security-override`). The annotation is only honored on networks where
the cluster admin has explicitly set `WorkloadOptOut`; on `Enabled` or `Disabled` networks
the annotation has no effect. This preserves the admin as the sole decision-maker: the admin
controls whether the network permits overrides, while the annotation is just the opt-in
signal per attachment.

This mode addresses mixed-role networks where a small number of specialized pods (virtual
routers, nested hypervisors, keepalived pairs) need MAC freedom while the remaining pods
benefit from anti-spoofing protection. Without per-attachment granularity, the admin must
either disable MAC spoof protection for all pods or create separate networks for different
security postures.

The same per-attachment mechanism provides the natural integration point for a future
`AllowList` mode with per-pod `allowedMACs`. Rather than fully disabling MAC spoof protection,
a pod annotation could declare additional MAC addresses to append to the LSP's `port_security`
column (e.g., `k8s.ovn.org/allowed-addresses: '{"net": ["00:00:5e:00:01:01"]}'`). OVN's
`port_security` column natively accepts multiple MAC entries per LSP, so this maps directly
to the underlying data model.

Both extensions — `WorkloadOptOut` and `AllowList` — can be added as non-breaking enum
additions to the existing `MACSecurityConfig` struct. The initial `Enabled`/`Disabled` API
proposed in this OKEP is forward-compatible with these future modes.

### Implementation Details

#### OVN Logical Topology

The following diagram illustrates how MAC spoof protection affects traffic flow:

```
 Pod A (VM with MAC fa:16:3e:aa:bb:cc)
   |
   | veth pair
   |
 OVS Bridge (br-int)
   |
   | OVN LSP (port_security: [] if macSecurity.mode: Disabled)
   |          (addresses: ["0a:58:...", "unknown"])
   |
 OVN Logical Switch (L2 secondary network)
   |
   | OVN LSP for Pod B
   |
 OVS Bridge (br-int)
   |
 Pod B (can send unicast to fa:16:3e:aa:bb:cc via FDB)
```

When `macSecurity.mode` is `Enabled` (default), the LSP has:
- `addresses: ["0a:58:c0:a8:01:03"]`
- `port_security: ["0a:58:c0:a8:01:03"]`
- No `unknown` in addresses

When `macSecurity.mode` is `Disabled` (requires `ipam.mode: Disabled`), the LSP has:
- `addresses: ["0a:58:c0:a8:01:03", "unknown"]` (MAC only, no IP — IPAM is disabled)
- `port_security: []` (empty)

### Testing Details

#### E2E Tests

- Create a secondary layer2 network with `macSecurity.mode: Disabled`.
- Deploy two pods on the network.
- From pod A, send traffic with a spoofed source MAC address.
- Verify pod B receives the traffic (it would be dropped without the feature).
- Repeat for localnet topology.
- Test with both UserDefinedNetwork and ClusterUserDefinedNetwork CRDs for layer2,
  and ClusterUserDefinedNetwork for localnet (not just raw NAD).

#### Cross Feature Testing

- Verify that `allowPersistentIPs` and `macSecurity.mode: Disabled` are mutually exclusive:
  `allowPersistentIPs` requires IPAM enabled (to assign and persist IPs across live migrations),
  while `macSecurity.mode: Disabled` requires `ipam.mode: Disabled`. Validation should reject
  user-defined network CRDs that specify both.

### Documentation Details

- Update `docs/features/multiple-networks/multi-homing.md` with the new configuration option
  for layer2 and localnet topologies, including usage examples.
- Add this OKEP to `mkdocs.yml` under the OKEPs navigation section.

## Risks, Known Limitations and Mitigations

1. **Security risk from disabled MAC spoof protection**: Disabling MAC spoof protection allows
   any pod on the network to send traffic with arbitrary MAC and IP addresses, enabling MAC
   spoofing, ARP spoofing/poisoning (allowing MITM attacks on the L2 segment), and potentially
   IP spoofing attacks.
   - **Mitigation**: The feature is opt-in, per-network, restricted to secondary networks with
     `Secondary` role only. The default remains secure (MAC spoof protection is enabled). 
     Administrators deploying this feature should use encrypted transport on networks with MAC
     spoof protection disabled when sensitive traffic is present.

2. **Broadcast storm risk with unknown addresses**: Adding `unknown` to LSP addresses means
   unicast frames for unknown MACs may be delivered to all `unknown` ports, which can create
   traffic amplification.
   - **Mitigation**: OVN performs FDB lookup for unicast frames destined to MAC addresses not
     found in any port's `addresses` column. 
     Flooding to all `unknown` ports occurs only when no FDB association exists. 
     After OVN learns the MAC-to-port mapping from observed source traffic, subsequent frames are
     delivered directly.

3. **Immutability constraint**: The field is immutable after creation in the initial
   implementation, meaning administrators cannot toggle MAC spoof protection on an existing
   network.
   - **Mitigation**: This is a deliberate simplification. Toggling MAC spoof protection on a live
     network would require updating all existing LSPs atomically. This can be relaxed in a
     future iteration once the reconciliation logic is proven.

## OVN-Kubernetes Version Skew

This feature is planned for introduction in the next OVN-Kubernetes release.

No special version skew handling is required: the feature is a per-network configuration option.
Controllers running older versions that do not recognize the `macSecurity` sub-struct will
ignore the field (it defaults to `Enabled`), and existing networks will continue to function
with MAC spoof protection enabled.

## Backwards Compatibility

- The `macSecurity` sub-struct is optional. When omitted, the default behavior is `Enabled`,
  preserving the current behavior of enforcing port security on all LSPs.
- The NAD JSON config `macSecurityMode` field is additive and optional. Existing NAD
  configurations without the field continue to work identically.
- The CRD field is an optional pointer with nil default. Existing UserDefinedNetwork and
  ClusterUserDefinedNetwork resources are unaffected. Both resources can opt in to
  `mode: Disabled` on supported secondary networks with `ipam.mode: Disabled`.
- No migration or upgrade steps are required.

## Alternatives

### Alternative 1: Two Separate Knobs (PR #4377 Original Design)

The original implementation in [PR #4377](https://github.com/ovn-kubernetes/ovn-kubernetes/pull/4377)
proposed two independent boolean fields:
- `disablePortSecurity`: controls the `port_security` column on LSPs.
- `enableL2Unknown`: controls whether `unknown` is added to `addresses` (the original PR also
  set `force_fdb_lookup`, which is no longer proposed — see Alternative 7).

**Why rejected:** There is no identified use case for controlling these behaviors independently.
If MAC spoof protection is disabled (allowing arbitrary source MACs), the network must also handle
`unknown` destination MACs — otherwise, return traffic to spoofed MAC addresses would be dropped.
Conversely, enabling `unknown` addresses without disabling MAC spoof protection is contradictory:
the port would accept traffic for unknown MACs but still enforce source MAC restrictions.

Two independent booleans create a 2x2 configuration matrix where two of the four states are
invalid or nonsensical. A single consolidated knob eliminates this confusion.

### Alternative 2: Per-Pod Annotation

Instead of a per-network setting, MAC spoof protection could be controlled via a per-pod
annotation (e.g., `k8s.ovn.org/allow-mac-spoofing: "true"`).

**Why rejected:**
- **Security**: Any pod (or user with pod-create access) could potentially set the annotation,
  widening the attack surface. A per-network setting requires permission to configure the
  namespace-scoped UDN or cluster-scoped CUDN resource, rather than just pod-create access.
- **Consistency**: The bridge CNI's `macspoofchk` is per-network, and OVN-Kubernetes should
  follow the same granularity for consistency.
- **Semantics**: MAC spoof protection is a property of the network infrastructure, not of
  individual workloads. A mixed network where some pods have MAC spoof protection and others
  don't creates complex and hard-to-reason-about security boundaries.
- Per-pod control could be considered as a future extension if a use case emerges.

### Alternative 3: NAD-Only (No CRD Integration)

Keep the feature in the NAD JSON configuration only, without adding a field to the UDN or CUDN CRDs.

**Why rejected:** The OVN-Kubernetes community is moving toward structured CRD APIs for network
configuration. [OKEP-5085](okep-5085-localnet-api.md) established the pattern of defining
features in the CUDN CRD with automatic NAD generation. Adding a feature only to NADs creates
a management gap where UDN- or CUDN-managed networks cannot use the feature without manual NAD editing,
which defeats the purpose of the CRD controller.

### Alternative 4: Three-Valued Enum

Instead of two modes, use a three-valued enum `macSecurity.mode: Enabled | MACOnly | Disabled`:
- `Enabled` (default): full MAC + IP port security.
- `MACOnly`: only MAC port security, no IP restrictions.
- `Disabled`: no port security at all.

**Why rejected:** This is over-engineering for the current use cases. The `MACOnly` option has
no identified user demand. The `ipam.mode: Disabled` setting already handles the case where IP
port security is not applicable (no IPs to secure). Adding a third mode increases API surface
area and testing complexity without clear benefit. It can be added later as a non-breaking
change (widening the enum validation set) if a use case emerges.

### Alternative 5: Boolean Field

Use a simple boolean field `allowUnknownAddresses: bool` directly on `Layer2Config` and
`LocalnetConfig`, defaulting to `false`.

**Why rejected:** Kubernetes API conventions discourage boolean fields because they cannot grow
to accommodate future requirements. If a third security posture is needed later (e.g., an
allow-list mode for VRRP/keepalived), a boolean requires either a second field (creating
field interaction complexity) or a breaking API change. The `macSecurity` sub-struct with a
mode enum discriminator follows the established `VLANConfig` and `IPAMConfig` patterns in the
CRD, provides a natural extension point for future modes and per-mode parameters, and costs
only marginally more boilerplate than a boolean.

### Alternative 6: `portSecurity` and `macSpoofing` Naming

Two earlier iterations of this OKEP used different field names before settling on
`macSecurity`:

1. `portSecurity` with a `mode` discriminator.
2. `macSpoofing` with a `mode` discriminator.

**Why `portSecurity` was rejected:** While "port security" accurately describes the OVN-level
mechanism being configured, it is overly broad and could imply control over IP-level
restrictions or other port-level security features beyond MAC spoofing.

**Why `macSpoofing` was rejected:** `macSpoofing` names the field after the attack the knob
protects against rather than the security posture itself. This makes the enum values read
ambiguously: `macSpoofing.mode: Enabled` could be misread as "spoofing is enabled" (i.e., the
port is vulnerable) instead of its intended meaning, "spoof protection is enabled" (i.e., the
default, secure state). `macSecurity.mode: Enabled` removes that ambiguity — it reads naturally
as "MAC security is on," which matches the field's default value and secure-by-default posture,
and `macSecurity.mode: Disabled` reads just as naturally as "MAC security is off." The
`macSecurity` name still aligns with the bridge CNI's `macspoofchk` terminology that users are
already familiar with, while removing the double-negative naming issue.

### Alternative 7: Use `force_fdb_lookup` LSP Option to optimize flooding

OVN 24.03 introduced the `force_fdb_lookup` option on logical switch ports, which was originally
considered as part of the proposed solution to reduce flooding frames destined to unknown MAC addresses
(destination MAC address not present in any port's `addresses` column), for ports set to handle unknown MACs
(`unknown` set in the port's `addresses` column).

**Why not used:** 
The `force_fdb_lookup` option does not change behavior for such packets.
OVN already performs FDB lookup for frames whose destination MAC is unknown.
Flooding to all `unknown` ports occurs only when no FDB association is found. 
Setting the `force_fdb_lookup` option adds no benefit for this use case.
Moreover, it would cause unnecessary FDB lookups for frames destined to known MACs (destination MAC match the port MAC)
which is handled by the existing flows.
Hence, omitted from the proposed solution.

## References

- Feature request issue: [#3926](https://github.com/ovn-kubernetes/ovn-kubernetes/issues/3926)
- Initial implementation PR: [#4377](https://github.com/ovn-kubernetes/ovn-kubernetes/pull/4377)
- OVN Northbound DB schema — Logical_Switch_Port table: `port_security`, `addresses` columns
  and `force_fdb_lookup` option
  ([ovn-nb man page](https://man7.org/linux/man-pages/man5/ovn-nb.5.html))
- OVN 24.03 release notes — `force_fdb_lookup` introduction:
  [NEWS](https://github.com/ovn-org/ovn/blob/main/NEWS)
- Bridge CNI `macspoofchk` documentation:
  [CNI plugins — bridge](https://www.cni.dev/plugins/current/main/bridge/)
- OKEP-5085 — Localnet API (CRD design pattern reference):
  [okep-5085-localnet-api.md](okep-5085-localnet-api.md)
- OKEP-5193 — User Defined Networks (UDN CRD API):
  [okep-5193-user-defined-networks.md](okep-5193-user-defined-networks.md)
