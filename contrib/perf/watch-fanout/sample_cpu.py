# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

"""Sample the kind API server's process CPU without adding API requests."""
import json
import os
import sys
import time
from pathlib import Path

stat = Path("/proc") / str(int(sys.argv[1])) / "stat"
ticks = os.sysconf("SC_CLK_TCK")
deadline = time.monotonic()
while True:
    name, fields = stat.read_text().rsplit(") ", 1)
    if not name.endswith("(kube-apiserver"):
        raise SystemExit("API server PID changed")
    fields = fields.split()  # The first field after the command name is field 3.
    cpu = (int(fields[11]) + int(fields[12])) / ticks
    print(json.dumps([time.time(), cpu, int(fields[19])]), flush=True)
    deadline += 1
    time.sleep(max(0, deadline - time.monotonic()))
