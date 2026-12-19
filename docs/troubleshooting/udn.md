# User Defined Networks

Use `ovnkube-trace` to match routing tables to user-defined networks (UDNs).

## Local gateway VRF table ID numbers for networks

The following command lists UDN VRF table IDs in local gateway mode.

```bash
ovnkube-trace -dump-udn-vrf-table-ids
```

You need permission to list Nodes and NetworkAttachmentDefinitions (NADs)
cluster-wide and to execute commands in `ovnkube-node` pods. By default,
`ovnkube-trace` lists pods across all namespaces to locate OVN. Use
`-ovn-config-namespace` to limit that lookup to the OVN namespace.

`ovnkube-trace` matches the network IDs on NADs to management interfaces
on each node. The output groups table IDs by node and network name. A node
without an `ovnkube-node` pod or any matching interfaces has an empty entry.

```json
{
    "ovn-control-plane": {
       "net-blue": 1,
       "net-red": 2
    },
    "ovn-worker": {
       "net-blue": 3,
       "net-red": 4
    }
}
```
