// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package cudn

import "github.com/ovn-kubernetes/ovn-kubernetes/test/crd-integration/testscenario"

var NamespaceSelectorInvalid = []testscenario.ValidateCRScenario{
	{
		Description: "invalid namespaceSelector - In operator with empty values",
		ExpectedErr: `namespaceSelector match expressions with In or NotIn operators must have non-empty values`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: namespace-selector-in-values-empty-fail
spec:
  namespaceSelector: {matchExpressions: [{key: environment, operator: In, values: []}]}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["192.168.1.0/24"]
`,
	},
	{
		Description: "invalid namespaceSelector - In operator with unset values",
		ExpectedErr: `namespaceSelector match expressions with In or NotIn operators must have non-empty values`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: namespace-selector-in-values-unset-fail
spec:
  namespaceSelector: {matchExpressions: [{key: environment, operator: In}]}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["192.168.1.0/24"]
`,
	},
	{
		Description: "invalid namespaceSelector - NotIn operator with empty values",
		ExpectedErr: `namespaceSelector match expressions with In or NotIn operators must have non-empty values`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: namespace-selector-not-in-values-empty-fail
spec:
  namespaceSelector: {matchExpressions: [{key: environment, operator: NotIn, values: []}]}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["192.168.1.0/24"]
`,
	},
	{
		Description: "invalid namespaceSelector - NotIn operator with unset values",
		ExpectedErr: `namespaceSelector match expressions with In or NotIn operators must have non-empty values`,
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: namespace-selector-not-in-values-unset-fail
spec:
  namespaceSelector: {matchExpressions: [{key: environment, operator: NotIn}]}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["192.168.1.0/24"]
`,
	},
}
