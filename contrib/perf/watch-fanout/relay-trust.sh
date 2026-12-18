#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail
umask 077
mkdir -m 700 /tmp/fanout-relay
cd /tmp/fanout-relay

case "$1" in
  aggregate)
    # Only the public trust bundle and client names are needed from kubeadm.
    kubectl -n kube-system get configmap extension-apiserver-authentication -o json |
      jq -e '{global: {podRelayMode: "aggregate", relayFrontCA: .data["requestheader-client-ca-file"],
                       relayFrontNames: .data["requestheader-allowed-names"]}}' > values.json
    ;;
  direct|control)
    # CI-only credentials accepted by the relay. They grant no Kubernetes access.
    openssl req -new -newkey rsa:2048 -nodes -x509 -days 1 -subj /CN=benchmark-relay \
      -keyout ca.key -out ca.crt
    openssl req -new -newkey rsa:2048 -nodes -subj /CN=system:ovn-node:benchmark/O=system:ovn-nodes \
      -keyout client.key -out client.csr
    openssl x509 -req -in client.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 1 \
      -out client.crt -extfile <(printf 'extendedKeyUsage=clientAuth\n')
    # Keep one kube-apiserver and place two more managers on existing workers.
    # The chart's required Pod anti-affinity keeps the replicas on distinct hosts.
    jq -n --rawfile ca ca.crt --arg mode "$1" --arg cluster "${KIND_CLUSTER_NAME:-ovn}" '{
      global: {enableOptimizedWatches: ($mode == "direct"), enablePodWatchRelay: ($mode == "direct"),
               podRelayMode: "direct", podWatchRelayAddress: "discover", relayBenchmarkCA: $ca},
      "ovnkube-control-plane": {replicas: 3, affinity: {
        nodeAffinity: {requiredDuringSchedulingIgnoredDuringExecution: {
          nodeSelectorTerms: [{matchExpressions: [{key: "kubernetes.io/hostname", operator: "In",
            values: [($cluster+"-control-plane"), ($cluster+"-worker"), ($cluster+"-worker2")]}]}]
        }}
      }}
    }' > values.json
    ;;
  *) exit 2 ;;
esac
