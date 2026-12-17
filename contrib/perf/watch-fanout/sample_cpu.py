# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

"""Sample kind processes on the runner without adding API requests."""
import json
import os
import sys
import time
from pathlib import Path


def process(stat, expected):
    name, fields = stat.read_text().rsplit(") ", 1)
    if not name.endswith("(" + expected):
        raise SystemExit(f"Expected {expected} at {stat}")
    fields = fields.split()  # The first field after the command name is field 3.
    return (int(fields[11]) + int(fields[12])) / ticks, int(fields[19])


api, manager = (Path("/proc") / str(int(pid)) / "stat" for pid in sys.argv[1:])
ticks = os.sysconf("SC_CLK_TCK")
deadline = time.monotonic()
while True:
    print(json.dumps([time.time(), *process(api, "kube-apiserver"), *process(manager, "ovnkube")]), flush=True)
    deadline += 1
    time.sleep(max(0, deadline - time.monotonic()))
