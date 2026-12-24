# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

"""Launch real Pods with all listeners connected, optionally interrupting a relay."""
import argparse
import concurrent.futures
import json
import os
import re
import subprocess
import time
from pathlib import Path


ns = "ovn-kubernetes"
windows = Path("fanout-windows.json")
info = json.loads(Path("fanout-managers.json").read_text())
workers = [item[0] for item in json.loads(Path("fanout-workers.json").read_text())]


def command(*args):
    return subprocess.check_output(args, timeout=45, text=True)


def kubectl(*args):
    return command("kubectl", "-n", ns, *args)


def record(**fields):
    windows.write_text(json.dumps(json.loads(windows.read_text()) | fields, indent=2))
    print(fields, flush=True)


def worker_sources(stage, since=None):
    # Retain only source transitions. A long burst can rotate the container
    # log, so also save a copy shortly after the interruption.
    def sources(pod):
        args = [] if since is None else ["--since-time=" + since]
        log = kubectl("logs", pod, "-c", "ovnkube-controller", "--timestamps=true", *args)
        events = []
        nodes = []
        for line in log.splitlines():
            if "Watching *v1.NodeList on " in line and "with remote peers enabled=" in line:
                nodes.append([line.split()[0], line.endswith("enabled=true")])
            elif "Watching local Pods from Kubernetes and remote Pods from relay" in line:
                ip = re.search(r"endpoint=([0-9.]+):10443 mode=direct resumed=(true|false)", line)
                if not ip:
                    raise ValueError(f"Unexpected worker source for {pod}")
                events.append([line.split()[0], ip[1], ip[2] == "true"])
            elif "reverting to cluster-wide Kubernetes Pod watch" in line:
                events.append([line.split()[0], "fallback", False])
        return events, nodes

    with concurrent.futures.ThreadPoolExecutor(5) as pool:
        pods, nodes = zip(*pool.map(sources, workers))
    logs = dict(zip(workers, pods))
    Path(f"fanout-nodes-{stage}.json").write_text(json.dumps(dict(zip(workers, nodes)), indent=2))
    Path(f"fanout-sources-{stage}.json").write_text(json.dumps(logs, indent=2))
    return logs


def interrupt(sources, count):
    # Check the current lease and exact container identity immediately
    # before stopping the selected manager. Leave its Pod for kubelet to restart.
    if os.getenv("GITHUB_ACTIONS") != "true" or command("kubectl", "config", "current-context").strip() != "kind-ovn":
        raise RuntimeError("Expected the disposable CI cluster")
    lease = json.loads(kubectl("get", "lease", "ovn-kubernetes-master", "-o", "json"))
    if lease["metadata"]["uid"] != info["leaseUID"] or lease["spec"]["holderIdentity"] != info["leader"]:
        raise RuntimeError("Manager leadership changed")
    choices = [m for m in info["managers"] if m["node"] != info["leader"]]
    victim = max(choices, key=lambda m: list(sources.values()).count(m["ip"]))
    node = victim["node"]
    if node not in command("kind", "get", "nodes", "--name", "ovn").split() or victim["ip"] not in sources.values():
        raise RuntimeError("No suitable nonleader with real listeners")
    pod = json.loads(kubectl("get", "pod", victim["pod"], "-o", "json"))
    status, = (s for s in pod["status"]["containerStatuses"] if s["name"] == "ovnkube-cluster-manager")
    cid = status["containerID"].removeprefix("containerd://")
    if (pod["metadata"]["uid"] != victim["uid"] or pod["spec"]["nodeName"] != node or
            not status["ready"] or status["restartCount"] != victim["restarts"] or not re.fullmatch("[0-9a-f]{64}", cid)):
        raise RuntimeError("Unexpected manager container")
    record(victim=node, victim_ip=victim["ip"], pods_observed=count)
    start = time.time()
    command("docker", "exec", node, "ctr", "-n", "k8s.io", "tasks", "kill", "--signal", "SIGKILL", cid)
    record(kill=start, kill_return=time.time())
    return victim


def interrupt_during_burst(since):
    victim = None
    while workload.poll() is None:
        names = command("kubectl", "get", "pods", "-A", "-l", "app in (client,nginx)",
                        "-o", "custom-columns=NS:.metadata.namespace", "--no-headers")
        n = sum(name.startswith("udn-density-l2-pods-netpol-") for name in names.splitlines())
        if n >= 1400:
            logs = worker_sources("before")
            if not all(events and events[-1][1] != "fallback" for events in logs.values()):
                raise RuntimeError("A worker is missing its direct source before injection")
            victim = interrupt({pod: events[-1][1] for pod, events in logs.items()}, n)
            break
        time.sleep(12)
    if not victim:
        raise RuntimeError("Did not see the Pod burst")
    deadline = time.monotonic() + 180
    while time.monotonic() < deadline:
        status = json.loads(kubectl("get", "pod", victim["pod"], "-o", "json"))["status"]
        if any(c["name"] == "ovnkube-cluster-manager" and c["ready"] and c["restartCount"] > victim["restarts"]
               for c in status.get("containerStatuses", [])):
            record(restart_ready=time.time())
            break
        time.sleep(2)
    worker_sources("early", since)


parser = argparse.ArgumentParser()
parser.add_argument("--no-disruption", action="store_true")
args = parser.parse_args()
# The synthetic clients are all connected when they start this subprocess.
if args.no_disruption:
    worker_sources("before")
since = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
time.sleep(30)
begin = time.time()
time.sleep(60)
record(listeners=[begin, time.time()])
with subprocess.Popen(["kube-burner", "init", "--config", "workloads/udn-density-l2-pods-netpol.yml",
                       "-e", "metric-endpoint-local.yml", "--user-metadata", "perf-meta.yml"]) as workload:
    try:
        if not args.no_disruption:
            interrupt_during_burst(since)
        if workload.wait():
            raise RuntimeError("Pod burst failed")
        start = time.time()
        time.sleep(60)
        record(recovered=[start, time.time()])
        worker_sources("end", since)
    finally:
        if workload.poll() is None:
            workload.terminate()
