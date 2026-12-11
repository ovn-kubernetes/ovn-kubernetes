# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

import json
import sys
from pathlib import Path


def workloads(requested):
    path = Path(__file__).resolve().parents[1] / "ci-workloads.json"
    standard = json.loads(path.read_text())
    if not requested:
        return standard
    counts = [int(value) for value in requested.split(",")]
    if not 1 <= len(counts) <= 4 or len(set(counts)) != len(counts):
        raise ValueError("Specify one to four distinct worker totals")
    if any(count < 25 or count > 600 for count in counts):
        raise ValueError("Worker totals must be between 25 and 600")
    template = next(row for row in standard if row["perf-test"] == "dynamic_udn-density-l2-pods-netpol")
    rows = []
    for count in counts:
        for mode in ["false", "true"]:
            rows.append({
                **template,
                "workers-total": count,
                "peer-mode": mode,
                "artifact": f"fanout-{count}-peers-{mode}",
            })
    return rows


if __name__ == "__main__":
    print(json.dumps(workloads(sys.argv[1]), separators=(",", ":")))
