#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

# Print the environment of one e2e lane as NAME=value lines, derived from its
# profile in test/profiles. The CI e2e job appends the output to
# $GITHUB_ENV, and run-profile.sh exports it for local runs, so both derive a
# lane the same way.
#
# Usage: lane-env.sh <profile.yaml>

set -euo pipefail

profile=${1:?usage: $0 <profile.yaml>}
if [ ! -f "${profile}" ]; then
  echo "profile not found: ${profile}" >&2
  exit 1
fi

# A profile is flat "key: value" lines; comments and blank lines are ignored.
value() {
  awk -v key="$1" '
    /^[[:space:]]*(#|$)/ { next }
    {
      k = $0; sub(/:.*/, "", k)
      v = $0; sub(/^[^:]*:[[:space:]]*/, "", v); sub(/[[:space:]]+$/, "", v)
      gsub(/^"|"$/, "", v)
    }
    k == key { print v; exit }' "${profile}"
}

# GitHub expressions compare strings ignoring case; so do these helpers.
lower() { printf '%s' "$1" | tr '[:upper:]' '[:lower:]'; }
is() { [ "$(lower "$1")" = "$(lower "$2")" ]; }
starts() { case "$(lower "$1")" in "$(lower "$2")"*) return 0 ;; esac; return 1; }
ends() { case "$(lower "$1")" in *"$(lower "$2")") return 0 ;; esac; return 1; }
# Print "true" when the command succeeds, "false" otherwise.
flag() { if "$@"; then echo true; else echo false; fi; }

target=$(value target)
gateway_mode=$(value gateway-mode)
ipfamily=$(value ipfamily)
snat=$(value disable-snat-multiple-gws)
second_bridge=$(value second-bridge)
cni_mode=$(value cni-mode)
image_family=$(value image_family)
num_workers=$(value num-workers)
forwarding=$(value forwarding)
dns=$(value dns-name-resolver)
netseg=$(value network-segmentation)
traffic_flow_tests=$(value traffic-flow-tests)
routeadvertisements=$(value routeadvertisements)
evpn=$(value evpn)
no_overlay=$(value no-overlay)
# Feature keys enable their feature with any value; "false" means off, the
# same as leaving the key out.
if is "${routeadvertisements}" false; then routeadvertisements=; fi
if is "${no_overlay}" false; then no_overlay=; fi
if is "${traffic_flow_tests}" false; then traffic_flow_tests=; fi
isolation_mode=$(value advertised-udn-isolation-mode)
disable_flood=$(value disable-udn-arp-ndp-flood)
skip_disruptive=$(value skip-disruptive)
local_registry=$(value local-kind-registry)

if [ -z "${target}" ]; then
  echo "profile ${profile} has no target" >&2
  exit 1
fi

control_plane() { is "${target}" control-plane; }
netseg_target() { starts "${target}" network-segmentation; }
bgp_target() { starts "${target}" bgp; }
kv() { is "${target}" kv-live-migration; }
ipv4() { is "${ipfamily}" ipv4 || is "${ipfamily}" dualstack; }
ipv6() { is "${ipfamily}" ipv6 || is "${ipfamily}" dualstack; }
netseg_enabled() { netseg_target || is "${netseg}" enable-network-segmentation; }
ubuntu() { is "${image_family}" ubuntu; }

ubuntu_or() { if ubuntu; then echo "$1"; else echo "$2"; fi; }

cat <<EOF
JOB_NAME=$(basename "${profile}" .yaml)
OVN_HYBRID_OVERLAY_ENABLE=$(flag eval 'control_plane && ipv4')
OVN_MULTICAST_ENABLE=$(flag eval 'control_plane || netseg_target || bgp_target')
OVN_EMPTY_LB_EVENTS=$(flag eval 'control_plane || bgp_target')
OVN_IMAGE_FAMILY=${image_family:-fedora}
OVN_IMAGE=$(ubuntu_or ovn-daemonset-ubuntu:pr ovn-daemonset-fedora:pr)
CI_E2E_IMAGE_ARTIFACT=$(ubuntu_or test-image-pr-ubuntu test-image-pr)
CI_E2E_IMAGE_TAR=$(ubuntu_or image-pr-ubuntu.tar image-pr.tar)
OVN_DISABLE_SNAT_MULTIPLE_GWS=$(flag is "${snat}" noSnatGW)
KIND_INSTALL_METALLB=$(flag eval 'control_plane || netseg_target')
OVN_GATEWAY_MODE=${gateway_mode}
OVN_DUMMY_GATEWAY_BRIDGE=$(flag is "${target}" no-uplink)
OVN_SECOND_BRIDGE=$(flag is "${second_bridge}" 2br)
ENABLE_MULTI_NET=$(flag eval 'is "${target}" multi-homing || kv || netseg_target || is "${target}" tools || is "${target}" traffic-flow-test-only || [ -n "${routeadvertisements}" ]')
ENABLE_NETWORK_SEGMENTATION=$(flag netseg_enabled)
DISABLE_UDN_ARP_NDP_FLOOD=${disable_flood}
SKIP_DISRUPTIVE=$(flag is "${skip_disruptive}" true)
PLATFORM_IPV4_SUPPORT=$(flag ipv4)
PLATFORM_IPV6_SUPPORT=$(flag ipv6)
KIND_LOCAL_REGISTRY=$(flag is "${local_registry}" true)
KIND_INSTALL_KUBEVIRT=$(flag kv)
KIND_INSTALL_PLUGINS=$(flag kv)
KIND_NUM_WORKER=${num_workers}
OVN_DISABLE_FORWARDING=$(flag is "${forwarding}" disable-forwarding)
OVN_ENABLE_DNSNAMERESOLVER=$(flag is "${dns}" enable-dns-name-resolver)
OVN_NETWORK_QOS_ENABLE=$(flag eval 'control_plane || kv')
TRAFFIC_FLOW_TESTS=${traffic_flow_tests}
ENABLE_ROUTE_ADVERTISEMENTS=$(flag [ -n "${routeadvertisements}" ])
ENABLE_EVPN=$(flag eval 'is "${target}" evpn || is "${evpn}" enable-evpn')
ADVERTISE_DEFAULT_NETWORK=$(flag is "${routeadvertisements}" advertise-default)
ENABLE_NETWORK_CONNECT=$(flag netseg_target)
ENABLE_UPLINK=$(flag netseg_enabled)
ENABLE_PRE_CONF_UDN_ADDR=$(flag netseg_enabled)
ADVERTISED_UDN_ISOLATION_MODE=${isolation_mode}
OVN_UNPRIVILEGED_MODE=$(flag is "${cni_mode}" unprivileged)
MULTI_POD_SUBNET=true
DYNAMIC_UDN_ALLOCATION=$(flag ends "${target}" -dynamic)
ENABLE_NO_OVERLAY=$(flag [ -n "${no_overlay}" ])
ENABLE_NO_OVERLAY_OUTBOUND_SNAT=$(flag eval 'is "${no_overlay}" snat-enabled || is "${no_overlay}" managed')
ENABLE_NO_OVERLAY_MANAGED_ROUTING=$(flag is "${no_overlay}" managed)
E2E_RUN_TIMEOUT_MINUTES=$(if is "${target}" shard-conformance || is "${target}" no-uplink || is "${target}" tools || is "${target}" traffic-flow-test-only; then echo 130; else echo 190; fi)
EOF
