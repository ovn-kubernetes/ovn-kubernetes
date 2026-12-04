# Testing Guide

This guide explains how OVN-Kubernetes E2E tests are organized, selected, and
executed. CI lanes are defined in `test/profiles`; see its README for the
format and for running a lane locally.

## Test Types

| Type | What It Tests | Make Target | Runner |
|------|--------------|-------------|--------|
| Upstream K8s E2E | Conformance and sig-network | `shard-conformance`, `shard-network` | `e2e.test` via ginkgo |
| OVN-Kubernetes Control Plane | OVN-Kubernetes features | `control-plane` | Ginkgo CLI (`go tool ginkgo run`) |
| Conformance | NetworkPolicy V2 | `conformance` | `go test` |
| Traffic Flow | Traffic validation | `traffic-flow-tests` | Python TFT |
| Tools | ovnkube-trace | `tools` | Shell |

## Feature Labels

Tests are tagged with Ginkgo labels defined in `test/e2e/feature/features.go`.
Labels follow the pattern `Feature:<Name>` and control which tests are included
or excluded in each CI lane.

| Label | Area |
|-------|------|
| `Feature:Service` | Services, NodePort, MetalLB |
| `Feature:NetworkPolicy` | ACL logging, ICMP bypass |
| `Feature:AdminNetworkPolicy` | ANP/BANP |
| `Feature:BaselineNetworkPolicy` | BANP |
| `Feature:NetworkSegmentation` | User Defined Networks |
| `Feature:EgressIP` | EgressIP |
| `Feature:EgressFirewall` | Egress firewall rules |
| `Feature:EgressService` | Egress via services |
| `Feature:EgressQos` | Egress QoS marking |
| `Feature:ExternalGateway` | External gateway |
| `Feature:Multicast` | IGMP multicast |
| `Feature:MultiHoming` | Multi-homing / multi-network |
| `Feature:PersistentIPs` | Persistent IPs across pod and VM restarts |
| `Feature:DHCPIPAM` | Localnet networks with DHCP IPAM |
| `Feature:Uplink` | UDN uplinks |
| `Feature:DPU` | DPU simulator specs that disrupt a host node |
| `Feature:RouteAdvertisements` | BGP route advertisements |
| `Feature:RouteAdvertisementsDynamicUDN` | BGP with dynamic UDN allocation |
| `Feature:EVPN` | Ethernet VPN |
| `Feature:NoOverlay` | No-overlay mode |
| `Feature:NetworkQos` | NetworkQoS DSCP |
| `Feature:NetworkConnect` | ClusterNetworkConnect |
| `Feature:VirtualMachineSupport` | KubeVirt VM live migration |
| `Feature:NodeIPMACMigration` | Node IP/MAC migration |
| `Feature:Unidle` | Service unidling |
| `Feature:DisablePacketMTUCheck` | Gateway MTU |
| `Feature:OVSCPUPin` | OVS CPU pinning |
| `Feature:Interconnect` | Multi-zone interconnect |
| `Feature:MACSecurity` | MAC spoofing protection |
| `Feature:Metrics` | Metrics |

## Test Selection

Which specs a lane runs is decided in this order:

1. **Lane profile** (`test/profiles/<lane>.yaml`): the lane's settings. CI builds
   the `e2e` job matrix from the profiles and derives each lane's environment
   with `test/scripts/lane-env.sh`; see [the profiles README](https://github.com/ovn-kubernetes/ovn-kubernetes/blob/master/test/profiles/README.md).
2. **Suite routing** (`WHAT`): the e2e job runs one or more suites per lane,
   such as `WHAT="Network Segmentation"`. `test/scripts/e2e-cp.sh` turns `WHAT`
   into a focus or a label requirement, and keeps the suites that only their
   own lanes run (External Gateway, KubeVirt, ClusterNetworkConnect, Node IP
   migration) out of the others.
3. **Feature labels**: when a lane does not enable a feature, `e2e-cp.sh`
   filters out its specs by label (`--label-filter="!(Feature:EVPN)"`).
4. **Spec skips**: a spec that needs a particular IP family, gateway mode or
   network configuration calls `ginkgo.Skip()` itself, through a helper such as
   `isPlatformIPv6Enabled()` or `isAdvertiseDefaultNetworkEnabled()` in
   `test/e2e/util.go`. Do not read a new setting from the environment in a
   spec or helper: add it as a `Config` constant in
   `test/e2e/deploymentconfig/api`, implement it for kind, and check it with
   `IsConfigurationEnabled()`, so that other providers can answer it too.

When adding a test, gate a whole feature suite with its feature label, and
anything narrower with a skip in the spec that states the reason. A skip that
covers a whole container goes in a `BeforeEach` registered before the
container's framework, so no namespace is created for a skipped spec. Do not
add name patterns to `e2e-cp.sh`: they break silently when a spec is renamed.

To see which specs a lane selects, without a cluster:

```shell
make -C test run-profile PROFILE=<lane> MODE=--list-specs
```

It runs the lane's `test/e2e` suites through Ginkgo's dry run. It does not list
the upstream specs of `shard-conformance` and similar lanes, which run no
`test/e2e` suite. A dry run does not execute spec bodies, so specs that skip
themselves at run time still appear; the JSON reports of a CI run list them as
skipped.

## Running Tests Locally

### Prerequisites

- Docker, or Podman with `skopeo`. With Podman, export
  `KIND_EXPERIMENTAL_PROVIDER=podman` before creating the cluster; see
  [Launching OVN-Kubernetes on KIND](../installation/launching-ovn-kubernetes-on-kind.md)
- A Linux host (amd64 or arm64): the kind setup downloads Linux binaries and
  installs them with `sudo`
- Go (version matching `go-controller/go.mod`)
- `jq`, which the kind setup checks for
- `jinjanate`, from the `jinjanator` Python package (`pipx install "jinjanator[yaml]"`)
- ~20 GB free disk space

### Quick Start

```bash
# Set environment variables for your configuration
export OVN_GATEWAY_MODE=shared
export PLATFORM_IPV4_SUPPORT=true
export PLATFORM_IPV6_SUPPORT=false
export KIND_INSTALL_INGRESS=true
export KIND_ALLOW_SYSTEM_WRITES=true

# Deploy Kind cluster with OVN-Kubernetes
make -C test install-kind

# Run tests
make -C test control-plane WHAT="Services"
```

### Common Scenarios

**Control plane (shared gateway, IPv4)**:
```bash
export OVN_GATEWAY_MODE=shared
export PLATFORM_IPV4_SUPPORT=true
export PLATFORM_IPV6_SUPPORT=false
# The Load Balancer Service tests need MetalLB, as in the CI control-plane lanes.
export KIND_INSTALL_METALLB=true
make -C test install-kind
make -C test control-plane
```

**Network Segmentation (UDN)**:
```bash
export ENABLE_MULTI_NET=true
export ENABLE_NETWORK_SEGMENTATION=true
export OVN_GATEWAY_MODE=shared
export PLATFORM_IPV4_SUPPORT=true
export PLATFORM_IPV6_SUPPORT=true
# Some Network Segmentation specs use LoadBalancer services, which need MetalLB.
export KIND_INSTALL_METALLB=true
make -C test install-kind
make -C test control-plane WHAT="Network Segmentation"
```

**BGP / Route Advertisements**:
```bash
export ENABLE_MULTI_NET=true
export ENABLE_NETWORK_SEGMENTATION=true
export ENABLE_ROUTE_ADVERTISEMENTS=true
export OVN_GATEWAY_MODE=local
export PLATFORM_IPV4_SUPPORT=true
export PLATFORM_IPV6_SUPPORT=true
make -C test install-kind
make -C test control-plane WHAT="BGP"
```

`WHAT="BGP"` runs the route advertisement suites only: the rest of the
control-plane suite needs settings this cluster does not have, such as MetalLB.
To run a whole BGP lane with CI's settings, use its profile, for example
`make -C test run-profile PROFILE=bgp-local-dualstack-dns`.

**Dual-stack conformance**:
```bash
export OVN_GATEWAY_MODE=local
export PLATFORM_IPV4_SUPPORT=true
export PLATFORM_IPV6_SUPPORT=true
make -C test install-kind
make -C test shard-conformance
```

**Single test by name**:
```bash
make -C test control-plane WHAT="Should validate the egress IP SNAT functionality for stateful-sets"
```

### Cleanup

```bash
kind delete cluster --name ovn
```

## CI Matrix

The `e2e` job runs the 39 lanes defined by the profiles in `test/profiles`. A
lane runs as one job named `e2e (<lane>)`, or, when its profile declares
`shards:`, as one job per shard named `e2e (<lane>/<shard>)`: for example
`e2e (bgp-local-dualstack-dns/networks)` and `e2e (bgp-local-dualstack-dns/rest)`.
The 39 lanes make 67 jobs. Lanes by target:

| Category | Lanes | Target |
|----------|-------|--------|
| Conformance | 7 | `shard-conformance` |
| Control Plane | 6 | `control-plane` |
| Multi-Homing / Migration | 3 | `multi-homing`, `node-ip-mac-migration` |
| External Gateway | 4 | `external-gateway` |
| KubeVirt | 2 | `kv-live-migration` |
| Network Segmentation | 5 | `network-segmentation`, `network-segmentation-dynamic` |
| BGP | 7 | `bgp`, `bgp-no-overlay`, `bgp-no-overlay-dynamic`, `bgp-loose-isolation`, `bgp-managed` |
| EVPN / No uplink / Traffic / Tools / Serial | 5 | `evpn`, `no-uplink`, `traffic-flow-test-only`, `tools`, `serial` |

Outside the matrix, the workflow also runs the upgrade jobs and the dual-stack
conversion job. `make -C test run-profile PROFILE=<lane>` runs a lane locally.

## Test Images

Test container images are defined in
`test/e2e/deploymentconfig/configs/kind/kind.go` and read through
`test/e2e/images`. The images with an override variable in this table can be
overridden through it; the others cannot:

| Image | Default | Override Variable |
|-------|---------|-------------------|
| agnhost | upstream Kubernetes e2e test image | `AGNHOST_IMAGE` |
| nginx | upstream Kubernetes e2e test image | `NGINX_IMAGE` |
| netshoot | `ghcr.io/nicolaka/netshoot:v0.16` | `NETSHOOT_IMAGE` |
| frr | `quay.io/frrouting/frr:10.5.3` | `FRR_IMAGE` |
| Fedora KubeVirt container disk | `quay.io/kubevirtci/fedora-with-test-tooling:v20250416-e37573e` | `FEDORA_KUBEVIRT_CONTAINER_DISK_IMAGE` |
| dnsmasq | `docker.io/andyshinn/dnsmasq:2.83`, pinned by digest | none |

## Further Reading

- [Local Testing Guide](local_testing_guide.md) -- Step-by-step setup including
  building Kubernetes components and configuring kubeconfig.
- [CI Testing Guide](../ci/ci.md) -- CI pipeline overview, debugging failures,
  and PR comment commands.
- `test/profiles/README.md` -- The lane profiles: format, keys, and how to run
  or list a lane locally.
