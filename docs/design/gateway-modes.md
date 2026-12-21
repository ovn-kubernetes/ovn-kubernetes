# Gateway Modes

OVN-Kubernetes supports two gateway modes that control how north-south
(pod ↔ external) traffic leaves the cluster at each node. The mode is
set cluster-wide via `--gateway-mode`.

## Shared Gateway Mode (`shared`)

In shared gateway mode the node's external IP address is **shared**
between the host and OVN. Pod egress traffic is routed entirely through
OVN — the Gateway Router (GR) performs SNAT to the node IP and sends
packets directly out the physical uplink via the external bridge
(br-ex). The host kernel is not in the egress data path.

This is the default mode in standard OVN-Kubernetes deployments/manifests.
At the binary CLI level, omitting `--gateway-mode` leaves gateway functionality disabled.

## Local Gateway Mode (`local`)

In local gateway mode (default network), pod egress traffic exits the OVN br-int bridge
but is delivered to the **host kernel** (via the management port, ovn-k8s-mp0) instead
of going directly to the physical NIC. The host's routing table and
iptables/nftables masquerading handle the final hop out. This gives the
host full control over outbound path selection.

Note: For some no-overlay CUDN paths, OVN network-scoped router SNAT-exemption/NAT
objects also participate, so the exact SNAT mechanism is network-type dependent.

## Pod Egress Routing on the Cluster Router

Layer 3 networks use a destination default route per IP family across Geneve,
no-overlay and EVPN transports (EVPN supports local gateway mode only). Shared
gateway mode points it at the local gateway router. Local gateway mode points it
at the local management port.

```text
0.0.0.0/0  dst-ip  100.64.0.2   # shared, via GR_<node>
0.0.0.0/0  dst-ip  10.244.1.2   # local, via ovn-k8s-mp0
```

Gateway reconciliation replaces the old node-subnet and aggregate cluster-subnet
source routes atomically with the defaults. No-overlay and L3 EVPN use the
default for remote pod traffic as well, with the GR or host VRF providing
onward routing. EgressIP, EgressService and KubeVirt do not create aggregate
source routes.

### Cluster Router Policies

This table shows the egress path on L3 Geneve networks. Priorities 90, 80
and 70 apply only to Geneve. EgressIP and EgressService are unsupported on
no-overlay and EVPN networks.

The cluster router evaluates these policies in the main chain, highest priority
first. The first matching policy finishes the lookup. An `allow` preserves the
route or multicast output group selected by the preceding routing stage. A
`reroute` selects a different next hop. Packets that match no policy keep
their original route.

| Priority | Match | Action |
|---|---|---|
| 1004 | Traffic from the local node switch to a same-node address listed below | Reroute to the node's management port IP |
| 501 | Local pod selected by Multiple External Gateways (MEG), destination outside the cluster subnets, local gateway mode | Reroute to the local GR for external gateway selection |
| 102 | Pod-to-pod or pod-to-join exemption | Allow normal routing |
| 102 | EgressIP reply traffic (`pkt.mark == 42`) | Allow normal routing |
| 102 | EgressIP/EgressService pod to a node IP | Allow normal routing and set `pkt_mark=1008` |
| 102 | EgressIP/EgressService pod on a primary UDN to a UDN-enabled Service | Allow normal routing |
| 101 | EgressService-selected traffic | Reroute to the EgressService next hop |
| 100 | EgressIP-selected traffic | Reroute to the EgressIP next hop(s) |
| 90 | Multicast, or destination in this network's cluster, join or transit subnets | Preserve the destination route or multicast output group |
| 80 | Traffic enters from the local node switch | Allow destination routing, including the gateway mode's default |
| 70 | Source in this network's cluster subnets | Reroute to the local GR |

On the default network, priority 1004 matches the annotated gateway IP of
each family. Shared gateway mode also includes the node's other host IPs.
On a primary UDN, both modes include the network's masquerade IP.

The source node's logical switch marks tracked replies from EgressIP pods
with `42` so the priority-102 reply exemption preserves their return route.
The pod-to-node exemption matches local EgressIP and EgressService pods and
sets `1008` so the host also bypasses EgressIP routing.

The gateway installs priorities 90, 80 and 70 for each IP family in the same
transaction as the default routes. Disabling the gateway removes these policies
and routes together. The gateway installs the same-node rule at priority 1004
separately. A match there bypasses the lower-priority egress policies.
Feature controllers manage priorities 501, 102, 101 and 100.

### Local and Migrated Pod Traffic

Priority 80 identifies local pods by their incoming router port, including
migrated VMs with an address from another node's subnet. Ordinary egress from
those pods uses mp0 in local gateway mode and the local GR in shared gateway
mode.

Traffic redirected over transit enters the egress node through a different
port. For external destinations, the next hop depends on the feature.

| Traffic arriving at the egress node | Priority | Next hop |
|---|---|---|
| EgressService | 101 | Management port |
| EgressIP on a secondary host interface (default network only) | 100 | Management port |
| EgressIP on the primary interface | 70 | Local GR |

For a primary-interface EgressIP, the source node's priority-100 policy
selects the remote egress node. On that node the packet skips priority 80
because it arrived over transit. Priority 70 then sends it to the GR,
even in local gateway mode.

For the default network in local gateway mode, host masquerading matches
all configured cluster CIDRs so retained VM addresses are covered. EgressIP and
EgressService SNAT retains its earlier priority, and advertised-network exemptions
still apply. Migration's per-VM destination routes continue to direct return
traffic to the node currently hosting the VM.

During a local-gateway upgrade, the host installs cluster-CIDR SNAT rules
before publishing `local-gateway-snat-subnets`. Full-mode nodes publish
this field in `l3-gateway-config`. On DPU nodes the DPU owns that annotation,
so the host publishes coverage in `primary-dpu-host-addr`. Gateway
reconciliation waits for every configured cluster CIDR before replacing
the old source routes.

Existing connections that change from GR SNAT to host SNAT may need to
reconnect. Fresh connections must work without creating an un-NATed conntrack
entry during the transition.

For example, a default-network VM retains `10.244.1.10` after migrating from
node A (`10.244.1.0/24`) to node B (`10.244.2.0/24`) in a `10.244.0.0/16`
cluster using local gateway mode.

```mermaid
flowchart LR
    A["Node A cluster router<br/>10.244.1.10/32 → B transit IP"]
    B["Node B cluster router<br/>10.244.1.10/32 → 10.244.1.10 via rtos-B<br/>10.244.2.0/24 → local switch<br/>0.0.0.0/0 → 10.244.2.2"]
    VM["Migrated VM<br/>10.244.1.10"]
    Pod["Local pod<br/>10.244.2.10"]
    MP["B: ovn-k8s-mp0<br/>10.244.2.2<br/>host SNAT covers 10.244.0.0/16"]
    External[External destination]
    A -->|return traffic over transit| B
    VM <-->|VM /32 route| B
    B <-->|connected subnet| Pod
    B -->|ordinary external egress| MP --> External
```

On B, VM-to-pod traffic follows the connected `/24` and pod-to-VM traffic
follows the VM's `/32` route through `rtos-B`, the router port connected to
B's node switch. Priority 90 preserves both routes when a priority-102
exemption has not already allowed the traffic. For ordinary
VM-to-external traffic, priority 80 matches B's local switch port and preserves
the default route to mp0. The packet never reaches the priority-70 GR reroute,
even though the VM's address is outside B's host subnet. EgressService and
EgressIP still take precedence at priorities 101 and 100, respectively.

Layer 2 networks retain their existing routing scheme. No-overlay and EVPN keep
their existing service policies and SNAT exemptions.

## When to Use Which

| Consideration | Shared | Local |
|---|---|---|
| Simplicity | Simpler — fewer moving parts, no host iptables dependency for egress | More iptables/nftables rules on the host |
| Egress path control | OVN default route; BGP/Route Advertisements and MEG can steer traffic to dynamic next hops | Full control via host routing table, VRFs, policy routing; BGP/Route Advertisements also supported |
| VLAN tagging on external port | Supported (`--gateway-vlanid`) | Supported |
| Custom egress routing / VRFs | No | Yes |
| OVS offload (max throughput) | Yes — required for full OVS offload | No |

Choose **shared** when you want a straightforward setup and don't need
host-level routing control. Choose **local** when you need advanced
egress routing, VRF isolation, or EVPN integration.

## Configuration

```bash
--gateway-mode=shared   # deployment default (when enabled by tooling/manifests)
--gateway-mode=local
```

Helm:

```yaml
global:
  gatewayMode: "shared"
```

KinD:

```bash
./kind.sh --gateway-mode shared
./kind.sh --gateway-mode local
```
