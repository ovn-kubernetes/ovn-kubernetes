# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

"""Compare the timed 3,000-Pod job, excluding network preparation and watch setup."""
import bisect
import json
import sys
from datetime import datetime
from pathlib import Path


def seconds(timestamp):
    return datetime.fromisoformat(timestamp.replace("Z", "+00:00")).timestamp()


def interpolate(times, values, t):
    i = bisect.bisect_left(times, t)
    if i < len(times) and times[i] == t:
        return values[i]
    if not 0 < i < len(times):
        raise ValueError("Workload window extends beyond counter samples")
    weight = (t - times[i - 1]) / (times[i] - times[i - 1])
    return values[i-1] + weight * (values[i] - values[i-1])


def cpu_samples(directory, start, end, server_cpu, managers):
    samples = [json.loads(line) for line in (directory / "fanout-cpu.jsonl").read_text().splitlines()]
    times = [row["time"] for row in samples]
    nodes = list(managers)
    processes = ["kube_apiserver", *nodes]
    if len({tuple(row["processes"][name][1] for name in processes) for row in samples}) != 1:
        raise ValueError("CPU samples must cover one uninterrupted run of all four processes")
    relevant = times[max(0, bisect.bisect_right(times, start)-1):bisect.bisect_left(times, end)+1]
    if any(not 0 < b-a <= 2 for a, b in zip(relevant, relevant[1:])):
        raise ValueError("Gap in one-second CPU samples")
    # Sum aligned process counters before finding peaks. Their individual maxima can occur at different times.
    result = {}
    groups = {name: [name] for name in processes}
    groups.update(cluster_manager=nodes, combined=processes)
    for name, fields in groups.items():
        values = [sum(row["processes"][k][0] for k in fields) for row in samples]
        total = interpolate(times, values, end) - interpolate(times, values, start)
        if name == "kube_apiserver" and abs(total-server_cpu) > max(5, 0.03*server_cpu):
            raise ValueError("Process CPU and API server counter disagree")
        points = [interpolate(times, values, start+i) for i in range(int(end-start)+1)]
        result[name] = {"cpu_seconds": total, "mean_cores": total / (end-start)}
        for width in (1, 10):
            peak, offset = max(((points[i]-points[i-width])/width, i-width) for i in range(width, len(points)))
            result[name][f"peak_{width}s"] = {"cores": peak, "seconds_after_start": offset}
    for node in nodes:
        managers[node]["cpu"] = result.pop(node)
    return result


def relay_distribution(directory, samples, delta):
    metadata = json.loads((directory / "fanout-managers.json").read_text())
    hosts = {manager["node"]: manager["ip"] for manager in metadata["managers"]}
    workers = samples[0]["syntheticRelayWorkers"]
    if (len(hosts) != 3 or metadata["leader"] not in hosts or set(workers) != set(hosts.values())
            or min(workers.values()) < 1 or sum(workers.values()) != 577
            or any(row["syntheticRelayWorkers"] != workers for row in samples)):
        raise ValueError(f"Expected 577 synthetic workers distributed over three managers: {workers}")

    # A worker with no reconnects stays on its original relay throughout the burst.
    def endpoints(filename):
        return dict(line.split() for line in (directory / filename).read_text().splitlines())

    before = endpoints("fanout-endpoints-start.txt")
    after = before | endpoints("fanout-endpoint-changes.txt")
    if len(before) != 23 or len(after) != 23 or not (set(before.values()) | set(after.values())) <= set(workers):
        raise ValueError(f"Expected 23 real workers connected to known relay IPs: {before}, {after}")
    managers = {}
    for node, ip in hosts.items():
        byte_count = round(delta("syntheticRelayBytes", ip))
        if byte_count <= 0:
            raise ValueError(f"No projected Pod bytes received from {node}")
        managers[node] = {
            "ip": ip, "leader": node == metadata["leader"],
            "synthetic_workers": workers[ip], "synthetic_projected_bytes": byte_count,
            "workers_before": workers[ip] + list(before.values()).count(ip),
            "workers_after": workers[ip] + list(after.values()).count(ip),
        }
    return managers


def summarize(directory):
    workload = "udn-density-l2-pods-netpol"
    jobs = json.loads((directory / "metrics/jobSummary.json").read_text())
    job, = (j for j in jobs if j["jobConfig"]["name"] == workload)
    if not all(j["passed"] for j in jobs) or not any(j["jobConfig"]["name"] == "prepare-fanout-networks" for j in jobs):
        raise ValueError("Workload or network preparation failed")
    latencies = json.loads((directory / f"metrics/podLatencyMeasurement-{workload}.json").read_text())
    if job.get("churnStartTimestamp", "").strip()[:4] not in ("", "0001") or any(p.get("churnMetric") for p in latencies):
        raise ValueError("Unexpected churn in burst profile")
    inventory = json.loads((directory / "fanout-inventory.json").read_text())
    if (inventory != {"total": 3000, "ready": 3000} or len(latencies) != 3000 or
            len({(p["namespace"], p["podName"]) for p in latencies}) != 3000):
        raise ValueError(f"Expected 3,000 distinct Pods Ready together: {inventory}")
    creation = sorted(seconds(p["timestamp"]) for p in latencies)
    samples = [json.loads(line) for line in (directory / "fanout.jsonl").read_text().splitlines()]
    first = samples[0]
    if first["phase"] != "start" or samples[-1]["phase"] != "end":
        raise ValueError("Incomplete watch measurement")
    if first["mode"] != "direct" or first["target"] != 600 or first["real"] != 23:
        raise ValueError("Expected a 23-node cluster with 600 total worker listeners")
    if len({row["server"]["process_start_time_seconds"] for row in samples}) != 1:
        raise ValueError("API server restarted")
    times = [seconds(row["time"]) for row in samples]
    if any(not 0 < b-a <= 30 for a, b in zip(times, times[1:])):
        raise ValueError("Missing API server samples")
    start, end = seconds(job["timestamp"]), seconds(job["endTimestamp"])

    def delta(category, key):
        values = [sample[category].get(key, 0) for sample in samples]
        return interpolate(times, values, end) - interpolate(times, values, start)

    managers = relay_distribution(directory, samples, delta)
    cpu = cpu_samples(directory, start, end, delta("server", "process_cpu_seconds_total"), managers)
    # The Kubernetes watch-cache size counter excludes relay frames.
    synthetic = {key: round(delta("syntheticResponseBytes", key)) for key in first["syntheticResponseBytes"]}
    if synthetic.get("projectedpods", 0) <= 0:
        raise ValueError("No projected Pod bytes received")
    return {
        "mode": first["mode"], "worker_total": first["target"], "real": first["real"],
        "pods": len(latencies), "nodes": job["totalNodes"], "uuid": job["uuid"],
        "seconds": end-start, "pod_creation_span_seconds": creation[-1] - creation[0],
        "cpu": cpu, "cluster_managers": managers,
        "inventory": inventory,
        "synthetic_response_bytes": synthetic,
        "core_watch_bytes": {key: round(delta("server", key)) for key in ("nodes", "pods")},
        "reopened_streams": samples[-1]["watchReopens"],
        "relists": samples[-1].get("watchRelists", {}),
    }


if __name__ == "__main__":
    print(json.dumps(summarize(Path(sys.argv[1])), indent=2))
