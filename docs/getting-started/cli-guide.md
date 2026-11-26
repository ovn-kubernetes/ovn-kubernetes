# CLI Guide

This guide describes the OVN-Kubernetes command-line tools: how to build
them, how configuration is resolved, and the most common modes and
options. For deeper flag detail, run each binary with `--help`, or consult
the troff man pages checked in under `docs/installation/` in the
repository.

In a typical cluster deployment (Helm, KinD, kubeadm), these binaries
already run inside the `ovnkube-control-plane` and `ovnkube-node` pods.
You mainly need this guide when building from source, debugging a
deployment, or understanding how the containers are started.

## Getting the binaries

Which binaries ship in a release, and what each one is for, is listed in
[Release Documentation](../developer-guide/release.md). This guide does not
repeat that inventory — it covers how to *invoke* the tools.

To build them from source:

```bash
cd go-controller
make
```

Executables land in `go-controller/_output/go/bin/`. The ones with a
command-line surface documented below:

- [`ovnkube`](#ovnkube) — modes, flags, and configuration precedence
- [`ovn-k8s-cni-overlay`](#ovn-k8s-cni-overlay) — CNI plugin; invoked by the
  container runtime, not run by hand
- [`ovn-kube-util`](#ovn-kube-util) — subcommands
- [`ovnkube-trace`](#ovnkube-trace) — packet path tracing
- [Other binaries](#other-binaries) — `ovnkube-identity`, `ovnkube-observ`,
  and `hybrid-overlay-node`, which are documented with their features

See [Architecture](../design/architecture.md) for how `ovnkube` maps onto
the control-plane and node pods.

## Configuration precedence

OVN-Kubernetes resolves settings in this order (highest wins):

1. Command-line flags
2. Configuration file (`--config-file`, default `/etc/openvswitch/ovn_k8s.conf`)
3. Environment variables (`[kubernetes]` settings only)
4. Kubernetes service-account files (`[kubernetes]` settings only — CA cert and token)
5. Built-in defaults

Layers 3 and 4 apply only to the Kubernetes section. Every other
section resolves from flags, the config file, and built-in defaults
alone — there are no environment variables for `mtu`, `gateway-mode`,
or any other non-Kubernetes setting.

Exceptions:

- A flag that still equals its saved built-in default is treated as
  unset and does **not** override a value from the config file (or a
  lower layer). For example, with `mtu=1450` in the file, passing
  `--mtu=1400` leaves MTU at `1450` because `1400` is the code default.
  Non-default flag values still override. To restore a built-in default
  when the file sets something else, change or remove that key in the
  file.
- `--cnilogfile` is different. The flag's CLI default
  (`/var/log/ovn-kubernetes/ovn-k8s-cni-overlay.log`) is not the same
  as the saved logging default (empty), so omitting the flag still
  applies that path and **replaces** any `cnilogfile` set in the config
  file. Pass `--cnilogfile=` (empty) to keep the config-file path. To
  disable shim file logging, pass `--cnilogfile=` and leave
  `cnilogfile` unset in the file.
- Legacy service CIDR keys are applied **after** the normal merge. If
  the config file sets `[kubernetes] service-cidr`, or you pass
  `--k8s-service-cidr` / `--service-cluster-ip-range`, that value
  overrides `--k8s-service-cidrs` (and `[kubernetes] service-cidrs`).
  Remove the legacy key or flag when you intend to change the service
  CIDR with `--k8s-service-cidrs`.
- Legacy `--cluster-subnet` is also applied after the merge. If both
  `--cluster-subnet` and `--cluster-subnets` are set, the legacy value
  replaces the newer one. Remove `--cluster-subnet` when changing the
  range with `--cluster-subnets`.

Kubernetes API access can come from `--k8s-kubeconfig`, from
`--k8s-apiserver` with `--k8s-cacert` and `--k8s-token` /
`--k8s-token-file`, from `KUBECONFIG` / `K8S_*` environment variables,
or from a combination of those with the in-pod service-account mount at
`/var/run/secrets/kubernetes.io/serviceaccount/`.

A nonempty `KUBECONFIG` or `--k8s-kubeconfig` selects the cluster from
that kubeconfig. In that case `--k8s-apiserver`, `--k8s-cacert`, and
`--k8s-token` / `--k8s-token-file` do not take effect for the REST
client. To drive a different cluster with those flags, unset
`KUBECONFIG` and clear the kubeconfig setting.

The service-account mount supplies the CA certificate, the token value,
and the token file path. It does not set the API endpoint, so with the
mount alone the API server stays at its built-in default
(`http://localhost:8443`). Also set `--k8s-apiserver` (or provide a
kubeconfig) when using the mount.

## `ovnkube`

`ovnkube` is a single binary that selects its role from init flags. You
must pass at least one mode. Allowed combinations:

| Mode flag | Component | Notes |
|-----------|-----------|-------|
| `--init-cluster-manager <name>` | Cluster manager | Watches nodes; allocates per-node subnets. Does **not** connect to OVN DBs. |
| `--init-ovnkube-controller <name>` | ovnkube-controller | Watches pods/services/policies and programs OVN Northbound DB. |
| `--init-node <name>` | ovnkube-node | Programs OVS, gateway, host networking, and serves CNI. |
| `--cleanup-node <name>` | Node cleanup | Tears down OVS resources after the node DaemonSet is removed. Cannot be combined with other modes. |

`<name>` must be the Kubernetes node name (the same value `kubectl get
nodes` shows). When combining modes in one process, every init flag must
use the **same** identity.

Supported multi-mode combination:

- `--init-ovnkube-controller` **with** `--init-node` (common in
  `ovnkube-node` pods)

Not supported in one process:

- Cluster manager with ovnkube-controller (controllers run co-located
  with the node today)
- Cluster manager with node-only mode
- Cleanup with any other mode

List every flag category with:

```bash
ovnkube --help
```

Help groups flags into Generic, CNI, Feature, Kubernetes, OVN
Northbound DB, OVN Southbound DB, Gateway, Cluster Manager, Cluster
Manager HA, OVN Kube Node, Monitoring, IPFIX flow tracing, Metrics,
TLS, Egress IP health-check, and Hybrid Overlay options. A few flags
are accepted but belong to no help group and so are not listed —
`--ovs-run-dir` is one.

### Commonly used flags

| Flag | Purpose | Default (code) |
|------|---------|----------------|
| `--config-file` | Path to the INI config file | `/etc/openvswitch/ovn_k8s.conf` |
| `--cluster-subnets` | Comma-separated cluster pod networks as `IP/prefix/hostsubnet-prefix` | `10.128.0.0/14/23` |
| `--k8s-service-cidrs` | Service ClusterIP CIDR(s); must match kube-apiserver `--service-cluster-ip-range` | `172.16.1.0/24` |
| `--gateway-mode` | Node north-south gateway: `shared` or `local`. Gateway is disabled only when no configuration source selects a mode (omitting the flag alone does not override `[gateway] mode=` in the config file). | *(unset)* |
| `--gateway-interface` | Uplink the gateway bridge is built on, in both `shared` and `local` mode; defaults to the interface that owns the default route. Rejected when the gateway is disabled. | |
| `--nodeport` | Enable NodePort service support on gateways | |
| `--mtu` | Overlay MTU | `1400` |
| `--conntrack-zone` | Conntrack zone for gateway conntrack flows | `64000` |
| `--encap-type` | Overlay encapsulation (`geneve`, `vxlan`, `gre`) | `geneve` |
| `--loglevel` | klog verbosity (info/warn/error/fatal always print; use `5` for debug) | `4` |
| `--logfile` | Optional file for ovnkube logs | |
| `--cnilogfile` | CNI shim log path; must be under `/var/log/ovn-kubernetes` | `/var/log/ovn-kubernetes/ovn-k8s-cni-overlay.log` |
| `--cni-conf-dir` | Directory for the written CNI config | `/etc/cni/net.d` |
| `--cni-plugin` | CNI plugin name written into that config | `ovn-k8s-cni-overlay` |
| `--metrics-bind-address` | Address:port for the metrics HTTP server | |
| `--ovnkube-node-mode` | Node operating mode: `full`, `dpu`, or `dpu-host` | `full` |
| `--unprivileged-mode` | Run node without `SYS_ADMIN`; CNI shim creates the veth (only with `--init-node`) | |
| `--enable-multicast` | Enable multicast support (ovnkube-controller) | |
| `--pidfile` | Optional PID file path | |

`--k8s-service-cidr` and `--service-cluster-ip-range` remain accepted as
deprecated aliases of `--k8s-service-cidrs`.

`--cluster-subnets` entries use
`[IP address/prefix-length/hostsubnet-prefix-length]`. The hostsubnet
prefix selects how large a slice each node receives. For IPv4 it
defaults to `/24` if omitted; for IPv6 it must be `/64`. Entries must
not overlap.

Gateway mode details are in [Gateway Modes](../design/gateway-modes.md).
Shared gateway is the default in standard Helm/KinD manifests. At the
raw CLI level, the gateway stays disabled only when neither the flag
nor another config source (such as `[gateway] mode=` in the file) sets
a mode.

### Environment variables

| Variable | Overridden by |
|----------|---------------|
| `KUBECONFIG` | `--k8s-kubeconfig` |
| `K8S_APISERVER` | `--k8s-apiserver` |
| `K8S_CACERT` | `--k8s-cacert` |
| `K8S_TOKEN` | `--k8s-token` |
| `K8S_TOKEN_FILE` | `--k8s-token-file` |

Prefer `--k8s-token-file` (or `K8S_TOKEN_FILE`) over `--k8s-token` so the
bearer token is not visible in the process list or shell history. Keep
the token file permissions restricted. Token-file precedence applies
when both values survive the **same** configuration layer (for example
both set on the CLI, or both set in the environment): the token file is
read periodically and takes precedence. Across layers, a higher layer
that supplies only `--k8s-token` clears a lower-layer token file — so
`K8S_TOKEN_FILE` plus `--k8s-token` uses the CLI token, not the env
file. The clearing works both ways: a layer that supplies only
`--k8s-token-file` drops the token value from every lower layer,
including the one read from the service-account mount.

That matters for node mode. `--init-node` refuses to start unless the
resolved token **value** is nonempty:

```text
cannot initialize node without service account 'token'. Please provide one with --k8s-token argument
```

Cluster-manager and ovnkube-controller modes have no such check and work
with a token file alone. For `--init-node` (including the
`--init-ovnkube-controller` + `--init-node` combination), use one of the
configurations node startup accepts:

- Pass no token flag at all and let the in-pod service-account mount
  supply both the token value and the token file. This is what the
  standard DaemonSets do.
- Pass `--k8s-token` **and** `--k8s-token-file` on the same layer (or set
  `K8S_TOKEN` and `K8S_TOKEN_FILE` together), as the DPU entrypoint in
  `dist/images/ovnkube.sh` does. The token value satisfies the startup
  check, while the token file still takes precedence for API calls and is
  re-read as the token rotates.

### Example: cluster manager

Set `--cluster-subnets` and `--k8s-service-cidrs` to your cluster's
ranges. `--k8s-service-cidrs` must match kube-apiserver
`--service-cluster-ip-range`. For dual-stack, pass both IPv4 and IPv6
entries (comma-separated).

```bash
ovnkube --init-cluster-manager <node-name> \
  --k8s-cacert </path/to/ca.crt> \
  --k8s-token-file </path/to/token> \
  --k8s-apiserver https://<api-host>:6443 \
  --cluster-subnets <pod-network-cidr>/<hostsubnet-prefix> \
  --k8s-service-cidrs <service-cidr>[,<ipv6-service-cidr>]
```

The cluster manager watches nodes and allocates host subnets (and related
join/transit addresses) from the configured cluster ranges.

### Example: ovnkube-controller

```bash
ovnkube --init-ovnkube-controller <node-name> \
  --k8s-cacert </path/to/ca.crt> \
  --k8s-token-file </path/to/token> \
  --k8s-apiserver https://<api-host>:6443 \
  --cluster-subnets <pod-network-cidr>/<hostsubnet-prefix> \
  --k8s-service-cidrs <service-cidr>[,<ipv6-service-cidr>]
```

The controller initializes OVN logical topology for its zone and watches
nodes, pods, services/endpoints, NetworkPolicies, and related resources.

### Example: node (with gateway)

Install the CNI binary first (`make install` from `go-controller/`, or
copy `ovn-k8s-cni-overlay` into the node CNI bin directory, commonly
`/opt/cni/bin`).

Pass the cluster's pod and service CIDRs (or point at a config file that
sets them). Without that, the node falls back to the IPv4-only built-in
defaults and will not enable IPv6 on a dual-stack cluster.

Node mode needs a nonempty token value, so pass `--k8s-token` alongside
`--k8s-token-file` (see [Environment variables](#environment-variables)).
`--k8s-token-file` alone clears the token value and startup fails with
`cannot initialize node without service account 'token'`. Inside a pod
with the service-account mount, omit both flags instead — the mount
supplies the value and the file.

Point both flags at the same file so the value the startup check reads and
the file the client re-reads cannot drift apart:

```bash
TOKEN_FILE=/path/to/token

ovnkube --init-node <node-name> \
  --k8s-cacert </path/to/ca.crt> \
  --k8s-token "$(cat "${TOKEN_FILE}")" \
  --k8s-token-file "${TOKEN_FILE}" \
  --k8s-apiserver https://<api-host>:6443 \
  --cluster-subnets <pod-network-cidr>/<hostsubnet-prefix> \
  --k8s-service-cidrs <service-cidr>[,<ipv6-service-cidr>] \
  --gateway-mode shared \
  --nodeport
```

An inline `--k8s-token` is visible in the process list and shell history,
so prefer running the node from a pod with the service-account mount when
you can, and treat the inline form as a debugging convenience.

Combined controller + node (as used by many DaemonSet entrypoints) has
the same token requirement, because it also runs node mode:

```bash
ovnkube \
  --init-ovnkube-controller <node-name> \
  --init-node <node-name> \
  --gateway-mode shared \
  --nodeport \
  ...
```

### Example: clean up a node

After removing the ovnkube-node DaemonSet from a host:

```bash
ovnkube --cleanup-node <node-name> --gateway-mode shared
```

## Configuration file

The default path is `/etc/openvswitch/ovn_k8s.conf`. Override it with
`--config-file`. The file uses INI-style `key=value` sections. A sample
shipped with the tree is `go-controller/etc/ovn_k8s.conf`. The man page
source `docs/installation/ovn_k8s.conf.5` documents the sections in more
detail.

Example:

```ini
[default]
mtu=1400
conntrack-zone=64000
cluster-subnets=10.128.0.0/14/23

[logging]
loglevel=4
logfile=/var/log/ovnkube.log
cnilogfile=/var/log/ovn-kubernetes/ovn-k8s-cni-overlay.log

[cni]
conf-dir=/etc/cni/net.d
plugin=ovn-k8s-cni-overlay

[kubernetes]
apiserver=https://1.2.3.4:6443
cacert=/etc/kubernetes/ca.crt
token=
service-cidrs=172.16.1.0/24

[gateway]
mode=shared
nodeport=true

[ovnnorth]
run-dir=/var/run/ovn/
db-location=/etc/ovn/ovnnb_db.db

[ovnsouth]
run-dir=/var/run/ovn/
db-location=/etc/ovn/ovnsb_db.db

[egressip-healthcheck-tls]
client-privkey=/path/to/client.key
client-cert=/path/to/client.crt
client-cacert=/path/to/client-ca.crt
cert-common-name=egress-health-check.example.com

[ovnkubenode]
# Optional; see ovn_k8s.conf(5) for routing-table-id-start and
# kubelet-cgroup-path used by UDN / EgressIP / probe isolation.
```

Notes:

- Section and key names are case-insensitive in practice (`[Default]` and
  `[default]` both work).
- OVN Northbound and Southbound connections use local Unix sockets under
  `run-dir` in interconnect deployments.
- Egress IP health-check TLS options are also accepted under `[ovnnorth]`
  for compatibility; `[egressip-healthcheck-tls]` wins if both are set.
- `cnilogfile` must resolve to a path under `/var/log/ovn-kubernetes`.
  Because omitting `--cnilogfile` applies the flag default path, use
  `--cnilogfile=` to honor the config-file value, and use
  `--cnilogfile=` with `cnilogfile` unset in the file to disable shim
  file logging. See also `docs/installation/ovn_k8s.conf.5`.

Additional knobs (disable-forwarding, feature gates, and more) are
covered in the [Configuration Guide](configuration.md).

## `ovn-k8s-cni-overlay`

This is the CNI plugin binary. The kubelet / CRI (often via Multus)
invokes it for each pod network attachment. It is a thin shim that
talks to the CNI server inside ovnkube-node over a Unix socket. Place
it in the node CNI bin directory before starting kubelet with
OVN-Kubernetes as the network plugin.

## `ovn-kube-util`

Utility CLI used by container entrypoints and operators:

```text
ovn-kube-util [global options] COMMAND [command options] [arguments...]
```

| Command | Purpose |
|---------|---------|
| `nics-to-bridge <nics...>` | Create an OVS bridge for each NIC and move addressing onto the bridge |
| `bridges-to-nic <bridges...>` | Delete the OVS bridge and restore IP/routes onto the underlying NIC |
| `readiness-probe --target <name>` | Check readiness of a daemon used by the deployment |
| `ovs-exporter` | Export OVS metrics (`--metrics-bind-address`, default `0.0.0.0:9310`) |

`readiness-probe` targets:

- `ovn-controller`
- `ovnnb-db`
- `ovnsb-db`
- `ovn-northd`
- `ovs-daemons`
- `ovnkube-node`

Example:

```bash
ovn-kube-util readiness-probe --target ovn-controller
```

## `ovnkube-trace`

Traces simulated UDP/TCP traffic between pods (or to an external IP /
Service) using `ovn-trace`, `ovs-appctl ofproto/trace`, and optionally
`ovn-detrace`. Full usage and examples live in
[ovnkube-trace](../troubleshooting/ovnkube-trace.md).

```bash
ovnkube-trace \
  -src-namespace default \
  -src <src-pod> \
  -dst-namespace default \
  -dst <dst-pod> \
  -udp -dst-port 53 \
  -loglevel 0
```

The default address family is `ip4`. For IPv6 (or IPv6-only pods), add
`-addr-family ip6`; otherwise address selection can fail before the
trace starts.

## Other binaries

- **`ovnkube-identity`** — runs on control-plane nodes and provides
  certificate-based node identity / admission. See
  [Node Identity](../features/infrastructure-security-controls/node-identity.md).
- **`ovnkube-observ`** — observability helper for flow sampling; see
  [Observability](../observability/index.md).
- **`hybrid-overlay-node`** — VXLAN hybrid overlay dataplane for mixed
  Windows/Linux clusters. See [Hybrid Overlay](../features/hybrid-overlay.md).

## Using the tools in a running cluster

Container images already contain these binaries. Useful patterns:

```bash
# List ovn-kubernetes pods
kubectl -n ovn-kubernetes get pods -o wide

# Inspect how ovnkube was started
kubectl -n ovn-kubernetes get pod <ovnkube-node-pod> \
  -o jsonpath='{.spec.containers[*].command}{"\n"}{.spec.containers[*].args}{"\n"}'

# Run ovn-nbctl / ovn-sbctl against the local zone DB
# Helm charts name these containers nb-ovsdb and sb-ovsdb.
kubectl -n ovn-kubernetes exec -it <ovnkube-node-pod> -c nb-ovsdb -- ovn-nbctl show
kubectl -n ovn-kubernetes exec -it <ovnkube-node-pod> -c sb-ovsdb -- ovn-sbctl show

# Trace connectivity from a host that has kubeconfig and the binary
ovnkube-trace -src <pod-a> -dst <pod-b> -tcp -dst-port 80 -loglevel 2
```

For install-time and runtime checks (unique `system-id`, chassis
registration, overlay ports, and more), see
[Debugging](../troubleshooting/debugging.md).

## Man pages

Troff man page sources live next to the install docs in the repository.
Prefer `ovnkube --help` and this guide when they disagree with older
pages (for example, `--remove-node` appears in older man text but is no
longer a supported `ovnkube` mode; use `--cleanup-node` instead):

| File | Topic |
|------|-------|
| `docs/installation/ovnkube.1` | Main binary options |
| `docs/installation/ovn-kube-util.1` | Utility commands |
| `docs/installation/ovn_k8s.conf.5` | Configuration file |

## Related docs

- [Configuration Guide](configuration.md)
- [Architecture](../design/architecture.md)
- [Gateway Modes](../design/gateway-modes.md)
- [Launching on KinD](../installation/launching-ovn-kubernetes-on-kind.md)
- [Launching with Helm](../installation/launching-ovn-kubernetes-with-helm.md)
- [ovnkube-trace](../troubleshooting/ovnkube-trace.md)
