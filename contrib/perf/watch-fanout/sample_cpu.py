# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

"""Sample runner and kind process memory and CPU without adding API requests."""
import json
import os
import subprocess
import sys
import time
from pathlib import Path


def memory_kib(path, keys):
    values = {}
    for line in path.read_text().splitlines():
        key, _, value = line.partition(":")
        if key in keys:
            values[key] = int(value.split()[0])
    return values


def process(pid, expected):
    proc = Path("/proc") / str(pid)
    try:
        name, fields = (proc / "stat").read_text().rsplit(") ", 1)
        fields = fields.split()  # The first field after the command name is field 3.
        if not name.endswith("(" + expected) or fields[0] in ("Z", "X"):
            return None
        memory = memory_kib(proc / "status", ("VmRSS", "RssAnon"))
    except (FileNotFoundError, ProcessLookupError):
        return None
    if len(memory) != 2:
        return None  # A terminating process may already have released its address space.
    cpu = (int(fields[11]) + int(fields[12])) / ticks
    return cpu, int(fields[19]), pid, memory["VmRSS"], memory["RssAnon"]


def find_process(node, name, flag=None):
    output = subprocess.check_output(["docker", "top", node, "-eo", "pid,comm,args"], text=True, timeout=1)
    rows = [line.split() for line in output.splitlines()[1:] if line.strip()]
    matches = [int(row[0]) for row in rows if row[1] == name and (flag is None or flag in row)]
    if len(matches) == 1:
        print(f"Sampling {name} on {node} at PID {matches[0]}", file=sys.stderr)
        return matches[0]
    return None


managers = json.loads(Path(sys.argv[2]).read_text())["managers"]
targets = {m["node"]: (m["node"], "ovnkube", "--init-cluster-manager") for m in managers}
targets["kube_apiserver"] = (sys.argv[1], "kube-apiserver")
pids = {key: find_process(*target) for key, target in targets.items()}
if None in pids.values() or len(set(pids.values())) != 4:
    raise SystemExit(f"Expected one API server and three separate managers, found {pids}")
# Worker and etcd counters provide context for the control-plane measurements.
# Skip a whole group if any process is missing rather than undercounting it.
if len(sys.argv) > 3:
    workers = json.loads(Path(sys.argv[3]).read_text())
    extra = {"worker/" + w[3]: (w[3], "ovnkube", "--init-ovnkube-controller") for w in workers}
    for group in (extra, {"etcd": (sys.argv[1], "etcd")}):
        try:
            found = {key: find_process(*target) for key, target in group.items()}
        except (subprocess.CalledProcessError, subprocess.TimeoutExpired) as exc:
            print(f"Could not sample additional processes: {exc}", file=sys.stderr)
            continue
        if len(set(found.values())) == len(group) and None not in found.values():
            targets.update(group)
            pids.update(found)
        else:
            print(f"Skipping incomplete process group: {found}", file=sys.stderr)
ticks = os.sysconf("SC_CLK_TCK")
deadline = time.monotonic()
while True:
    now = time.time()
    counters = {}
    for key, pid in pids.items():
        if pid is not None:
            row = process(pid, targets[key][1])
            if row is not None:
                counters[key] = row
    host = memory_kib(Path("/proc/meminfo"), ("MemTotal", "MemAvailable"))
    print(json.dumps({"time": now, "processes": counters, "host": host}), flush=True)

    # A restarted container stays on the same kind node, with a new host PID.
    # Keep sampling surviving relays during the gap.
    for key in pids.keys() - counters.keys():
        try:
            pids[key] = find_process(*targets[key])
        except (subprocess.CalledProcessError, subprocess.TimeoutExpired):
            pids[key] = None
    deadline += 1
    time.sleep(max(0, deadline - time.monotonic()))
