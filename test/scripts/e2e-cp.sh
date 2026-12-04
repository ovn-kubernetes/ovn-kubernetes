#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0


set -ex

# setting this env prevents ginkgo e2e from trying to run provider setup
export KUBERNETES_CONFORMANCE_TEST=y
export KUBECONFIG=${KUBECONFIG:-${HOME}/ovn.conf}

SKIPPED_TESTS=""
skip() {
  if [ "$SKIPPED_TESTS" != "" ]; then
  	SKIPPED_TESTS+="|"
  fi
  SKIPPED_TESTS+=$*
}

LABELED_TESTS=""
skip_label() {
  if [ "$LABELED_TESTS" != "" ]; then
  	LABELED_TESTS+=" && "
  fi
  LABELED_TESTS+="!($*)"
}

require_label() {
  if [ "$LABELED_TESTS" != "" ]; then
  	LABELED_TESTS+=" && "
  fi
  LABELED_TESTS+="$*"
}

if [ "$ENABLE_MULTI_NET" != "true" ]; then
  skip_label "Feature:MultiHoming"
fi

if [ "$OVN_ENABLE_PERSISTENT_IPS" != "true" ]; then
  skip_label "Feature:PersistentIPs"
fi

if [ "$OVN_NETWORK_QOS_ENABLE" != "true" ]; then
  skip_label "Feature:NetworkQos"
fi

# Specs labeled Slow take too long for CI, such as the egress IP legacy health
# check, which needs two sequenced rollouts of the control plane components.
skip_label "Slow"

# Only run Node IP/MAC address migration tests if they are explicitly requested
IP_MIGRATION_TESTS="Node IP and MAC address migration"
if [[ "${WHAT}" != "${IP_MIGRATION_TESTS}"* ]]; then
  skip "Node IP and MAC address migration"
fi

# Only run external gateway tests if they are explicitly requested
EXTERNAL_GATEWAY_TESTS="External Gateway"
if [[ "${WHAT}" != "${EXTERNAL_GATEWAY_TESTS}"* ]]; then
  skip "External Gateway"
fi

# Only run kubevirt virtual machines tests if they are explicitly requested
KV_LIVE_MIGRATION_TESTS="Kubevirt Virtual Machines"
if [[ "${WHAT}" != "${KV_LIVE_MIGRATION_TESTS}"* ]]; then
  skip "$KV_LIVE_MIGRATION_TESTS"
fi

# Only run Localnet DHCP IPAM tests if they are explicitly requested: they
# need the dhcp CNI plugin binary on the nodes (KIND_INSTALL_PLUGINS) and
# NetworkQoS enabled. Contains-match, not prefix: the requesting lane carries
# this suite as a focus alternation ("Kubevirt Virtual Machines|Localnet DHCP
# IPAM"), so the suite name is not at the start of WHAT.
DHCP_IPAM_TESTS="Localnet DHCP IPAM"
if [[ "${WHAT}" != *"${DHCP_IPAM_TESTS}"* ]]; then
  skip_label "Feature:DHCPIPAM"
fi

# Select all Uplink tests by feature label. These tests span network
# segmentation and route advertisement suites, with individual specs deciding
# whether to use or skip DPU-specific behavior.
# Only run network segmentation tests if they are explicitly requested. Route
# advertisement lanes are the exception: allow tests in the intersection of
# network segmentation and route advertisements when both features are enabled.
UPLINK_TESTS="Uplink"
DPU_TESTS="DPU"
NETWORK_SEGMENTATION_TESTS="Network Segmentation"
if [[ "${WHAT}" = "${UPLINK_TESTS}" ]]; then
  require_label "Feature:Uplink"
  [ $# -eq 0 ] || shift # don't "focus" on Uplink since we filter by label
elif [[ "${WHAT}" = "${DPU_TESTS}" ]]; then
  # Feature:DPU specs need the dpu-simulator layout and the Uplink e2e environment,
  # and disrupt a host node, so the dpu-sim no-overlay lane runs them after Uplink.
  require_label "Feature:DPU"
  [ $# -eq 0 ] || shift # don't "focus" on DPU since we filter by label
elif [[ "${WHAT}" = "${NETWORK_SEGMENTATION_TESTS}"* ]]; then
  require_label "Feature:NetworkSegmentation"
  [ $# -eq 0 ] || shift # don't "focus" on Network Segmentation since we filter by label
elif [[ "${WHAT}" != "${NETWORK_SEGMENTATION_TESTS}"* ]]; then
  if [ "$ENABLE_NETWORK_SEGMENTATION" == true ] && [ "$ENABLE_ROUTE_ADVERTISEMENTS" == true ]; then
    skip_label "Feature:NetworkSegmentation && !(Feature:RouteAdvertisements)"
  else
    skip_label "Feature:NetworkSegmentation"
  fi
fi

# Network Segmentation suite selection uses a feature label and removes the
# suite prefix from the positional arguments. Keep any text after that prefix
# as a narrower Ginkgo focus.
if [[ "${WHAT}" == "${NETWORK_SEGMENTATION_TESTS} "* ]]; then
  set -- "${WHAT#"${NETWORK_SEGMENTATION_TESTS} "}"
fi

# Only run cluster network connect tests if they are explicitly requested
# To conserve CI resources, we run these tests as part of the network segmentation tests
CLUSTER_NETWORK_CONNECT_TESTS="ClusterNetworkConnect"
if [[ "${WHAT}" != "${CLUSTER_NETWORK_CONNECT_TESTS}"* ]]; then
  skip "$CLUSTER_NETWORK_CONNECT_TESTS"
fi

SERIAL_LABEL="Serial"
DISRUPTIVE_LABEL="Disruptive"
if [[ "${WHAT}" = "$SERIAL_LABEL" ]]; then
  require_label "$SERIAL_LABEL"
  [ $# -eq 0 ] || shift # don't "focus" on Serial since we filter by label
  # A lane that runs the Disruptive specs in a later, separate invocation sets
  # SKIP_DISRUPTIVE so that no other spec runs after a node shutdown; the
  # dedicated serial lane leaves it unset and keeps the Disruptive specs.
  if [ "${SKIP_DISRUPTIVE:-false}" = true ]; then
    skip_label "$DISRUPTIVE_LABEL"
  fi
elif [[ "${WHAT}" = "$DISRUPTIVE_LABEL" ]]; then
  require_label "$DISRUPTIVE_LABEL"
  [ $# -eq 0 ] || shift # don't "focus" on Disruptive since we filter by label
else
  # Disruptive specs (node shutdown) leave the cluster unusable for the specs
  # that follow on some layouts; only WHAT=Serial and WHAT=Disruptive run them.
  skip_label "$DISRUPTIVE_LABEL"
fi

if [ "$ENABLE_UPLINK" != true ]; then
  skip_label "Feature:Uplink"
fi

# The EVPN lane selects by feature label: a focus on the text "EVPN" misses
# specs such as the VTEP withdrawal one, whose names do not contain it.
if [[ "${WHAT}" = "EVPN" ]]; then
  require_label "Feature:EVPN"
  [ $# -eq 0 ] || shift # don't "focus" on EVPN since we filter by label
elif [ "$ENABLE_EVPN" != true ]; then
  skip_label "Feature:EVPN"
fi

if [ "$ENABLE_NO_OVERLAY" != true ]; then
  skip_label "Feature:NoOverlay"
fi

# RouteAdvertisements tests over dynamically allocated UDNs require a cluster
# with both route advertisements and dynamic UDN allocation enabled.
if [ "$ENABLE_ROUTE_ADVERTISEMENTS" != true ] || [ "$DYNAMIC_UDN_ALLOCATION" != true ]; then
  skip_label "Feature:RouteAdvertisementsDynamicUDN"
fi

if [ "$ENABLE_ROUTE_ADVERTISEMENTS" != true ]; then
  skip_label "Feature:RouteAdvertisements"
elif [ "$ADVERTISE_DEFAULT_NETWORK" = true ]; then
  # Some test don't work when the default network is advertised, either because
  # the configuration that the test exercises does not make sense for an advertised network, or
  # there is some bug or functional gap.
  # Individual specs skip themselves (isAdvertiseDefaultNetworkEnabled in
  # test/e2e); whole suites are left out here by label.

  # these tests require metallb but the configuration we do for it is not compatible with the configuration we do to advertise the default network
  # TODO: consolidate configuration
  skip_label "Feature:EgressService"

  if [ "$PLATFORM_IPV6_SUPPORT" == true ] && [ "$PLATFORM_IPV4_SUPPORT" == false ]; then
    # Skip all Multi Homing tests in BGP IPv6 only mode
    # TODO: The tests are doing weird static ipv4, ipv6, dualstack specific ginkgo entries instead of relying on
    # cluster family type to make a dynamic determination. These tests need to be refactored to be family-friendly
    # instead of assuming only single stack v4 or dualstack lanes exist.
    # https://github.com/ovn-kubernetes/ovn-kubernetes/issues/5569
    skip_label "Feature:MultiHoming"
  fi
fi

# Specs marked Serial are never skipped here. A single Ginkgo worker runs
# everything in sequence, and with several workers Ginkgo itself runs the
# Serial specs after the parallel phase on one worker. PARALLEL only affects
# the upstream shard runner in e2e-kind.sh.

if [ "$ENABLE_NO_OVERLAY" == true ]; then
  # No-overlay mode uses underlying network infrastructure directly.
  # Overlay-dependent features are not supported.
  skip_label "Feature:Multicast"
  skip_label "Feature:EgressIP"
  skip_label "Feature:EgressService"
fi

# setting these is required to make RuntimeClass tests work ... :/
export KUBE_CONTAINER_RUNTIME=remote
export KUBE_CONTAINER_RUNTIME_ENDPOINT=unix:///run/containerd/containerd.sock
export KUBE_CONTAINER_RUNTIME_NAME=containerd
# Nodes in the cluster, passed to the test framework as --num-nodes. Counted
# from the cluster itself so a locally created cluster with any worker count
# needs no extra variable; KIND_NUM_WORKER plus the control-plane node is the
# fallback when the API is not reachable yet.
NODE_COUNT=$(kubectl --kubeconfig "${KUBECONFIG}" get nodes --no-headers 2>/dev/null | wc -l)
if [ "${NODE_COUNT}" -eq 0 ]; then
  NODE_COUNT=$(( ${KIND_NUM_WORKER:-2} + 1 ))
fi
export NODE_COUNT

# A sharded lane runs one part of a suite per job. lane-env.sh names the
# suite in E2E_SHARD_SUITE ("*" for the whole control-plane suite) and the
# filters that select the shard's part of it; they apply to that suite only,
# so the other suites a job runs stay whole.
SHARD_FOCUS_FILE=""
SHARD_SKIP_FILE=""
if [ -n "${E2E_SHARD_SUITE:-}" ] && [ "${WHAT:-*}" = "${E2E_SHARD_SUITE}" ]; then
  if [ -n "${E2E_SHARD_LABEL_FILTER:-}" ]; then
    require_label "(${E2E_SHARD_LABEL_FILTER})"
  fi
  if [ -n "${E2E_SHARD_SKIP:-}" ]; then
    skip "${E2E_SHARD_SKIP}"
  fi
  if [ -n "${E2E_SHARD_FOCUS:-}" ]; then
    if [ -n "$*" ]; then
      # Narrow the run's focus: a spec must match both, the shard focus
      # later in its text than the run's, as a deeper container or spec name.
      set -- "($*).*(${E2E_SHARD_FOCUS})"
    else
      set -- "${E2E_SHARD_FOCUS}"
    fi
  fi
  SHARD_FOCUS_FILE=${E2E_SHARD_FOCUS_FILE:-}
  SHARD_SKIP_FILE=${E2E_SHARD_SKIP_FILE:-}
fi

FOCUS="$*"

# Ginkgo test timeout needs to be lower than github's timeout to be able to
# get proper Ginkgo output when it happens.
# Minutes; a trailing "m" is accepted so existing "120m" invocations keep working.
TEST_TIMEOUT=${TEST_TIMEOUT:-180}
TEST_TIMEOUT=${TEST_TIMEOUT%m}

# Number of Ginkgo worker processes. Only the EVPN specs are known to be
# parallel safe (unique per-test resource names, randomized subnets); every
# other selection runs on a single worker. Specs marked Serial run after the
# parallel phase on one worker.
if [[ "${WHAT}" = "EVPN" ]]; then
  GINKGO_PROCS=${GINKGO_PROCS:-3}
else
  GINKGO_PROCS=${GINKGO_PROCS:-1}
fi

# DRY_RUN=true makes Ginkgo list the specs this selection would run, in the
# reports and the log, without running any. It still needs a kubeconfig whose
# current context is a kind one, but no reachable cluster.
DRY_RUN_ARG=""
if [ "${DRY_RUN:-false}" = true ]; then
  DRY_RUN_ARG="--dry-run"
  # Ginkgo only dry-runs on a single process.
  GINKGO_PROCS=1
fi

pushd e2e

go mod download

# The ginkgo CLI is a tool dependency of the e2e module (see go.mod), so its
# version always matches the Ginkgo library compiled into the suite.
go tool ginkgo run \
      --procs="${GINKGO_PROCS}" \
      ${DRY_RUN_ARG:+"${DRY_RUN_ARG}"} \
      -v \
      --focus="${FOCUS:-.}" \
      --fail-on-empty \
      --timeout="${TEST_TIMEOUT}m" \
      --flake-attempts="${FLAKE_ATTEMPTS:-2}" \
      --skip="${SKIPPED_TESTS}" \
      ${LABELED_TESTS:+--label-filter="${LABELED_TESTS}"} \
      ${SHARD_FOCUS_FILE:+--focus-file="${SHARD_FOCUS_FILE}"} \
      ${SHARD_SKIP_FILE:+--skip-file="${SHARD_SKIP_FILE}"} \
      --junit-report="${E2E_REPORT_DIR}/junit_${E2E_REPORT_PREFIX}report.xml" \
      --json-report="${E2E_REPORT_DIR}/${E2E_REPORT_PREFIX}report.json" \
      . \
      -- \
      -provider skeleton \
      -kubeconfig "${KUBECONFIG}" \
      ${NODE_COUNT:+"--num-nodes=${NODE_COUNT}"} \
      ${E2E_REPORT_DIR:+"--report-dir=${E2E_REPORT_DIR}"}
popd
