// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1

type NetworkTopology string

const (
	NetworkTopologyLayer2 NetworkTopology = "Layer2"
	NetworkTopologyLayer3 NetworkTopology = "Layer3"
)

// +kubebuilder:validation:XValidation:rule="self.role != 'Secondary' || self.subnets == oldSelf.subnets", message="Subnets is immutable for Secondary role"
// +kubebuilder:validation:XValidation:rule="self.role != 'Secondary' || !has(self.subnets) || self.subnets.size() <= 2", message="Secondary networks may define at most 2 subnets"
// +kubebuilder:validation:XValidation:rule="self.role != 'Secondary' || size(self.subnets) != 2 || !isCIDR(self.subnets[0].cidr) || !isCIDR(self.subnets[1].cidr) || cidr(self.subnets[0].cidr).ip().family() != cidr(self.subnets[1].cidr).ip().family()", message="When 2 CIDRs are set for Secondary networks, they must be from different IP families"
// +kubebuilder:validation:XValidation:rule="!has(self.joinSubnets) || has(self.role) && self.role == 'Primary'", message="JoinSubnets is only supported for Primary network"
// +kubebuilder:validation:XValidation:rule="!has(self.subnets) || !has(self.mtu) || !self.subnets.exists_one(i, isCIDR(i.cidr) && cidr(i.cidr).ip().family() == 6) || self.mtu >= 1280", message="MTU should be greater than or equal to 1280 when IPv6 subnet is used"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.subnets) || oldSelf.subnets.all(old, self.subnets.exists(new, new.cidr == old.cidr))", message="Removing existing subnets is not allowed"
// +kubebuilder:validation:XValidation:rule="!has(self.subnets) || self.subnets.size() == 1 || !self.subnets.exists(i, self.subnets.exists(j, i != j && cidr(i.cidr).containsCIDR(j.cidr)))", message="Subnets must not overlap or contain each other"
// +kubebuilder:validation:XValidation:rule="!has(self.subnets) || self.subnets.size() == 1 || !self.subnets.exists(i, self.subnets.filter(j, j.cidr == i.cidr).size() > 1)", message="Subnets with same CIDR are not allowed"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.subnets) || oldSelf.subnets.all(old, self.subnets.exists(new, new.cidr == old.cidr && (!has(old.hostSubnet) && !has(new.hostSubnet) || has(old.hostSubnet) && has(new.hostSubnet) && old.hostSubnet == new.hostSubnet)))", message="hostSubnet is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.subnets) || self.subnets.size() == 1 || self.subnets.all(i, self.subnets.all(j, cidr(i.cidr).ip().family() != cidr(j.cidr).ip().family() || (has(i.hostSubnet) == has(j.hostSubnet) && (!has(i.hostSubnet) || i.hostSubnet == j.hostSubnet))))", message="Subnets from the same IP family must use the same hostSubnet value"
// +kubebuilder:validation:XValidation:rule="!has(self.serviceSubnets) || has(self.subnets)", message="serviceSubnets must be unset when subnets is unset"
// +kubebuilder:validation:XValidation:rule="!has(self.serviceSubnets) || has(self.role) && self.role == 'Primary'", message="serviceSubnets is only supported for Primary network"
// +kubebuilder:validation:XValidation:rule="!has(self.serviceSubnets) || self.serviceSubnets.all(s, isCIDR(s) && cidr(s) == cidr(s).masked())", message="serviceSubnets must be a masked network address (no host bits set)"
// +kubebuilder:validation:XValidation:rule="!has(self.serviceSubnets) || !has(self.joinSubnets) || self.serviceSubnets.all(svc, !self.joinSubnets.exists(j, cidr(svc).containsCIDR(cidr(j)) || cidr(j).containsCIDR(cidr(svc))))", message="serviceSubnets must not overlap with joinSubnets"
// +kubebuilder:validation:XValidation:rule="!has(self.serviceSubnets) || !has(self.subnets) || self.serviceSubnets.all(svc, !self.subnets.exists(s, cidr(s.cidr).containsCIDR(cidr(svc))))", message="serviceSubnets must not be within any subnets CIDR for Layer3 topology (use an external address block)"

type Layer3Config struct {
	// Role describes the network role in the pod.
	//
	// Allowed values are "Primary" and "Secondary".
	// Primary network is automatically assigned to every pod created in the same namespace.
	// Secondary network is only assigned to pods that use `k8s.v1.cni.cncf.io/networks` annotation to select given network.
	//
	// +kubebuilder:validation:Enum=Primary;Secondary
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="role is immutable"
	// +required
	Role NetworkRole `json:"role"`

	// MTU is the maximum transmission unit for a network.
	//
	// MTU is optional, if not provided, the globally configured value in OVN-Kubernetes (defaults to 1400) is used for the network.
	//
	// +kubebuilder:validation:Minimum=576
	// +kubebuilder:validation:Maximum=65536
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="mtu is immutable"
	// +optional
	MTU int32 `json:"mtu,omitempty"`

	// Subnets are used for the pod network across the cluster.
	//
	// Each IP family can have multiple subnets.
	// For each IP family, every node allocates a smaller subnet from the provided subnets.
	//
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=400
	// +required
	// +listType=atomic
	Subnets []Layer3Subnet `json:"subnets,omitempty"`

	// JoinSubnets are used inside the OVN network topology.
	//
	// Dual-stack clusters may set 2 subnets (one for each IP family), otherwise only 1 subnet is allowed.
	// This field is only allowed for "Primary" network.
	// It is not recommended to set this field without explicit need and understanding of the OVN network topology.
	// When omitted, the platform will choose a reasonable default which is subject to change over time.
	//
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="joinSubnets is immutable"
	// +optional
	JoinSubnets DualStackCIDRs `json:"joinSubnets,omitempty"`

	// serviceSubnets specifies a list of CIDRs reserved for load-balancer VIP allocation.
	// OVN-Kubernetes allocates VIPs from these ranges for LoadBalancer Services with
	// loadBalancerClass k8s.ovn.org/udn-loadbalancer.
	//
	// For Layer3 topology, serviceSubnets MUST be external to all configured subnets
	// (i.e. not within any cidr listed in the subnets field). This is because each
	// node is allocated a per-node slice of the subnets range by the node allocator,
	// which does not currently support carving out sub-ranges for VIP use.
	// Using an independent address block (e.g. a dedicated service CIDR from your
	// IPAM) is the recommended approach and avoids any interaction with per-node
	// subnet allocation.
	//
	// Pods receive a host route for the serviceSubnets CIDR via their node's gateway,
	// so VIPs are reachable from within the UDN.
	//
	// Must not overlap with joinSubnets. Must be a valid masked CIDR.
	// Only supported for Primary networks.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=10
	ServiceSubnets []CIDR `json:"serviceSubnets,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.hostSubnet) || !isCIDR(self.cidr) || self.hostSubnet > cidr(self.cidr).prefixLength()", message="HostSubnet must be smaller than CIDR subnet"
// +kubebuilder:validation:XValidation:rule="!has(self.hostSubnet) || !isCIDR(self.cidr) || (cidr(self.cidr).ip().family() != 4 || self.hostSubnet < 32)", message="HostSubnet must < 32 for ipv4 CIDR"
type Layer3Subnet struct {
	// CIDR specifies L3Subnet, which is split into smaller subnets for every node.
	//
	// +required
	CIDR CIDR `json:"cidr,omitempty"`

	// HostSubnet specifies the subnet size for every node.
	//
	// When not set, it will be assigned automatically.
	//
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=127
	// +optional
	HostSubnet int32 `json:"hostSubnet,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="has(self.ipam) && has(self.ipam.mode) && self.ipam.mode != 'Enabled' || has(self.subnets)", message="Subnets is required with ipam.mode is Enabled or unset"
// +kubebuilder:validation:XValidation:rule="!has(self.ipam) || !has(self.ipam.mode) || self.ipam.mode != 'Disabled' || !has(self.subnets)", message="Subnets must be unset when ipam.mode is Disabled"
// +kubebuilder:validation:XValidation:rule="!has(self.ipam) || !has(self.ipam.mode) || self.ipam.mode != 'Disabled' || self.role == 'Secondary'", message="Disabled ipam.mode is only supported for Secondary network"
// +kubebuilder:validation:XValidation:rule="!has(self.ipam) || !has(self.ipam.mode) || self.ipam.mode != 'DHCP'", message="DHCP ipam.mode is not supported for Layer2 topology, use Localnet topology instead"
// +kubebuilder:validation:XValidation:rule="!has(self.joinSubnets) || has(self.role) && self.role == 'Primary'", message="JoinSubnets is only supported for Primary network"
// +kubebuilder:validation:XValidation:rule="!has(self.subnets) || !has(self.mtu) || !self.subnets.exists_one(i, isCIDR(i) && cidr(i).ip().family() == 6) || self.mtu >= 1280", message="MTU should be greater than or equal to 1280 when IPv6 subnet is used"
// +kubebuilder:validation:XValidation:rule="!has(self.defaultGatewayIPs) || has(self.role) && self.role == 'Primary'", message="defaultGatewayIPs is only supported for Primary network"
// +kubebuilder:validation:XValidation:rule="!has(self.defaultGatewayIPs) || self.defaultGatewayIPs.all(ip, self.subnets.exists(subnet, cidr(subnet).containsIP(ip)))", message="defaultGatewayIPs must belong to one of the subnets specified in the subnets field"
// +kubebuilder:validation:XValidation:rule="!has(self.defaultGatewayIPs) || size(self.defaultGatewayIPs) == size(self.subnets)", message="defaultGatewayIPs must be specified for all IP families"
// +kubebuilder:validation:XValidation:rule="!has(self.reservedSubnets) || has(self.subnets)", message="reservedSubnets must be unset when subnets is unset"
// +kubebuilder:validation:XValidation:rule="!has(self.reservedSubnets) || has(self.role) && self.role == 'Primary'", message="reservedSubnets is only supported for Primary network"
// +kubebuilder:validation:XValidation:rule="!has(self.infrastructureSubnets) || has(self.subnets)", message="infrastructureSubnets must be unset when subnets is unset"
// +kubebuilder:validation:XValidation:rule="!has(self.infrastructureSubnets) || has(self.role) && self.role == 'Primary'", message="infrastructureSubnets is only supported for Primary network"
// +kubebuilder:validation:XValidation:rule="!has(self.infrastructureSubnets) || !has(self.defaultGatewayIPs) || self.defaultGatewayIPs.all(ip, self.infrastructureSubnets.exists(subnet, cidr(subnet).containsIP(ip)))", message="defaultGatewayIPs have to belong to infrastructureSubnets"
// +kubebuilder:validation:XValidation:rule="!has(self.reservedSubnets) || self.reservedSubnets.all(e, self.subnets.exists(s, cidr(s).containsCIDR(cidr(e))))",message="reservedSubnets must be subnetworks of the networks specified in the subnets field",fieldPath=".reservedSubnets"
// +kubebuilder:validation:XValidation:rule="!has(self.infrastructureSubnets) || self.infrastructureSubnets.all(e, self.subnets.exists(s, cidr(s).containsCIDR(cidr(e))))",message="infrastructureSubnets must be subnetworks of the networks specified in the subnets field",fieldPath=".infrastructureSubnets"
// +kubebuilder:validation:XValidation:rule="!has(self.infrastructureSubnets) || !has(self.reservedSubnets) || self.infrastructureSubnets.all(infra, !self.reservedSubnets.exists(reserved, cidr(infra).containsCIDR(reserved) || cidr(reserved).containsCIDR(infra)))", message="infrastructureSubnets and reservedSubnets must not overlap"
// +kubebuilder:validation:XValidation:rule="!has(self.infrastructureSubnets) || self.infrastructureSubnets.all(s, isCIDR(s) && cidr(s) == cidr(s).masked())", message="infrastructureSubnets must be a masked network address (no host bits set)"
// +kubebuilder:validation:XValidation:rule="!has(self.reservedSubnets) || self.reservedSubnets.all(s, isCIDR(s) && cidr(s) == cidr(s).masked())", message="reservedSubnets must be a masked network address (no host bits set)"
// +kubebuilder:validation:XValidation:rule="!has(self.macSecurity) || self.macSecurity.mode != 'Disabled' || self.role == 'Secondary'", message="macSecurity.mode Disabled is only supported for Secondary networks"
// +kubebuilder:validation:XValidation:rule="!has(self.macSecurity) || self.macSecurity.mode != 'Disabled' || (has(self.ipam) && has(self.ipam.mode) && self.ipam.mode == 'Disabled')", message="macSecurity.mode Disabled requires ipam.mode to be Disabled"
// +kubebuilder:validation:XValidation:rule="!has(self.serviceSubnets) || has(self.subnets)", message="serviceSubnets must be unset when subnets is unset"
// +kubebuilder:validation:XValidation:rule="!has(self.serviceSubnets) || has(self.role) && self.role == 'Primary'", message="serviceSubnets is only supported for Primary network"
// +kubebuilder:validation:XValidation:rule="!has(self.ipam) || !has(self.ipam.mode) || self.ipam.mode != 'Disabled' || !has(self.serviceSubnets)", message="serviceSubnets must be unset when ipam.mode is Disabled"
// +kubebuilder:validation:XValidation:rule="!has(self.serviceSubnets) || !has(self.reservedSubnets) || self.serviceSubnets.all(svc, !self.reservedSubnets.exists(reserved, cidr(svc).containsCIDR(cidr(reserved)) || cidr(reserved).containsCIDR(cidr(svc))))", message="serviceSubnets and reservedSubnets must not overlap"
// +kubebuilder:validation:XValidation:rule="!has(self.serviceSubnets) || !has(self.infrastructureSubnets) || self.serviceSubnets.all(svc, !self.infrastructureSubnets.exists(infra, cidr(svc).containsCIDR(cidr(infra)) || cidr(infra).containsCIDR(cidr(svc))))", message="serviceSubnets and infrastructureSubnets must not overlap"
// +kubebuilder:validation:XValidation:rule="!has(self.serviceSubnets) || !has(self.defaultGatewayIPs) || self.serviceSubnets.all(svc, !self.defaultGatewayIPs.exists(gw, cidr(svc).containsIP(gw)))", message="serviceSubnets must not contain any of the defaultGatewayIPs"
// +kubebuilder:validation:XValidation:rule="!has(self.serviceSubnets) || self.serviceSubnets.all(s, isCIDR(s) && cidr(s) == cidr(s).masked())", message="serviceSubnets must be a masked network address (no host bits set)"
type Layer2Config struct {
	// Role describes the network role in the pod.
	//
	// Allowed value is "Secondary".
	// Secondary network is only assigned to pods that use `k8s.v1.cni.cncf.io/networks` annotation to select given network.
	//
	// +kubebuilder:validation:Enum=Primary;Secondary
	// +kubebuilder:validation:Required
	// +required
	Role NetworkRole `json:"role"`

	// MTU is the maximum transmission unit for a network.
	// MTU is optional, if not provided, the globally configured value in OVN-Kubernetes (defaults to 1400) is used for the network.
	//
	// +kubebuilder:validation:Minimum=576
	// +kubebuilder:validation:Maximum=65536
	// +optional
	MTU int32 `json:"mtu,omitempty"`

	// Subnets are used for the pod network across the cluster.
	// Dual-stack clusters may set 2 subnets (one for each IP family), otherwise only 1 subnet is allowed.
	//
	// The format should match standard CIDR notation (for example, "10.128.0.0/16").
	// This field must be omitted if `ipam.mode` is `Disabled`.
	//
	// +optional
	Subnets DualStackCIDRs `json:"subnets,omitempty"`

	// reservedSubnets specifies a list of CIDRs reserved for static IP assignment, excluded from automatic allocation.
	// reservedSubnets is optional. When omitted, all IP addresses in `subnets` are available for automatic assignment.
	// IPs from these ranges can still be requested through static IP assignment.
	// Each item should be in range of the specified CIDR(s) in `subnets`.
	// The maximum number of entries allowed is 25.
	// The format should match standard CIDR notation (for example, "10.128.0.0/16").
	// This field must be omitted if `subnets` is unset or `ipam.mode` is `Disabled`.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=25
	// +listType=atomic
	ReservedSubnets []CIDR `json:"reservedSubnets,omitempty"`

	// infrastructureSubnets specifies a list of internal CIDR ranges that OVN-Kubernetes will reserve for internal network infrastructure.
	// Any IP addresses within these ranges cannot be assigned to workloads.
	// When omitted, OVN-Kubernetes will automatically allocate IP addresses from `subnets` for its infrastructure needs.
	// When there are not enough available IPs in the provided infrastructureSubnets, OVN-Kubernetes will automatically allocate IP addresses from subnets for its infrastructure needs.
	// When `reservedSubnets` is also specified the CIDRs cannot overlap.
	// When `defaultGatewayIPs` is also specified, the default gateway IPs must belong to one of the infrastructure subnet CIDRs.
	// Each item should be in range of the specified CIDR(s) in `subnets`.
	// The maximum number of entries allowed is 4.
	// The format should match standard CIDR notation (for example, "10.128.0.0/16").
	// This field must be omitted if `subnets` is unset or `ipam.mode` is `Disabled`.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=4
	// +listType=atomic
	InfrastructureSubnets []CIDR `json:"infrastructureSubnets,omitempty"`

	// defaultGatewayIPs specifies the default gateway IP used in the internal OVN topology.
	//
	// Dual-stack clusters may set 2 IPs (one for each IP family), otherwise only 1 IP is allowed.
	// This field is only allowed for "Primary" network.
	// It is not recommended to set this field without explicit need and understanding of the OVN network topology.
	// When omitted, an IP from the subnets field is used.
	//
	// +optional
	DefaultGatewayIPs DualStackIPs `json:"defaultGatewayIPs,omitempty"`

	// JoinSubnets are used inside the OVN network topology.
	//
	// Dual-stack clusters may set 2 subnets (one for each IP family), otherwise only 1 subnet is allowed.
	// This field is only allowed for "Primary" network.
	// It is not recommended to set this field without explicit need and understanding of the OVN network topology.
	// When omitted, the platform will choose a reasonable default which is subject to change over time.
	//
	// +optional
	JoinSubnets DualStackCIDRs `json:"joinSubnets,omitempty"`

	// serviceSubnets specifies a list of CIDRs reserved for load-balancer VIP allocation.
	// OVN-Kubernetes allocates VIPs from these ranges for LoadBalancer Services with
	// loadBalancerClass k8s.ovn.org/udn-loadbalancer.
	//
	// Each CIDR may be either:
	//   a) Within the range of the specified CIDR(s) in `subnets` — pods on the UDN
	//      can reach VIPs directly via the OVN switch LB without leaving the L2 segment.
	//   b) Outside the UDN subnet entirely — useful for stable IP ranges managed
	//      externally (e.g. existing DNS/IP management systems). Pods receive a host
	//      route for the external VIP range via the UDN gateway so they can still
	//      reach VIPs. External clients reach VIPs via BGP-advertised /32 routes.
	//
	// Must not overlap with `reservedSubnets`, `infrastructureSubnets`, or
	// `defaultGatewayIPs`. Must be a valid masked CIDR (no host bits set).
	// Format: standard CIDR notation (for example, "192.168.100.0/24").
	// This field must be omitted if `subnets` is unset or `ipam.mode` is `Disabled`.
	// This field is only supported for Primary networks.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=10
	ServiceSubnets []CIDR `json:"serviceSubnets,omitempty"`

	// IPAM section contains IPAM-related configuration for the network.
	// +optional
	IPAM *IPAMConfig `json:"ipam,omitempty"`

	// macSecurity configures MAC spoof protection on the network's logical switch ports.
	//
	// +optional
	MACSecurity *MACSecurityConfig `json:"macSecurity,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.lifecycle) || self.lifecycle != 'Persistent' || !has(self.mode) || self.mode == 'Enabled'", message="lifecycle Persistent is only supported when ipam.mode is Enabled"
// +kubebuilder:validation:MinProperties=1
type IPAMConfig struct {
	// Mode controls how much of the IP configuration will be managed by OVN.
	// `Enabled` means OVN-Kubernetes will apply IP configuration to the SDN infrastructure and it will also assign IPs
	// from the selected subnet to the individual pods.
	// `DHCP` delegates IP assignment to a DHCP server reachable on the physical network; OVN-Kubernetes
	// does not allocate addresses. Lease acquisition depends on the workload type: regular pods use the
	// DHCP CNI plugin on the node, while KubeVirt virtual machines run a DHCP client inside the guest OS.
	// Only supported for Localnet Secondary networks, and currently only for IPv4.
	// `Disabled` means OVN-Kubernetes will only assign MAC addresses and provide layer 2 communication, letting users
	// configure IP addresses for the pods.
	// `Disabled` is only available for Secondary networks.
	// By disabling IPAM, any Kubernetes features that rely on selecting pods by IP will no longer function
	// (such as network policy, services, etc). Additionally, IP port security will also be disabled for interfaces attached to this network.
	// Defaults to `Enabled`.
	// +optional
	Mode IPAMMode `json:"mode,omitempty"`

	// Lifecycle controls IP addresses management lifecycle.
	//
	// The only allowed value is Persistent. When set, the IP addresses assigned by OVN-Kubernetes will be persisted in an
	// `ipamclaims.k8s.cni.cncf.io` object. These IP addresses will be reused by other pods if requested.
	// Only supported when mode is `Enabled`.
	//
	// +optional
	Lifecycle NetworkIPAMLifecycle `json:"lifecycle,omitempty"`
}

// +kubebuilder:validation:Enum=Enabled;Disabled;DHCP
type IPAMMode string

const (
	IPAMEnabled  IPAMMode = "Enabled"
	IPAMDisabled IPAMMode = "Disabled"
	IPAMDHCP     IPAMMode = "DHCP"
)

type NetworkRole string

const (
	NetworkRolePrimary   NetworkRole = "Primary"
	NetworkRoleSecondary NetworkRole = "Secondary"
)

// +kubebuilder:validation:Enum=Persistent
type NetworkIPAMLifecycle string

const IPAMLifecyclePersistent NetworkIPAMLifecycle = "Persistent"

// +kubebuilder:validation:XValidation:rule="isCIDR(self)", message="CIDR is invalid"
// +kubebuilder:validation:MaxLength=43
type CIDR string

// +kubebuilder:validation:MinItems=1
// +kubebuilder:validation:MaxItems=2
// +kubebuilder:validation:XValidation:rule="size(self) != 2 || !isCIDR(self[0]) || !isCIDR(self[1]) || cidr(self[0]).ip().family() != cidr(self[1]).ip().family()", message="When 2 CIDRs are set, they must be from different IP families"
type DualStackCIDRs []CIDR

// +kubebuilder:validation:XValidation:rule="isIP(self)", message="IP is invalid"
type IP string

// +kubebuilder:validation:MinItems=1
// +kubebuilder:validation:MaxItems=2
// +kubebuilder:validation:XValidation:rule="size(self) != 2 || !isIP(self[0]) || !isIP(self[1]) || ip(self[0]).family() != ip(self[1]).family()", message="When 2 IPs are set, they must be from different IP families"
type DualStackIPs []IP

// +kubebuilder:validation:Enum=Enabled;Disabled
type MACSecurityMode string

const (
	MACSecurityEnabled  MACSecurityMode = "Enabled"
	MACSecurityDisabled MACSecurityMode = "Disabled"
)

// MACSecurityConfig configures MAC spoof protection behavior.
type MACSecurityConfig struct {
	// mode controls the MAC spoof protection enforcement posture.
	// `Enabled` (default) restricts traffic to assigned addresses.
	// `Disabled` removes all MAC spoof protection restrictions and enables unknown MAC address
	// handling for nested virtualization and NFV use cases.
	// Only `Disabled` requires ipam.mode to be Disabled.
	//
	// +kubebuilder:validation:Required
	// +required
	Mode MACSecurityMode `json:"mode"`
}
