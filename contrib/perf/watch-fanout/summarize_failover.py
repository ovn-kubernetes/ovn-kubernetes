# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

"""Measure steady state, burst and failover using aligned process counters."""
import bisect
import json
import statistics
import sys
from datetime import datetime
from pathlib import Path
from typing import NamedTuple


class Process(NamedTuple):
    cpu: float
    start_ticks: int
    pid: int
    rss_kib: int
    anon_kib: int


def seconds(value):
    try:
        return float(value)
    except ValueError:
        return datetime.fromisoformat(value.replace("Z", "+00:00")).timestamp()


def resources(samples, names, start, end):
    # Sum only live processes at each instant. Do not take CPU differences
    # across a missing sample, PID turnover, or a change in group membership.
    times, identities, cpu, rss, anon = [], [], [], [], []
    for row in samples:
        processes = [row["processes"][key] for key in names if key in row["processes"]]
        times.append(row["time"])
        identities.append(tuple((p.pid, p.start_ticks) for p in processes))
        cpu.append(sum(p.cpu for p in processes))
        if processes and start <= row["time"] <= end:
            rss.append(sum(p.rss_kib for p in processes) / 1024)
            anon.append(sum(p.anon_kib for p in processes) / 1024)

    if not rss:
        return {"samples": 0}

    def point(t):
        i = bisect.bisect_left(times, t)
        if times[i] == t:
            return (identities[i], cpu[i]) if identities[i] else None
        if not identities[i] or identities[i] != identities[i-1] or times[i] - times[i-1] > 2:
            return None
        fraction = (t - times[i-1]) / (times[i] - times[i-1])
        return identities[i], cpu[i-1] + fraction * (cpu[i] - cpu[i-1])

    result = {
        "samples": len(rss),
        "rss_mib": {"mean": statistics.mean(rss), "median": statistics.median(rss), "peak": max(rss)},
        "anon_rss_mib": {"median": statistics.median(anon), "peak": max(anon)},
    }
    grid = [start+i for i in range(int(end-start)+1)]
    points = [point(t) for t in grid]
    for width in (1, 10):
        rates = []
        for i in range(width, len(grid)):
            window = points[i-width:i+1]
            if window[0] and all(p and p[0] == window[0][0] for p in window):
                rates.append((window[-1][1] - window[0][1]) / width)
        if rates:
            result[f"cores_{width}s"] = {"median": statistics.median(rates), "peak": max(rates)}
    # Report the actual observed coverage. The killed process's last partial
    # second and the replacement's first partial second cannot be recovered.
    total = covered = 0.0
    for i in range(1, len(times)):
        dt = times[i] - times[i-1]
        if dt > 2 or not identities[i] or identities[i] != identities[i-1]:
            continue
        elapsed = max(0, min(times[i], end) - max(times[i-1], start))
        total += (cpu[i] - cpu[i-1]) * elapsed / dt
        covered += elapsed
    result["cpu_seconds"] = total
    result["cpu_covered_seconds"] = covered
    if covered:
        result["mean_cores"] = total / covered
    return result


def process_change(samples, victim):
    old = samples[0]["processes"][victim]
    old_times, new_times = [], []
    replacement = None
    for row in samples:
        p = row["processes"].get(victim)
        if p is None:
            continue
        if (p.pid, p.start_ticks) == (old.pid, old.start_ticks):
            old_times.append(row["time"])
        else:
            if replacement and (p.pid, p.start_ticks) != (replacement.pid, replacement.start_ticks):
                raise ValueError(f"Multiple restarts of {victim}")
            replacement = p
            new_times.append(row["time"])
    if len(old_times) == len(samples):
        raise ValueError(f"No observed termination of {victim}")

    return {
        "old_pid": old.pid, "last_old_sample": old_times[-1],
        "new_pid": replacement.pid if replacement else None,
        "first_new_sample": new_times[0] if new_times else None,
        "missing_samples": len(samples) - len(old_times) - len(new_times),
        "sample_gap_at_restart_seconds": new_times[0] - old_times[-1] if new_times else None,
    }


def summarize(directory):
    def read(path):
        return json.loads((directory / path).read_text())

    control = read("fanout-managers.json")
    nodes = [m["node"] for m in control["managers"]]
    timeline = read("fanout-windows.json")
    victim = timeline.get("victim")
    windows = {key: timeline[key] for key in ("empty", "steady", "listeners", "recovered") if key in timeline}
    if victim and (victim not in nodes or victim == control["leader"]):
        raise ValueError("Expected one non-leader cluster manager to be terminated")
    samples = [json.loads(line) for line in (directory / "fanout-cpu.jsonl").read_text().splitlines()]
    times = [row["time"] for row in samples]
    if any(b <= a for a, b in zip(times, times[1:])):
        raise ValueError("Process samples out of order")
    for row in samples:
        row["processes"] = {name: Process(*values) for name, values in row["processes"].items()}
    survivors = [n for n in nodes if n != victim]
    for key in ["kube_apiserver", *survivors]:
        identities = {(p.pid, p.start_ticks) if p else None
                      for p in (r["processes"].get(key) for r in samples)}
        if len(identities) != 1 or None in identities:
            raise ValueError(f"Unexpected restart or missing sample for {key}")

    result = {
        "leader": control["leader"],
        "host_total_mib": samples[0]["host"]["MemTotal"] / 1024,
        "max_sample_gap_seconds": max(b-a for a, b in zip(times, times[1:])),
        "windows": {},
    }
    if "listeners" in windows:
        jobs = read("metrics/jobSummary.json")
        burst, = (j for j in jobs if j["jobConfig"]["name"] == "udn-density-l2-pods-netpol")
        windows["burst"] = [seconds(burst["timestamp"]), seconds(burst["endTimestamp"])]
        pods = read("metrics/podLatencyMeasurement-udn-density-l2-pods-netpol.json")
        created = [seconds(p["timestamp"]) for p in pods]
        windows["creation"] = [min(created), max(created)]
    if victim:
        kill = seconds(timeline["kill"])
        if not windows["burst"][0] <= kill < windows["burst"][1]:
            raise ValueError("Termination did not occur during the launch job")
        windows["after_kill"] = [kill, min(kill+60, times[-1])]
        result.update(victim=victim, kill=kill, **process_change(samples, victim))

    for phase, bounds in windows.items():
        start, end = map(seconds, bounds)
        if not times[0] <= start < end <= times[-1]:
            raise ValueError(f"{phase} outside process sample coverage")
        rows = samples[max(0, bisect.bisect_right(times, start)-1):bisect.bisect_left(times, end)+1]
        free = [r["host"]["MemAvailable"] / 1024 for r in rows if start <= r["time"] <= end]
        result["windows"][phase] = {
            "start": start, "end": end, "seconds": end-start,
            "host_available_mib": {"median": statistics.median(free), "min": min(free)},
            "kube_apiserver": resources(rows, ["kube_apiserver"], start, end),
            "managers": {node: resources(rows, [node], start, end) for node in nodes},
            "manager_total": resources(rows, nodes, start, end),
            "combined": resources(rows, ["kube_apiserver", *nodes], start, end),
        }
        workers = [k for k in rows[0]["processes"] if k.startswith("worker/")]
        groups = {"worker_total": workers, "etcd": ["etcd"]}
        for name, keys in groups.items():
            if (name != "worker_total" or len(keys) == 23) and all(
                    row["processes"].keys() >= set(keys) for row in rows):
                result["windows"][phase][name] = resources(rows, keys, start, end)
        if victim:
            result["windows"][phase]["survivor_total"] = resources(rows, survivors, start, end)
    return result


if __name__ == "__main__":
    print(json.dumps(summarize(Path(sys.argv[1])), indent=2))
