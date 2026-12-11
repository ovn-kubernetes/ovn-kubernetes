# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

import bisect
import json
import sys
from datetime import datetime
from pathlib import Path


def seconds(timestamp):
    return datetime.fromisoformat(timestamp.replace("Z", "+00:00")).timestamp()


def cpu_peaks(directory, start, end, server_cpu):
    samples = [json.loads(line) for line in (directory / "fanout-cpu.jsonl").read_text().splitlines()]
    times = [row[0] for row in samples]
    if len({row[2] for row in samples}) != 1 or times[0] > start or times[-1] < end:
        raise ValueError("CPU samples must cover the workload on a single API-server process")
    relevant = times[max(0, bisect.bisect_right(times, start)-1):bisect.bisect_left(times, end)+1]
    max_gap = max(b-a for a, b in zip(relevant, relevant[1:]))
    if max_gap > 2 or any(b <= a for a, b in zip(relevant, relevant[1:])):
        raise ValueError(f"Gap in one-second API-server CPU samples: {max_gap:.2f}s")

    def cpu(t):
        i = bisect.bisect_right(times, t) - 1
        if times[i] == t:
            return samples[i][1]
        weight = (t-times[i]) / (times[i+1]-times[i])
        return samples[i][1] + weight * (samples[i+1][1] - samples[i][1])

    process_cpu = cpu(end) - cpu(start)
    if abs(process_cpu-server_cpu) > max(5, 0.03*server_cpu):
        raise ValueError("Process CPU and API-server counter disagree")
    points = [cpu(start+i) for i in range(int(end-start)+1)]
    peaks = {}
    for width in (1, 10):
        rate, offset = max(((points[i]-points[i-width])/width, i-width) for i in range(width, len(points)))
        peaks[f"{width}s"] = {"cores": rate, "seconds_after_start": offset}
    return peaks


def summarize(directory):
    workload = "udn-density-l2-pods-netpol"
    jobs = json.loads((directory / "metrics/jobSummary.json").read_text())
    job, = (j for j in jobs if j["jobConfig"]["name"] == workload)
    burst = any(j["jobConfig"]["name"] == "prepare-fanout-networks" for j in jobs)
    if any(not j["passed"] for j in jobs):
        raise ValueError("Workload or network preparation failed")
    latencies = json.loads((directory / f"metrics/podLatencyMeasurement-{workload}.json").read_text())
    if not job["passed"] or len(latencies) != 3000 or job["jobConfig"]["name"] != workload:
        raise ValueError("Incomplete 3,000-Pod L2 network-policy workload")
    samples = [json.loads(line) for line in (directory / "fanout.jsonl").read_text().splitlines()]
    if samples[0]["phase"] != "start" or samples[-1]["phase"] != "end":
        raise ValueError("Incomplete watch measurement")
    if len({row["server"]["process_start_time_seconds"] for row in samples}) != 1:
        raise ValueError("API server restarted")
    times = [seconds(row["time"]) for row in samples]
    if any(b <= a or b - a > 30 for a, b in zip(times, times[1:])):
        raise ValueError("Missing API server samples")
    cpu = "process_cpu_seconds_total"
    kinds = ["nodes", "pods", "icnodepeers", "icpodpeers"]
    keys = [cpu] + kinds + ["synthetic"]
    counters = [{**row["server"], "synthetic": sum(row["syntheticResponseBytes"].values())} for row in samples]

    def at(t):
        i = bisect.bisect_left(times, t)
        if not 0 < i < len(times):
            raise ValueError("Workload window extends beyond counter samples")
        weight = (t - times[i - 1]) / (times[i] - times[i - 1])
        return {k: counters[i-1].get(k, 0) + weight * (counters[i].get(k, 0) - counters[i-1].get(k, 0)) for k in keys}

    def window(start, end):
        before, after = at(start), at(end)
        delta = {k: after[k] - before[k] for k in keys}
        return {
            "seconds": end - start,
            "cpu_seconds": delta[cpu],
            "mean_cores": delta[cpu] / (end - start),
            "apiserver_watch_bytes": sum(delta[k] for k in kinds),
            "bytes_by_resource": {k: round(delta[k]) for k in kinds},
            "synthetic_watch_bytes": round(delta["synthetic"]),
        }

    first = samples[0]
    if first["optimized"]:
        for kind in ("icpodpeers", "icnodepeers"):
            counts = [sample["server"].get(kind + "_open", 0) for sample in samples]
            if min(counts) < first["target"]:
                raise ValueError(f"{kind} watches below target: minimum {min(counts)}")
    start, end = seconds(job["timestamp"]), seconds(job["endTimestamp"])
    result = {
        "worker_total": first["target"], "real": first["real"], "peers": first["optimized"],
        "pods": len(latencies), "nodes": job["totalNodes"], "uuid": job["uuid"],
        "reopened_streams": samples[-1]["watchReopens"],
        "workload": window(start, end),
    }
    if burst:
        if job.get("churnStartTimestamp", "").strip()[:4] not in ("", "0001") or any(p.get("churnMetric") for p in latencies):
            raise ValueError("Unexpected churn in burst profile")
        inventory = json.loads((directory / "fanout-inventory.json").read_text())
        if inventory != {"total": 3000, "ready": 3000} or len({(p["namespace"], p["podName"]) for p in latencies}) != 3000:
            raise ValueError(f"Expected 3,000 distinct Pods Ready together: {inventory}")
        creation = sorted(seconds(p["timestamp"]) for p in latencies)
        result["pod_creation_span_seconds"] = creation[-1] - creation[0]
        delivery = [sum(row.get(k, 0) for k in kinds) for row in counters]
        rate, width = max(((delivery[i]-delivery[i-1])/(times[i]-times[i-1]), times[i]-times[i-1])
                          for i in range(1, len(times)) if start <= times[i-1] and times[i] <= end)
        result["peak_watch_bytes_per_second"] = rate
        result["peak_watch_window_seconds"] = width
        result["inventory"] = inventory
        result["cpu_peaks"] = cpu_peaks(directory, start, end, result["workload"]["cpu_seconds"])
    else:
        result["initial"] = window(start, seconds(job["churnStartTimestamp"]))
        result["churn"] = window(seconds(job["churnStartTimestamp"]), seconds(job["churnEndTimestamp"]))
    bytes_by_kind = result["workload"]["bytes_by_resource"]
    if bytes_by_kind["pods"] <= 0 or (first["optimized"] and bytes_by_kind["icpodpeers"] <= 0):
        raise ValueError(f"Unexpected watch traffic for mode {first['optimized']}: {bytes_by_kind}")
    return result


if __name__ == "__main__":
    print(json.dumps(summarize(Path(sys.argv[1])), indent=2))
