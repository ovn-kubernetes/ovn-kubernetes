#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

# A live publisher Lease only means a worker may switch. Check the most recent
# watch opened by each worker so the following workload exercises the requested mode.
mode=${1:?expected true or false}
[[ "$mode" == true || "$mode" == false ]]
export KUBECONFIG="${KUBECONFIG:-${HOME}/${KIND_CLUSTER_NAME:-ovn}.conf}"
kubectl_cmd=(kubectl -n ovn-kubernetes)
deadline=$((SECONDS + 600))
while (( SECONDS < deadline )); do
    pods=$("${kubectl_cmd[@]}" get pods -l app=ovnkube-node -o name)
    waiting=()
    for pod in $pods; do
        if ! "${kubectl_cmd[@]}" logs "$pod" -c ovnkube-controller | awk -v want="$mode" '
            /Watching \*v1\.NodeList on .* with remote peers enabled=/ { node=$NF }
            /Watching \*v1\.PodList on .* with remote peers enabled=/  { pod=$NF }
            END { exit !(node == "enabled=" want && pod == "enabled=" want) }
        '; then
            waiting+=("$pod")
        fi
    done
    if [[ -n "$pods" && ${#waiting[@]} == 0 ]]; then
        echo "All workers opened both remote watches with peers enabled=$mode"
        exit 0
    fi
    echo "Waiting for peer mode $mode on ${waiting[*]:-ovnkube-node pods}"
    sleep 5
done
exit 1
