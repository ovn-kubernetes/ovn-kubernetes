# Disabling ARP/NDP Flooding to UDN Gateway Routers

## Introduction

Every primary UDN has a gateway router (GR) on each node where it is
rendered, and all GRs on a gateway bridge share the bridge's IP and MAC
addresses. By default, unicast ARP replies, Neighbor Advertisements and
Router Advertisements that arrive from outside and are addressed to that
MAC are copied to every primary UDN GR on the bridge. Each copy uses part
of OVS's fixed resubmit budget, which can run out at roughly 35–50 primary
UDNs on the same bridge: OVS then drops these frames and UDN workloads can
lose external connectivity. Below that point, `ovs-vswitchd` CPU use still
grows with the number of primary UDNs.

The opt-in `disable-udn-arp-ndp-flood` option, disabled by default, removes
this per-UDN fan-out. When it is enabled:

- Unicast ARP and IPv6 NS, NA and RA addressed to the bridge MAC are
  delivered to one source GR per bridge and to the host, instead of to
  every GR. The source is the default network GR on the default gateway
  bridge, and one designated UDN GR on an [Uplink](uplinks.md) bridge.
- The MAC binding controller in ovnkube-node copies the source GR's
  `MAC_Binding` rows to the other primary UDN GRs on the same bridge. On
  the default gateway bridge it also writes `Static_MAC_Binding` rows for
  node IPs.

The [External Bridge (breth0) OpenFlow Design](../../design/bridge-flows.md#opt-in-arpndp-steering)
describes the flows, and
[OKEP-6691](../../okeps/okep-6691-scalable-arp-ndp-broadcast-udn.md)
the motivation and design. The OKEP's per-node UDN scale target is a design
goal, not a supported UDN count.

## Requirements and restrictions

- Network segmentation must be enabled (`--enable-multi-network` and
  `--enable-network-segmentation`).
  ovnkube fails at startup if the option is set without
  `--enable-network-segmentation`.
- ovnkube-controller and the node must run in the same ovnkube process
  (`ovnkube --init-ovnkube-controller <node> --init-node <node>`), as in the
  single-node-zone Helm charts started by
  `dist/images/ovnkube.sh ovnkube-controller-with-node`. Node-only mode
  fails at startup, because the MAC binding controller needs the local OVN
  Northbound and Southbound database clients.
- The option is rejected at startup in DPU host mode. In DPU deployments,
  enable it for the DPU-side ovnkube-node (`dpu` mode). `dpu` mode rejects
  IPv6 at startup, including dual-stack, so only the IPv4 ARP flows can
  apply there.
- ARP flows are rendered for IPv4 and NDP flows for IPv6; dual-stack nodes
  get both.
- ovnkube reads the option at startup, so changing it requires an
  ovnkube-node restart.
- The option does not disable ARP or NDP. Traffic that does not match the
  steering flows is still handled by the remaining bridge flows and OVS
  `NORMAL`.

## Enabling the option

The setting has a different name in each deployment layer:

| Layer | Name | Consumer |
|-------|------|----------|
| ovnkube flag | `--disable-udn-arp-ndp-flood` | ovnkube running `--init-ovnkube-controller <node> --init-node <node>` |
| Configuration file | `disable-udn-arp-ndp-flood` in `[gateway]` | ovnkube |
| Container environment | `OVN_DISABLE_UDN_ARP_NDP_FLOOD` | `dist/images/ovnkube.sh ovnkube-controller-with-node` in the ovnkube-node pod |
| Helm value | `global.disableUDNARPNDPFlood` | `ovnkube-single-node-zone` chart, which sets `OVN_DISABLE_UDN_ARP_NDP_FLOOD` |
| KinD | `-duanf` / `--disable-udn-arp-ndp-flood`, or `DISABLE_UDN_ARP_NDP_FLOOD=true` | `contrib/kind.sh` (same script as `contrib/kind-helm.sh`), which sets the Helm value |

`DISABLE_UDN_ARP_NDP_FLOOD` is a KinD script variable on the machine that
runs `kind.sh`. `OVN_DISABLE_UDN_ARP_NDP_FLOOD` is an environment variable
inside the ovnkube-node container. Setting one does not set the other
directly.

### Configuration file

Set the key in the `[gateway]` section of the configuration file that
ovnkube reads (see the
[Configuration Guide](../../getting-started/configuration.md#disable-udn-arpndp-flood-config)),
then restart ovnkube-node. With Helm, set the chart value instead (see
[Helm](#helm)):

```ini
[ovnkubernetesfeature]
enable-multi-network=true
enable-network-segmentation=true

[gateway]
disable-udn-arp-ndp-flood=true
```

### Helm

For a release that already enables network segmentation:

```bash
cd helm/ovn-kubernetes
helm upgrade ovn-kubernetes . --reuse-values \
  --set global.disableUDNARPNDPFlood=true
```

The upgrade rolls the `ovnkube-node` DaemonSet, which provides the restart
the option needs.

### KinD

Network segmentation and multi-network must also be enabled. On an existing
cluster, rerun `kind.sh` with `--deploy` and the options you created it
with; this upgrades the Helm release in place:

```bash
cd contrib
./kind.sh --deploy -mne -nse -duanf
```

Without `--deploy`, `kind.sh` deletes any cluster with the same name and
creates a new one.

## Disabling the option

Turn the option off in every layer that can turn it on. The ovnkube merge
applies command-line values only when they differ from the default, so a
command-line `--disable-udn-arp-ndp-flood=false`, an empty
`OVN_DISABLE_UDN_ARP_NDP_FLOOD`, or a Helm value of `false` does not
override `disable-udn-arp-ndp-flood=true` in the configuration file.

- Helm: run the `helm upgrade` command above with
  `--set global.disableUDNARPNDPFlood=false`. The rolling update restarts
  the pods. This removes only the flag derived from the container
  environment; also make sure no configuration file sets the key to `true`.
- KinD: run `kind.sh --deploy` with the same options but without `-duanf`,
  and make sure `DISABLE_UDN_ARP_NDP_FLOOD` is unset or `false` in the
  environment.
- ovnkube: remove `--disable-udn-arp-ndp-flood`, remove the
  `disable-udn-arp-ndp-flood` configuration-file key or set it to `false`,
  and make sure `OVN_DISABLE_UDN_ARP_NDP_FLOOD` is not `true` in the
  ovnkube-node container. Then restart ovnkube-node.

After the restart, the default fan-out flows are rendered again and the MAC
binding controller no longer runs.

## Verifying the option

Run these checks against the ovnkube-node pod of the node to inspect, after
the rollout has finished. The commands assume the `ovnkube-single-node-zone`
chart and the default gateway bridge `breth0`.

```bash
NODE="worker-1"
POD=$(kubectl -n ovn-kubernetes get pods -l app=ovnkube-node \
  --field-selector spec.nodeName="$NODE" -o jsonpath='{.items[0].metadata.name}')
```

1. Check the bridge flows. Expect, per external-ingress port, one ARP flow
   (IPv4) and three ICMPv6 flows (types 134, 135 and 136, IPv6) at
   priority 52, all with `actions=output:<N>,NORMAL`, where `<N>` is the
   default network patch port shown by the `ofport` command. The `dl_dst`
   fan-out count must be `0`; check that the dump succeeded first, because
   a failed dump leaves an empty file. After the option is turned off, the
   priority-52 flows are gone and the fan-out flow is back.

    ```bash
    kubectl -n ovn-kubernetes exec "$POD" -c ovnkube-controller -- \
      ovs-ofctl --no-stats dump-flows breth0 table=0 > /tmp/breth0-table0.txt \
      || echo "dump failed: ignore the results below"
    grep 'priority=52,' /tmp/breth0-table0.txt
    grep -c 'priority=10,.*dl_dst=' /tmp/breth0-table0.txt
    kubectl -n ovn-kubernetes exec "$POD" -c ovnkube-controller -- \
      ovs-vsctl get Interface "patch-breth0_${NODE}-to-br-int" ofport
    ```

2. Check the MAC bindings. Generate traffic to an external neighbor that is
   not a node IP and has no row yet on either the source or the follower
   ports. Its `MAC_Binding` row should appear on the source port
   (`rtoe-GR_<NODE>`) and, shortly after, with the same MAC on each follower
   port, for example `rtoe-GR_cluster_udn_blue_<NODE>` for a
   ClusterUserDefinedNetwork named `blue`. Node `InternalIP` addresses on
   the gateway subnet appear instead as `Static_MAC_Binding` rows with
   `override_dynamic_mac=true` on the follower ports.

    ```bash
    kubectl -n ovn-kubernetes exec "$POD" -c ovnkube-controller -- \
      ovn-sbctl --columns=logical_port,ip,mac list MAC_Binding
    kubectl -n ovn-kubernetes exec "$POD" -c ovnkube-controller -- \
      ovn-nbctl --columns=logical_port,ip,mac,override_dynamic_mac list Static_MAC_Binding
    ```

## References

* Scalable ARP/NDP Broadcast Handling for UDN [enhancement](../../okeps/okep-6691-scalable-arp-ndp-broadcast-udn.md)
* External Bridge (breth0) OpenFlow [design](../../design/bridge-flows.md#opt-in-arpndp-steering)
* Disable UDN ARP/NDP Flood [configuration](../../getting-started/configuration.md#disable-udn-arpndp-flood-config)
* User Defined Networks [feature page](user-defined-networks.md)
* Uplinks for User Defined Networks [feature page](uplinks.md)
