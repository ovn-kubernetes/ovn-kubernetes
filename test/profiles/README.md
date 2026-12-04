# E2E lane profiles

Each file here defines one lane of the `e2e` job in
`.github/workflows/test.yml`. The file name is the lane's name: it names the
CI job (`e2e (<name>)`), its artifacts and its reports.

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

