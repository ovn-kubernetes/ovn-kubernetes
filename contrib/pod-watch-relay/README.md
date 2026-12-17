# Pod watch relay experiment

This branch tests a way to reduce API server traffic in single-node zones
without storing a second copy of every Pod in etcd. Direct mode adds no CRD, APIService
or per-Pod write. The existing OVN annotation writes and Node watches continue
as before.

## Run it

On Linux/amd64 with Go, Docker (with `docker save --platform`), KinD, Helm and
kubectl, run the following command from the repository root.

```sh
./contrib/pod-watch-relay/kind.sh
```

The script builds the checkout's `ovnkube`, installs it on a temporary
three-node KinD cluster, and checks a named-port ingress policy between two
workers. Changing the client label should block, allow, then block TCP/8080.
A further 16 unrelated annotations and four label changes should produce
20 updates on the owner and four on each other controller.

The script uses a private kubeconfig and removes its cluster on exit.
Set `KEEP_CLUSTER=true` to retain the cluster and print the cleanup commands.
For a recovery check on that disposable cluster, scale
`deployment/ovnkube-control-plane` in `ovn-kubernetes` to zero, change the
client label again and restore the deployment to one replica. The node logs
show each switch between the relay and the full Kubernetes watch.

## What runs in CI

The standard single-node-zone Helm values enable the relay by default on
this branch. It requires `ovnkube-identity`. Set
`--set global.enablePodWatchRelay=false` to compare against the usual Pod
informer. The GitHub Actions KinD setup checks that each controller reached
the relay before starting the suites.

The default `global.podWatchRelayAddress=auto` assumes KinD's single control
plane. The manager listens on the API server host IP at TCP port 10443, so
the path works before cluster DNS and Services. To set an explicit address,
supply an IP and port on the manager host, using brackets for IPv6.

Helm creates one serving Secret and reuses it on upgrades. The manager mounts
its key. Workers pin the public certificate and use their existing rotating
OVN node credentials. The manager checks the client chain against the KinD
cluster CA and verifies the OVN node identity. No manual certificate setup is
required.

## Three active direct relays

Use `global.podWatchRelayAddress=discover` with
`ovnkube-control-plane.replicas=3` on three eligible hosts. Each manager
starts a Pod informer before leader election and listens on its host IP
at TCP port 10443 after the projection syncs. The elected manager shares
that informer with its normal controllers. All three mount the same serving
Secret. Only the elected manager runs the other controllers.

The headless Service publishes ready endpoints. Workers list its EndpointSlices
using existing Kubernetes permissions at snapshot time and watch renewal.
They connect directly to the host addresses, so startup does not depend on
cluster DNS, a Service VIP, or an external load balancer. Rendezvous hashing
ranks endpoints for each node. A failed connection can use the next endpoint
after a fresh LIST. A recovered endpoint can regain its previous workers at
their next watch renewal. Each replica has its own revision history. Initial
sync does not guarantee that one replica has caught up to another.

The burst job places two extra managers on KinD workers to keep the same
single kube-apiserver and 23 nodes. It checks the leader lease and each
manager's CPU while 23 real and 577 simulated clients watch the launch of
3,000 Pods. Simulated clients use a test-only signer and stay pinned to their
chosen endpoint for the measurement. This job measures load distribution
without injecting replica failures.

## Data path and limits

* The cluster manager projects its shared Pod informer into memory. Labels,
  network annotations, node binding, addresses, named ports and selected
  status fields survive. An unchanged projection produces no event.
* Each combined controller watches full local Pods with a `spec.nodeName`
  field selector. A typed client-go Pod client also lists and watches the
  relay over Kubernetes protobuf. The existing informer merges the two
  sources and ignores projected copies of locally bound Pods.
* The manager encodes each change once. It retains 1,024 changes for replay.
  A slow reader reconnects. An expired cursor or a new manager process
  requires a fresh snapshot. When the relay is unreachable, controllers
  fall back to a full Kubernetes watch and retry after 20–30 seconds.
* The manager still sends a projected stream to every controller, including
  the owner. Both lists have independent revisions. The merged cache is
  eventually consistent, with no global order across the two streams.
* This is a CI experiment. Snapshot freshness on failover, serving certificate rotation,
  compatibility with a different client CA, and complete field coverage
  for every optional controller remain open.
