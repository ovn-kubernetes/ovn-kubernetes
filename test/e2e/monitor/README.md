# End-to-end monitors

A monitor checks invariants while other tests or operations run independently.
The Go module is in `test/e2e`. Build the executable from the repository root.

```sh
go -C test/e2e build -o /tmp/e2e-monitor ./monitor
/tmp/e2e-monitor list
```

You can run the binary from any directory. Only `start` requires
`--kubeconfig`. Pass the path to the kubeconfig for your kind cluster.

## Run monitors

```sh
/tmp/e2e-monitor start --kubeconfig "$HOME/ovn.conf" --report-dir /tmp/monitor-reports
sleep 30
/tmp/e2e-monitor stop --report-dir /tmp/monitor-reports
```

By default, `list` and `start` select all monitors. Use `--monitor` for an exact
name or `--label` for an exact label. If both are supplied, both must match.
An empty selection or a failed baseline causes `start` to fail.

Monitors set up their probes in parallel. Each starts collecting as soon as
its own probes are ready. `start` waits for every baseline to pass. If setup
fails, the runner cancels pending work and cleans up monitors that started.

A background process keeps each instance alive until `stop`, which waits for
collection, cleanup, validation and reporting. The two commands communicate
through a local Unix socket in the report directory (default `monitor-reports`).
Run both commands on the same host with the same directory. Use a separate
directory for each concurrent run.

Always run `stop` after a successful `start`, even if another test fails.
Each monitor evaluates the observations it collected until `stop`.
The outcome of the operation being monitored does not affect its verdict.

## Results

- `monitor.log` records background activity and diagnostics.
- `intervals.json` contains timestamped intervals grouped by monitor and invariant.
- `junit_monitor.xml` contains one case per evaluated invariant.

The GitHub Actions job summary shows the run times, invariant counts and
up to 20 failures or gaps per stage. It links to the full timelines and
monitor logs. You can render the same Markdown locally from `intervals.json`.

```sh
/tmp/e2e-monitor summary --report-dir /tmp/monitor-reports
```

The summary command requires no cluster access. Its exit status indicates
whether it could read and render the report. Use `stop` for the test verdict.

A check fails if any recorded interval is unmet or unknown, or if there are
no intervals. If a signal interrupts the collector or a monitor lifecycle
error occurs, JUnit records a run error, preserves failures and marks
otherwise passing checks as skipped.

`stop` exits nonzero for failed invariants, an incomplete run, a missing
collector or a report write failure.

## Add a monitor

Implement [the monitor interface](api/types.go) in `test/e2e/<feature>_monitor.go`.
In the same file, give the monitor a unique name and call
[monitorregistry.Register](registry/registry.go) at package level using
`var _ = monitorregistry.Register(monitorapi.MonitorDefinition{...})`.

The executable imports `e2e` to register all monitors during package
initialization. Rebuild it and run `list` to verify registration.

## Monitor design guidelines

Keep the monitor independent of the operation under test. The same
invariant should be useful while scaling a cluster, restarting a component
or running an ordinary test suite.

### Design for concurrent runs

During scale testing, several monitors can observe the same cluster at
once. Each `start` runs one instance of each selected monitor. To run
multiple instances of the same monitor, start separate runs with distinct
report directories.

- Keep state on the monitor instance. Use a dedicated namespace and unique
  resource names so instances can start and stop in any order.
- Avoid changes to shared cluster configuration that could affect other tests.
- Document prerequisites and resource usage. Limit API polling and probe
  traffic per instance. For long runs, consider how much memory it takes
  to retain observations.
- Share workloads when invariants have the same lifecycle. The
  [Service monitor](../service_monitor.go) uses one client and server to
  check established and new TCP connections, with a separate result for each.

### Collect reliable observations

- In `Setup`, verify every invariant before returning success. For example,
  wait for a successful connection even if the client pod is already running.
  If setup fails, clean up any resources it created.
- Where possible, run probes inside the workload so they keep sampling
  when the API server is unavailable. The Service monitor collects timestamped
  probe logs once API access resumes.
- Keep sampling after a failure. Preserve the failure and any recovery, and
  mark gaps in evidence as `Unknown`. A successful retry must never erase a
  failed observation.
- When the `Run` context is canceled, collect final observations and clean
  up resources with bounded timeouts. Retain enough evidence for `Validate`
  to evaluate each invariant after cleanup.
