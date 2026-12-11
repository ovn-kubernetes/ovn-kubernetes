# Performance tooling
```
contrib/perf
├── generate_perf_report.py         # Generates high-level report of OVNK Container CPU/Memory utilization during a workload
├── metrics.yml                     # Metrics we capture with kube-burner
├── performance-meta.yml            # Additional Metadata we append to our OpenSearch documents
├── download-artifacts.py           # Download artifacts from GitHub Actions workflow runs
├── get-pr-info.py                  # Extract PR information from workflow runs
├── get-baseline-run.py             # Find the latest successful baseline workflow run
├── compare-reports.py              # Compare performance reports and generate comparison tables
├── post-pr-comment.py              # Post performance reports as comments to GitHub PRs
├── requirements.txt                # Python dependencies for CI scripts
└── workloads                       # Workload definition folder
    ├── kubelet-density-cni.yml             # kubelet-density-cni workload
    ├── udn-density-l2-pods.yml             # UDN L2 density with just one pod
    ├── cudn-density-l2-pods-netpol.yml     # CUDN L2 density with pods, services and network policies
    ├── udn-density-l2-pods-netpol.yml      # UDN L2 density with pods, services and network policies
    ├── udn-density-l3-pods-netpol.yml      # UDN L3 density with pods, services and network policies
    └── templates/udn-density/              # Shared object templates for UDN/CUDN workloads
```

## Workloads
### kubelet-density-cni
This simple workload launches a webserver, service and a curl client within a namespace.

For our use-case we make some modifications to the base config shipped with kube-burner.

```
  - name: kubelet-density-cni
    jobIterations: {{.ITERATIONS}}
    qps: 20
    burst: 20
    namespacedIterations: false
    namespace: kubelet-density-cni
    waitWhenFinished: true
    podWait: false
    preLoadImages: true
    preLoadPeriod: 5m
    churnConfig:
      percent: 10
      cycles: 10
      mode: objects
```

We enable churn, which will delete and recreate the objects we created in the namespace. We also cap the QPS at 20/20 since
we are testing on a KinD cluster.

`jobIterations` is templated: kube-burner renders the workload as a Go template, so `{{.ITERATIONS}}` resolves from the
`ITERATIONS` environment variable, which the `performance-test` workflow sets per matrix entry.

### udn-density-l2-pods
This workload creates UDN L2 networks along with client pods.

### cudn-density-l2-pods-netpol / udn-density-l2-pods-netpol / udn-density-l3-pods-netpol
These workloads create UDN or CUDN networks (L2 or L3) along with server deployments, client deployments, services, and network policies (deny-all + allow-from-clients).

## Test Reporting Locally.

Generate a GH Token :

`$ export GITHUB_TOKEN=$(gh auth token)`

List some of the recent PRs that have had the performance workload :

`$ gh run list --workflow performance-test.yml --limit 5`

Pick from the list and run the end to end script.

`$ bash test-full-workflow.sh 25505803912`

### Measuring worker watch fan-out

Set the performance workflow's `watch_fanout` input, or add a commit trailer
such as `OVN-Watch-Fanout: 25,100,300,600` to a PR head commit. Each count runs
the dynamic L2 network-policy workload twice on fresh clusters using the same
image, with optimized watches disabled and enabled. The workload creates 1,500
Pods and replaces 1,500 through namespace churn. Each count includes the real
ovnkube-node Pods. Extra workers are watch clients with unique node names and
no scheduled Pods. They establish their own TLS connections, read the same
encoded watch streams as remote workers, and poll the publisher Lease in peer
mode. A closed watch resumes from the last complete event’s resource version,
and the summary reports the number of reopens. This isolates established Node
and Pod watch traffic. The simulated
workers do not add kubelets, VM traffic, or unrelated OVN controllers.

The `fanout-*-counters-*` artifacts contain ten-second snapshots and a summary
over kube-burner's job and churn timestamps. CPU-seconds come from the API
server's process counter. Mean cores equal CPU-seconds divided by elapsed
seconds. Watch bytes sum the API server's encoded event sizes for Nodes, Pods,
ICNodePeers, and ICPodPeers across all clients. These bytes exclude TLS and
TCP overhead. Separate counters measure the response bytes actually read by
the simulated workers. Job boundaries are interpolated between counter samples.


For a single launch wave, use `OVN-Watch-Fanout: burst:600`. The benchmark
prepares the same 750 L2 namespaces, networks, services, and policies before the
timed job. That job requests two replicas of both the client and the server in
each namespace, with churn disabled. CI verifies 3,000 distinct Pod creations
and 3,000 Ready Pods in one inventory. The summary includes the creation span,
one- and ten-second API-server CPU peaks from the process CPU counter on the
kind host, total watch bytes, and peak watch throughput over a sampled interval.
