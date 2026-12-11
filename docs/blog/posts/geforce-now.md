---
date: 2026-12-15
authors:
  - girishmg
---

# Cloud Gaming on OVN-Kubernetes: How NVIDIA GeForce NOW Runs Its Data Center Network

NVIDIA GeForce NOW (GFN) renders games on GPUs in our data centers and streams the
result to a player's device. Every data center is a single Kubernetes cluster, and
OVN-Kubernetes is the only CNI in it — for pods, for Kata Containers pods, and for the
KubeVirt virtual machines that the games actually run inside. Every workload interface
in that cluster is an SR-IOV virtual function on an NVIDIA ConnectX NIC in switchdev
mode, so the OVS datapath and most of the network services we layer on top of it run in
NIC hardware rather than on the host CPU.

This post walks through how the network is put together: the server classes, the
services, the Network Attachment Definitions, and the OVN-Kubernetes features we lean on
most — multi-VTEP, NetworkQoS, MultiNetworkPolicy, stateless ACLs, EgressFirewall, and a
policy-based routing API that we have not yet upstreamed.

<!-- more -->

## What GeForce NOW is

A player opens the GFN client on a PC, Mac, Android or iOS device, a smart TV, or a
browser, picks a game from the catalog they are entitled to, and presses Play. The game
launches on a GPU in one of our data centers. From that point on the client is a thin
terminal: it ships input events up and decodes a video and audio stream coming down.

Three properties of that workload shape everything below.

The first is that it is **latency- and jitter-sensitive**. The round trip from a key
press to the corresponding pixel has to stay inside a budget that a player perceives as
local. Data centers are geo-distributed to keep the propagation part of that budget
small, which means the part we control — queueing, encapsulation, policy enforcement —
has to stay small too.

The second is that sessions are **ephemeral and uninterruptible**. A seat is created
when a player starts, is destroyed when they stop or when they hit the maximum session
length, and must not be disturbed in between. There is no live migration to fall back
on; a game seat holds a passthrough GPU. Any network change we roll out has to be safe
to apply while thousands of sessions are mid-flight.

The third is the key startup metric: the **time from Play to the first rendered frame**.
Most of that time is spent getting the game's disk image attached and the game process
started, which makes the storage network part of the critical path rather than a
background concern.

## Server classes in a data center

A data center is one Kubernetes cluster with a few hundred nodes, divided into classes:

- **GPU servers** run the game seats. These are the overwhelming majority of nodes.
- **Storage servers** host the game catalog and expose each title as a mountable disk.
- **CPU servers** run the GFN service stack — reverse proxies, internet gateways,
telemetry, session management — along with the Kubernetes control plane.

All of them have NVIDIA ConnectX NICs. There are no DPUs in this fleet: OVN-Kubernetes,
OVN and OVS run on the host, and the NIC provides SR-IOV and the hardware datapath.

```mermaid
flowchart LR
    Player(["Player device"])

    subgraph DC["GFN data center - one Kubernetes cluster"]
        subgraph SS["Storage servers"]
            ST["Storage service<br/>game catalog as disks"]
        end
        subgraph GPU["GPU servers"]
            GS["Game seat VMs"]
        end
        subgraph CPU["CPU servers"]
            RP["Reverse proxy"]
            IGW["Internet gateway"]
            SVC["GFN service stack<br/>Kubernetes control plane"]
        end
    end

    Net(["Internet"])

    ST ---|storage| GS
    GS ---|stream| RP
    GS ---|primary| IGW
    GS ---|primary| SVC
    RP <-->|"public, SNAT"| Player
    IGW <-->|"public, SNAT"| Net
```

## The services, and the networks they live on

### The game seat

A game seat is a KubeVirt VM with a Windows or Linux guest and a passthrough GPU. It has
exactly three interfaces, and each one does one job.

The **primary** interface is the cluster default network, so the seat reaches the GFN
control plane and the Kubernetes API over it the same way any pod would. It also carries
game-initiated internet traffic — a title uploading a score, syncing a save file, or
calling a publisher's authentication service — which leaves via the internet gateway
described further down.

The **stream** interface carries the encoded video and audio produced by the GPU to the
reverse proxy, and the player's input events back. This is the traffic the latency budget
is actually about.

The **storage** interface is RoCEv2 — RDMA over Converged Ethernet. When a player picks a
title, that title's disk is mounted from a storage server over this interface and the
game is launched from it. Because "Play to first frame" is the metric we optimize, this
network is tuned for throughput and tail latency: a 9000-byte MTU, a lossless RoCE
configuration in the fabric, and — as we will come back to — no connection tracking
anywhere in the path.

```mermaid
flowchart LR
    subgraph VM["Game seat VM - KubeVirt"]
        direction TB
        P["primary<br/>control and internet"]
        S["stream<br/>video, audio, input"]
        D["storage<br/>RoCEv2"]
    end

    P --> NP["NAD: ovn-primary<br/>cluster default network<br/>VF bridged into the guest"]
    S --> NS["NAD: ovn-stream<br/>layer3 secondary<br/>VF passed through to the guest"]
    D --> ND["NAD: ovn-storage<br/>layer3 secondary, MTU 9000<br/>VF passed through to the guest"]
```

The primary interface is a netdevice VF plugged into the virt-launcher pod and bridged
into the guest, because it has to behave like an ordinary pod interface for the rest of
Kubernetes. The stream and storage interfaces are VFs bound to `vfio-pci` and handed
straight to the guest, so the guest driver talks to the NIC with no host-side packet
processing at all.

### The reverse proxy

The reverse proxy also has three interfaces: a **stream** one that receives stream
traffic from game seats, a **public** one with a routable address, and a **primary** one
for GFN control and management traffic.

A seat sends its stream traffic to the reverse proxy's stream interface. From there it is
hairpinned, SNATed to a public address, and sent out to the player across one or more ISP
links. Return traffic takes the reverse path. Neither the game seat nor the player ever
sees the other's real address.

```mermaid
flowchart LR
    GS["Game seat VM<br/>stream interface"]
    RPP["Reverse proxy<br/>stream interface"]
    RPU["Reverse proxy<br/>public interface<br/>SNAT to public IP"]
    ISP(["ISP links"])
    C(["Player client"])

    GS -->|ovn-stream| RPP
    RPP -->|hairpin| RPU
    RPU -->|ovn-public| ISP
    ISP --> C
```

### The internet gateway

Game-initiated internet traffic does not go out through the reverse proxy. It goes to a
dedicated internet gateway, which forwards and SNATs it out of a public interface.

The gateway's forwarding interface sits on a layer2 network of its own. Getting a seat's
internet-bound traffic from the cluster default network onto that interface is a routing
problem, and it is the subject of the next section.

### The storage service

Storage services are VMs on storage servers. They also have three interfaces: a primary,
and two on the storage network. They export game titles as disks, and the game seats
mount them over RDMA transport — which is what puts RoCEv2 on this network rather than
plain TCP.

## One cluster, one CNI

All of this is one Kubernetes cluster and one CNI. OVN-Kubernetes runs in **interconnect
mode**, with each node as its own OVN zone — so there is no central OVN database pair for
a few hundred nodes to contend on, and a node's northbound and southbound databases
describe only that node. It runs in **shared gateway mode**, with **Multus** in front of
it so that workloads can attach to more than one network.
`clusterNetwork` in the Multus configuration points at the OVN-Kubernetes default
network, and every secondary attachment is also an OVN-Kubernetes network:

```json
{
  "cniVersion": "0.4.0",
  "name": "multus-cni-network",
  "type": "multus",
  "clusterNetwork": "ovn-primary",
  "multusNamespace": "default",
  "readinessindicatorfile": "/etc/cni/net.d/10-ovn-kubernetes.conf"
}
```

The pools of VFs are advertised to the kubelet by the
[SR-IOV network device plugin](https://github.com/k8snetworkplumbingwg/sriov-network-device-plugin),
one resource per NIC port and per driver binding, and each NAD names the resource it
draws from with the `k8s.v1.cni.cncf.io/resourceName` annotation. A representative pool
definition looks like this:

```json
{
  "resourceList": [
    {
      "resourceName": "cx_netdev",
      "resourcePrefix": "nvidia.com",
      "selectors": { "vendors": ["15b3"], "drivers": ["mlx5_core"], "pfNames": ["<pf0>#1-63"] }
    },
    {
      "resourceName": "cx_vfio",
      "resourcePrefix": "nvidia.com",
      "selectors": { "vendors": ["15b3"], "drivers": ["vfio-pci"], "pfNames": ["<pf0>#64-95"] }
    }
  ]
}
```

The three workload shapes — plain pods, Kata Containers pods, and KubeVirt VMs — all get
their networking from the same controller and the same logical topology. That is the
single biggest operational reason we are on OVN-Kubernetes. A `MultiNetworkPolicy` that
isolates the storage network does not need to know or care whether the thing on the other
end is a container or a Windows VM.

## The Network Attachment Definitions

Four networks matter for the services described above. All of the examples below are
sanitized: addresses come from RFC 1918 and
[RFC 5737](https://datatracker.ietf.org/doc/html/rfc5737) documentation ranges, and VLAN
IDs and resource names are placeholders.

### ovn-primary — the cluster default network

Every pod and every VM has an interface here. It is the OVN-Kubernetes cluster default
network, referenced by Multus as `clusterNetwork`, and it carries control traffic, the
Kubernetes API, DNS, and game-initiated internet traffic.

```yaml
apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
metadata:
  name: ovn-primary
  namespace: default
  annotations:
    k8s.v1.cni.cncf.io/resourceName: nvidia.com/cx_netdev
spec:
  config: |
    {
      "cniVersion": "0.4.0",
      "name": "ovn-primary",
      "netAttachDefName": "default/ovn-primary",
      "type": "ovn-k8s-cni-overlay"
    }
```

### ovn-stream — game seat to reverse proxy

A layer3 secondary network, one subnet per node, carrying stream traffic between the game
seats and the reverse proxies — the stream interface on both ends attaches here. There are
two NADs with the same network `name` — one requesting a passthrough VF for VM guests, one
requesting a netdevice VF for pods — which is how a single OVN network serves both
workload shapes.

```yaml
apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
metadata:
  name: ovn-stream
  namespace: default
  annotations:
    k8s.v1.cni.cncf.io/resourceName: nvidia.com/cx_vfio
spec:
  config: |
    {
      "cniVersion": "0.4.0",
      "name": "ovn-stream",
      "netAttachDefName": "default/ovn-stream",
      "topology": "layer3",
      "subnets": "10.200.0.0/16/26",
      "mtu": 1500,
      "type": "ovn-k8s-cni-overlay"
    }
```

### ovn-storage — RoCEv2 to the storage servers

Also layer3, but with a 9000-byte MTU and configured for lossless RoCEv2. The uplinks are
set to 9100 so that the GENEVE header fits without fragmenting a 9000-byte payload.

```yaml
apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
metadata:
  name: ovn-storage
  namespace: default
  annotations:
    k8s.v1.cni.cncf.io/resourceName: nvidia.com/cx_vfio
spec:
  config: |
    {
      "cniVersion": "0.4.0",
      "name": "ovn-storage",
      "netAttachDefName": "default/ovn-storage",
      "topology": "layer3",
      "subnets": "10.201.0.0/16/26",
      "mtu": 9000,
      "type": "ovn-k8s-cni-overlay"
    }
```

### ovn-public — the public underlay

A `localnet` network on a tagged VLAN, carrying the public-facing interfaces of the
reverse proxies and the internet gateways. `excludeSubnets` keeps OVN-Kubernetes IPAM
away from the addresses that physical routers and other non-Kubernetes consumers already
own on that segment, starting with the next-hop router.

```yaml
apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
metadata:
  name: ovn-public
  namespace: gfn-public
  annotations:
    k8s.v1.cni.cncf.io/resourceName: nvidia.com/cx_vfio
spec:
  config: |
    {
      "cniVersion": "0.4.0",
      "name": "ovn-public",
      "netAttachDefName": "gfn-public/ovn-public",
      "topology": "localnet",
      "subnets": "203.0.113.0/26",
      "excludeSubnets": "203.0.113.0/30,203.0.113.8/31",
      "vlanID": 4000,
      "mtu": 1500,
      "type": "ovn-k8s-cni-overlay"
    }
```

## Every interface is a hardware-offloaded VF

There are no `veth` pairs in this cluster. Every workload interface, on every network, is
an SR-IOV virtual function on a ConnectX NIC running in **switchdev** mode. What OVS sees
in `br-int` is not the VF but its *representor*: a kernel netdev that exists purely so
that OVS can install flows against the VF. See the upstream
[hardware offload guide](../../features/hardware-offload/ovs-kernel.md) for how that is
wired up.

```
# ovs-vsctl show, on a GPU server
    Bridge br-int
        fail_mode: secure
        datapath_type: system
        Port enp1s0f0r34          <-- VF representor for a game seat interface
            Interface enp1s0f0r34
        Port ovn-9c460c-0
            Interface ovn-9c460c-0
                type: geneve
                options: {csum="true", key=flow, local_ip="10.135.0.11", ...}
```

The first packet of a flow goes up to the kernel datapath, OVS resolves it against the
OpenFlow pipeline that `ovn-controller` installed, and the resulting datapath flow is
pushed into the NIC through TC. Every subsequent packet of that flow is switched,
rewritten, NATed and marked in the ASIC — NVIDIA's ASAP² — and never touches a host CPU
core.

This matters for three separate reasons, and the third is the one that is easy to
overlook.

It matters for **latency**, because a hardware-switched packet avoids the host's
scheduling and interrupt jitter entirely. It matters for **throughput**, because a GPU
server with dozens of seats streaming simultaneously would otherwise spend a meaningful
fraction of its cores on packet processing. And it matters for **density**: cores not
spent on networking are cores available to the game seats, and seats-per-server is the
number our capacity planning is built on.

The important consequence for how we write policy is that offload is not just for the
datapath. The ACLs that implement `MultiNetworkPolicy`, the NAT that implements SNAT, and
the DSCP marking that implements `NetworkQoS` are all expressed as OVN logical flows,
which become OpenFlow rules, which become hardware flows. A policy is not something we
pay for on the host — unless it forces connection tracking, which is the subject of a
later section.

## Multi-VTEP: giving a service its own NIC

A GPU server has one NIC, and every game seat on it shares that NIC. That is fine: the
seats are peers, they are all the same kind of workload, and nothing is gained by
separating them.

The CPU servers are a different problem. A reverse proxy terminates thousands of
concurrent player sessions, and it is the one service in the data center that is directly
exposed to the internet. We do not want it sharing a physical port with the telemetry
pods, the session managers, and whatever else happens to be scheduled on the same node —
not for throughput, not for the noisy-neighbour effect on tail latency, and not from a
blast-radius point of view. So CPU servers have several NICs, and the overlay traffic for
a given service is pinned to one of them.

Pinning the *underlay* side is easy; the question is what happens to the overlay. Traffic
between a reverse proxy on one node and a game seat on another is GENEVE-encapsulated,
and encapsulation happens in `br-int`, which is shared by every workload on the node. If
there is one tunnel endpoint, every pod's overlay traffic leaves through the same NIC no
matter which VF it was allocated. Dedicating a NIC to a service would accomplish nothing.

[Multi-VTEP](../../features/multiple-networks/multi-vtep.md) is the feature that closes
that gap. Each NIC gets its own tunnel endpoint, and OVN picks the right one based on
which interface the packet came from and which interface it is going to. On a CPU server
that looks like this:

```
# ovs-vsctl show, on a CPU server
    Bridge brbond0
        Port bond0            <-- NIC 1, general service traffic
        Port vtep0
            Interface vtep0
                type: internal
    Bridge brbond1
        Port bond1            <-- NIC 2, dedicated to the reverse proxy
        Port vtep1
            Interface vtep1
                type: internal
    Bridge brbond2
        Port bond2            <-- NIC 3, dedicated to the internet gateway
        Port vtep2
            Interface vtep2
                type: internal
```

The VTEP interfaces, their addresses, the bonds underneath them and the source-based
routing that steers each VTEP's traffic out of its own NIC are all configured by the host
provisioning layer before OVN-Kubernetes starts — this is the part of the feature that
depends on the underlay rather than on the CNI:

```
$ ip rule list
6081:   from 10.136.0.11 lookup 6081 proto static
6082:   from 10.136.0.12 lookup 6082 proto static
6083:   from 10.136.0.13 lookup 6083 proto static
```

OVN-Kubernetes then does the association. The chassis advertises all three addresses in
`external_ids:ovn-encap-ip`, and a mapping from physical function to tunnel endpoint in
`external_ids:ovn-pf-encap-ip-mapping`. When ovnkube-node plugs a pod's VF into `br-int`,
it works out which PF that VF belongs to, looks up the mapping, and stamps the resulting
address on the OVS port. `ovn-controller` propagates it to the port binding in the
southbound database, and from then on OVN uses it as the source address of the tunnel for
anything that interface sends.

The visible result is that `br-int` holds more than one tunnel to the same remote
chassis, distinguished by which local endpoint they originate from:

```
    Bridge br-int
        Port ovn-d266af-2
            Interface ovn-d266af-2
                type: geneve
                options: {local_ip="10.136.0.11", remote_ip="10.136.4.23", tos=inherit, ...}
        Port ovn-41e66a-0
            Interface ovn-41e66a-0
                type: geneve
                options: {local_ip="10.136.0.13", remote_ip="10.136.4.23", tos=inherit, ...}
```

A reverse proxy's stream VF is allocated from the NIC behind `vtep1`, so every encapsulated
packet it sends leaves on that NIC and arrives at the remote node addressed to that node's
corresponding endpoint. Nothing in the service's configuration mentions a NIC; the binding
falls out of which SR-IOV resource pool its NAD draws from. That is the part we like about
this feature — NIC assignment is a property of the network attachment, not a thing each
application has to be taught.

The same separation covers the public side, because a `localnet` network is patched into
the bridge of the NIC that carries it. A reverse proxy's internet-facing traffic and an
internet gateway's internet-facing traffic do not share a port either.

GPU servers do not need any of this and do not have it: one NIC, one tunnel endpoint, no
source-based routing rules. Multi-VTEP costs nothing where it is not used.

## NetworkQoS: marking tiers so every hop can tell them apart

GFN has service tiers, and the network has to be able to treat them differently —
not just at one chokepoint, but at every hop between the game seat and the player or the
internet. The mechanism for that is the oldest one in the book: mark the packet at the
source with a DSCP code point, and let every device along the path act on the mark.

OVN-Kubernetes gives us exactly that with the
`NetworkQoS` [CR](../../features/network-qos/index.md), enabled with
`--enable-network-qos`. We select the seats of a given class with a pod selector and set
the code point:

```yaml
apiVersion: k8s.ovn.org/v1alpha1
kind: NetworkQoS
metadata:
  name: free-tier-gameseat
  namespace: gfn-gs
spec:
  priority: 100
  podSelector:
    matchLabels:
      gfn.example.com/seat-tier: free
  egress:
    - dscp: 36
```

There is no `networkSelectors` block because the traffic this policy marks is on the
cluster default network, and an omitted selector is how you say that. A `NetworkQoS`
applies to one network, so covering both directions a seat's traffic can take means one
policy per network: this one for game-initiated internet traffic on the default network,
and a second selecting the `ovn-stream` attachment for the video and audio going to the
player.

Seats that do not match keep the default code point, so the fabric sees two distinguishable
classes without us having to write a rule for every tier. OVN-Kubernetes turns this into a
single row in the northbound `QoS` table, attached to the logical switch the seats are on,
and from there into a hardware flow that rewrites the DSCP field.

One configuration detail makes this work end to end rather than only inside OVN, and it
is not part of OVN-Kubernetes. Traffic between nodes is GENEVE-encapsulated, and by
default the outer header's TOS byte is independent of the inner packet's. Copying the
inner DSCP onto the outer header is an OVN chassis setting, applied on each node:

```bash
ovs-vsctl set open . external_ids:ovn-encap-tos=inherit
```

Without it the `NetworkQoS` rule still marks the inner packet, but the physical fabric —
which only ever sees the outer header — has nothing to classify on. With it,
game-initiated internet traffic arrives at the internet gateway already marked and can be
queued there according to the player's tier.

## AdminPolicyBasedRoute: steering internet traffic to a gateway

Internet-bound traffic from a game seat's primary interface enters the OVN logical
topology like any other packet on the default network. Left alone, OVN would send it to
the node's gateway router and straight out. We want it to go to an internet gateway
instead, where it can be SNATed to a controlled public address and subjected to the
gateway's policy.

This is where we use a CR that does not exist upstream. `AdminPolicyBasedRoute` is a
downstream feature, open-sourced in our fork at
[dsx-ai-factory/ovn-kubernetes](https://github.com/dsx-ai-factory/ovn-kubernetes). It is a
cluster-scoped API that installs a logical router policy on the cluster router for a
named network: *traffic from these pods, to these destinations, reroute to this next hop*.

Upstream has a related API,
[`AdminPolicyBasedExternalRoute`](../../api-reference/admin-epbr-api-spec.md), which sends
a selected namespace's egress traffic to external gateways — either static next-hop
addresses or gateway pods, whose address can be read from a named network attachment.
What it does not have is the two things this use case depends on: it selects source
namespaces where we need to select source *nodes*, since gateway sharding follows the
GPU servers, and it routes all egress alike where we need a destination match, so that
RFC 1918 keeps its normal path and only internet-bound traffic is diverted. The
downstream CR adds both, plus a `networkAttachmentName` that says which OVN-Kubernetes
network the policy is installed on.

```yaml
apiVersion: k8s.ovn.org/v1beta1
kind: AdminPolicyBasedRoute
metadata:
  name: igw-pbr-a
spec:
  networkAttachmentName: default/ovn-primary
  policies:
    - from:
        nodeSelector:
          matchLabels:
            gfn.example.com/igw: a
      to:
        cidr: 0.0.0.0/0
        except:
          - 10.0.0.0/8
          - 172.16.0.0/12
          - 192.168.0.0/16
      nexthop:
        ips:
          - 10.132.0.251
```

The `from` selector picks seats by the node they are running on, which is how we shard
seats across several gateways: each group of GPU servers carries a label naming the
gateway address it should use, and there is one `AdminPolicyBasedRoute` per address. The
`to` block says "the internet" the only way you can say it without a routing table —
everything except RFC 1918.

The next hop is the address of the internet gateway's interface on the gateway network:

```mermaid
flowchart LR
    GS["Game seat VM<br/>primary interface"]
    CR["OVN cluster router<br/>logical router policy<br/>priority 80, reroute"]
    OV(["GENEVE overlay"])
    IGW["Internet gateway<br/>interface address<br/>10.132.0.251"]
    NAT["SNAT to public IP"]
    NET(["Internet"])

    GS --> CR
    CR -->|"dst not RFC1918"| OV
    OV --> IGW
    IGW --> NAT --> NET
```

The reroute happens on the cluster router, so the packet is still on the overlay when the
decision is made; OVN encapsulates it to whichever node hosts the gateway and resolves the
next hop on the gateway network there. Nothing on the game seat is aware of any of this —
the seat has a default route and that is all.

What this looks like once it has landed in the northbound database is a single policy on
the cluster router:

```
priority : 80
match    : "ip4.src == {$a_gfn_gs_igw_a} && ip4.dst == 0.0.0.0/0 &&
            ip4.dst != {10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16}"
action   : reroute
nexthops : ["10.132.0.251"]
```

We would like to upstream this. The shape of the API is deliberately close to the
existing `AdminPolicyBasedExternalRoute`, and the main open question is whether to extend
that CR with a network reference or keep a separate kind.

## MultiNetworkPolicy on the secondary networks

`NetworkPolicy` only governs the cluster default network. For the stream, storage and
public networks we use
[`MultiNetworkPolicy`](../../features/multiple-networks/multi-network-policies.md), which
OVN-Kubernetes implements as ACLs on the secondary network's logical switches. Each
policy names the networks it applies to with the
`k8s.v1.cni.cncf.io/policy-for` annotation. It is off by default — the examples below do
nothing at all without `--enable-multi-networkpolicy` on top of `--enable-multi-network`.

Every namespace starts from a deny-all on the public network, so nothing is reachable
from the internet until something explicitly opens it:

```yaml
apiVersion: k8s.cni.cncf.io/v1beta2
kind: MultiNetworkPolicy
metadata:
  name: public-deny-all
  namespace: gfn-gs
  annotations:
    k8s.v1.cni.cncf.io/policy-for: gfn-public/ovn-public
spec:
  podSelector: {}
  policyTypes: [Ingress, Egress]
```

On **ovn-stream**, the game seat namespace allows ingress only from the reverse proxy
namespace, on the specific UDP and TCP ports the streaming protocol uses, and allows
egress only to the telemetry service and to the relay ports on the proxies. A seat cannot
reach another seat on the stream network at all, which is the property we care about
most: a compromised game process gets no lateral reach toward anybody else's session.

On **ovn-public**, the reverse proxy namespace allows ingress from the internet on the
ports the client connects to, and egress to the internet on the ports the stream uses,
with RFC 1918 excluded in both directions so a public-facing interface can never be used
to re-enter the private estate.

On **ovn-storage**, the game seat namespace allows exactly one thing to the storage
namespace: UDP 4791 for RoCEv2. Nothing else, in either direction.

## Stateless ACLs on the storage network

That last policy has a problem, and it is the most interesting constraint in this whole
deployment.

An ordinary `MultiNetworkPolicy` is stateful. OVN implements it by sending packets
through `conntrack`, committing new connections, and matching replies against established
state. That is the right default — it is what lets you write an ingress rule without also
writing the matching egress rule for return traffic. But a packet that has to be
conntracked cannot be fully offloaded in the same way, and RoCEv2 is precisely the traffic
where that cost is unacceptable: it is high-rate, latency-sensitive, and sits directly on
the Play-to-first-frame path.

OVN-Kubernetes supports **stateless ACLs** for exactly this case, requested with the
`k8s.ovn.org/acl-stateless` annotation on the policy:

```yaml
apiVersion: k8s.cni.cncf.io/v1beta2
kind: MultiNetworkPolicy
metadata:
  name: allow-storage-stateless
  namespace: gfn-gs
  annotations:
    k8s.ovn.org/acl-stateless: "true"
    k8s.v1.cni.cncf.io/policy-for: default/ovn-storage
spec:
  podSelector: {}
  policyTypes: [Egress, Ingress]
  egress:
    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: gfn-storage
      ports:
        - { protocol: UDP, port: 4791 }
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: gfn-storage
      ports:
        - { protocol: UDP, port: 4791 }
```

The annotation needs `--enable-stateless-netpol`, which defaults to false; without it the
policy controller ignores the annotation and generates ordinary stateful ACLs. With the
flag on, the ACLs OVN generates are `allow-stateless` rather than `allow-related`, so
matching packets bypass conntrack entirely and stay on the offloaded path.

The tradeoff is real and worth stating plainly. A stateless policy does not know about
connections, so it cannot allow return traffic implicitly — you have to write both
directions, which is why the policy above has a symmetric ingress and egress rule. It also
cannot distinguish a reply from an unsolicited packet; anything matching the five-tuple is
allowed. On a storage network whose only legitimate traffic is RDMA between two known
namespaces, that is an acceptable loss of precision.

## EgressFirewall everywhere

`MultiNetworkPolicy` governs the secondary networks. For egress from the cluster default
network we use
[`EgressFirewall`](../../features/network-security-controls/egress-firewall.md), and we
apply it in every namespace that runs a GFN workload. The shape is the same everywhere:

```yaml
apiVersion: k8s.ovn.org/v1
kind: EgressFirewall
metadata:
  name: default
  namespace: gfn-gs
spec:
  egress:
    - type: Allow
      to:
        cidrSelector: 10.133.0.64/26   # Kubernetes API server endpoints
    - type: Deny
      to:
        cidrSelector: 10.0.0.0/8
    - type: Deny
      to:
        cidrSelector: 172.16.0.0/12
    - type: Deny
      to:
        cidrSelector: 192.168.0.0/16
```

`cidrSelector` takes one CIDR, so closing the private space takes one `Deny` per RFC 1918
range. Rules are evaluated in order and anything not matched is allowed, so together they
say: this namespace may reach the Kubernetes API server, may reach the internet, and may
reach nothing else in RFC 1918 space. Namespaces whose services legitimately need to
talk to other internal services get additional `Allow` rules above the `Deny`;
namespaces that have no business reaching the API server simply omit the first rule.

Two things about that are worth being precise about, because both are easy to read as
more than they are. The deny covers the three RFC 1918 ranges and nothing else — a
destination in, say, `100.64.0.0/10` matches no rule and is allowed, which is the same
"not matched is allowed" behavior that lets the internet through. And `EgressFirewall`
governs traffic on its way out of the cluster network: where a rule's CIDR overlaps the
pod subnet, OVN-Kubernetes excludes that subnet from the generated ACL, so a `Deny` on
`10.0.0.0/8` becomes `ip4.dst == 10.0.0.0/8 && ip4.dst != <pod subnet>`. Pod-to-pod
traffic inside the cluster is not what this rule controls; `NetworkPolicy` is.

Writing it this way means the private estate is closed by default and each opening is a
line of YAML in the namespace that needs it, reviewed with that namespace's code. It also
composes cleanly with the per-network policies: a game seat is restricted on the default
network by `EgressFirewall`, on the stream and storage networks by `MultiNetworkPolicy`,
and on the public network by a deny-all it never overrides.

## Debugging with ovn-kubernetes-mcp

The gap between "the CR says what I meant" and "the NIC is doing what I meant" is
several translations deep: CR, northbound database, logical flows, southbound database,
OpenFlow, datapath, hardware. Debugging used to mean knowing which `ovn-nbctl`,
`ovn-sbctl`, `ovs-ofctl` and `ovs-appctl` invocation to reach for, and then knowing which
of the hundreds of nodes to run it on — which, in interconnect mode where each node is
its own zone, is not a detail you can skip.

[ovn-kubernetes-mcp](https://github.com/ovn-kubernetes/ovn-kubernetes-mcp) is an MCP
server that exposes those commands as read-only tools an AI assistant can call. It covers
the OVN layer (`ovn-nbctl show`, table reads, `lflow-list`, `ovn-trace`), the OVS layer
(`ovs-vsctl`, `ovs-ofctl dump-flows`, `ovs-appctl`), host kernel state (conntrack, nftables,
iproute2), and plain `kubectl` reads. Every call targets a zone, so the assistant picks the
node instead of the engineer doing it.

A concrete example. A tier-differentiation change went in, and the question was whether
free-tier seats were actually being marked. Previously that would have been: find a node
hosting a free-tier seat, exec into its `ovnkube-node` pod, run `ovn-nbctl list QoS`,
read the external IDs to work out which CR each row came from. Instead:

> Is the free-tier NetworkQoS actually programmed on the node running this seat?

The assistant resolved the seat to its node, read the northbound `QoS` table in that
node's zone, and came back with the row:

```
action       : {dscp=36}
direction    : to-lport
priority     : 11000
match        : "ip4.src == {$a_gfn_gs_free_tier}"
external_ids : {"k8s.ovn.org/owner-type"=NetworkQoS,
                "k8s.ovn.org/name"="gfn-gs:free-tier-gameseat", ...}
```

The `external_ids` tie the row back to the CR by name, which is the step that usually
costs the most time when several features write to the same table. The same pattern works
for the policy-based routes — asking which internet gateway a given seat's traffic is
steered to returns the priority-80 `Logical_Router_Policy` and its next hop, read from
that node's own northbound database rather than inferred from the CRs.

What makes this useful rather than a novelty is that it is read-only by construction. We
are comfortable pointing it at a production data center precisely because there is no tool
in it that can change state.

## Validating the SDN layer with kubernetes-traffic-flow-tests

Policy that is correct on paper and correct in the northbound database can still be wrong
on the wire, usually in the combinations nobody thought to check: pod to pod on the same
node versus across nodes, pod to service, host-network pod to pod, traffic that crosses a
gateway. We use
[kubernetes-traffic-flow-tests](https://github.com/ovn-kubernetes/kubernetes-traffic-flow-tests)
to cover that matrix.

The tool runs a declarative set of connectivity tests across the cluster: for each
scenario it places a client and a server deliberately — same node, different nodes, host
network, external endpoint — runs a traffic generator between them, and asserts the
expected outcome, including the cases that are supposed to *fail*. A run tells us not just
that connectivity works, but that isolation works.

We run it on pre-production and production clusters, and on any cluster that has had its
SDN configuration changed, before game seats are scheduled onto it. The scenarios that
matter most to us are the ones that exercise the parts of the topology we have customized:
pod-to-pod across nodes, which proves the GENEVE overlay and the node-to-node path; the
same test with large frames, which proves the 9000-byte storage path end to end including
the uplink MTU; traffic to an external destination, which proves the gateway and SNAT
path; and the negative cases, which prove that the deny-all policies are actually
denying.

"Good" is a clean run with every expected-pass scenario passing and every expected-fail
scenario failing, at the throughput we expect for the interface class. A clean run on a
node is what qualifies it to take sessions.

## Where we are, and what is next

The thing we would highlight to anyone evaluating OVN-Kubernetes for a workload like this
is not any single feature — it is that one CNI covers containers, Kata pods and KubeVirt
VMs across four networks with completely different characteristics, and that the policy
APIs are expressive enough that we have not had to write a sidecar or an agent to fill a
gap. ACLs, NAT, QoS marking and routing are all OVN constructs, which means they are all
offloadable to the NIC, which is what makes a GPU server able to spend its cores on games
instead of packets.

Where we are heading is away from Network Attachment Definitions. Everything in this post
is built on NADs, and they have carried us a long way, but the model shows its age at this
size. A NAD's configuration is an opaque CNI JSON document inside a string field: nothing
validates it at admission, a typo in `subnets` or a `name` that does not match its
siblings surfaces much later as a pod that will not start, and there is no status to tell
us whether the network was ever realized. We also carry two NAD objects for every network
— one naming a netdevice VF pool for pods, one naming a passthrough pool for VM guests —
whose network settings have to stay identical down to the field, differing only in the
resource annotation and in `netAttachDefName`, which has to name each NAD's own
namespace and name or the attachment is rejected.

[User Defined Networks](../../features/user-defined-networks/user-defined-networks.md)
fix most of that by being an actual API. A `ClusterUserDefinedNetwork` is a validated CRD
with a schema and a status, it selects the namespaces it applies to by label instead of
needing an object per namespace, and it reports conditions when reconciliation fails.
More importantly it changes the default: workloads on different UDNs are isolated because
they are on different networks, not because somebody remembered to write a
`MultiNetworkPolicy`. That inverts the failure mode of a mistake, and today's direction is
the wrong one — a forgotten policy means too much reach.

The piece that makes the move practical for us is
[`ClusterNetworkConnect`](../../features/user-defined-networks/cluster-network-connect.md).
Our topology is not a set of islands: the seats' network has to reach the internet
gateways, and a network that is isolated by default is only useful if the few connections
it genuinely needs can be declared. CNC does exactly that — name the networks, say whether
you want pod connectivity, service connectivity or both, and let the controller build the
transit router between them. Connections are explicit, symmetric and non-transitive, so
the reachability of a network is something you can read off a handful of objects rather
than reconstruct from a pile of policy.

CNC connects primary UDNs and CUDNs, and nothing else — not the cluster default network,
not a secondary attachment. So it is not a layer we can put over the topology described
above; the seats and the gateways both have to land on primary user defined networks
first. That is the migration, and the two halves of it arrive together.
