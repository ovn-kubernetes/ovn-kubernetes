// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package cudn

import "github.com/ovn-kubernetes/ovn-kubernetes/test/crd-integration/testscenario"

var Layer3InvalidSubnetsUpdate = []testscenario.UpdateCRScenario{
	{
		InitialManifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: secondary-modify-subnet-ipv4
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Secondary
      subnets:
      - cidr: 10.1.0.0/16
        hostSubnet: 24
`,
		ValidateCRScenario: testscenario.ValidateCRScenario{
			Description: "modifying Secondary network's subnets is not allowed",
			Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: secondary-modify-subnet-ipv4
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Secondary
      subnets:
      - cidr: 10.1.0.0/16
        hostSubnet: 24
      - cidr: 10.2.0.0/16
        hostSubnet: 24
`,
			ExpectedErr: "Subnets is immutable for Secondary role",
		},
	},
	{
		InitialManifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: primary-remove-subnet-ipv4
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Primary
      subnets:
      - cidr: 10.1.0.0/16
        hostSubnet: 24
      - cidr: 10.2.0.0/16
        hostSubnet: 24
`,
		ValidateCRScenario: testscenario.ValidateCRScenario{
			Description: "IPv4: remove subnet is not allowed",
			Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: primary-remove-subnet-ipv4
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Primary
      subnets:
      - cidr: 10.1.0.0/16
        hostSubnet: 24`,
			ExpectedErr: "Removing existing subnets is not allowed",
		},
	},
	{
		InitialManifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: primary-mutate-host-subnet-ipv4
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Primary
      subnets:
      - cidr: 10.1.0.0/16
        hostSubnet: 24
`,
		ValidateCRScenario: testscenario.ValidateCRScenario{
			Description: "IPv4: mutate hostSubnet is not allowed",
			Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: primary-mutate-host-subnet-ipv4
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Primary
      subnets:
      - cidr: 10.1.0.0/16
        hostSubnet: 18
`,
			ExpectedErr: "hostSubnet is immutable",
		},
	},
	{
		InitialManifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: primary-remove-subnet-ipv6
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Primary
      subnets:
      - cidr: 2001:db8:1::/48
        hostSubnet: 64
      - cidr: 2001:db8:2::/48
        hostSubnet: 64
`,
		ValidateCRScenario: testscenario.ValidateCRScenario{
			Description: "IPv6: remove subnet is not allowed",
			Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: primary-remove-subnet-ipv6
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Primary
      subnets:
      - cidr: 2001:db8:1::/48
        hostSubnet: 64
`,
			ExpectedErr: "Removing existing subnets is not allowed",
		},
	},
	{
		InitialManifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: primary-mutate-host-subnet-ipv6
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Primary
      subnets:
      - cidr: 2001:db8:1::/48
        hostSubnet: 64
`,
		ValidateCRScenario: testscenario.ValidateCRScenario{
			Description: "IPv6: mutate hostSubnet is not allowed",
			Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: primary-mutate-host-subnet-ipv6
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Primary
      subnets:
      - cidr: 2001:db8:1::/48
        hostSubnet: 60
`,
			ExpectedErr: "hostSubnet is immutable",
		},
	},
}

var Layer3UDNInvalid = []testscenario.ValidateCRScenario{
	{
		Description: "Secondary network with IPv6 hostSubnet 65",
		ExpectedErr: "spec.layer3.subnets[0].hostSubnet",
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: UserDefinedNetwork
metadata:
  namespace: default
  name: secondary-ipv6-host-subnet
spec:
  topology: Layer3
  layer3:
    role: Secondary
    subnets:
    - cidr: 2001:db8:1::/56
      hostSubnet: 65
`,
	},
}

var Layer3InvalidSubnets = []testscenario.ValidateCRScenario{
	{
		Description: "Secondary network with IPv6 hostSubnet 63",
		ExpectedErr: "spec.network.layer3.subnets[1].hostSubnet",
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: secondary-dual-stack-host-subnet
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Secondary
      subnets:
      - cidr: 10.1.0.0/16
        hostSubnet: 24
      - cidr: 2001:db8:1::/56
        hostSubnet: 63
`,
	},
	{
		Description: "Secondary network with more than 2 subnets is not allowed",
		ExpectedErr: `Secondary networks may define at most 2 subnets`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: secondary-more-than-two-subnets
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Secondary
      subnets:
      - cidr: 10.1.0.0/16
        hostSubnet: 24
      - cidr: 2001:db8:1::/48
        hostSubnet: 64
      - cidr: 10.2.0.0/16
        hostSubnet: 24
`,
	},
	{
		Description: "Secondary network with 2 same-family subnets is not allowed",
		ExpectedErr: `When 2 CIDRs are set for Secondary networks, they must be from different IP families`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: secondary-same-family-subnets
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Secondary
      subnets:
      - cidr: 10.1.0.0/16
        hostSubnet: 24
      - cidr: 10.2.0.0/16
        hostSubnet: 24
`,
	},
	{
		Description: "IPv4: overlap subnets are not allowed",
		ExpectedErr: `Subnets must not overlap or contain each other`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: primary-overlap-subnets-ipv4
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Primary
      subnets:
      - cidr: 10.1.0.0/16
        hostSubnet: 24
      - cidr: 10.1.128.0/17
        hostSubnet: 24
`,
	},
	{
		Description: "IPv4: same subnets are not allowed",
		ExpectedErr: `Subnets with same CIDR are not allowed`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: primary-same-subnets-ipv4
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Primary
      subnets:
      - cidr: 10.1.0.0/16
        hostSubnet: 24
      - cidr: 10.1.0.0/16
        hostSubnet: 24
`,
	},
	{
		Description: "IPv4: subnets with different hostSubnet is not allowed",
		ExpectedErr: `Subnets from the same IP family must use the same hostSubnet value`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: primary-different-host-subnet-ipv4
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Primary
      subnets:
      - cidr: 10.1.0.0/16
        hostSubnet: 24
      - cidr: 10.2.0.0/16
        hostSubnet: 27
`,
	},
	{
		Description: "IPv6: overlap subnets are not allowed",
		ExpectedErr: `Subnets must not overlap or contain each other`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: primary-overlap-subnets-ipv6
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Primary
      subnets:
      - cidr: 2001:db8:1::/48
        hostSubnet: 64
      - cidr: 2001:db8:1:8000::/49
        hostSubnet: 64
`,
	},
	{
		Description: "IPv6: same subnets are not allowed",
		ExpectedErr: `Subnets with same CIDR are not allowed`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: primary-same-subnets-ipv6
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Primary
      subnets:
      - cidr: 2001:db8:1::/48
        hostSubnet: 64
      - cidr: 2001:db8:1::/48
        hostSubnet: 64
`,
	},
	{
		Description: "IPv6: subnets with different hostSubnet is not allowed",
		ExpectedErr: `Subnets from the same IP family must use the same hostSubnet value`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: primary-different-host-subnet-ipv6
spec:
  namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: red}}
  network:
    topology: Layer3
    layer3:
      role: Primary
      subnets:
      - cidr: 2001:db8:1::/48
        hostSubnet: 64
      - cidr: 2001:db8:2::/48
        hostSubnet: 60
`,
	},
}
