#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

# Print the environment of one e2e lane as NAME=value lines, derived from its
# profile in test/profiles. The CI e2e job appends the output to
# $GITHUB_ENV, and run-profile.sh exports it for local runs, so both derive a
# lane the same way.
#
# A profile with a "shards" key runs as one job per shard. Given a shard, the
# output also selects that shard's part of the lane (see shard_filters); with
# no shard it describes the whole lane.
#
# Usage: lane-env.sh <profile.yaml> [shard]

set -euo pipefail

profile=${1:?usage: $0 <profile.yaml> [shard]}
shard=${2:-}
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
shards=$(value shards)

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

# The part of the lane a shard runs: the suite it narrows (a WHAT value, "*"
# for the whole control-plane suite) and the filters e2e-cp.sh applies to
# that suite. The shards of a lane must together select exactly the specs of
# the whole lane; "run-profile.sh --check-shards" verifies it.
shard_suite=""
shard_label_filter=""
shard_focus=""
shard_skip=""
shard_focus_file=""
shard_skip_file=""
control_plane_half_a='/(e2e|service|egress_services|multicast|egressqos|pod|static_pods|multihoming|ipam_claim)\.go$'
shard_filters() {
  case "${target}:${shard}" in
    # Network Segmentation, split in three, and ClusterNetworkConnect alone.
    network-segmentation*:egressip)
      shard_suite="Network Segmentation"
      shard_label_filter="Feature:EgressIP"
      ;;
    network-segmentation*:core)
      shard_suite="Network Segmentation"
      shard_label_filter="!Feature:EgressIP"
      shard_focus_file='network_segmentation\.go$'
      ;;
    network-segmentation*:rest)
      shard_suite="Network Segmentation"
      shard_label_filter="!Feature:EgressIP"
      shard_skip_file='network_segmentation\.go$'
      ;;
    network-segmentation*:cnc)
      shard_suite="ClusterNetworkConnect"
      ;;
    # BGP lanes run the whole control-plane suite: the BGP configured
    # networks Describe apart from the rest. A shard pattern names a suite or
    # network type, never a single spec, and --check-shards catches a rename.
    bgp:networks)
      shard_suite="*"
      shard_focus="BGP: For BGP configured networks"
      ;;
    bgp-no-overlay:networks)
      shard_suite="*"
      shard_focus="BGP: For BGP configured networks"
      shard_skip="BGP: For BGP configured networks When the tested network is of type [A-Za-z0-9-]+( [A-Za-z0-9-]+)* no-overlay "
      ;;
    bgp-no-overlay:networks-no-overlay)
      shard_suite="*"
      shard_focus="BGP: For BGP configured networks When the tested network is of type [A-Za-z0-9-]+( [A-Za-z0-9-]+)* no-overlay "
      ;;
    bgp*:rest)
      shard_suite="*"
      shard_skip="BGP: For BGP configured networks"
      ;;
    # The control-plane suite in two halves by source file, about even on
    # the control-plane and BGP lanes: a has general connectivity, services
    # and Multi Homing; b has egress IP, ACL logging, NetworkQoS, uplink and
    # route advertisements.
    control-plane:a|bgp*:a)
      shard_suite="*"
      shard_focus_file="${control_plane_half_a}"
      ;;
    control-plane:b|bgp*:b)
      shard_suite="*"
      shard_skip_file="${control_plane_half_a}"
      ;;
    # KubeVirt: IP persistence across live migration apart from the rest.
    kv-live-migration:live-migration)
      shard_suite="Kubevirt Virtual Machines|Localnet DHCP IPAM"
      shard_focus="should keep ip after live migration"
      ;;
    kv-live-migration:rest)
      shard_suite="Kubevirt Virtual Machines|Localnet DHCP IPAM"
      shard_skip="should keep ip after live migration"
      ;;
    # EVPN, on three Ginkgo workers: networks with a random VTEP apart from
    # the rest.
    evpn:random-vtep)
      shard_suite="EVPN"
      shard_focus="random VTEP"
      ;;
    evpn:rest)
      shard_suite="EVPN"
      shard_skip="random VTEP"
      ;;
    *)
      echo "no shard ${shard} for target ${target}" >&2
      return 1
      ;;
  esac
}

if [ -n "${shard}" ]; then
  case " ${shards} " in
    *" ${shard} "*) ;;
    *)
      echo "profile ${profile} has no shard ${shard} (shards: ${shards:-none})" >&2
      exit 1
      ;;
  esac
  shard_filters
fi

job_name=$(basename "${profile}" .yaml)${shard:+-${shard}}

cat <<EOF
JOB_NAME=${job_name}
E2E_TARGET=${target}
E2E_SHARDS=${shards}
E2E_SHARD=${shard}
E2E_SHARD_SUITE=${shard_suite}
E2E_SHARD_LABEL_FILTER=${shard_label_filter}
E2E_SHARD_FOCUS=${shard_focus}
E2E_SHARD_SKIP=${shard_skip}
E2E_SHARD_FOCUS_FILE=${shard_focus_file}
E2E_SHARD_SKIP_FILE=${shard_skip_file}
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
E2E_NETPOL_CONFORMANCE=$(flag eval '{ is "${target}" shard-conformance || control_plane; } && ! is "${ipfamily}" ipv6 && { [ -z "${shard}" ] || is "${shard}" b; }')
E2E_RUN_TIMEOUT_MINUTES=$(if is "${target}" shard-conformance || is "${target}" no-uplink || is "${target}" tools || is "${target}" traffic-flow-test-only; then echo 130; else echo 190; fi)
EOF
