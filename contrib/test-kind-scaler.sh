#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

set -eo pipefail

# Mocked CLI smoke tests; they do not start or modify a Kind cluster.
DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" >/dev/null 2>&1 && pwd)
source "${DIR}/kind-common.sh"

test_dir=$(mktemp -d)
trap 'rm -rf "$test_dir"' EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

pass() {
  echo "PASS: $*"
}

test_local_registry_validation_precedes_kubeconfig_removal() {
  local kubeconfig="${test_dir}/kubeconfig"
  printf 'keep this kubeconfig\n' > "$kubeconfig"
  KIND_CLUSTER_NAME=smoke
  KIND_CREATE=true
  KIND_ADD_NODES=false
  KIND_ADD_CONTROL_PLANES=false
  KIND_LOCAL_REGISTRY=true
  KIND_LOCAL_REGISTRY_NAME=registry
  KIND_LOCAL_REGISTRY_PORT=0
  KUBECONFIG=$kubeconfig

  if set_common_default_params >/dev/null 2>&1; then
    fail "invalid local registry port was accepted"
  fi
  [ "$(cat "$kubeconfig")" = 'keep this kubeconfig' ] || fail "invalid registry settings removed the kubeconfig"
  pass "invalid registry settings preserve the existing kubeconfig"
}

test_podman_rejects_unsupported_custom_network() {
  KIND_EXPERIMENTAL_PROVIDER=podman
  KIND_EXPERIMENTAL_DOCKER_NETWORK=custom-kind
  KIND_CREATE=false
  KIND_LOCAL_REGISTRY=false
  if set_common_default_params >/dev/null 2>&1; then
    fail "Podman accepted a custom network override that Kind ignores"
  fi
  unset KIND_EXPERIMENTAL_PROVIDER KIND_EXPERIMENTAL_DOCKER_NETWORK
  pass "Podman rejects a custom Docker-network override before cluster changes"
}

test_scale_only_option_validation() {
  KIND_CREATE=false
  KIND_LOCAL_REGISTRY=false
  KIND_SCALE_PARALLEL=invalid
  set_common_default_params >/dev/null || fail "an invalid scale-only setting blocked normal default setup"
  KIND_ADD_CONTROL_PLANES=false
  if validate_kind_scale_options >/dev/null 2>&1; then
    fail "invalid parallel setting was accepted for a scaling request"
  fi
  KIND_SCALE_PARALLEL=true
  KIND_ADD_CONTROL_PLANES=true
  if validate_kind_scale_options >/dev/null 2>&1; then
    fail "parallel control-plane scaling was accepted"
  fi
  pass "parallel settings validate during scaling and control-plane parallel mode is rejected"
}

test_node_count_bounds() {
  [ "$(kind_normalize_shell_integer 00012)" = 12 ] || fail "leading-zero node count was not normalized"
  [ "$(kind_normalize_shell_integer 9223372036854775807)" = 9223372036854775807 ] || fail "maximum shell integer was rejected"
  if kind_normalize_shell_integer 9223372036854775808 >/dev/null 2>&1; then
    fail "shell integer overflow was accepted"
  fi
  if kind_scale_nodes worker 101 >/dev/null 2>&1; then
    fail "more than 100 nodes were accepted in one scaling request"
  fi
  pass "node counts reject integer overflow and cap each request at 100"
}

test_registry_uses_configured_network() {
  local mock_log="${test_dir}/registry-network.log"
  : > "$mock_log"
  OCI_BIN=docker
  KIND_CLUSTER_NAME=smoke
  KIND_LOCAL_REGISTRY=true
  KIND_LOCAL_REGISTRY_NAME=smoke-registry
  KIND_LOCAL_REGISTRY_PORT=5000
  KIND_EXPERIMENTAL_DOCKER_NETWORK=custom-kind
  docker() {
    printf '%s\n' "$*" >> "$mock_log"
    if [ "$1" = inspect ]; then printf 'null\n'; fi
  }
  kubectl() { cat >/dev/null; }
  kind_get_nodes() { printf 'smoke-worker1\n'; }
  configure_local_registry_node() { return 0; }

  connect_local_registry || fail "local registry connection failed on a custom network"
  grep -Fq '"custom-kind"' "$mock_log" || fail "registry inspect ignored the configured network name"
  grep -Fxq 'network connect --alias smoke-registry custom-kind smoke-registry' "$mock_log" || fail "registry was not connected to the configured network with a DNS alias"
  pass "local registry connects to the configured Kind network with a DNS alias"
}

test_apiserver_url_uses_configured_network() {
  KIND_CLUSTER_NAME=smoke
  OCI_BIN=docker
  KIND_EXPERIMENTAL_DOCKER_NETWORK=custom-kind
  PLATFORM_IPV4_SUPPORT=true
  PLATFORM_IPV6_SUPPORT=false
  kind() { printf 'server: https://smoke-control-plane:6443\n'; }
  docker() {
    [ "$1" = inspect ] || return 1
    [[ "$3" == *'index .NetworkSettings.Networks "custom-kind"'* ]] || return 1
    printf '10.0.0.10\n'
  }

  detect_apiserver_url || fail "API server URL detection failed on a configured network"
  [ "$API_URL" = 'https://10.0.0.10:6443' ] || fail "API server URL ignored the configured network"

  PLATFORM_IPV4_SUPPORT=false
  PLATFORM_IPV6_SUPPORT=true
  docker() {
    [[ "$3" == *GlobalIPv6Address* ]] || return 1
    printf 'fd00::10\n'
  }
  detect_apiserver_url || fail "IPv6 API server URL detection failed on a configured network"
  [ "$API_URL" = 'https://[fd00::10]:6443' ] || fail "IPv6 API server URL was not bracketed"

  PLATFORM_IPV4_SUPPORT=true
  PLATFORM_IPV6_SUPPORT=false
  docker() { printf '<no value>\n'; }
  if detect_apiserver_url >/dev/null 2>&1; then
    fail "missing API server address was accepted"
  fi
  pass "API server URL detection uses the configured network and rejects missing addresses"
}

test_podman_registry_uses_attachable_network() {
  local mock_log="${test_dir}/podman-registry.log"
  : > "$mock_log"
  OCI_BIN=podman
  KIND_LOCAL_REGISTRY_NAME=smoke-registry
  KIND_LOCAL_REGISTRY_PORT=5000
  podman() {
    printf '%s\n' "$*" >> "$mock_log"
    if [ "$1" = inspect ]; then printf 'false\n'; fi
  }

  create_local_registry || fail "Podman local registry creation failed"
  grep -Fxq 'run --network podman -d --restart=always -p 127.0.0.1:5000:5000 --name smoke-registry registry:2' "$mock_log" || fail "Podman registry was not started on its attachable bridge"
  pass "Podman local registry starts on its attachable bridge network"
}

test_podman_rejects_existing_pasta_registry() {
  local mock_log="${test_dir}/podman-existing-registry.log"
  : > "$mock_log"
  OCI_BIN=podman
  KIND_LOCAL_REGISTRY_NAME=smoke-registry
  KIND_LOCAL_REGISTRY_PORT=5000
  podman() {
    printf '%s\n' "$*" >> "$mock_log"
    case "$*" in
      'inspect -f {{.State.Running}} smoke-registry') printf 'true\n' ;;
      'inspect -f {{json .NetworkSettings.Networks}} smoke-registry') printf 'null\n' ;;
      *) return 1 ;;
    esac
  }

  if create_local_registry >/dev/null 2>&1; then
    fail "an existing Podman registry on pasta networking was accepted"
  fi
  if grep -q '^run ' "$mock_log"; then
    fail "an existing Podman registry was replaced"
  fi
  pass "an existing Podman registry without an attachable network fails before cluster creation"
}

test_podman_registry_requires_dns_alias() {
  local mock_log="${test_dir}/podman-registry-alias.log"
  : > "$mock_log"
  OCI_BIN=podman
  KIND_LOCAL_REGISTRY=true
  KIND_LOCAL_REGISTRY_NAME=smoke-registry
  KIND_LOCAL_REGISTRY_PORT=5000
  KIND_EXPERIMENTAL_DOCKER_NETWORK=kind
  podman() {
    printf '%s\n' "$*" >> "$mock_log"
    if [[ "$*" == *Aliases* ]]; then
      printf '["container-id"]\n'
    else
      printf '{"kind":{"IPAddress":"10.89.0.2"}}\n'
    fi
  }
  if connect_local_registry >/dev/null 2>&1; then
    fail "Podman accepted a connected registry without its DNS alias"
  fi
  grep -Fq 'Aliases' "$mock_log" || fail "Podman registry alias validation did not inspect the network entry"
  pass "Podman rejects an attached local registry without its DNS alias"
}

test_scale_context_requires_matching_ca() {
  KIND_CLUSTER_NAME=smoke
  OCI_BIN=docker
  kind() {
    printf 'apiVersion: v1\n'
  }
  kubectl() {
    local kubeconfig=active arg
    for arg in "$@"; do
      if [ "$arg" = --kubeconfig ]; then
        kubeconfig=target
      fi
    done
    case "$*" in
      *certificate-authority-data*)
        if [ "$kubeconfig" = target ]; then printf 'target-ca\n'; else printf 'other-ca\n'; fi
        ;;
      *cluster.server*)
        printf 'https://127.0.0.1:6443\n'
        ;;
      *) return 1 ;;
    esac
  }

  if kind_verify_active_context >/dev/null 2>&1; then
    fail "a CA mismatch with a matching server URL was accepted"
  fi
  pass "a matching API URL cannot bypass a CA mismatch"
}

test_in_container_kubeconfig_rewrite() {
  local kubeconfig="${test_dir}/container-kubeconfig"
  KUBECONFIG=$kubeconfig
  KIND_CLUSTER_NAME=smoke
  KIND_EXPERIMENTAL_DOCKER_NETWORK=custom-kind
  OCI_BIN=docker
  docker() {
    [[ "$*" == *'"custom-kind"'* ]] || return 1
    case "$*" in
      *GlobalIPv6Address*) printf 'fd00::10\n' ;;
      *IPAddress*) printf '10.0.0.10\n' ;;
      *) return 1 ;;
    esac
  }

  PLATFORM_IPV4_SUPPORT=true
  printf 'server: https://127.0.0.1:6443\n' > "$KUBECONFIG"
  chmod 600 "$KUBECONFIG"
  run_script_in_container || fail "IPv4 kubeconfig rewrite failed"
  grep -Fxq 'server: https://10.0.0.10:6443' "$KUBECONFIG" || fail "IPv4 kubeconfig endpoint was not rewritten"
  [ "$(stat -c '%a' "$KUBECONFIG")" = 600 ] || fail "kubeconfig permissions were broadened"

  PLATFORM_IPV4_SUPPORT=false
  printf 'server: https://127.0.0.1:6443\n' > "$KUBECONFIG"
  run_script_in_container || fail "IPv6 kubeconfig rewrite failed"
  grep -Fxq 'server: https://[fd00::10]:6443' "$KUBECONFIG" || fail "IPv6 kubeconfig endpoint was not rewritten"

  docker() { printf '\n'; }
  printf 'server: https://127.0.0.1:6443\n' > "$KUBECONFIG"
  if run_script_in_container >/dev/null 2>&1; then
    fail "empty control-plane address was accepted"
  fi
  grep -Fxq 'server: https://127.0.0.1:6443' "$KUBECONFIG" || fail "failed rewrite changed the kubeconfig"
  pass "in-container IPv4 and IPv6 rewrites are checked before modifying kubeconfig"
}

test_prejoin_container_cleanup() {
  local test_case=$1
  MOCK_LOG="${test_dir}/${test_case}.log"
  : > "$MOCK_LOG"
  KIND_CLUSTER_NAME=smoke
  OCI_BIN=docker
  KIND_LOCAL_REGISTRY=false
  docker() {
    printf '%s\n' "$*" >> "$MOCK_LOG"
    case "$1" in
      inspect) return 1 ;;
      run) return 0 ;;
      exec)
        if [ "$3" = crictl ]; then
          [ "$test_case" = runtime-failure ] && return 1
          return 0
        fi
        if [ "$3" = kubeadm ]; then return 1; fi
        ;;
      rm) return 0 ;;
    esac
    return 0
  }
  sleep() { :; }

  case "$test_case" in
    runtime-failure)
      if kind_scale_node smoke-worker2 worker image kubeadm join >/dev/null 2>&1; then
        fail "runtime failure unexpectedly joined a node"
      fi
      grep -Fxq 'rm -f smoke-worker2' "$MOCK_LOG" || fail "runtime failure left its new container behind"
      pass "a node whose runtime never starts is removed"
      ;;
    registry-failure)
      KIND_LOCAL_REGISTRY=true
      configure_local_registry_node() { return 1; }
      if kind_scale_node smoke-worker2 worker image kubeadm join >/dev/null 2>&1; then
        fail "registry configuration failure unexpectedly joined a node"
      fi
      grep -Fxq 'rm -f smoke-worker2' "$MOCK_LOG" || fail "registry failure left its new container behind"
      pass "a pre-join registry failure removes its new container"
      ;;
    join-failure)
      if kind_scale_node smoke-worker2 worker image kubeadm join >/dev/null 2>&1; then
        fail "join failure unexpectedly succeeded"
      fi
      if grep -Fxq 'rm -f smoke-worker2' "$MOCK_LOG"; then
        fail "a container was removed after kubeadm join began"
      fi
      pass "a failed kubeadm join preserves the container for recovery"
      ;;
  esac
}

test_registration_retries_transient_api_error() {
  local kind_list_state="${test_dir}/kind-list-count" api_list_state="${test_dir}/api-list-count"
  printf '0\n' > "$kind_list_state"
  printf '0\n' > "$api_list_state"
  KIND_CLUSTER_NAME=smoke
  OCI_BIN=docker
  KIND_SCALE_PARALLEL=false
  KIND_LOCAL_REGISTRY=false
  KIND_SCALED_NODES=()
  kind_verify_active_context() { :; }
  kind() {
    local calls
    calls=$(cat "$kind_list_state")
    calls=$((calls + 1))
    printf '%s\n' "$calls" > "$kind_list_state"
    if [ "$calls" -eq 3 ]; then return 1; fi
    if [ "$calls" -lt 3 ]; then
      printf 'smoke-control-plane\nsmoke-worker1\nsmoke-worker2\n'
    else
      printf 'smoke-control-plane\nsmoke-worker1\nsmoke-worker2\nsmoke-worker3\n'
    fi
  }
  kubectl() {
    case "$*" in
      *'get nodes'*)
        local calls
        calls=$(cat "$api_list_state")
        calls=$((calls + 1))
        printf '%s\n' "$calls" > "$api_list_state"
        if [ "$calls" -eq 2 ]; then return 1; fi
        if [ "$calls" -eq 1 ]; then
          printf 'smoke-control-plane\nsmoke-worker1\nsmoke-worker2\n'
        else
          printf 'smoke-control-plane\nsmoke-worker1\nsmoke-worker2\nsmoke-worker3\n'
        fi
        ;;
      *) return 0 ;;
    esac
  }
  docker() {
    case "$*" in
      'inspect --format {{.Config.Image}} smoke-control-plane') printf 'kindest/node:test\n' ;;
      *'kubeadm token create'*) printf 'kubeadm join smoke-control-plane:6443 --token abc.def --discovery-token-ca-cert-hash sha256:0123456789abcdef\n' ;;
      *) return 0 ;;
    esac
  }
  kind_scale_node() { :; }
  sleep() { :; }

  kind_scale_nodes worker 1 >/dev/null || fail "scaling failed after a transient Kubernetes list error"
  [ "$(cat "$api_list_state")" -ge 3 ] || fail "Kubernetes node listing was not retried"
  [ "${KIND_SCALED_NODES[*]}" = 'smoke-worker1 smoke-worker2 smoke-worker3' ] || fail "registered existing and new nodes were not returned for reconciliation"
  [ "${KIND_SCALE_NEW_NODES[*]}" = smoke-worker3 ] || fail "newly added node was not identified separately"
  pass "transient Kind and Kubernetes listing errors retry and registered nodes are reconciled"
}

test_control_plane_scaling() {
  local mock_dir="${test_dir}/control-plane"
  local cert_key=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
  mkdir -p "$mock_dir"
  printf '0\n' > "${mock_dir}/kind-count"
  printf '0\n' > "${mock_dir}/api-count"
  : > "${mock_dir}/joins"
  : > "${mock_dir}/deleted-tokens"
  KIND_CLUSTER_NAME=smoke
  OCI_BIN=docker
  KIND_LOCAL_REGISTRY=false
  KIND_SCALE_PARALLEL=false
  KIND_ADD_CONTROL_PLANES=true
  MOCK_CP_DIR=$mock_dir
  MOCK_CP_MODE=valid
  MOCK_CP_CERT_KEY=$cert_key
  local active=0 maximum=0
  kind_verify_active_context() { :; }
  kind() {
    local calls
    calls=$(cat "${MOCK_CP_DIR}/kind-count")
    calls=$((calls + 1))
    printf '%s\n' "$calls" > "${MOCK_CP_DIR}/kind-count"
    if [ "$calls" -lt 3 ]; then
      printf 'smoke-control-plane\n'
    else
      printf 'smoke-control-plane\nsmoke-control-plane2\nsmoke-control-plane3\n'
    fi
  }
  kubectl() {
    local calls
    calls=$(cat "${MOCK_CP_DIR}/api-count")
    calls=$((calls + 1))
    printf '%s\n' "$calls" > "${MOCK_CP_DIR}/api-count"
    if [ "$calls" -eq 1 ]; then
      printf 'smoke-control-plane\n'
    else
      printf 'smoke-control-plane\nsmoke-control-plane2\nsmoke-control-plane3\n'
    fi
  }
  docker() {
    case "$*" in
      'inspect --format {{.Config.Image}} smoke-control-plane') printf 'kindest/node:test\n' ;;
      *'kubeadm token create'*) printf 'kubeadm join smoke-control-plane:6443 --token abc.def --discovery-token-ca-cert-hash sha256:0123456789abcdef\n' ;;
      *'kubeadm init phase upload-certs --upload-certs'*)
        if [ "$MOCK_CP_MODE" = valid ]; then
          printf 'certificate key:\n%s\n' "$MOCK_CP_CERT_KEY"
        else
          printf 'not-a-certificate-key\n'
        fi
        ;;
      *'kubeadm token delete'*) printf '%s\n' "${*: -1}" >> "${MOCK_CP_DIR}/deleted-tokens" ;;
      *) return 0 ;;
    esac
  }
  kind_scale_node() {
    active=$((active + 1))
    [ "$active" -gt "$maximum" ] && maximum=$active
    [[ " $* " == *" --control-plane --certificate-key ${MOCK_CP_CERT_KEY} "* ]] || return 1
    printf '%s\n' "$1 $*" >> "${MOCK_CP_DIR}/joins"
    active=$((active - 1))
    return 0
  }
  sleep() { :; }

  kind_scale_nodes control-plane 2 >/dev/null || fail "control-plane scaling failed with a valid certificate key"
  [ "$(wc -l < "${mock_dir}/joins")" -eq 2 ] || fail "two sequential control-plane joins did not run"
  [ "$maximum" -eq 1 ] || fail "control-plane joins were not sequential"
  grep -Fq 'smoke-control-plane2 ' "${mock_dir}/joins" || fail "first control-plane join was missing"
  grep -Fq 'smoke-control-plane3 ' "${mock_dir}/joins" || fail "second control-plane join was missing"
  [ "$(cat "${mock_dir}/deleted-tokens")" = abc.def ] || fail "bootstrap token was not deleted"
  [ "${KIND_SCALED_NODES[*]}" = 'smoke-control-plane2 smoke-control-plane3' ] || fail "new control-plane nodes were not confirmed"
  [ "${KIND_SCALE_NEW_NODES[*]}" = 'smoke-control-plane2 smoke-control-plane3' ] || fail "new control-plane nodes were not tracked"

  printf '0\n' > "${mock_dir}/kind-count"
  printf '0\n' > "${mock_dir}/api-count"
  : > "${mock_dir}/joins"
  : > "${mock_dir}/deleted-tokens"
  MOCK_CP_MODE=malformed
  if kind_scale_nodes control-plane 1 >/dev/null 2>&1; then
    fail "malformed certificate key was accepted"
  fi
  [ ! -s "${mock_dir}/joins" ] || fail "node join started with a malformed certificate key"
  [ "$(cat "${mock_dir}/deleted-tokens")" = abc.def ] || fail "token was not cleaned up after certificate validation failed"
  pass "control-plane joins validate certificate keys, stay sequential, and clean up tokens"
}

test_parallel_worker_batches() {
  local mock_dir="${test_dir}/parallel"
  local worker2_end worker3_end worker4_start
  mkdir -p "$mock_dir"
  printf '0\n' > "${mock_dir}/kind-count"
  printf '0\n' > "${mock_dir}/api-count"
  printf '0\n' > "${mock_dir}/active"
  printf '0\n' > "${mock_dir}/max-active"
  : > "${mock_dir}/events"
  KIND_CLUSTER_NAME=smoke
  OCI_BIN=docker
  KIND_LOCAL_REGISTRY=false
  KIND_SCALE_PARALLEL=true
  KIND_ADD_CONTROL_PLANES=false
  MOCK_PARALLEL_DIR=$mock_dir
  kind_verify_active_context() { :; }
  kind() {
    local calls
    calls=$(cat "${MOCK_PARALLEL_DIR}/kind-count")
    calls=$((calls + 1))
    printf '%s\n' "$calls" > "${MOCK_PARALLEL_DIR}/kind-count"
    if [ "$calls" -lt 3 ]; then
      printf 'smoke-control-plane\nsmoke-worker1\n'
    else
      printf 'smoke-control-plane\nsmoke-worker1\nsmoke-worker3\nsmoke-worker4\n'
    fi
  }
  kubectl() {
    local calls
    calls=$(cat "${MOCK_PARALLEL_DIR}/api-count")
    calls=$((calls + 1))
    printf '%s\n' "$calls" > "${MOCK_PARALLEL_DIR}/api-count"
    if [ "$calls" -eq 1 ]; then
      printf 'smoke-control-plane\nsmoke-worker1\n'
    else
      printf 'smoke-control-plane\nsmoke-worker1\nsmoke-worker3\nsmoke-worker4\n'
    fi
  }
  docker() {
    case "$*" in
      'inspect --format {{.Config.Image}} smoke-control-plane') printf 'kindest/node:test\n' ;;
      *'kubeadm token create'*) printf 'kubeadm join smoke-control-plane:6443 --token abc.def --discovery-token-ca-cert-hash sha256:0123456789abcdef\n' ;;
      *) return 0 ;;
    esac
  }
  parallel_lock() {
    until mkdir "${MOCK_PARALLEL_DIR}/lock" 2>/dev/null; do command sleep 0.005; done
  }
  parallel_unlock() { rmdir "${MOCK_PARALLEL_DIR}/lock"; }
  kind_scale_node() {
    local node=$1 active maximum attempts=0 batch_started=true
    parallel_lock
    active=$(cat "${MOCK_PARALLEL_DIR}/active")
    active=$((active + 1))
    printf '%s\n' "$active" > "${MOCK_PARALLEL_DIR}/active"
    maximum=$(cat "${MOCK_PARALLEL_DIR}/max-active")
    [ "$active" -gt "$maximum" ] && printf '%s\n' "$active" > "${MOCK_PARALLEL_DIR}/max-active"
    printf 'start %s\n' "$node" >> "${MOCK_PARALLEL_DIR}/events"
    parallel_unlock

    if [ "$node" = smoke-worker2 ] || [ "$node" = smoke-worker3 ]; then
      while [ "$(grep -c '^start ' "${MOCK_PARALLEL_DIR}/events")" -lt 2 ]; do
        if [ "$attempts" -ge 200 ]; then
          batch_started=false
          break
        fi
        command sleep 0.01
        attempts=$((attempts + 1))
      done
    fi
    command sleep 0.02

    parallel_lock
    active=$(cat "${MOCK_PARALLEL_DIR}/active")
    active=$((active - 1))
    printf '%s\n' "$active" > "${MOCK_PARALLEL_DIR}/active"
    printf 'end %s\n' "$node" >> "${MOCK_PARALLEL_DIR}/events"
    parallel_unlock
    [ "$batch_started" = true ] && [ "$node" != smoke-worker2 ]
  }
  sleep() { command sleep "$@"; }

  if kind_scale_nodes worker 3 >/dev/null 2>&1; then
    fail "partial parallel worker failure was reported as success"
  fi
  [ "$(cat "${mock_dir}/max-active")" -eq 2 ] || fail "parallel worker batch exceeded two active joins"
  worker2_end=$(grep -n '^end smoke-worker2$' "${mock_dir}/events" | cut -d: -f1)
  worker3_end=$(grep -n '^end smoke-worker3$' "${mock_dir}/events" | cut -d: -f1)
  worker4_start=$(grep -n '^start smoke-worker4$' "${mock_dir}/events" | cut -d: -f1)
  [ "$worker2_end" -lt "$worker4_start" ] && [ "$worker3_end" -lt "$worker4_start" ] || fail "next batch started before the first batch finished"
  [ "${KIND_SCALED_NODES[*]}" = 'smoke-worker1 smoke-worker3 smoke-worker4' ] || fail "successful workers were not retained for setup"
  [ "${KIND_SCALE_NEW_NODES[*]}" = 'smoke-worker3 smoke-worker4' ] || fail "failed parallel worker was marked as added"
  pass "parallel workers run in batches of two and retain successful nodes after a peer fails"
}

test_partial_scale_runs_setup_then_returns_failure() {
  local setup_log="${test_dir}/partial-scale.log"
  : > "$setup_log"
  KIND_SCALE_PARALLEL=false
  KIND_ADD_CONTROL_PLANES=false
  KIND_NUM_WORKER=1
  KIND_LOCAL_REGISTRY=false
  KIND_SCALE_SETUP_REQUIRED=false
  KIND_SCALED_NODES=()
  KIND_SCALE_NEW_NODES=()
  KIND_IMAGE=kindest/node
  OVN_IMAGE=existing
  OVN_ISOLATED=false
  OVN_ENABLE_DNSNAMERESOLVER=false
  OVN_SECOND_BRIDGE=false
  ENABLE_MULTI_NET=false
  kind_scale_nodes() {
    KIND_SCALED_NODES=(smoke-worker1 smoke-worker2)
    KIND_SCALE_NEW_NODES=(smoke-worker2)
    return 1
  }
  install_ovn_image() { printf 'image\n' >> "$setup_log"; }
  kind_configure_scaled_nodes() { printf 'nodes\n' >> "$setup_log"; }

  if kind_scale_cluster_locked; then
    fail "partial scale did not return failure"
  fi
  [ "$KIND_SCALE_SETUP_REQUIRED" = true ] || fail "partial scale setup was not marked for follow-up"
  [ "$(cat "$setup_log")" = $'image\nnodes' ] || fail "partial scale skipped image or node setup"

  : > "$setup_log"
  KIND_SCALE_SETUP_REQUIRED=false
  kind_scale_nodes() {
    KIND_SCALED_NODES=(smoke-worker1)
    KIND_SCALE_NEW_NODES=()
    return 1
  }
  if kind_scale_cluster_locked >/dev/null 2>&1; then
    fail "scale failure with no confirmed new node was reported as success"
  fi
  [ "$KIND_SCALE_SETUP_REQUIRED" = false ] || fail "setup ran without a confirmed new node"
  [ ! -s "$setup_log" ] || fail "post-scaling setup ran when no new node was confirmed"
  pass "partial scaling finishes confirmed-node setup and still reports failure"
}

test_isolated_scaled_node_host_entries() {
  local node
  local host_dir="${test_dir}/hosts"
  local route_log="${test_dir}/route-deletes"
  mkdir -p "$host_dir"
  printf '127.0.0.1 localhost\n' > "${host_dir}/smoke-worker1"
  printf '127.0.0.1 localhost\n' > "${host_dir}/smoke-worker2"
  KIND_CLUSTER_NAME=smoke
  OCI_BIN=docker
  KIND_EXPERIMENTAL_DOCKER_NETWORK=custom-kind
  KIND_SCALED_NODES=(smoke-worker2)
  kind_get_nodes() { printf 'smoke-worker1\nsmoke-worker2\n'; }
  docker() {
    if [ "$1" = inspect ]; then
      [[ "$3" == *"\"${KIND_EXPERIMENTAL_DOCKER_NETWORK}\""* ]] || return 1
      case "$4" in
        smoke-worker1)
          if [[ "$3" == *GlobalIPv6Address* ]]; then printf '\n'; else printf '10.0.0.1\n'; fi
          ;;
        smoke-worker2)
          if [[ "$3" == *GlobalIPv6Address* ]]; then printf 'fd00::2\n'; else printf '10.0.0.2\n'; fi
          ;;
      esac
      return 0
    fi
    if [ "$1" = exec ] && [ "$3" = ip ] && [ "$4" = route ]; then
      if [ "$5" = show ] && [ ! -f "${host_dir}/${2}.route-deleted" ]; then
        printf 'default via 10.0.0.1\n'
      elif [ "$5" = delete ]; then
        touch "${host_dir}/${2}.route-deleted"
        printf '%s\n' "$2" >> "$route_log"
      fi
      return 0
    fi
    if [ "$1" = exec ] && [ "$2" = -i ]; then
      node=$3
      while IFS= read -r entry; do
        [ -z "$entry" ] && continue
        grep -Fqx "$entry" "${host_dir}/${node}" || printf '%s\n' "$entry" >> "${host_dir}/${node}"
      done
      return 0
    fi
    return 0
  }

  kind_apply_isolation_to_scaled_nodes || fail "isolation updates failed"
  kind_apply_isolation_to_scaled_nodes || fail "repeated isolation updates failed"
  grep -Fxq '10.0.0.2 smoke-worker2' "${host_dir}/smoke-worker1" || fail "existing node lacks the new worker address"
  ! grep -Fxq '10.0.0.1 smoke-worker1' "${host_dir}/smoke-worker1" || fail "existing node received an unnecessary host entry"
  grep -Fxq '10.0.0.1 smoke-worker1' "${host_dir}/smoke-worker2" || fail "new node lacks the existing worker address"
  grep -Fxq 'fd00::2 smoke-worker2' "${host_dir}/smoke-worker2" || fail "new node lacks its IPv6 host entry"
  [ "$(grep -Fc '10.0.0.2 smoke-worker2' "${host_dir}/smoke-worker2")" -eq 1 ] || fail "repeated updates duplicated the new node entry"
  [ "$(cat "$route_log")" = smoke-worker2 ] || fail "default route removal was not limited to the new node"
  pass "isolated scaled nodes use the configured network and get idempotent routes and host entries"
}

test_local_registry_validation_precedes_kubeconfig_removal
test_podman_rejects_unsupported_custom_network
test_scale_only_option_validation
test_node_count_bounds
test_registry_uses_configured_network
test_apiserver_url_uses_configured_network
test_podman_registry_uses_attachable_network
test_podman_rejects_existing_pasta_registry
test_podman_registry_requires_dns_alias
test_scale_context_requires_matching_ca
test_in_container_kubeconfig_rewrite
test_prejoin_container_cleanup runtime-failure
test_prejoin_container_cleanup registry-failure
test_prejoin_container_cleanup join-failure
test_registration_retries_transient_api_error
test_control_plane_scaling
test_parallel_worker_batches
test_partial_scale_runs_setup_then_returns_failure
test_isolated_scaled_node_host_entries

echo "All kind scaler smoke tests passed."
