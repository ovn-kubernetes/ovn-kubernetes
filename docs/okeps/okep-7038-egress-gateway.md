# OKEP-7038: Egress Gateway

* Upstream tracking: [#7038](https://github.com/ovn-kubernetes/ovn-kubernetes/issues/7038)

## Problem Statement

Cluster administrators need to route pod north-south egress traffic through
designated nodes that provide required external connectivity, such as BGP
sessions and allowlisted node IPs. Ordinary egress through workload nodes does
not enforce these required paths and source addresses.

## Goals

- Route pod north-south traffic through designated gateways per network
  unless EgressService or EgressIP handles it.
- Support the CDN and primary UDNs in both local and shared gateway modes.
- Support enabling, updating and disabling Egress Gateway after cluster
  installation (Day 1).
- Use the existing IP of the gateway's outgoing interface for source NAT
  (SNAT) without allocating or managing additional IP addresses. SNAT
  includes masquerading.
- Distribute pod egress flows across healthy gateway nodes using ECMP.
- Add or remove gateway nodes from ECMP forwarding based on health checks.
- Preserve EgressService and EgressIP priority and behavior.

## Non-Goals

- Support installation-time configuration (Day 0).
- Support egress routing through secondary UDNs.
- Provide a floating virtual SNAT IP that moves between gateway nodes.
- Preserve established connections across gateway membership changes.
- Select individual workloads to use or bypass egress-gateway routing.
- Replace EgressIP or EgressService.

## Introduction

Egress Gateway lets administrators choose the default egress path for each
network by selecting gateway nodes with the required upstream connectivity
and approved source IPs.

> The customer requires SNAT to use the existing IP address of the gateway
> node's outgoing interface. EgressIP requires a separate IP address for
> SNAT and therefore does not meet this requirement.

## User-Stories/Use-Cases

As a cluster administrator, I want to steer pod egress traffic cluster-wide
through designated gateway nodes with minimal configuration, using their
existing outgoing-interface IPs, so that external systems see approved node
IP addresses and traffic is subject to centralized controls.

As a cluster administrator, I want pod egress flows distributed across healthy
gateway nodes to use their combined forwarding capacity.

As a cluster administrator, I want new connections to use healthy gateways
after a gateway failure, with applications reconnecting disrupted flows.

## Proposed Solution

Introduce two cluster-scoped CRDs:

- `EgressGateway` defines the gateway nodes and networks.
- Each gateway node has one `EgressGatewayNodeState` CR that reports its
  readiness for each selected network.

Each node independently determines healthy gateways and programs ECMP
in its local OVN NBDB. Each network maintains its own ECMP set, SNAT
and connection tracking state.

### API

#### EgressGateway

The administrator uses `spec.networkSelectors` to select the cluster default
network (CDN), primary UDNs or both. Omitting `spec.networkSelectors` selects
the CDN. The administrator selects gateway nodes with `spec.nodeSelector`.

The CDN and primary UDNs may share gateway nodes or use different pools.
This example selects gateways for the CDN.

```yaml
apiVersion: k8s.ovn.org/v1alpha1
kind: EgressGateway
metadata:
  name: cdn-egress
spec:
  networkSelectors:
    - networkSelectionType: DefaultNetwork
  nodeSelector:
    matchExpressions:
      - key: kubernetes.io/hostname
        operator: In
        values: [worker-a, worker-b]
```

#### EgressGatewayNodeState

Each gateway's controller creates one `EgressGatewayNodeState` named after
its Node. All accepted `EgressGateway` CRs that select the node share this
state. The Node owns the CR, so Kubernetes garbage collection removes it
when the Node is deleted.

```yaml
apiVersion: k8s.ovn.org/v1alpha1
kind: EgressGatewayNodeState
metadata:
  name: worker-a
  ownerReferences:
    - apiVersion: v1
      kind: Node
      name: worker-a
      uid: aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa
status:
  lastHeartbeatTime: "2026-12-16T10:00:30Z"
  conditions:
    - type: default/DatapathReady
      status: "True"
      reason: DatapathConfigured
      message: Gateway datapath configured for the default network.
      lastTransitionTime: "2026-12-16T10:00:05Z"
```

### Controllers

The proposal adds two controllers to existing OVN-Kubernetes components.

#### Central controller in `ovnkube-cluster-manager`

- Watches both CRs, Nodes, Namespaces, UDNs and CUDNs.
- Resolves network selectors and detects conflicts.
- Sets `Accepted=True` when no selected network conflicts with another CR.
- Sets `Available=True` when at least one selected gateway is healthy.

```yaml
apiVersion: k8s.ovn.org/v1alpha1
kind: EgressGateway
metadata:
  name: cdn-egress
  generation: 1
spec:
  networkSelectors:
    - networkSelectionType: DefaultNetwork
  nodeSelector:
    matchExpressions:
      - key: kubernetes.io/hostname
        operator: In
        values: [worker-a, worker-b]
status:
  conditions:
    - type: Accepted
      status: "True"
      reason: EgressGatewayAccepted
      message: EgressGateway CR accepted for the cluster default network.
      observedGeneration: 1
      lastTransitionTime: "2026-12-16T10:00:00Z"
    - type: Available
      status: "True"
      reason: AllGatewaysHealthy
      message: 2 of 2 selected gateways are healthy on the default network.
      observedGeneration: 1
      lastTransitionTime: "2026-12-16T10:00:05Z"
```

Only one `EgressGateway` CR is accepted per network. For example, a second
CR targeting the CDN receives `Accepted=False` with reason `NetworkConflict`.

The reasons for `Available` are `AllGatewaysHealthy`, `PartialAvailability`
and `NoHealthyGateways`.

#### Per-node controller (`EgressGatewayController`) in `ovnkube-node`

- Watches `EgressGateway` CRs, local Node labels and gateway Node readiness.
- Watches `EgressGatewayNodeState` CRs to track gateways per network.

##### Gateway setup — on selected nodes only

- Checks `Accepted=True` for the current `EgressGateway` generation.
- Creates or reuses the node's `EgressGatewayNodeState` CR.
- Configures SNAT per network using the OVN gateway router in shared mode
  and Linux nftables masquerading in local mode.
- Reports one `<network>/DatapathReady` condition per selected network.
- Renews its heartbeat every 10 seconds by default.
- Removes unused conditions and local rules when selection changes.
  Deletes the state CR when no accepted CR selects the node.

```yaml
apiVersion: k8s.ovn.org/v1alpha1
kind: EgressGatewayNodeState
metadata:
  name: worker-a
  ownerReferences:
    - apiVersion: v1
      kind: Node
      name: worker-a
      uid: aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa
status:
  lastHeartbeatTime: "2026-12-16T10:00:30Z"
  conditions:
    - type: default/DatapathReady
      status: "True"
      reason: DatapathConfigured
      message: Gateway datapath configured for the default network.
      lastTransitionTime: "2026-12-16T10:00:05Z"
```

##### Routing local pod traffic — all nodes

  - Determine healthy gateways per network using:
    - Node readiness (`Node.status.conditions`, type `Ready`).
    - A fresh `EgressGatewayNodeState.status.lastHeartbeatTime` (see
      [Gateway Failover](#gateway-failover)).
    - The network's datapath condition and its required readiness gates.
  - Resolve next-hop IPs for healthy gateways:
    - Remote gateway: transit switch port IP.
    - Local gateway, shared mode: gateway router join port IP.
    - Local gateway, local mode: management port IP.
  - Reconcile the ECMP reroute rule in the local OVN NBDB, removing it
    when no healthy gateways remain.

#### Packet Path in LocalGateway (Default Network)

- Pod `10.128.1.10` runs on source node A `192.0.2.10`.
- Gateway node B `192.0.2.20` uses outgoing interface `eth1` (`198.51.100.20`).
- External server: `203.0.113.80:443`.
- Cluster pod subnet: `10.128.0.0/14`.

```text
# Pod sends a TCP SYN.
pod/eth0 Out IP 10.128.1.10.40000 > 203.0.113.80.443: Flags [S]

  [OVN cluster-router policy selection: pod, service, machine, and link-local destinations excluded first]
  Priority 101: EgressService LoadBalancerIP -> reroute to the service's selected node.
  Priority 100: EgressIP -> reroute to a node holding an assigned EgressIP.
  Priority 90: Egress Gateway -> ECMP reroute to B's transit switch port IP.
source-node/br-int Out IP 10.128.1.10.40000 > 203.0.113.80.443: Flags [S]

  [Geneve tunnel: 192.0.2.10 -> 192.0.2.20]
gateway-node/br-int In IP 10.128.1.10.40000 > 203.0.113.80.443: Flags [S]

# B forwards to its local management port. OVS delivers the packet to Linux.
gateway-node/ovn-k8s-mp0 In IP 10.128.1.10.40000 > 203.0.113.80.443: Flags [S]

  [Existing Linux routing]
  Route to 203.0.113.80 through outgoing interface eth1.

  [Extend Masquerade rule installed before ECMP admission to accept full pod network]
  Existing POSTROUTING priority 101 runs after EgressService/EgressIP SNAT.
  ip saddr 10.128.0.0/14 masquerade

  SOURCE CHANGES:
    10.128.1.10:40000 -> 198.51.100.20:40000

# Packet leaves the gateway, SNATed; conntrack records the translation.
gateway-node/eth1 Out IP 198.51.100.20.40000 > 203.0.113.80.443: Flags [S]

# External server replies.
gateway-node/eth1 In IP 203.0.113.80.443 > 198.51.100.20.40000: Flags [S.]

  [Linux conntrack/NAT: reverse the recorded SNAT in PREROUTING]
  DESTINATION CHANGES:
    198.51.100.20:40000 -> 10.128.1.10:40000
  No separate reply SNAT rule is needed.

  [Linux routing]
  Route the restored pod destination using the existing global podCIDR
  route (10.128.0.0/14) through its management port.

gateway-node/ovn-k8s-mp0 Out IP 203.0.113.80.443 > 10.128.1.10.40000: Flags [S.] mark: 0x0

  [Geneve tunnel: 192.0.2.20 -> 192.0.2.10]

pod/eth0 In IP 203.0.113.80.443 > 10.128.1.10.40000: Flags [S.] mark: 0x0
```

### Bring your own health check

Custom health checks follow the Kubernetes Pod readiness gates pattern.
The administrator lists required condition types in
`EgressGateway.spec.readinessGates`. This field is optional.

The gateway controller owns the `<network>/DatapathReady` conditions in
`EgressGatewayNodeState.status.conditions`. Each external provider owns
its readiness gate conditions.

```yaml
spec:
  readinessGates:
    - conditionType: example.com/InternetReachable
```

An external controller checks internet reachability from each gateway.
For `worker-a`, it applies the following condition to the `/status`
subresource of `EgressGatewayNodeState/worker-a`. The condition
`type` matches the configured `conditionType`.

```yaml
apiVersion: k8s.ovn.org/v1alpha1
kind: EgressGatewayNodeState
metadata:
  name: worker-a
status:
  conditions:
    - type: example.com/InternetReachable
      status: "True"
      reason: ProbeSucceeded
      message: Node worker-a reached the internet probe endpoint.
      lastTransitionTime: "2026-12-16T10:00:10Z"
```


### Testing Details

Unit tests will cover gateway eligibility, health-state transitions, ECMP
policy and SNAT reconciliation, precedence with EgressIP and EgressService,
and cleanup after label removal or feature disablement.

CRD admission tests in `test/crd-integration/` will cover valid and invalid
`EgressGateway` selectors and `EgressGatewayNodeState` conditions.
Controller tests will verify that removing one CR preserves the conditions
and rules still needed by other CRs on the same node.

E2E tests will validate the IPv4, IPv6 and dual-stack datapaths in local
and shared gateway modes on the CDN and primary UDNs.

- Verify egress uses multiple healthy gateways and each outgoing interface's
  IP for SNAT, including secondary NICs. Established flows must keep their
  gateway while ECMP membership is unchanged.
- Add and remove gateway labels, then fail and restore health checks. Verify
  new flows use the updated healthy gateway set after convergence.
- Verify ordinary egress routing and SNAT when no gateways are available, and
  gateway routing resumes when a gateway recovers.
- Verify pod-to-pod, ClusterIP, and node-IP traffic is unchanged, and
  NetworkPolicy and EgressFirewall restrictions still apply.
- Verify EgressIP and Egress Gateway on the same node use EgressIP SNAT for
  selected traffic and gateway SNAT otherwise. Verify EgressService
  `LoadBalancerIP` SNAT takes precedence over EgressIP, and EgressService
  `Network` routing and SNAT are unchanged.
- Restart controllers with healthy gateways and with none available; verify
  forwarding and fallback behavior is preserved.
- Disable the feature; verify ordinary egress resumes and feature rules are
  removed. Keep existing E2E coverage with the feature disabled.

Scale testing will vary gateway, pod, and flow counts, measuring OVN
policy growth, health-check load, and convergence after membership changes.
Target sizes and acceptable convergence times remain to be agreed.

### Documentation Details

Add user documentation to `docs/features/cluster-egress-controls/egress-gateway.md`
covering configuration, gateway-node requirements, UDN setup, traffic
exclusions, local/shared packet paths, failover, and disabling the feature.
Document precedence and coexistence with EgressIP and EgressService, with
troubleshooting steps for no healthy gateways and incomplete network setup.

## Risks, Known Limitations and Mitigations

### Rebalancing when ECMP set changes

Flows remain assigned to their selected gateway while ECMP membership is
unchanged. Adding, removing, or recovering a gateway may remap established
flows, including flows using healthy gateways. Remapped connections break
because their SNAT source address changes. Preserving established connections
across membership changes is outside this proposal's scope.

### Gateway Failover

If the last healthy gateway fails, each node removes the ECMP reroute rule.
Ordinary egress resumes, so traffic may leave through a workload node
with a source IP outside the approved gateway pool.

Each node removes a gateway from ECMP after three missed heartbeats.
The interval depends on cluster size. A 1-second interval may suit small
clusters.

After failure detection, each node immediately reconciles ECMP.
End-to-end failover latency requires benchmarking.

If heartbeat traffic limits scalability, evaluate dedicated gateway Leases
like those Kubernetes uses for Node heartbeats.

### Gateway node sizing

Gateway nodes aggregate egress traffic from across the cluster and need
sufficient CPU, memory, and NIC bandwidth to handle the expected load. Prefer
dedicated nodes to avoid resource contention with application workloads. These
nodes must participate in OVN but do not need to host Kubernetes workloads.

## Backwards Compatibility / Toggle Feature

Creating an `EgressGateway` CR enables gateway routing for the selected
networks once accepted and healthy gateways are available. Deleting the
CR restores ordinary egress routing.

## Alternatives

- Gateway appliances: add devices between the Kubernetes bare-metal cluster
  and the Provider Edge routers.

### API alternatives

A cluster-wide feature flag and a fixed node label would give every network
the same gateway pool. The proposed `EgressGateway` CR lets administrators
select a shared pool or different pools per network.

### Implement the feature using EgressIP

EgressIP node selectors restrict which nodes host egress IPs. EgressIP
still requires separate IP addresses for SNAT. This conflicts with the
requirement to use the existing IP of the gateway's outgoing interface.

If pod selection is required, another approach would extend EgressIP to route
traffic through an egress node without specifying an EgressIP address. The
node would masquerade traffic to its outgoing-interface IP, following
`ip route get <destination>` in local gateway mode.
```yaml
apiVersion: k8s.ovn.org/v1
kind: EgressIP
metadata:
  name: cluster-egress
spec:
  egressIPs:
    - auto (or missing the egressIP)
  namespaceSelector:
    matchLabels:
      kubernetes.io/metadata.name: <test-namespace>
  podSelector:
    matchLabels:
      app: example
```

This alternative was rejected to keep EgressIP and Egress Gateway separate
from the user's perspective, although they might share implementation.

### Implement the feature using MEG (Multiple External Gateways)

The egress-gateway feature could be implemented by extending MEG.

This approach uses the following MEG CR and host-networked gateway pods:

```yaml
apiVersion: k8s.ovn.org/v1
kind: AdminPolicyBasedExternalRoute
metadata:
  name: via-gateway-pod
spec:
  from:
    namespaceSelector:
      matchLabels:
        egress-gateway: "true"
        kubernetes.io/metadata.name: meg-client
  nextHops:
    dynamic:
    - bfdEnabled: false
      namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: egress-gateways
      networkAttachmentName: ""
      podSelector:
        matchLabels:
          app: egress-gateway
status:
  status: Success
---
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: egress-gateway
  namespace: egress-gateways
spec:
  selector:
    matchLabels:
      app: egress-gateway
  template:
    metadata:
      labels:
        app: egress-gateway
    # Deploy host-networked gateway pods to add MASQUERADE rules for all podCIDRs.
    # Install custom return routes.
```

Earlier experiment: intended path with a custom return route on the gateway.
This is not the current MASQUERADE-only DaemonSet configuration.

```text
MEG with host-networked gateway pods
  # Client podIP:         10.131.1.6       (meg-client on mno-worker-0)
  # Client nodeIP:        10.10.30.233     (mno-worker-0)
  # Selected nodeIP:      10.10.30.230     (mno-master-0)
  # External gatewayIP:   10.10.30.1       (ToR)
  # Destination serverIP: 200.200.200.200

meg-client/eth0 Out IP 10.131.1.6.43102 > 200.200.200.200.443: Flags [S] (podIP.43102 > serverIP.443)
    ECMP: GR_mno-worker-0 selects 10.10.30.230 (master-0 nodeIP).
mno-worker-0/br-ex Out IP 10.131.1.6.43102 > 200.200.200.200.443: Flags [S] (podIP.43102 > serverIP.443)
    Underlay
mno-master-0/br-ex In IP 10.131.1.6.43102 > 200.200.200.200.443: Flags [S] (podIP.43102 > serverIP.443)
    MASQUERADE: source 10.131.1.6 (podIP) → 10.10.30.230 (nodeIP).  # MASQUERADE rule added by gateway pod
mno-master-0/br-ex Out IP 10.10.30.230.43102 > 200.200.200.200.443: Flags [S] (nodeIP.43102 > serverIP.443)
ToR In IP 10.10.30.230.43102 > 200.200.200.200.443: Flags [S] (nodeIP.43102 > serverIP.443)
    Outside → server → reply.
ToR Out IP 200.200.200.200.443 > 10.10.30.230.43102: Flags [S.] (serverIP.443 > nodeIP.43102)
mno-master-0/br-ex In IP 200.200.200.200.443 > 10.10.30.230.43102: Flags [S.] (serverIP.443 > nodeIP.43102)
    Reverse NAT: destination 10.10.30.230 (nodeIP) → 10.131.1.6 (podIP).
    Custom return route required: via 10.10.30.233 (worker nodeIP), through br-ex; bypasses master mp0.
mno-master-0/br-ex Out IP 200.200.200.200.443 > 10.131.1.6.43102: Flags [S.] (serverIP.443 > podIP.43102)
    Underlay
mno-worker-0/br-ex In IP 200.200.200.200.443 > 10.131.1.6.43102: Flags [S.] (serverIP.443 > podIP.43102)
OVN → meg-client/eth0 In IP 200.200.200.200.443 > 10.131.1.6.43102: Flags [S.] (serverIP.443 > podIP.43102)
```

MEG gateway pods support custom health checks, resource requests, and reuse
of the existing selection mechanism. This OKEP rejects this approach because
it sends pod IPs over the underlay and requires custom return routes to bypass
the existing pod-network route through the management port.

## References

- [VMware NSX-T gateway NAT](https://techdocs.broadcom.com/us/en/vmware-cis/nsx/nsxt-dc/3-2/administration-guide/network-address-translation.html):
  centralized egress SNAT on Tier-0/Tier-1 gateways in active-standby mode.
- [Dynamic UDN Node Allocation](okep-5552-dynamic-udn-node-allocation.md)
- [EgressIP Node Selector](okep-6800-egressip-node-selector.md)
- [Per-destination EgressIP proposal](https://github.com/ovn-kubernetes/ovn-kubernetes/pull/6228)
- [MEG implementation][meg]
- [Kubernetes Leases](https://kubernetes.io/docs/concepts/architecture/leases/)
- [Kubernetes Pod readiness gates][pod-readiness-gates]

[meg]: https://github.com/ovn-kubernetes/ovn-kubernetes/pull/3462
[pod-readiness-gates]:
  https://k8s.io/docs/concepts/workloads/pods/pod-lifecycle/#pod-readiness-gate
