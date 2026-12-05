#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

# Print the e2e job matrix as one line of JSON, {"include": [...]}, with one
# entry per profile in test/profiles: the profile name under "profile" plus
# its keys and values, all strings. A profile with a "shards" key gets one
# entry per shard instead, with the shard name under "shard". A key that
# lane-env.sh does not know, or a key given twice, fails the run, so a typo
# cannot silently drop or change a setting.
#
# Usage: e2e-matrix.sh [profiles-dir]

set -euo pipefail

profiles_dir=${1:-$(dirname "$0")/../profiles}

known_keys=" target gateway-mode ipfamily disable-snat-multiple-gws second-bridge
  cni-mode image_family num-workers forwarding dns-name-resolver
  network-segmentation traffic-flow-tests routeadvertisements evpn no-overlay
  advertised-udn-isolation-mode disable-udn-arp-ndp-flood skip-disruptive
  local-kind-registry shards "

shopt -s nullglob
profiles=("${profiles_dir}"/*.yaml)
if [ ${#profiles[@]} -eq 0 ]; then
  echo "no profiles in ${profiles_dir}" >&2
  exit 1
fi

for profile in "${profiles[@]}"; do
  name=$(basename "${profile}" .yaml)
  # One "key<TAB>value" line per setting; comments and blank lines ignored.
  pairs=$(awk '
    /^[[:space:]]*(#|$)/ { next }
    !/^[A-Za-z0-9_-]+:/ { printf "%s: not a flat key: value line: %s\n", FILENAME, $0 > "/dev/stderr"; bad = 1; next }
    {
      k = $0; sub(/:.*/, "", k)
      if (k in seen) { printf "%s: duplicate key: %s\n", FILENAME, k > "/dev/stderr"; bad = 1; next }
      seen[k] = 1
      v = $0; sub(/^[^:]*:[[:space:]]*/, "", v); sub(/[[:space:]]+$/, "", v)
      gsub(/^"|"$/, "", v)
      print k "\t" v
    }
    END { exit bad }' "${profile}")
  while IFS=$'\t' read -r key _; do
    case "${known_keys}" in
      *[[:space:]]"${key}"[[:space:]]*) ;;
      *) echo "${profile}: unknown key ${key}" >&2; exit 1 ;;
    esac
  done <<< "${pairs}"
  printf '%s\n' "${pairs}" | jq -R -s --arg profile "${name}" '
    [split("\n")[] | select(length > 0) | split("\t") | {(.[0]): .[1]}]
    | add | {profile: $profile} + .
    | if has("shards") then (.shards | split(" ") | map(select(length > 0))) as $shards
        | if ($shards | length) == 0 then error("\($profile): shards lists no shard") else . end
        | del(.shards) as $lane | $shards[] | $lane + {shard: .}
      else . end'
done | jq -c -s '{include: .}'
