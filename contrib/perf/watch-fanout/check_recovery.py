# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

"""Correlate the relay outage with worker transitions and the burst inventory."""
import json
import math
from datetime import datetime
from pathlib import Path


def load(name):
    return json.loads(Path(f"fanout-{name}.json").read_text())


def seconds(timestamp):
    return datetime.fromisoformat(timestamp.replace("Z", "+00:00")).timestamp()


def distribution(values):
    data = sorted(values)
    if not data:
        return None
    return {label: round(data[math.ceil(len(data)*q)-1], 3)
            for label, q in (("p50", .5), ("p95", .95), ("max", 1))}


windows = load("windows")
killed = windows["kill"]
victim = windows["victim_ip"]
managers = load("managers")
expected = load("managers")
for m in expected["managers"]:
    if m["ip"] == victim:
        m["restarts"] += 1
if load("managers-end") != expected:
    raise ValueError("Expected exactly one nonleader restart with a stable lease")
if load("resident")["uid_sha256"] != load("resident-end")["uid_sha256"]:
    raise ValueError("Resident Pod population changed")
items = json.loads(Path("metrics/podLatencyMeasurement-udn-density-l2-pods-netpol.json").read_text())
created = sorted(seconds(i["timestamp"]) for i in items)
if (load("inventory") != {"total": 3000, "ready": 3000} or len(items) != 3000 or
        len({(p["namespace"], p["podName"]) for p in items}) != 3000 or
        any(i.get("churnMetric") for i in items) or not created[0] < killed < created[-1]):
    raise ValueError("Expected one 3,000 Pod burst with the disruption during creation")

samples = [json.loads(s) for s in Path("fanout.jsonl").read_text().splitlines()]
before = [s for s in samples if seconds(s["time"]) < killed][-1]
end = samples[-1]
if (samples[0]["phase"] != "start" or end["phase"] != "end" or
        set(end["syntheticRelayBackground"].values()) != {20000} or
        any(sum(row["syntheticRelayWorkers"].values()) != 577 for row in (before, end))):
    raise ValueError("Unexpected membership, incomplete measurement or missing resident Pods")
events = [e for e in end["syntheticRelayRecoveries"] if seconds(e["disconnectedAt"]) >= killed]
first = {}
for e in sorted(events, key=lambda event: event["disconnectedAt"]):
    if e["from"] == victim:
        first.setdefault(e["worker"], e)
switched = [e for e in first.values() if e["to"] != victim and e.get("connectedAt")]
resumed = [e for e in switched if not e["relists"]]
# A LIST can legitimately replace part of the event stream. Everyone else
# must have received the same workload changes through the 3,000th creation.
relisted = {e["worker"] for e in end["syntheticRelayRecoveries"] if e["relists"]}
digests = [d for worker, d in end["syntheticBurstDigests"].items() if worker not in relisted]
real = {pod: log[-1][1] for pod, log in load("sources-before").items()}
early, final = load("sources-early"), load("sources-end")
transitions = {p: sorted({(seconds(t), src, resume) for t, src, resume in early[p]+final[p] if seconds(t) >= killed})
               for p in real}
affected = {p: log for p, log in transitions.items() if real[p] == victim}
real_recovery = {p: next(((t-killed, src) for t, src, _ in log if src != "fallback"), None)
                 for p, log in affected.items()}
fallbacks = [p for p, log in transitions.items() if any(src == "fallback" for _, src, _ in log)]
summary = {
    "burst_created_by_kill": sum(t <= killed for t in created),
    "seconds_into_creation": killed-created[0],
    "replacement_ready_seconds": windows.get("restart_ready", killed)-killed,
    "real_affected": len(affected), "real_recoveries": real_recovery, "real_fallbacks": fallbacks,
    "real_resumed": sum(1 for log in affected.values() if log and log[0][2]),
    "real_relisted": sum(1 for log in affected.values() if log and not log[0][2] and log[0][1] != "fallback"),
    "synthetic_before": before["syntheticRelayWorkers"], "synthetic_end": end["syntheticRelayWorkers"],
    "synthetic_affected": len(first), "synthetic_switched": len(switched),
    "synthetic_resumed": len(resumed), "synthetic_relisted": len(switched) - len(resumed),
    "synthetic_burst_digests": len(digests), "distinct_burst_digests": len(set(digests)),
    "disconnect_to_watch_seconds": distribution(seconds(e["connectedAt"])-seconds(e["disconnectedAt"]) for e in switched),
    "kill_to_watch_seconds": distribution(seconds(e["connectedAt"])-killed for e in switched),
    "kill_to_frame_seconds": distribution(seconds(e["firstFrameAt"])-killed for e in switched if e.get("firstFrameAt")),
    "kill_to_real_watch_seconds": distribution(entry[0] for entry in real_recovery.values() if entry),
    "synthetic_reopens": end["watchReopens"], "synthetic_relists": end["watchRelists"],
    "synthetic_relist_bytes": sum(end["syntheticRelayRelistBytes"].values()),
    "post_kill_reconnections": len(events),
    "endpoints": {m["ip"]: m["node"] for m in managers["managers"]},
}
print(json.dumps(summary, indent=2))
if (not affected or len(real) != 23 or fallbacks or
        any(not e or e[1] == victim for e in real_recovery.values()) or
        len(switched) != before["syntheticRelayWorkers"][victim] or
        any(not e.get("firstFrameAt") for e in switched) or
        any(e["relistBytes"] or e["lastRV"] != e["watchRV"] for e in resumed)):
    raise ValueError("Incomplete failover or a worker reverted to core Pod watches")
if len(digests) != 577 - len(relisted) or len(set(digests)) != 1:
    raise ValueError("Listeners without a relist did not receive identical burst events")
