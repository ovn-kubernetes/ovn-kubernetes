# External Bridge (breth0) OpenFlow Design

## Introduction

OVN-Kubernetes programs OpenFlow rules on the external bridge (`breth0`)
to steer traffic between the physical network,
OVN patch ports, and the kernel (LOCAL port or a PF/VF representor on DPU
setups). This document describes the flow tables, their responsibilities,
and the design decisions behind notable flow sets.

Here, UDN means a user-defined network with the primary role. This applies
to networks defined through either `UserDefinedNetwork` or
`ClusterUserDefinedNetwork`; the network role determines this behavior.

For service-specific traffic flows, see
[Host-to-NodePort Hairpin Traffic](host-to-node-port-hairpin-trafficflow.md)
and [Service Traffic Policy](service-traffic-policy.md).

## The Shared Bridge

The external bridge (`breth0`) is common to both shared gateway and local
gateway modes. During node setup, ovnkube-node creates an OVS bridge named
`br<iface>` (e.g. `eth0` → `breth0`), moves the primary NIC into it as
an uplink port, and migrates the NIC's IP addresses and routes onto the
bridge. The host's physical IP and MAC are then shared between the kernel
and OVN — each Gateway Router's (GR) external port uses the same MAC as
`breth0`.

The key difference between gateway modes is what happens *after* traffic
leaves OVN:

- **Shared gateway** — traffic stays within the OVS datapath and exits
  directly via `breth0`.
- **Local gateway** — traffic exits OVN to the host kernel via the
  management port (`ovn-k8s-mp0`), then the host routes it out.

The OpenFlow rules on `breth0` described below apply to both modes unless
noted otherwise.

## Layer 2 Behavior

By default, `breth0` table 0 forwards packets using standard L2 switching
behavior via the `priority=0, actions=NORMAL` rule. Two higher-priority
rules handle traffic destined to the shared bridge MAC:

- **Priority 10 (fan-out)** — Rendered only when the
  `disable-udn-arp-ndp-flood` gateway option is `false`, the default (see
  [ARP/NDP Behavior](#arpndp-behavior)). When a packet arrives with
  `dl_dst=<bridgeMAC>`, it is replicated to every OVN patch port (default
  network + all primary UDN GRs). The default
  patch is processed before the UDN outputs, with NORMAL for LOCAL delivery
  kept last. The rule offers traffic destined to the node to each OVN network.

  ```text
  priority=10, table=0, dl_dst=<bridgeMAC>,
      actions=output:<patch-default>,output:<patch-udn1>,...,NORMAL
  ```

  Each patch output traverses the OVN pipeline and consumes part of OVS's
  resubmit budget for a flow translation. At high UDN counts, fan-out can
  exceed that budget before reaching every network. OVS's
  `patch_port_output()` clears errors from the peer bridge when returning
  to the external bridge, preserving accumulated datapath actions. The
  resubmit counter remains exhausted, so later patch branches still fail.
  Processing the default patch first uses this error boundary to protect
  it from later UDN branches exhausting the budget. ARP MAC
  learning does not require a datapath recirculation for this protection.
  This is specific to the patch-port fan-out path: an error that reaches
  the outer `xlate_actions()` handler clears the accumulated actions.
  It does not remove the UDN limit or isolate the default network from
  shared CPU load.

- **Priority 10 / 9 (OVN egress validation)** — For each patch port, a
  rule verifies that traffic coming from OVN has `dl_src=<bridgeMAC>`. A
  companion priority 9 rule drops traffic from patch ports with incorrect
  source MAC. These don't conflict with the fan-out rule: the egress validation
  rules match `in_port=<patch-X>` (traffic originating from OVN), while
  the fan-out rule matches `dl_dst=<bridgeMAC>` (traffic destined *to*
  the node, typically arriving from the physical port). Traffic that a UDN
  GR sends out, such as an ARP request for an external host, matches its
  egress validation rule and reaches NORMAL there. On bridges that also
  carry the default network, [no-flood](#no-flood-on-udn-patch-ports)
  keeps NORMAL's flood away from the other UDN GRs.

  ```text
  priority=10, table=0, in_port=<patch-X>, dl_src=<bridgeMAC>, actions=output:NORMAL
  priority=9,  table=0, in_port=<patch-X>, actions=drop
  ```

### ARP/NDP Behavior

Each primary UDN gateway router (GR) on the shared bridge has an external
interface that shares the node's physical IP.
Without filtering, every GR replies to ARP/NDP requests for the node IP,
creating a reply storm that floods the physical network with identical
frames. Remote nodes passively learn redundant `MAC_Binding` entries,
and `ovs-vswitchd` CPU scales linearly with the number of UDNs. In
testing, 70 CUDNs drove `ovs-vswitchd` CPU to ~400% with packet drops.

The `disable-udn-arp-ndp-flood` gateway option (default `false`, see the
[Configuration Guide](../getting-started/configuration.md#disable-udn-arpndp-flood-config))
selects one of two flow designs. ovnkube-node reads it at startup, so a
change takes effect when ovnkube-node restarts and re-renders the bridge
flows.

- **`false` (default)** — [Default ARP/NDP Handling](#default-arpndp-handling)
  keeps the priority-10 fan-out and filters ARP/NDP with no-flood and the
  priority-12, priority-11 and table-1 priority-14 flows. Every primary
  UDN GR on the bridge still receives unicast ARP replies, Neighbor
  Advertisements and Router Advertisements addressed to the bridge MAC.
- **`true`** — [Opt-In ARP/NDP Steering](#opt-in-arpndp-steering) removes
  those fan-out flows. Unicast ARP/NDP addressed to the bridge MAC is
  steered to a single source GR per bridge, and the MAC binding controller
  copies the resulting neighbor entries to the other GRs.

The following table summarizes which ARP/NDP-related flows each value
renders. All other flows on the bridge are unaffected by the option.

| Flow | `false` (default) | `true` |
|------|-------------------|--------|
| Table 0, priority 52: unicast ARP/NDP to `<bridgeMAC>` from external-ingress ports → source patch + `NORMAL` | Not rendered | Rendered |
| Table 0, priority 50: `ip`/`ipv6, dl_dst=<bridgeMAC>` → conntrack, table 1 | Rendered | Rendered |
| Table 0, priority 12: node-IP ARP request / NS → default patch + `NORMAL` | Rendered | Not rendered |
| Table 0, priority 11: external broadcast ARP / all-nodes NA → `NORMAL` + UDN patches | Rendered | Not rendered |
| Table 0, priority 10: `dl_dst=<bridgeMAC>` fan-out → default patch (if present), primary UDN patches, `NORMAL` | Rendered | Not rendered |
| Table 0, priority 10: egress validation `in_port=<patch>, dl_src=<bridgeMAC>` → `NORMAL`, per gateway router patch | Rendered | Rendered |
| Table 0, priority 9: `in_port=<patch>` → drop, per gateway router patch | Rendered | Rendered |
| Table 0, priority 0: catch-all `NORMAL` | Rendered | Rendered |
| Table 1, priority 14: ICMPv6 RA/NA → `FLOOD` + UDN patches (IPv6 only) | Rendered | Not rendered |
| `OFPPC_NO_FLOOD` on UDN patch ports (bridges that also carry the default network) | Set | Set |
| MAC binding controller in ovnkube-node | Not started | Started |

Flows are rendered only when their preconditions hold: the table-0 fan-out,
filter and steering flows need a physical port on the bridge, priorities 12
and 11 need the default network, and priority 11 also needs at least one
primary UDN.

The table lists only the flows the option changes plus the ones it
commonly interacts with; flows that match before them, such as the
priority-110 ARP/NS bypass for Service VIPs on the physical port, still
take precedence for the traffic they match.

#### No-Flood on UDN Patch Ports

UDN GR patch ports have the `OFPPC_NO_FLOOD` OpenFlow port config flag
set via `ovs-ofctl mod-port`. This prevents NORMAL's implicit flood
action from reaching them, while still allowing explicit `output:<port>`
actions to deliver traffic. The flag is initially set when the patch
port is registered in `SetNetworkOfPatchPort()` and periodically
re-applied by `SyncNoFlood()` during the OpenFlow sync loop (every
~15 s), since `OFPPC_NO_FLOOD` is volatile — it is not persisted in
OVSDB and is lost when `ovs-vswitchd` restarts or ports are re-created.

### Default ARP/NDP Handling

This section describes the flows rendered when `disable-udn-arp-ndp-flood`
is `false`, the default.

#### Priority-12: Node IP ARP/NDP Filter

Priority-12 flows intercept ARP requests and IPv6 Neighbor Solicitations
for the node IP. They match `arp_tpa` / `nd_target` for the node IP
without restricting `dl_dst` or `in_port`, so they catch broadcast,
unicast, and multicast variants from any source. The action sends only
to the default network patch port plus NORMAL:

```text
priority=12, table=0, arp, arp_op=1, arp_tpa=172.18.0.3,
    actions=output:<default-patch>,NORMAL
priority=12, table=0, icmp6, icmpv6_type=135, nd_target=fd00::3,
    actions=output:<default-patch>,NORMAL
```

NORMAL performs FDB learning (recording the external source MAC on its
ingress port) and delivers to LOCAL via broadcast flooding (since
`dl_dst=ff:ff:ff:ff:ff:ff` for ARP, or solicited-node multicast for
NS). Because UDN ports are no-flood, NORMAL's flood does not reach
them. Only the default GR replies — no storm.

#### Priority-11: External Broadcast ARP/NA Forwarding

With no-flood, broadcast ARP from external sources (e.g. a gateway router
announcing a new MAC via GARP) would no longer reach UDNs. Priority-11
flows match broadcast ARP arriving on the physical port. NORMAL delivers
to the default patch and host first; explicit UDN outputs follow so their
MAC_Bindings can also be updated:

```text
priority=11, table=0, in_port=<phys>, dl_dst=ff:ff:ff:ff:ff:ff, arp,
    actions=NORMAL,output:<udn1-patch>,...
priority=11, table=0, in_port=<phys>, dl_dst=33:33:00:00:00:01, icmp6, icmpv6_type=136,
    actions=NORMAL,output:<udn1-patch>,...
```

The default patch is not explicitly output again: it already receives the
broadcast or multicast through NORMAL. UDN patches remain no-flood.

The IPv6 flow matches `dl_dst=33:33:00:00:00:01` — the Ethernet multicast
MAC for IPv6 all-nodes (`ff02::1`). This restricts to unsolicited Neighbor
Advertisements (the IPv6 equivalent of GARP) only. Neighbor Solicitations
are intentionally **not** matched here — NS for the node IP is already
handled by priority-12 (which targets `nd_target=<nodeIP>` specifically),
and NS for masquerade IPs should never appear on the wire at all (see
[masquerade-ips.md](masquerade-ips.md#kernel-static-neighbor-entries) for
how kernel static neighbor entries prevent this).

Unicast solicited NAs — i.e. an external host replying to a Neighbor
Solicitation that the *node* sent — arrive with `dl_dst=bridgeMAC` and
are handled by priority-50 (`dl_dst=bridgeMAC, ip6 → ct → table 1`),
then delivered to UDN patches via priority-14's explicit output actions.
This is distinct from the GR's *outgoing* NA reply to a multicast NS for
the node IP: only the default network GR receives that NS (priority 12;
a unicast NS addressed to the bridge MAC can match priority 50 instead), and
its NA exits OVN via the default patch port and is handled by the
priority-100 IPv6 egress flow (`in_port=<patch>, dl_src=bridgeMAC, ipv6
→ ct(commit), output:<phys>`), which sends it out the physical port.

The `in_port=<phys>` match ensures only externally-originated broadcast
is forwarded; OVN-originated traffic from patch ports is unaffected.
Node-IP ARPs never fall here (caught at priority-12 first).

#### Priority-0: Catch-All NORMAL

All remaining traffic falls through to the default rule:

```text
priority=0, table=0, actions=NORMAL
```

This rule is rendered with both values of `disable-udn-arp-ndp-flood`. It
handles frames that no higher-priority flow matches, such as broadcast and
multicast ARP/NDP from the physical port that the filters above do not
catch. Since UDN patch ports on bridges that also carry the default network
have `no-flood`, NORMAL's flood does not reach them.

#### Why All Three Layers Are Required

The no-flood setting, priority-12, and priority-11 form a dependency chain
where each compensates for the one below:

1. **no-flood** prevents NORMAL from flooding to UDNs → solves the storm.
2. **Priority 11** is needed because no-flood also blocks legitimate
   broadcast ARP (GARPs from external routers) → explicitly forwards
   external broadcast to all GR patches so MAC bindings stay current.
3. **Priority 12** is needed because priority 11 fans out ALL external
   broadcast ARP, including node-IP ARP requests which would re-create
   the storm → intercepts node-IP ARPs first and sends only to the
   default patch.

Removing any one breaks the design:

- Without priority 12: node-IP ARPs hit priority 11 → storm returns.
- Without priority 11: GARPs never reach UDNs → stale MAC bindings.
- Without no-flood: NORMAL floods everything to UDNs → storm returns
  (and priorities 11/12 become pointless).

These layers filter which GRs receive broadcast and node-IP ARP/NDP. They
do not remove the fan-out of unicast traffic addressed to the bridge MAC:
unicast ARP other than requests for the node IP still reaches every
primary UDN GR patch port through priority 10, and unicast NA and RA
through the table-1 flows below.

The priority-12 and priority-11 table-0 ARP/NDP flows above are generated by
`arpFanoutFilterFlows()` in `go-controller/pkg/node/bridgeconfig/bridgeflows.go`.
The priority-0 catch-all NORMAL rule is part of the base bridge configuration.

#### Table-1: ICMPv6 FLOOD with UDN Delivery

Existing table-1 flows FLOOD ICMPv6 Router Advertisements (type 134) and
Neighbor Advertisements (type 136) because they cannot create conntrack
entries (kernel bug). FLOOD delivers to the default patch and host before
the UDN fan-out can exhaust the resubmit budget. Since FLOOD also respects
no-flood, UDN patches are appended as explicit outputs:

```text
priority=14, table=1, icmp6, icmpv6_type=134,
    actions=FLOOD,output:<udn1-patch>,output:<udn2-patch>,...
priority=14, table=1, icmp6, icmpv6_type=136,
    actions=FLOOD,output:<udn1-patch>,output:<udn2-patch>,...
```

When no UDNs are configured, these remain plain `actions=FLOOD`.

### Opt-In ARP/NDP Steering

This section describes the flows rendered when `disable-udn-arp-ndp-flood`
is `true`. See the
[ARP/NDP flooding feature page](../features/user-defined-networks/arp-ndp-flood.md)
for prerequisites, restrictions and operator steps, and
[OKEP-6691](../okeps/okep-6691-scalable-arp-ndp-broadcast-udn.md) for the
design rationale.

#### Priority-52: Unicast ARP/NDP Steering

For each external-ingress port on the bridge, priority-52 flows deliver
unicast ARP and NDP addressed to the bridge MAC to the source GR's patch
port and to NORMAL:

```text
priority=52, table=0, in_port=<ext-ingress>, [dl_vlan=<vlan-id>,] dl_dst=<bridgeMAC>, arp,
    actions=output:<source-patch>,NORMAL
priority=52, table=0, in_port=<ext-ingress>, [dl_vlan=<vlan-id>,] dl_dst=<bridgeMAC>, icmp6, icmpv6_type=136,
    actions=output:<source-patch>,NORMAL
priority=52, table=0, in_port=<ext-ingress>, [dl_vlan=<vlan-id>,] dl_dst=<bridgeMAC>, icmp6, icmpv6_type=134,
    actions=output:<source-patch>,NORMAL
priority=52, table=0, in_port=<ext-ingress>, [dl_vlan=<vlan-id>,] dl_dst=<bridgeMAC>, icmp6, icmpv6_type=135,
    actions=output:<source-patch>,NORMAL
```

- **External-ingress ports** are the physical port and every secondary
  localnet patch port on the bridge.
- **IP families** — The ARP flow is rendered when IPv4 is enabled. The
  Neighbor Advertisement (136), Router Advertisement (134) and Neighbor
  Solicitation (135) flows are rendered when IPv6 is enabled. A dual-stack
  bridge therefore has four flows per external-ingress port.
- **VLAN** — `dl_vlan=<vlan-id>` is matched when the gateway `vlan-id`
  option is nonzero.
- **Explicit source output** — On the default gateway bridge and on Uplink
  bridges, ovnkube-node installs a static FDB entry that maps the bridge
  MAC to the host port. NORMAL therefore never forwards a frame
  addressed to the bridge MAC to a GR, so the source GR needs an explicit
  `output`.
- **Trailing NORMAL** — NORMAL learns the external source MAC in the FDB
  and delivers the frame to the host, whose kernel neighbor table depends
  on it.
- **Priority** — Priority 52 is above the priority-50 conntrack flows, so
  unicast NDP does not take the conntrack and table-1 path.

The ARP flow matches any ARP opcode addressed to the bridge MAC. Typical
matches of the priority-52 flows are ARP replies and Neighbor
Advertisements that answer requests a GR or the host sent with the shared
MAC. Only the source GR (through the explicit output) and the host
(through NORMAL) receive them. A follower GR that sent
the request does not see the reply. It relies on
[MAC Binding Propagation](#mac-binding-propagation) instead.

#### Broadcast and Multicast ARP/NDP

Broadcast and multicast ARP/NDP does not match priority 52. This covers
broadcast ARP requests (including requests for the node IP), GARPs,
solicited-node multicast NS, multicast NA and multicast RA. With the
priority-12 and priority-11 filters not rendered, these frames fall
through to the priority-0 catch-all NORMAL, unless a higher-priority flow
matches them first, such as the priority-110 ARP/NS bypass for Service
VIPs. NORMAL floods them to the eligible ports, which excludes ports with
no-flood and the ingress port. On a bridge that also carries the default
network, the flood reaches the default network patch (the source GR), the
host and any secondary localnet patch ports. No-flood keeps it away from
UDN patch ports.

#### Source Gateway Router per Bridge

Steering flows are generated per bridge, and every priority-52 flow on a
bridge targets the same source patch port:

- On the default gateway bridge, the source is the default network GR.
- An Uplink bridge has no default network. The source is the bridge's
  designated network: the first network that ovnkube-node adds to that
  bridge after it starts. When that network is removed from the bridge,
  one of the remaining networks becomes the source, with no defined order.
  The steering flows and the MAC binding controller then follow the new
  source.

#### MAC Binding Propagation

Follower GRs no longer receive unicast ARP replies or NAs addressed to the
bridge MAC. The MAC binding controller keeps their neighbor entries
current instead. It runs in ovnkube-node only when the option is `true`
and uses the node's local OVN Northbound and Southbound databases.

Networks that share a bridge form a group with one source and a set of
followers. The controller tracks the GR external ports (`rtoe-GR_*`) of
the default network and of primary Layer 2 and Layer 3 UDNs:

- **Default group** — The source is the default network GR port
  (`rtoe-GR_<node>`). The followers are the primary UDN GR ports that do
  not use an Uplink.
- **Uplink group** — The source is the network the bridge steers to (see
  [Source Gateway Router per Bridge](#source-gateway-router-per-bridge)).
  The followers are the other primary UDN GR ports on that Uplink.

The controller uses two mechanisms:

- **Dynamic SB `MAC_Binding` mirroring** — The controller watches the
  source port's `MAC_Binding` rows in the Southbound database. It writes
  copies with the same IP, MAC and timestamp for every follower port. A
  copy is updated when the source row's MAC changes or carries a newer
  timestamp. Mirrored rows are not deleted explicitly. They age out
  through the GR `mac_binding_age_threshold` option (300 seconds) unless
  they are refreshed.
- **Static NB `Static_MAC_Binding` for node IPs** — In the default group,
  node IPs are written as Northbound `Static_MAC_Binding` rows with
  `override_dynamic_mac=true` on every follower port, and are not mirrored
  dynamically. The node IPs are the `InternalIP` addresses of all nodes
  that fall within this node's gateway subnets from the
  `k8s.ovn.org/l3-gateway-config` annotation. Each is paired with that
  node's default network gateway MAC from the same annotation. The rows
  are updated when nodes are added or deleted, or when node IPs or gateway
  MACs change.

The `Static_MAC_Binding` table has no `external_ids` column. The
controller therefore treats any row on a `rtoe-` port as its own, except
the gateway's rows for the dummy next-hop and host masquerade IPs, and
deletes such rows when they are stale.

## Code Reference

All flow generation lives in
`go-controller/pkg/node/bridgeconfig/bridgeflows.go`. The two main entry
points are:

- `flowsForDefaultBridge()` — flows specific to the default bridge setup
  (encap handling, egress, conntrack).
- `commonFlows()` — flows shared across configurations (fan-out, ARP
  filter or ARP/NDP steering, table 1/2/3/4/5 dispatch, UDN isolation).
  `DefaultBridgeFlows()`, `ExternalBridgeFlows()` and
  `UplinkBridgeFlows()` pass it the source network used for ARP/NDP
  steering.

With `disable-udn-arp-ndp-flood`, `arpFanoutFilterFlows()` returns the
priority-52 flows from `externalIngressARPNDPSteeringFlows()` instead of
the priority-12 and priority-11 filters. The no-flood port configuration
lives in `go-controller/pkg/node/bridgeconfig/bridgeconfig.go`. The MAC
binding controller lives in `go-controller/pkg/node/controllers/macbinding/`.
