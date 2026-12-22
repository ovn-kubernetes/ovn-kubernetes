---
description: Prometheus metrics exported by OVN-Kubernetes components.
---

# Metrics

OVN-Kubernetes exports Prometheus metrics for its own components and for the
OVN and Open vSwitch services that provide the network data plane. Metrics are
documented by component:

- [OVN-Kubernetes control plane](metrics/ovnkube-control-plane.md) covers
  `ovnkube_clustermanager_*` metrics.
- [OVN-Kubernetes node](metrics/ovnkube-node.md) covers
  `ovnkube_controller_*`, `ovnkube_node_*`, and libovsdb client metrics.
- [OVN](metrics/ovn.md) covers `ovn_controller_*`, `ovn_northd_*`, and
  `ovn_db_*` metrics.
- [Open vSwitch](metrics/ovs.md) covers `ovs_*` metrics.

The catalogs list metrics registered by OVN-Kubernetes source code. A metric
may be absent when its component, feature, or metrics option is disabled.

OVN and OVS coverage metrics are exported as Prometheus gauges even when the
underlying daemon value is cumulative. A daemon restart can reset these
values.

## OVN/OVS collection mode

The `--metrics-collection-interval` option controls when OVN and OVS metric
values are refreshed. It is specified in seconds and defaults to `30`.

- A positive value collects metrics in the background at the configured interval.
  Scrapes return the latest stored values without waiting for OVN/OVS commands.
- `0` collects metrics on demand during each `/metrics` scrape, before returning
  the response. No background collection runs in this mode. Collection cycles
  do not overlap; a concurrent scrape waits for any collection already in progress
  to finish before starting its own.
- A negative value falls back to the default interval of 30 seconds.

On-demand collection attempts to refresh values before each response and avoids
periodic extraction when metrics are not scraped. If a collection command fails,
the error is logged and affected metrics may retain previously stored values.
Scrape duration includes the time spent running OVN/OVS commands, so slow commands
can cause Prometheus scrape timeouts. Background collection avoids that delay, but
values may be stale between cycles. Response generation is not synchronized with
collection, so a scrape can observe an update from the background loop in periodic
mode or from another scrape in on-demand mode. In on-demand mode, the mutex
serializes collection cycles only.

The equivalent configuration file option is `collection-interval` in the
`[metrics]` section. An explicit command-line value takes precedence over the
configuration file. The standalone `ovn-kube-util ovs-exporter` accepts the same
`--metrics-collection-interval` option, but does not read the `[metrics]`
configuration section.

## Change log
This list is to help notify if there are additions, changes or removals to metrics. Latest changes are at the top of this list.

- Change the `workqueue_queue_duration_seconds` and `workqueue_work_duration_seconds` histogram buckets of both `ovnkube_clustermanager_workqueue_*` and `ovnkube_controller_workqueue_*` from six base-10 buckets spanning 10ms to 1000s to twenty base-2 buckets spanning 1ms to ~524s. Queries that read the `_bucket` series by `le` must use the new boundaries
- Add the `ovnkube_clustermanager_route_advertisement_*` reconcile, FRRConfiguration, prefix, and NAD metrics, registered with route advertisements and `--metrics-enable-scale`
- Add `ovnkube_controller_route_import_*` metrics, registered with `--enable-route-advertisements` and `--metrics-enable-scale`, and `ovnkube_node_evpn_*` metrics, registered with `--enable-evpn` and `--metrics-enable-scale`
- Add `ovnkube_ovsdb_txn_duration_seconds` and `ovnkube_ovsdb_txn_ops`, observed on every OVSDB transaction by ovnkube-controller and ovnkube-node, registered with `--metrics-enable-scale`
- Deprecate `ovnkube_controller_resource_add_latency_seconds`, `ovnkube_controller_resource_update_latency_seconds`, and `ovnkube_controller_resource_delete_latency_seconds`. These metrics will be removed in the next release.
- Remove the Raft-only `ovn_db_cluster_*` metrics because supported OVN NB and SB databases run as standalone instances.
- Add `ovnkube_clustermanager_route_advertisement_condition`, `ovnkube_clustermanager_cluster_user_defined_network_condition`, and `ovnkube_clustermanager_vtep_condition` condition metrics
- Add `transport` label to `ovnkube_clustermanager_cluster_user_defined_networks` to distinguish CUDNs by transport type (Default, EVPN, NoOverlay)
- Add metrics to track logfile size for ovnkube processes - ovnkube_node_logfile_size_bytes and ovnkube_controller_logfile_size_bytes
- Remove ovnkube_controller_ovn_cli_latency_seconds metrics since we have moved most of the OVN DB operations to libovsdb.
- Effect of OVN IC architecture:
  - Move all the metrics from the legacy master subsystem to subsystem "ovnkube-controller". Metrics scraping continues through the controller and cluster-manager pods. See https://github.com/ovn-kubernetes/ovn-kubernetes/pull/3723 for details
  - Move the following metrics from subsystem "master" to subsystem "clustermanager". Therefore, the following metrics are renamed.
    - `ovnkube_master_num_v4_host_subnets` -> `ovnkube_clustermanager_num_v4_host_subnets`
    - `ovnkube_master_num_v6_host_subnets` -> `ovnkube_clustermanager_num_v6_host_subnets`
    - `ovnkube_master_allocated_v4_host_subnets` -> `ovnkube_clustermanager_allocated_v4_host_subnets`
    - `ovnkube_master_allocated_v6_host_subnets` -> `ovnkube_clustermanager_allocated_v6_host_subnets`
    - `ovnkube_master_num_egress_ips` -> `ovnkube_clustermanager_num_egress_ips`
    - `ovnkube_master_egress_ips_node_unreachable_total` -> `ovnkube_clustermanager_egress_ips_node_unreachable_total`
    - `ovnkube_master_egress_ips_rebalance_total` -> `ovnkube_clustermanager_egress_ips_rebalance_total`
- Update description of ovnkube_master_pod_creation_latency_seconds
- Add libovsdb metrics - ovnkube_master_libovsdb_disconnects_total and ovnkube_master_libovsdb_monitors.
- Add ovn_controller_southbound_database_connected metric (https://github.com/ovn-kubernetes/ovn-kubernetes/pull/3117).
- Stopwatch metrics now report in seconds instead of milliseconds.
- Rename (https://github.com/ovn-kubernetes/ovn-kubernetes/pull/3022):
  - `ovs_vswitchd_interface_link_resets` -> `ovs_vswitchd_interface_resets_total`
  - `ovs_vswitchd_interface_rx_dropped` -> `ovs_vswitchd_interface_rx_dropped_total`
  - `ovs_vswitchd_interface_tx_dropped` -> `ovs_vswitchd_interface_tx_dropped_total`
  - `ovs_vswitchd_interface_rx_errors` -> `ovs_vswitchd_interface_rx_errors_total`
  - `ovs_vswitchd_interface_tx_errors` -> `ovs_vswitchd_interface_tx_errors_total`
  - `ovs_vswitchd_interface_collisions` -> `ovs_vswitchd_interface_collisions_total`
- Remove (https://github.com/ovn-kubernetes/ovn-kubernetes/pull/3022):
  - `ovs_vswitchd_dp_if`
  - `ovs_vswitchd_interface_driver_name`
  - `ovs_vswitchd_interface_driver_version`
  - `ovs_vswitchd_interface_firmware_version`
  - `ovs_vswitchd_interface_rx_packets`
  - `ovs_vswitchd_interface_tx_packets`
  - `ovs_vswitchd_interface_rx_bytes`
  - `ovs_vswitchd_interface_tx_bytes`
  - `ovs_vswitchd_interface_rx_frame_err`
  - `ovs_vswitchd_interface_rx_over_err`
  - `ovs_vswitchd_interface_rx_crc_err`
  - `ovs_vswitchd_interface_name`
  - `ovs_vswitchd_interface_duplex`
  - `ovs_vswitchd_interface_type`
  - `ovs_vswitchd_interface_admin_state`
  - `ovs_vswitchd_interface_link_state`
  - `ovs_vswitchd_interface_ifindex`
  - `ovs_vswitchd_interface_link_speed`
  - `ovs_vswitchd_interface_mtu`
  - `ovs_vswitchd_interface_ofport`
  - `ovs_vswitchd_interface_ingress_policing_burst`
  - `ovs_vswitchd_interface_ingress_policing_rate`
- Add `ovnkube_master_network_programming_duration_seconds` and `ovnkube_master_network_programming_ovn_duration_seconds` (https://github.com/ovn-kubernetes/ovn-kubernetes/pull/2878)
- Remove `ovnkube_master_skipped_nbctl_daemon_total` (https://github.com/ovn-kubernetes/ovn-kubernetes/pull/2707)
- Add `ovnkube_master_egress_routing_via_host` (https://github.com/ovn-kubernetes/ovn-kubernetes/pull/2833)
- Add `ovnkube_resource_retry_failures_total` (https://github.com/ovn-kubernetes/ovn-kubernetes/pull/3314)
- Add `ovs_vswitchd_interfaces_total` and `ovs_vswitchd_interface_up_wait_seconds_total` (https://github.com/ovn-kubernetes/ovn-kubernetes/pull/3391)
- Add `ovnkube_controller_admin_network_policies` and `ovnkube_controller_baseline_admin_network_policies` (https://github.com/ovn-kubernetes/ovn-kubernetes/pull/4239)
- Add `ovnkube_controller_admin_network_policies_db_objects` and `ovnkube_controller_baseline_admin_network_policies_db_objects` (https://github.com/ovn-kubernetes/ovn-kubernetes/pull/4254)
