# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

"""Sample kind processes on the runner without adding API requests."""
import json
import os
import subprocess
import sys
import time
from pathlib import Path


def process(stat, expected):
    name, fields = stat.read_text().rsplit(") ", 1)
    if not name.endswith("(" + expected):
        raise SystemExit(f"Expected {expected} at {stat}")
    fields = fields.split()  # The first field after the command name is field 3.
    return (int(fields[11]) + int(fields[12])) / ticks, int(fields[19])


def find_process(node, name, flag=None):
    output = subprocess.check_output(["docker", "top", node, "-eo", "pid,comm,args"], text=True)
    rows = [line.split() for line in output.splitlines()[1:] if line.strip()]
    matches = [int(row[0]) for row in rows if row[1] == name and (flag is None or flag in row)]
    if len(matches) != 1:
        raise SystemExit(f"Expected one {name} on {node}, found PIDs {matches}")
    print(f"Sampling {name} on {node} at PID {matches[0]}", file=sys.stderr)
    return Path("/proc") / str(matches[0]) / "stat"


api = find_process(sys.argv[1], "kube-apiserver")
managers = json.loads(Path(sys.argv[2]).read_text())["managers"]
processes = {m["node"]: find_process(m["node"], "ovnkube", "--init-cluster-manager") for m in managers}
if len(set(processes.values())) != 3:
    raise SystemExit("Expected three separate cluster manager processes")
ticks = os.sysconf("SC_CLK_TCK")
deadline = time.monotonic()
while True:
    now = time.time()
    counters = {"kube_apiserver": process(api, "kube-apiserver")}
    counters.update({node: process(stat, "ovnkube") for node, stat in processes.items()})
    print(json.dumps({"time": now, "processes": counters}), flush=True)
    deadline += 1
    time.sleep(max(0, deadline - time.monotonic()))
