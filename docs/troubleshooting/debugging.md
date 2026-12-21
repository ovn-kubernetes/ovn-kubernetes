---
description: General debugging strategies and common issues in OVN-Kubernetes clusters.
---

## Initial setup issues.

### Each host should have unique system-ids.

In a OVN cluster, each host should have a unique system-id.  This value
is set in external-ids:system-id of the Open_vSwitch table of each host's
Open_vSwitch database.  You can fetch its value with:

```
ovs-vsctl get Open_vSwitch . external-ids:system-id
```

This is automatically set by OVS startup scripts (that come with packages).
But if you installed OVS from source, and don't use a startup script,
this will be empty.  If you clone your VM, then you may endup with
same system-id for all your VMs - which is a problem.

### Check chassis registration in the local OVN SB database.

Against the SBDB for the zone being diagnosed, run:

```
ovn-sbctl list chassis
```

The SBDB runs in the `sb-ovsdb` container of the node's `ovnkube-node` pod, for
example
`kubectl -n ovn-kubernetes exec <ovnkube-node-pod> -c sb-ovsdb -- ovn-sbctl list chassis`.
In DPU-host mode the host's `ovnkube-node` pod has no SBDB. Run the command in
the `sb-ovsdb` container of the `ovnkube-node-dpu` pod on that node's DPU, in
the DPU's cluster.

In the interconnect architecture, each node has its own zone and SB database.
This command lists the local chassis and synchronized remote-node chassis in
that database. The `name` column identifies each chassis; remote-node records
have `is-remote=true` in `other_config`.

Expect one record for every node in the cluster except hybrid overlay nodes
(for example, Windows nodes), which have no chassis. The
`k8s.ovn.org/node-name` key in `external_ids` names the node that owns each
record. If no record carries a node's name, check whether the node has
registered without that ownership key yet before concluding that it is
missing: compare each record's `name` with the node's OVS system ID
(`ovs-vsctl get Open_vSwitch . external_ids:system-id` on that node, also
published as the node's `k8s.ovn.org/node-chassis-id` annotation), and look
for chassis adoption errors in the `ovnkube-controller` logs.

## Hosts should have unique node names.

When you run 'ovnkube -init-node', 'ovnkube -init-ovnkube-controller'
or 'ovnkube -init-cluster-manager' commands, it will ask for node names.
This should all be unique.
This should also be the same as used by "kubelet" on each node.
So the names you see when you run the below command should be the same
ones that you supply to ovnkube:

```
kubectl get nodes
```

### Check the presence of "geneve" or "stt" kernel module.

If you cannot ping between pods in 2 nodes, make sure to check whether
you have the OVS kernel modules correctly installed by running:

```
lsmod | grep openvswitch
lsmod | grep geneve  # Or "stt" if your encap type was chosen to be "stt".
```

If you do not see the kernel module, modprobe them

```
modprobe openvswitch
modprobe vport-geneve  # or vport-stt for "stt".
```

### Sanity check cross host ping.

Since on each host a management port named "ovn-k8s-mp0" is created (an OVS
internal device by default, or a netdev in DPU-host mode or when a
management-port netdev is configured)
with the `.2` (subnet base + 2) address in each assigned node subnet (IPv4,
IPv6, or both), you
should be able to check cross-host connectivity by pinging these
devices across hosts. Find the peer's address with
`ip -4 addr show dev ovn-k8s-mp0` or `ip -6 addr show dev ovn-k8s-mp0`, then
run `ping -4 <peer-IPv4-address>` or `ping -6 <peer-IPv6-address>` from this
host. Ignore the IPv6 link-local address; use the address in the peer's
assigned node subnet.

### Firewall blocking overlay networks

If your host has a firewall blocking incoming connections as a default policy,
you should open up ports to allow overlay networks.  If you use "geneve" as the
encapsulation type, you should open up UDP port 6081.  If you use "stt" as the
encapsulation type, you should open up TCP port 7471.

You can use the following command to achieve it via iptables.

```
# To open up Geneve port.
/usr/share/openvswitch/scripts/ovs-ctl --protocol=udp \
        --dport=6081 enable-protocol

# To open up STT port.
/usr/share/openvswitch/scripts/ovs-ctl --protocol=tcp \
        --dport=7471 enable-protocol
```

### Check ovn-northd's log file.

On the node running ovn-northd, look at /var/log/openvswitch/ovn-northd.log
for any errors with the OVN database and northd setup.

## Runtime issues

### Stale local chassis ownership after a Node rename

In Interconnect mode, a host can rejoin under a new Kubernetes Node name while
keeping its OVS system ID and local Southbound database (SBDB). If the local
chassis row still records the old Node name, the controller updates the owner
after verifying the local OVS system ID and confirming through the Kubernetes
API that the old Node no longer exists.

If the controller reports that the chassis belongs to another Node, check
whether the old Node is still registered and whether the affected host kept
the same OVS system ID and local SBDB. If the Kubernetes API cannot confirm
that the old Node is gone, the controller leaves the recorded owner in place.

### Check the watcher's log file.

On the master, check whether ovnkube is running by:

```
ps -ef | grep ovnkube
```

Check the watcher's log file at "/var/log/ovn-kubernetes/ovnkube.log"
to see whether it is creating logical ports whenever a pod is created and
for any obvious errors.

### Check the OVN CNI log file.

When you create a pod and it gets scheduled on a particular host, the
OVN CNI plugin on that host, tries to access the pod's information from
the K8s api server.  Specifically, it tries to get the IP address and
mac address for that pod.  This information is logged in the OVN CNI log
file on each node if you have specified a log file via
"/etc/openvswitch/ovn_k8s.conf". You can read how to provide a logfile
by reading 'man ovn_k8s.conf.5'.

### Check ovnkube-node Pod readiness.

The single-node-zone chart uses the `ovnkube-node` readiness probe.
The probe reads `/etc/cni/net.d/10-ovn-kubernetes.conf` and runs the OVN
CNI plugin's `STATUS` command with a five-second timeout. The file can
survive a container restart, so the probe also requires a response over the
local CNI socket. A missing or unreadable file, a plugin or connection error,
or a timeout keeps the Pod unready. This checks local CNI availability. Other
OVN-Kubernetes roles can still be initializing.

The same check runs on DPU hosts. A `DPU is not ready` response (CNI error
code 50) also passes: it confirms the CNI server is running, allowing the host
cluster to finish deploying before the DPU starts renewing its lease. The
CNI STATUS response to the container runtime is unchanged.

Use `kubectl describe pod` to check the readiness events. If the config is
readable but `STATUS` fails, check the node container logs for CNI server
startup errors and check the socket at
`/var/run/ovn-kubernetes/cni/ovn-cni-server.sock`.

### Check the kubelet's log file.

If there were any issues with downloading upstream CNI plugins, then
kubelet will complain about them in its log file.

### Check ovn-controller's log file.

If you suspect issues on only one of the host, look at the log file of
ovn-controller at /var/log/openvswitch/ovn-controller.log to see any
obvious error messages.
