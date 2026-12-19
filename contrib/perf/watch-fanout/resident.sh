#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

controllers() {
  kubectl -n ovn-kubernetes get pods -l app=ovnkube-node -o json |
    jq -ceS '[.items[] | [.metadata.name, .metadata.uid, (.status.containerStatuses[] |
      select(.name=="ovnkube-controller" and .ready).restartCount), .spec.nodeName] | select(length==4)] |
      select(length==23) | sort'
}
managers() {
  local lease
  lease=$(kubectl -n ovn-kubernetes get lease ovn-kubernetes-master -o json |
    jq -ce '{leader:.spec.holderIdentity, transitions:.spec.leaseTransitions, leaseUID:.metadata.uid}')
  kubectl -n ovn-kubernetes get pods -l name=ovnkube-control-plane -o json |
    jq -ceS --argjson lease "$lease" '[.items[] | {
      pod:.metadata.name, uid:.metadata.uid, node:.spec.nodeName, ip:.status.hostIP,
      restarts:(.status.containerStatuses[] | select(.name=="ovnkube-cluster-manager" and .ready).restartCount)
    }] | sort_by(.node) | select(length == 3 and (unique_by(.node) | length) == 3 and
        (unique_by(.ip) | length) == 3 and any(.node == $lease.leader)) | $lease + {managers:.}'
}

# Measure the same intervals on the unmodified three-manager topology.
window() {
  local begin
  begin=$(date +%s.%N)
  sleep 60
  jq --arg key "$1" --argjson start "$begin" --argjson end "$(date +%s.%N)" \
    '.[$key] = [$start, $end]' fanout-windows.json > /tmp/relay-windows
  mv /tmp/relay-windows fanout-windows.json
}

[[ "$GITHUB_ACTIONS" == true && "$(kubectl config current-context)" == "kind-ovn" ]]
controllers > fanout-workers.json
managers | tee fanout-managers.json
# A chart default can turn the feature on even in the control job.
kubectl -n ovn-kubernetes get deploy/ovnkube-control-plane ds/ovnkube-node -o json |
  jq -e --arg mode "$RELAY_MODE" 'all(.items[]; [.spec.template.spec.containers[].env[]?] |
      ([.[] | select(.name=="OVN_ENABLE_OPTIMIZED_WATCHES").value] == [($mode=="direct" | tostring)]) and
      (any(.name=="OVN_POD_WATCH_RELAY") == ($mode=="direct")))'
echo '{}' > fanout-windows.json
python3 watch-fanout/sample_cpu.py "$KIND_CLUSTER_NAME-control-plane" fanout-managers.json fanout-workers.json > fanout-cpu.jsonl &
sampler=$!
token=$(mktemp)
trap 'kill "$sampler" 2>/dev/null || true; rm -f "$token"' EXIT
until [[ -s fanout-cpu.jsonl ]]; do
  kill -0 "$sampler"
  sleep 1
done
window empty
/tmp/resident | tee fanout-resident.json
sleep 90
window steady
sleep 3
controllers | diff fanout-workers.json -
managers | diff fanout-managers.json -
kill -0 "$sampler"

kubectl -n ovn-kubernetes create serviceaccount fanout-reader
resources=pods,nodes
if [[ "$RELAY_MODE" == direct ]]; then
  resources+=,icnodepeers.k8s.ovn.org
  kubectl -n ovn-kubernetes create role fanout-discovery --verb=list --resource=endpointslices.discovery.k8s.io
  kubectl -n ovn-kubernetes create rolebinding fanout-discovery --role=fanout-discovery --serviceaccount=ovn-kubernetes:fanout-reader
  bash watch-fanout/prepare.sh
fi
kubectl create clusterrole fanout-reader --verb=watch --resource="$resources"
kubectl create clusterrolebinding fanout-reader --clusterrole=fanout-reader --serviceaccount=ovn-kubernetes:fanout-reader
kubectl -n ovn-kubernetes create token fanout-reader --duration=2h > "$token"
/tmp/watch-fanout -real 23 -target "$WATCH_TARGET" -relay-mode "$RELAY_MODE" -background-pods 20000 \
  -worker-token-file "$token" -out fanout.jsonl -- python3 watch-fanout/interrupt_relay.py --no-disruption

kill -0 "$sampler"
sleep 3
managers | tee fanout-managers-end.json | diff fanout-managers.json -
controllers | diff fanout-workers.json -
/tmp/resident -verify | tee fanout-resident-end.json
jq -se '.[0].uid_sha256 == .[1].uid_sha256' fanout-resident.json fanout-resident-end.json
