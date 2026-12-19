#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

# Run from any directory. The cluster, image tag and kubeconfig are private to this demo.
set -euo pipefail
cd "$(dirname "$0")/../.."
D=$(mktemp -d)
export KUBECONFIG="$D/config" KIND_EXPERIMENTAL_PROVIDER=docker
cluster="ovn-relay-$(basename "$D" | tr -cd "[:alnum:]" | tr "[:upper:]" "[:lower:]")"
image="ovn-local/pod-relay:$cluster"
agnhost=registry.k8s.io/e2e-test-images/agnhost:2.45
created=false

cleanup() {
  if [[ "$created" == true && "${KEEP_CLUSTER:-false}" == true ]]; then
    echo "export KUBECONFIG=$KUBECONFIG"
    echo "kind delete cluster --name $cluster --kubeconfig $KUBECONFIG"
    echo "docker image rm $image"
    echo "Temporary files are in $D"
    return
  fi
  if [[ "$created" == true ]]; then
    kind delete cluster --name "$cluster" --kubeconfig "$KUBECONFIG"
  fi
  docker image rm "$image" >/dev/null 2>&1 || true
  rm -rf "$D"
}
trap cleanup EXIT

mkdir "$D/image"
(cd go-controller && CGO_ENABLED=0 go build -mod=vendor -o "$D/image/ovnkube" ./cmd/ovnkube)
docker build --quiet -t "$image" -f - "$D/image" <<'EOF'
FROM ghcr.io/ovn-kubernetes/ovn-kubernetes/ovn-kube-ubuntu:master
COPY ovnkube /usr/bin/ovnkube
EOF
docker image inspect "$agnhost" >/dev/null 2>&1 || docker pull "$agnhost"
docker save --platform linux/amd64 -o "$D/ovn.tar" "$image" "$agnhost"
kind create cluster --name "$cluster" --kubeconfig "$KUBECONFIG" --image kindest/node:v1.37.0 --config - <<'EOF'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  kubeProxyMode: "none"
  disableDefaultCNI: true
  podSubnet: "10.244.0.0/16"
  serviceSubnet: "10.96.0.0/16"
nodes:
- role: control-plane
- role: worker
- role: worker
EOF
created=true
kind load image-archive --name "$cluster" "$D/ovn.tar"
rm -f "$D/ovn.tar"

ip=$(kubectl get node "$cluster-control-plane" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}')
chart=helm/ovn-kubernetes
helm install ovn-kubernetes "$chart" -f "$chart/values-single-node-zone.yaml" \
  --set k8sAPIServer="https://$ip:6443" \
  --set global.image.repository=ovn-local/pod-relay --set global.image.tag="$cluster" \
  --set global.image.pullPolicy=Never --set ovnkube-single-node-zone.ovnkubeNodeLogLevel=5
kubectl -n ovn-kubernetes rollout status ds/ovnkube-node --timeout=240s
kubectl -n ovn-kubernetes wait --for=condition=Ready pod --all --timeout=180s
kubectl create namespace relay-demo
kubectl -n relay-demo apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: server
  labels:
    app: backend
spec:
  nodeName: $cluster-worker2
  containers:
  - name: server
    image: registry.k8s.io/e2e-test-images/agnhost:2.45
    imagePullPolicy: Never
    args: ["netexec", "--http-port=8080"]
    ports:
    - name: http
      containerPort: 8080
---
apiVersion: v1
kind: Pod
metadata:
  name: client
  labels:
    role: blocked
spec:
  nodeSelector:
    kubernetes.io/hostname: $cluster-worker
  containers:
  - name: client
    image: registry.k8s.io/e2e-test-images/agnhost:2.45
    imagePullPolicy: Never
    args: ["pause"]
EOF
kubectl -n relay-demo wait --for=condition=Ready pods --all --timeout=120s
kubectl -n relay-demo get pod -o wide

server=$(kubectl -n relay-demo get pod server -o jsonpath='{.status.podIP}')
probe() {
  local expected=$1 response status
  for attempt in {1..15}; do
    if response=$(kubectl -n relay-demo exec client -- /agnhost connect "$server:8080" --timeout=2s --protocol=tcp 2>&1); then
      status=allow
    elif grep -qx 'TIMEOUT' <<<"$response"; then
      status=deny
    else
      echo "unexpected probe failure: $response" >&2
      return 1
    fi
    echo "$(date -u +%T) TCP/8080 expected=$expected actual=$status"
    if [[ "$status" == "$expected" ]]; then return 0; fi
    sleep 0.5
  done
  return 1
}
probe allow
kubectl -n relay-demo apply -f - <<'EOF'
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: frontend
spec:
  podSelector:
    matchLabels:
      app: backend
  ingress:
  - from:
    - podSelector:
        matchLabels:
          role: frontend
    ports:
    - port: http
      protocol: TCP
EOF
probe deny
kubectl -n relay-demo label pod client role=frontend --overwrite
probe allow
kubectl -n relay-demo label pod client role=blocked --overwrite
probe deny

# Each worker must see both label transitions twice. Only the owner
# should also receive the unrelated annotation changes.
start=$(date -u +%FT%TZ)
for val in {1..16}; do
  kubectl -n relay-demo annotate pod client "example.net/noise=$val" --overwrite >/dev/null
done
for role in frontend blocked frontend blocked; do
  kubectl -n relay-demo label pod client role="$role" --overwrite >/dev/null
done
for attempt in {1..30}; do
  counts=$(kubectl -n ovn-kubernetes logs -l app=ovnkube-node -c ovnkube-controller \
    --tail=-1 --prefix --since-time="$start" |
    awk '/Pod watch MODIFIED relay-demo\/client local=/ { n[$1" "$NF]++ } END { for (k in n) print k,n[k] }')
  if [[ $(grep -c 'local=true 20$' <<<"$counts") == 1 && $(grep -c 'local=false 4$' <<<"$counts") == 2 ]]; then
    echo "$counts"
    echo "Pod relay and cross-node policy checks passed"
    exit 0
  fi
  sleep 0.5
done
echo "Unexpected Pod event counts" >&2
echo "$counts" >&2
exit 1
