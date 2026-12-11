# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

import bisect
import json
import sys
from datetime import datetime
from pathlib import Path


def seconds(timestamp):
    return datetime.fromisoformat(timestamp.replace("Z", "+00:00")).timestamp()


def summarize(directory):
    workload = "udn-density-l2-pods-netpol"
    job, = json.loads((directory / "metrics/jobSummary.json").read_text())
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
        "initial": window(start, seconds(job["churnStartTimestamp"])),
        "churn": window(seconds(job["churnStartTimestamp"]), seconds(job["churnEndTimestamp"])),
    }
    bytes_by_kind = result["workload"]["bytes_by_resource"]
    if bytes_by_kind["pods"] <= 0 or (first["optimized"] and bytes_by_kind["icpodpeers"] <= 0):
        raise ValueError(f"Unexpected watch traffic for mode {first['optimized']}: {bytes_by_kind}")
    return result


if __name__ == "__main__":
    print(json.dumps(summarize(Path(sys.argv[1])), indent=2))
