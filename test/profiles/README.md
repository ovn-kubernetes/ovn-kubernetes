# E2E lane profiles

Each file here defines one lane of the `e2e` job in
`.github/workflows/test.yml`. The file name is the lane's name: it names the
CI job (`e2e (<name>)`, or `e2e (<name>/<shard>)` for each shard of a sharded
lane), its artifacts and its reports.

- `test/scripts/e2e-matrix.sh` turns the profiles into the job matrix.
- `test/scripts/lane-env.sh <profile>` derives the lane's environment. CI
  appends it to `$GITHUB_ENV`; `test/scripts/run-profile.sh` exports it for a
  local run.

To add a lane, add a profile. To change a lane, edit its profile. A key that
`e2e-matrix.sh` does not know, or a key given twice, fails the matrix job.

## Format

Flat `key: value` lines, one setting each. Lines starting with `#` are
comments; keep the reason for an unusual lane next to it. A feature key with
the value `false` is the same as leaving the key out.

```yaml
target: network-segmentation
gateway-mode: shared
ipfamily: dualstack
disable-snat-multiple-gws: noSnatGW
second-bridge: 1br
cni-mode: privileged
disable-udn-arp-ndp-flood: true
```

## Keys

Valid options are:

```text
target: ["shard-conformance", "no-uplink", "control-plane", "multi-homing", "node-ip-mac-migration",
         "external-gateway", "kv-live-migration", "network-segmentation",
         "network-segmentation-dynamic", "bgp", "bgp-no-overlay", "bgp-no-overlay-dynamic", "bgp-loose-isolation",
         "evpn", "traffic-flow-test-only", "tools", "serial", "bgp-managed"]
        shard-conformance: hybrid-overlay = multicast-enable = emptylb-enable = false
        control-plane: multicast-enable = emptylb-enable = true, and hybrid-overlay = true
          when IPv4 is enabled (ipv4 or dualstack)
        targets ending in "-dynamic" run with dynamic UDN allocation enabled
gateway-mode: ["local", "shared"]
ipfamily: ["ipv4", "ipv6", "dualstack"]
disable-snat-multiple-gws: ["noSnatGW", "snatGW"]
second-bridge: ["2br", "1br"]
cni-mode: ["privileged", "unprivileged"]
num-workers: "<integer value>"
forwarding: ["", "disable-forwarding"]
dns-name-resolver: ["", "enable-dns-name-resolver"]
network-segmentation: ["", "enable-network-segmentation"]
traffic-flow-tests: "<tests range. i.e. 1-24>"
```

Further optional keys: `image_family` (`ubuntu`; Fedora when unset),
`routeadvertisements` (`advertise-default`, `true` or `managed`; any value
enables route advertisements, and only `advertise-default` advertises the
default network), `evpn` (`enable-evpn`), `no-overlay` (`true`,
`snat-enabled` or `managed`; `managed` is what selects no-overlay managed
routing),
`advertised-udn-isolation-mode` (`loose`), `disable-udn-arp-ndp-flood`
(`true`), `skip-disruptive` (`true`: the Disruptive specs run in their own
final step) and `local-kind-registry` (`true`).


## Shards

A lane whose suites take too long for one job is split into shards:
`shards: core egressip rest cnc` makes the matrix run one job per shard, named
`e2e (<lane>/<shard>)`. What each shard runs is defined once, in the
`shard_filters` table of `test/scripts/lane-env.sh`: the suite it narrows and
the label, file or suite filters `e2e-cp.sh` applies to that suite.

The shards of a lane must together select exactly the specs of the whole lane,
each in one shard only. The `e2e shards` CI job checks every sharded lane with
a Ginkgo dry run; locally:

```shell
make -C test check-shards
test/scripts/run-profile.sh --check-shards <lane>
```

Address one shard as `<lane>/<shard>`, for example
`make -C test run-profile PROFILE=network-segmentation-shared-ipv6/core`.

## Running a lane locally

```shell
make -C test run-profile PROFILE=<name>                    # run the lane on a kind cluster
make -C test run-profile PROFILE=<name> MODE=--list-specs  # list the specs it selects
make -C test run-profile PROFILE=<name> MODE=--print-env   # print its environment
```

`--list-specs` runs each of the lane's `test/e2e` suites through Ginkgo's dry
run (`DRY_RUN=true` in `e2e-cp.sh`) with a stub kubeconfig, so it needs no
cluster. It does not list the upstream shard suites. A dry run does not execute
spec bodies, so the listing includes specs that skip themselves at run time,
such as a `ginkgo.Skip` on the IP family.

A run creates the kind cluster `ovn` when there is none and records which
profile created it. It reuses the cluster for the same lane or its shards, and
stops for a different lane, since the cluster settings differ: delete the
cluster with `kind delete cluster --name ovn` first. A cluster created some
other way has no record, so the runner reuses it with a warning and cannot
check its settings; recreate it when you do not know how it was set up. A setup
that fails part way leaves a record that makes the next run stop until the
cluster is deleted. When the runner creates the cluster and the lane's image is
not already loaded, the kind setup builds one from source; a reused cluster
keeps the image it was created with.

`MODE=--print-env` prints the settings derived from the profile. A run also
exports the settings CI sets for every lane, such as `OVN_ENABLE_PERSISTENT_IPS`
and `KIND_INSTALL_INGRESS`; see `run-profile.sh`.

The traffic flow lanes run `traffic-flow-tests.sh`, which uses CI's
`/mnt/runner` workspace and sets up only once per cluster. Locally they need
that directory to be writable, and each run needs a fresh cluster and no
previous checkout: before a repeat run, delete the cluster and remove
`/mnt/runner/kubernetes-traffic-flow-tests`.

An exported `WHAT` narrows a run or a listing to that suite or spec, as with
`make control-plane`, and a narrowed run skips the follow-up network policy
conformance and traffic flow tests. Unset `WHAT` to run or list the whole lane.
`WHAT` applies to the `test/e2e` suites only: the `shard-conformance` and
`no-uplink` lanes run their fixed upstream focus, and on
`traffic-flow-test-only` a set `WHAT` skips the traffic flow run altogether. On
a shard, `WHAT` may only name the shard's own suite.
