#!/usr/bin/env python3
# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0
"""Report what frr-k8s did in each BGP perf lane, one column per lane.

analyze-bgp-lanes.py covers the RouteAdvertisements controller, which writes
the FRRConfigurations. This covers the other half: frr-k8s on every node,
which turns them into FRR configuration and reloads FRR.

The columns are whatever directories it is given, so it compares lanes of one
run, or the same lane across two runs: for example one with the pinned
frr-k8s and one with FRR_K8S_GIT_REF set to a change under test.

Figures are per node wherever nodes work independently, because that is what
scales: a node count twice as large must not read as twice the cost.

Usage:
    analyze-frr-k8s.py <artifact-dir> [-o report.md]

<artifact-dir> holds one subdirectory per column, as produced by
    gh run download <run-id> -n <lane>-performance-test-data-<run-id> -D <lane>
"""

import argparse
import json
import pathlib
import sys
from collections import defaultdict


def load(lane_dir, name):
    hits = list(pathlib.Path(lane_dir).rglob(f"metrics/{name}.json"))
    if not hits:
        return []
    try:
        return json.load(open(hits[0]))
    except (json.JSONDecodeError, OSError):
        return []


def hook(lane_dir):
    hits = list(pathlib.Path(lane_dir).rglob("bgp-state-*.json"))
    if not hits:
        return {}
    try:
        return json.load(open(hits[0])) or {}
    except (json.JSONDecodeError, OSError):
        return {}


def final_by(docs, label):
    """The last sample of every series, keyed by one of its labels.

    The queries are cumulative, so the last sample is the total for the run.
    """
    latest = {}
    for d in docs:
        key = d.get("labels", {}).get(label, "")
        if key not in latest or d.get("timestamp", "") > latest[key].get("timestamp", ""):
            latest[key] = d
    return {key: d["value"] for key, d in latest.items()}


def peak_by(docs, label):
    """The highest sample of every series: for gauges that move during the run."""
    peaks = defaultdict(float)
    for d in docs:
        key = d.get("labels", {}).get(label, "")
        peaks[key] = max(peaks[key], d["value"])
    return dict(peaks)


def mean(values):
    values = list(values)
    return sum(values) / len(values) if values else None


def total(values):
    values = list(values)
    return sum(values) if values else None


def highest(values):
    values = list(values)
    return max(values) if values else None


def collect(lane_dir):
    """The rows of one column, in report order. None means not measured."""
    h = hook(lane_dir)
    nodes = h.get("frrNodeStates") or []
    generated = (h.get("generatedFRRConfigurations") or {}).get("count")
    activity = h.get("frrK8sActivity") or []
    reloader = [a["reloader"] for a in activity if a.get("reloader")]
    # A log with no lines was not read, so it says nothing about reloads.
    reloader = [r for r in reloader if r.get("logLines")]
    frr = [a["frr"] for a in activity if a.get("frr") and a["frr"].get("logLines")]

    reconciles = final_by(load(lane_dir, "frrK8sReconciles"), "node")
    per_node = generated / len(nodes) if generated and nodes else None
    reconciles_mean = mean(reconciles.values())
    reconcile_seconds = final_by(load(lane_dir, "frrK8sReconcileSeconds"), "controller")
    reconcile_mean = final_by(load(lane_dir, "frrK8sReconcileDurationMean"), "controller")
    webhook_mean = final_by(load(lane_dir, "frrK8sWebhookDurationMean"), "operation")

    rows = [
        ("Nodes", len(nodes) or None, "{:.0f}"),
        ("Generated FRRConfigurations", generated, "{:.0f}"),
        ("Generated FRRConfigurations per node", per_node, "{:.0f}"),
        ("Reconciles per node", reconciles_mean, "{:.0f}"),
        ("Reconciles per FRRConfiguration of the node",
         reconciles_mean / per_node if reconciles_mean and per_node else None, "{:.2f}"),
        ("Reconcile time, all nodes (s)", total(reconcile_seconds.values()), "{:.2f}"),
        ("Mean reconcile, slowest controller (ms)",
         highest(v * 1000 for v in reconcile_mean.values()), "{:.1f}"),
        ("Reloads per node", mean(r["reloads"] for r in reloader), "{:.1f}"),
        ("Reload time per node (s)", mean(r["reloadSeconds"] for r in reloader), "{:.1f}"),
        ("Longest reload (s)", highest(r["maxReloadSeconds"] for r in reloader), "{:.0f}"),
        ("Failed reloads", total(r["failedReloads"] for r in reloader), "{:.0f}"),
        ("Largest runningConfig (bytes)", highest(n.get("bytes", 0) for n in nodes), "{:.0f}"),
        ("Daemon CPU per node (s)",
         mean(final_by(load(lane_dir, "frrK8sDaemonCPUSeconds"), "node").values()), "{:.2f}"),
        ("Daemon RSS, largest node (MiB)",
         highest(v / 2**20 for v in peak_by(load(lane_dir, "frrK8sDaemonRSS"), "node").values()),
         "{:.1f}"),
        ("Metrics exporter CPU per node (s)",
         mean(final_by(load(lane_dir, "frrK8sMetricsCPUSeconds"), "node").values()), "{:.2f}"),
        ("Slowest metrics scrape (s)",
         highest(peak_by(load(lane_dir, "frrK8sMetricsScrapeDuration"), "node").values()), "{:.3f}"),
        ("Neighbour down events", total(f["neighborsDown"] for f in frr), "{:.0f}"),
        ("CPU HOG warnings", total(f["cpuHogs"] for f in frr), "{:.0f}"),
        ("Container restarts",
         total(sum((a.get("restarts") or {}).values()) for a in activity), "{:.0f}"),
        ("Webhook admission, slowest operation (ms)",
         highest(v * 1000 for v in webhook_mean.values()), "{:.1f}"),
    ]
    return pathlib.Path(lane_dir).name, rows


def render(columns):
    out = ["# frr-k8s in the BGP lanes", ""]
    out.append("| | " + " | ".join(name for name, _ in columns) + " |")
    out.append("|---|" + "---:|" * len(columns))
    for i, (label, _, pattern) in enumerate(columns[0][1]):
        cells = []
        for _, rows in columns:
            value = rows[i][1]
            cells.append("n/a" if value is None else pattern.format(value))
        out.append(f"| {label} | " + " | ".join(cells) + " |")
    out += [
        "",
        "> Counters are totals since the cluster came up, so they include what frr-k8s",
        "> did before the workload started. `n/a` means the lane did not measure it:",
        "> no frr-k8s, a metric the deployed frr-k8s does not have, or logs that could",
        "> not be read.",
    ]
    return "\n".join(out) + "\n"


def main():
    parser = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    parser.add_argument("artifact_dir")
    parser.add_argument("-o", "--output")
    args = parser.parse_args()

    lanes = sorted(p for p in pathlib.Path(args.artifact_dir).iterdir() if p.is_dir())
    if not lanes:
        print(f"no lane directories under {args.artifact_dir}", file=sys.stderr)
        return 1

    report = render([collect(lane) for lane in lanes])
    if args.output:
        pathlib.Path(args.output).write_text(report)
    else:
        sys.stdout.write(report)
    return 0


if __name__ == "__main__":
    sys.exit(main())
