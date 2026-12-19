# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

"""Compare manager memory with and without three active relays."""
import json
from pathlib import Path


if __name__ == "__main__":
    workloads = json.loads((Path(__file__).resolve().parents[1] / "ci-workloads.json").read_text())
    template, = (r for r in workloads if r["perf-test"] == "dynamic_udn-density-l2-pods-netpol")
    print(json.dumps([{**template, "relay": mode} for mode in ("direct", "control")], separators=(",", ":")))
