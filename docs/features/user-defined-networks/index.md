---
title: Universal Connectivity
hide:
  - toc
---

# Universal Connectivity

User-defined networks and cross-network connectivity in OVN-Kubernetes.

**[UserDefinedNetwork](user-defined-networks.md)**

Create isolated tenant networks with Layer2 or Layer3 topologies.

**[Connecting UserDefinedNetworks](cluster-network-connect.md)**

Enable controlled connectivity between isolated User Defined Networks.

**[Uplinks for UserDefinedNetworks](uplinks.md)**

Expose User Defined Networks to external physical networks via uplink interfaces.

**[Disabling ARP/NDP Flooding to UDN Gateway Routers](arp-ndp-flood.md)**

Steer unicast ARP/NDP to one gateway router per bridge instead of every primary UDN gateway router.

**[Dynamic UDN Node Allocation](dynamic-udn.md)**

Allocate subnets to nodes on demand as pods are scheduled onto them.

**[DHCP IPAM for Localnet Networks](dhcp-ipam-localnet.md)**

Delegate IP assignment on Localnet networks to an external DHCP server.
