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

## OVN and OVS metric collection

A scrape does not query OVN or OVS. A background loop collects the `ovs_*`,
`ovn_db_*`, `ovn_controller_*` and `ovn_northd_*` metrics every
`--metrics-collection-interval` (30 seconds by default), and a scrape only
reads the result. Scrape duration is therefore independent of how long the
daemons take to answer.

The metrics are collected in two groups. The Open vSwitch group holds the
`ovs_*` metrics. The OVN group holds the `ovn_db_*`, `ovn_controller_*` and
`ovn_northd_*` metrics that are enabled. Each group is published as one
snapshot:

1. The loop runs the commands and database queries of the group and stores
   the values in a staging area that scrapes cannot see.
2. When the group is done, all its values are copied into a new snapshot
   that replaces the previous one in a single step.
3. A scrape returns the latest snapshot of each group.

A scrape therefore never sees a group in the middle of an update. All metrics
of a group come from the same collection cycle, and they change together
between two scrapes.

The snapshot is not a point-in-time view of the daemon. The commands of a
group, such as `ovs-appctl dpctl/show`, `ovs-ofctl dump-aggregate` and
`ovs-appctl coverage/show`, still run one after another, so the values of one
snapshot can be seconds apart when a daemon is slow to answer. Related metrics from different
commands, or from different groups, may not add up exactly.

Other consequences:

- A value can be as old as the collection interval plus the duration of the
  collection.
- `ovs_metrics_last_collection_timestamp_seconds` and
  `ovn_metrics_last_collection_timestamp_seconds` are the times the snapshot
  of the Open vSwitch group and of the OVN group were taken. Each timestamp is
  part of its snapshot, so it always belongs to the values returned by the
  same scrape.
- `ovs_metrics_collection_duration_seconds`,
  `ovn_db_metrics_collection_duration_seconds`,
  `ovn_controller_metrics_collection_duration_seconds` and
  `ovn_northd_metrics_collection_duration_seconds` are histograms of how long
  the collection of each component took. The three OVN durations are measured
  separately, although their values are published in one snapshot. Like the
  timestamp, the duration of a collection is published in the snapshot that
  it produced.
- These metrics are absent until the first collection completes.
- If a command fails or times out, its metrics keep the values from the
  previous cycle, while the rest of the group is updated.
- Metrics that are registered with these groups but written directly by
  OVN-Kubernetes, such as `ovs_vswitchd_interface_up_wait_seconds_total`, and
  the process metrics of the OVS daemons, are also published once per
  collection interval.

### Checking when metrics were last collected

A successful scrape only reads the latest snapshot, so it does not show that
the values are fresh. The age of the exported values in seconds is:

```promql
time() - ovs_metrics_last_collection_timestamp_seconds
time() - ovn_metrics_last_collection_timestamp_seconds
```

An age that keeps growing beyond a few collection intervals means that
collection no longer completes. A single command that fails or times out does
not stop the timestamp, because the cycle still completes.

### Checking how long collection takes

The duration histograms show the overhead of collection and reveal slow
collections, for example when a daemon answers slowly or a command runs into
its timeout. There is one histogram per component, so a slow daemon can be
told apart from the others. The 99th percentile of the collection time over
the last hour is:

```promql
histogram_quantile(0.99, rate(ovs_metrics_collection_duration_seconds_bucket[1h]))
histogram_quantile(0.99, rate(ovn_db_metrics_collection_duration_seconds_bucket[1h]))
histogram_quantile(0.99, rate(ovn_controller_metrics_collection_duration_seconds_bucket[1h]))
histogram_quantile(0.99, rate(ovn_northd_metrics_collection_duration_seconds_bucket[1h]))
```

A collection that takes longer than the collection interval delays the next
one, so the exported values are refreshed less often than configured.

## Change log
This list is to help notify if there are additions, changes or removals to metrics. Latest changes are at the top of this list.

- Publish the `ovs_*` metrics as one snapshot, and the `ovn_db_*`, `ovn_controller_*` and `ovn_northd_*` metrics as another, at the end of their collection, see [OVN and OVS metric collection](#ovn-and-ovs-metric-collection). These metrics are absent until the first collection completes
- Add the `ovs_metrics_collection_duration_seconds`, `ovn_db_metrics_collection_duration_seconds`, `ovn_controller_metrics_collection_duration_seconds` and `ovn_northd_metrics_collection_duration_seconds` histograms, the time one collection of the metrics of each component took
- Add `ovs_metrics_last_collection_timestamp_seconds` and `ovn_metrics_last_collection_timestamp_seconds`, the time the last collection of OVS metrics and of OVN metrics completed, exported when the corresponding metric groups are enabled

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
