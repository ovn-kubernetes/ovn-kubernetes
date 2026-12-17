#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail
cd /tmp/fanout-relay
case "$RELAY_MODE" in
  direct)
    kubectl -n ovn-kubernetes get configmap ovn-pod-relay-trust -o jsonpath='{.data.tls\.crt}' >tls.crt
    host=$(kubectl -n ovn-kubernetes get pods -l name=ovnkube-control-plane -o jsonpath='{.items[0].status.hostIP}')
    test -n "$host"
    printf '%s:10443' "$host" >address
    openssl verify -CAfile ca.crt client.crt
    ;;
  aggregate)
    kubectl wait --for=condition=Available --timeout=90s apiservice/v1alpha1.relay.k8s.ovn.org
    kubectl get --raw /apis/relay.k8s.ovn.org/v1alpha1 | jq -e '.resources[] | select(.name == "projectedpods")'
    ;;
  *) exit 2 ;;
esac
