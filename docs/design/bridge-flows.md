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

- **Priority 10 (fan-out)** — When a packet arrives with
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
  the node, typically arriving from the physical port).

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

#### No-Flood on UDN Patch Ports

UDN GR patch ports have the `OFPPC_NO_FLOOD` OpenFlow port config flag
set via `ovs-ofctl mod-port`. This prevents NORMAL's implicit flood
action from reaching them, while still allowing explicit `output:<port>`
actions to deliver traffic. The flag is initially set when the patch
port is registered in `SetNetworkOfPatchPort()` and periodically
re-applied by `SyncNoFlood()` during the OpenFlow sync loop (every
~15 s), since `OFPPC_NO_FLOOD` is volatile — it is not persisted in
OVSDB and is lost when `ovs-vswitchd` restarts or ports are re-created.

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
This is distinct from the GR's *outgoing* NA reply to an NS for the
node IP: that exits OVN via the patch port and is handled by the
priority-10 egress validation flow (`in_port=<patch>, dl_src=bridgeMAC
→ NORMAL`), which sends it out the physical port.

The `in_port=<phys>` match ensures only externally-originated broadcast
is forwarded; OVN-originated traffic from patch ports is unaffected.
Node-IP ARPs never fall here (caught at priority-12 first).

#### Priority-0: Catch-All NORMAL

All remaining traffic falls through to the default rule:

```text
priority=0, table=0, actions=NORMAL
```

Because UDN patch ports have `no-flood`, NORMAL's flood does not reach
them. When a UDN sends an ARP for an external host (or any other
broadcast/unknown-unicast), it hits priority-0, NORMAL performs an FDB
lookup, and floods only to non-UDN ports if the MAC is unknown. There
is no cross-UDN contamination through this path.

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

### Localnet Endpoints and FDB Refresh

A localnet network mapped to the bridge puts its endpoints in the host's
layer 2 domain, behind a localnet patch port. Traffic from the host to an
endpoint on the same node cannot leave through the physical port, because
the physical network does not send a frame back out the port it arrived
on. While the bridge has a localnet patch port, priority-102 flows
therefore forward host traffic, and in shared gateway mode default network
traffic from the GR, to the host subnets with NORMAL (`ipv6` and
`ipv6_dst` for IPv6):

```text
priority=102, in_port=<LOCAL or default patch>, dl_src=<bridgeMAC>, ip, nw_dst=<host subnet>,
    actions=ct(commit, zone=64000, exec(set_field:<mark>->ct_mark)), output:NORMAL
```

For IPv6, two more priority-102 flows per input port send Neighbor
Solicitations and Advertisements (`icmp6, icmpv6_type=135` and `136`) to
NORMAL the same way, because Neighbor Discovery often uses addresses
outside the host subnets, such as solicited-node multicast addresses.

NORMAL forwards these frames by the FDB. The replies from the physical
port match priority-50 (`dl_dst=<bridgeMAC> → ct → table 1`), and table 1
outputs them explicitly, so they never pass NORMAL. The bridge therefore
learns a peer's MAC only from frames that do pass NORMAL, mainly ARP and
NDP. While a long-lived connection keeps the kernel's neighbor entry
confirmed, no ARP is sent, the FDB entry ages out after the bridge's
`mac-aging-time` (300 s by default), and NORMAL floods the rest of the
connection to every other port. A flooded flow can also lose hardware
offload.

Priority-51 flows take these replies before priority-50 and refresh the
entry (`ipv6` and `ipv6_src` for IPv6):

```text
priority=51, in_port=<phys>, ip, dl_src=00:00:00:00:00:00/01:00:00:00:00:00,
    dl_dst=<bridgeMAC>, nw_src=<host subnet>,
    actions=clone(move:NXM_OF_ETH_SRC[]->NXM_OF_ETH_DST[], output:NORMAL),
    ct(zone=64000, nat, table=1)
```

In the clone, NORMAL runs with the destination MAC set to the source MAC.
It learns the peer MAC on the physical port, finds the destination on the
input port and drops the clone, which adds no datapath action. The reply
itself continues as with priority-50. Because NORMAL reads the source MAC,
the datapath flow of the replies matches it, so each peer gets its own
datapath flow with the same actions. The `dl_src` mask limits the flows to
unicast sources: NORMAL does not learn a multicast source, and it would
flood the clone to every port. The limits are:

- A connection that starts after the entry has expired is flooded until
  its first reply relearns the MAC.
- The bridge MAC has a static FDB entry, so the clone of a frame from the
  physical port with the bridge MAC as its source goes to the host, in
  addition to the frame's own delivery.
- Replies from a localnet endpoint on the same node enter on the localnet
  patch port, so they do not refresh that endpoint's entry.

`hostNetworkNormalActionFlows()` and `hostNetworkNormalLearningFlows()` in
`go-controller/pkg/node/bridgeconfig/bridgeflows.go` generate these flows.

## Code Reference

All flow generation lives in
`go-controller/pkg/node/bridgeconfig/bridgeflows.go`. The two main entry
points are:

- `flowsForDefaultBridge()` — flows specific to the default bridge setup
  (encap handling, egress, conntrack).
- `commonFlows()` — flows shared across configurations (fan-out, ARP
  filter, table 1/2/3/4/5 dispatch, UDN isolation).
