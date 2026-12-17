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


def cpu_samples(directory, start, end, server_cpu):
    samples = [json.loads(line) for line in (directory / "fanout-cpu.jsonl").read_text().splitlines()]
    times = [row[0] for row in samples]
    if len({(row[2], row[4]) for row in samples}) != 1:
        raise ValueError("CPU samples must cover one uninterrupted run of both processes")
    relevant = times[max(0, bisect.bisect_right(times, start)-1):bisect.bisect_left(times, end)+1]
    if any(not 0 < b-a <= 2 for a, b in zip(relevant, relevant[1:])):
        raise ValueError("Gap in one-second CPU samples")
    # Sum aligned process counters before finding peaks. Their individual maxima can occur at different times.
    result = {}
    for name, fields in (("kube_apiserver", (1,)), ("cluster_manager", (3,)), ("combined", (1, 3))):
        values = [sum(row[k] for k in fields) for row in samples]
        total = interpolate(times, values, end) - interpolate(times, values, start)
        if name == "kube_apiserver" and abs(total-server_cpu) > max(5, 0.03*server_cpu):
            raise ValueError("Process CPU and API server counter disagree")
        points = [interpolate(times, values, start+i) for i in range(int(end-start)+1)]
        result[name] = {"cpu_seconds": total, "mean_cores": total / (end-start)}
        for width in (1, 10):
            peak, offset = max(((points[i]-points[i-width])/width, i-width) for i in range(width, len(points)))
            result[name][f"peak_{width}s"] = {"cores": peak, "seconds_after_start": offset}
    return result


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
    if first["mode"] not in ("direct", "aggregate") or first["target"] != 600 or first["real"] != 23:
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

    # The Kubernetes watch-cache size counter excludes relay frames, including proxied responses.
    synthetic = {key: round(delta("syntheticResponseBytes", key)) for key in first["syntheticResponseBytes"]}
    if synthetic.get("projectedpods", 0) <= 0:
        raise ValueError("No projected Pod bytes received")
    return {
        "mode": first["mode"], "worker_total": first["target"], "real": first["real"],
        "pods": len(latencies), "nodes": job["totalNodes"], "uuid": job["uuid"],
        "seconds": end-start, "pod_creation_span_seconds": creation[-1] - creation[0],
        "cpu": cpu_samples(directory, start, end, delta("server", "process_cpu_seconds_total")),
        "inventory": inventory,
        "synthetic_response_bytes": synthetic,
        "core_watch_bytes": {key: round(delta("server", key)) for key in ("nodes", "pods")},
        "reopened_streams": samples[-1]["watchReopens"],
        "relists": samples[-1].get("watchRelists", {}),
    }


if __name__ == "__main__":
    print(json.dumps(summarize(Path(sys.argv[1])), indent=2))
