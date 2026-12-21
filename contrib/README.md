# OVN-Kubernetes KinD Setup

See [launching-ovn-kubernetes-on-kind.md](/docs/installation/launching-ovn-kubernetes-on-kind.md).

## Scaling KIND Clusters

Add workers to an existing KIND cluster with the same command used by both setup scripts:

Each scaling request can add at most 100 nodes.

```bash
./contrib/kind.sh --add-nodes --num-workers 3
```

Use the cluster name and provider used when creating the cluster. For a cluster named `dev` running with Podman, add `--cluster-name dev --experimental-provider podman` to the scaling command.
For Docker clusters created on a custom OCI network, also set `KIND_EXPERIMENTAL_DOCKER_NETWORK` to that network name when scaling. Kind's Podman provider uses its default `kind` network and ignores this Docker-specific override, so the script rejects a custom value with Podman. A registry container left over from an older Podman setup may use pasta networking; recreate it on Podman's `podman` bridge before creating a cluster.

Repeat any creation options that set up node networking, so new nodes receive the same configuration. This includes `--isolated`, `-eb`, `-mne`, and `-ub` when the cluster uses those features. The script does not save these settings in the cluster.

When `KUBECONFIG` is not set, the default cluster uses `$HOME/ovn.conf`; a cluster named `dev` uses `$HOME/dev.conf`.

If the cluster uses the local registry, pass `--local-kind-registry` on every scaling command. This lets the script configure new nodes to pull images from that registry.

```bash
./contrib/kind.sh --add-nodes --num-workers 3 --local-kind-registry
```

If you used a custom registry name or port when creating the cluster, pass the same values when scaling:

```bash
KIND_LOCAL_REGISTRY_NAME=dev-registry KIND_LOCAL_REGISTRY_PORT=5001 \
  ./contrib/kind.sh --cluster-name dev --add-nodes --num-workers 1 --local-kind-registry
```

Worker additions run sequentially by default. Add `-p` to the same `--add-nodes` command to run workers in parallel batches of two:

```bash
./contrib/kind.sh --add-nodes --num-workers 3 -p
```

`-p` only applies to `--add-nodes`; control-plane nodes are always added sequentially.
Set `KIND_SCALE_PARALLEL=true` to enable parallel worker additions without `-p`. Do not set it when adding control-plane nodes.

Add a control-plane node sequentially:

```bash
./contrib/kind.sh --add-control-planes --num-control-planes 1
```

This joins another control-plane node to the existing cluster. It does not create an API load balancer or change the cluster API endpoint.

For a local-registry cluster, add `--local-kind-registry` to that command too.

After scaling, check that each new node registers and becomes Ready. Replace the node names with those printed by `kubectl get nodes`, and run the matching wait command for each node you added:

```bash
KUBECONFIG="$HOME/ovn.conf" kubectl get nodes -o wide
KUBECONFIG="$HOME/ovn.conf" kubectl wait --for=condition=Ready node/ovn-worker3 --timeout=5m
KUBECONFIG="$HOME/ovn.conf" kubectl wait --for=condition=Ready node/ovn-control-plane2 --timeout=5m
```

For a cluster named `dev`, use `KUBECONFIG="$HOME/dev.conf"` and the corresponding `dev-*` node names.
