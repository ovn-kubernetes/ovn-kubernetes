// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package api

// Config represents a deployment configuration flag queryable by E2E tests.
// This interface replaces direct ENV variable checks, which don't work for all providers
// (some use CRDs, ConfigMaps, or other mechanisms).
// Add all new feature flags as Config constants and check via IsConfigurationEnabled().
type Config string

const (
	// L3UDNMultiSubnetConfig indicates whether L3 User Defined Network multi-subnet support is enabled
	L3UDNMultiSubnetConfig Config = "L3UDNMultiSubnet"
	// UDNARPNDPFloodDisabled indicates wheter disabling UDN ARP/NDP flood setting is set true
	UDNARPNDPFloodDisabled Config = "UDNARPNDPFloodDisabled"
	// ObservabilityConfig indicates whether OVN observability (sampling) is enabled
	ObservabilityConfig Config = "Observability"
	// NetworkSegmentationConfig indicates whether user defined network segmentation is enabled.
	// The UDN CRDs are always installed, so their presence cannot be used to detect it.
	NetworkSegmentationConfig Config = "NetworkSegmentation"
	// RouteAdvertisementsConfig indicates whether the RouteAdvertisements feature is enabled
	RouteAdvertisementsConfig Config = "RouteAdvertisements"
	// LoadBalancerProviderConfig indicates whether a LoadBalancer Service provider (MetalLB) is deployed
	LoadBalancerProviderConfig Config = "LoadBalancerProvider"
)

type ImageID int

type ImageConfig struct {
	ImageID  ImageID
	PullSpec string
}

// Image IDs for OVN-Kubernetes e2e test images
const (
	Agnhost ImageID = iota
	Netshoot
	Nginx
	FRR
	DNSMasq
	FedoraKubevirtContainerDisk
	MaxDefaultImageIDs
)

// DeploymentConfig offers visibility into the configuration OVN-Kubernetes environment for e2e test cases. This includes all host or node level config.
// Remove when OVN-Kubernetes exposes its config via an API.
type DeploymentConfig interface {
	OVNKubernetesNamespace() string
	FRRK8sNamespace() string
	ExternalBridgeName() string
	PrimaryInterfaceName() string
	// IsConfigurationEnabled checks whether a specific configuration flag is enabled in the deployment.
	IsConfigurationEnabled(config Config) bool
	NBDBContainerName() string
	// GetImage returns the ImageConfig for a given image ID.
	GetImage(imageID ImageID) ImageConfig
	// AddRequiredImage registers images that are needed by a test suite. Call after
	// checking if the configuration is enabled so that only images for enabled
	// test suites are included.
	AddRequiredImage(imageID ...ImageID)
	// GetRequiredImages returns the set of images needed for the current test run.
	GetRequiredImages() []ImageConfig
	// GetNodeMachineNetworks returns the routable subnet CIDRs for all nodes,
	// keyed by node name. Each node's slice contains IPv4 and/or IPv6 CIDRs
	// depending on the cluster's IP family configuration.
	GetNodeMachineNetworks() (map[string][]string, error)
	// OVNControllerLogPath returns the host filesystem path of the ovn-controller log
	// on cluster nodes (used by e2e to grep ACL audit lines).
	OVNControllerLogPath() string
}
