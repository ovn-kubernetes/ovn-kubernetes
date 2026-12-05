# Testing Guide

This guide explains how OVN-Kubernetes E2E tests are organized, selected, and
executed. For the full reference, see `test/README.md` in the repository root.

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

Test selection happens across four layers:

1. **CI matrix** (`.github/workflows/test.yml`): Defines 37 lane configurations,
   each setting environment variables that control which features are enabled.
2. **Shell scripts** (`test/scripts/e2e-cp.sh`, `e2e-kind.sh`): Read environment
   variables and build `--skip`, `--focus`, and `--label-filter` arguments.
3. **Ginkgo labels**: Tests declare their feature labels at the `Describe` level.
4. **Runtime skips**: Tests call `ginkgo.Skip()` based on cluster state.

To understand which tests run in a given CI lane, check all four layers. The
CI lane name follows the pattern:
`<target>-<ha>-<gateway-mode>-<ipfamily>-<snat>-<bridge>-<ic>-<image_family>`.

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

The CI runs 37 E2E lanes. Key lane categories:

| Category | Lanes | Target |
|----------|-------|--------|
| Conformance | 7 | `shard-conformance` |
| Control Plane | 6 | `control-plane` |
| Multi-Homing / Migration | 3 | `multi-homing`, `node-ip-mac-migration` |
| External Gateway | 4 | `external-gateway` |
| KubeVirt | 2 | `kv-live-migration` |
| Network Segmentation | 4 | `network-segmentation`, `network-segmentation-dynamic` |
| BGP | 6 | `bgp`, `bgp-no-overlay`, `bgp-no-overlay-dynamic`, `bgp-loose-isolation` |
| EVPN / Traffic / Tools / Serial | 4 | `evpn`, `traffic-flow-test-only`, `tools`, `serial` |
| Upgrade | 2 | `ovn-upgrade-e2e` |
| Dual-stack Conversion | 1 | `e2e-dual-conversion` |

See `test/README.md` for the complete lane-by-lane breakdown with all
configuration options.

## Test Images

Test container images are defined in `test/e2e/images/images.go`. Each can be
overridden via environment variables:

| Image | Default | Override Variable |
|-------|---------|-------------------|
| agnhost | `registry.k8s.io/e2e-test-images/agnhost` | `AGNHOST_IMAGE` |
| iperf3 | `quay.io/sronanrh/iperf:latest` | `IPERF3_IMAGE` |
| netshoot | `ghcr.io/nicolaka/netshoot:v0.13` | `NETSHOOT_IMAGE` |
| nginx | `nginx:1` | `NGINX_IMAGE` |
| frr | `quay.io/frrouting/frr:10.5.3` | `FRR_IMAGE` |

## Further Reading

- [Local Testing Guide](local_testing_guide.md) -- Step-by-step setup including
  building Kubernetes components and configuring kubeconfig.
- [CI Testing Guide](../ci/ci.md) -- CI pipeline overview, debugging failures,
  and PR comment commands.
- `test/README.md` -- Full reference for the test infrastructure, including all
  37 matrix lanes, environment variables, kind-helm.sh flags, Helm values, and
  test framework internals.
