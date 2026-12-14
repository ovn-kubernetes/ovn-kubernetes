#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0


set -ex

# setting this env prevents ginkgo e2e from trying to run provider setup
export KUBERNETES_CONFORMANCE_TEST=y
export KUBECONFIG=${KUBECONFIG:-${HOME}/ovn.conf}

# SUITE names a suite in test/suites.yaml, or a part of one as <suite>/<part>.
# WHAT, passed as the argument, is a Ginkgo focus within it. The lane tool
# prints what the suite selects as SUITE_* variables; the label filters below
# add what the features of the cluster allow.
suite_env=$(go -C lane run . suite "${SUITE:-control-plane}")
while IFS= read -r line; do
  declare "${line}"
done <<< "${suite_env}"

FOCUS="$*"
if [ -n "${FOCUS}" ] && [ -n "${SUITE_FOCUS}" ]; then
  # Ginkgo runs the specs that match either of two focuses, not both.
  echo "WHAT cannot narrow ${SUITE}, which has a focus of its own; use the whole suite" >&2
  exit 1
fi
FOCUS="${FOCUS:-${SUITE_FOCUS}}"

LABELED_TESTS="${SUITE_LABELS}"
skip_label() {
  if [ "$LABELED_TESTS" != "" ]; then
  	LABELED_TESTS+=" && "
  fi
  LABELED_TESTS+="!($*)"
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

if [ "$ENABLE_NETWORK_SEGMENTATION" != true ]; then
  skip_label "Feature:NetworkSegmentation"
fi

if [ "$ENABLE_UPLINK" != true ]; then
  skip_label "Feature:Uplink"
fi

if [ "$ENABLE_EVPN" != true ]; then
  skip_label "Feature:EVPN"
fi

# Observability (sampling) specs need a cluster deployed with
# --observability (OVN_OBSERV_ENABLE=true).
if [ "$OVN_OBSERV_ENABLE" != true ]; then
  skip_label "Feature:Observability"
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
  # Single specs require DefaultNetworkNotAdvertised (test/e2e/requires) or skip
  # themselves; whole suites are left out here by label.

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

# Ginkgo test timeout needs to be lower than github's timeout to be able to
# get proper Ginkgo output when it happens.
# Minutes; a trailing "m" is accepted so existing "120m" invocations keep working.
TEST_TIMEOUT=${TEST_TIMEOUT:-${SUITE_TIMEOUT}}
TEST_TIMEOUT=${TEST_TIMEOUT%m}

# Number of Ginkgo worker processes. Specs marked Serial run after the parallel
# phase on one worker.
GINKGO_PROCS=${GINKGO_PROCS:-${SUITE_PROCS}}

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

# E2E_TEST_BINARY is a suite built before, to build it once for many runs.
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
      --skip="${SUITE_SKIP}" \
      ${LABELED_TESTS:+--label-filter="${LABELED_TESTS}"} \
      ${SUITE_FOCUS_FILE:+--focus-file="${SUITE_FOCUS_FILE}"} \
      ${SUITE_SKIP_FILE:+--skip-file="${SUITE_SKIP_FILE}"} \
      --junit-report="${E2E_REPORT_DIR}/junit_${E2E_REPORT_PREFIX}report.xml" \
      --json-report="${E2E_REPORT_DIR}/${E2E_REPORT_PREFIX}report.json" \
      "${E2E_TEST_BINARY:-.}" \
      -- \
      -provider skeleton \
      -kubeconfig "${KUBECONFIG}" \
      ${NODE_COUNT:+"--num-nodes=${NODE_COUNT}"} \
      ${E2E_REPORT_DIR:+"--report-dir=${E2E_REPORT_DIR}"}
popd
