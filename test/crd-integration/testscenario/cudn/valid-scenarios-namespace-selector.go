// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package cudn

import "github.com/ovn-kubernetes/ovn-kubernetes/test/crd-integration/testscenario"

var NamespaceSelectorValid = []testscenario.ValidateCRScenario{
	{
		Description: "valid namespaceSelector - empty selector",
		Name:        "namespace-selector-empty-success",
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: namespace-selector-empty-success
spec:
  namespaceSelector: {}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["192.168.1.0/24"]
`,
	},
	{
		Description: "valid namespaceSelector - empty matchExpressions",
		Name:        "namespace-selector-empty-match-expressions-success",
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: namespace-selector-empty-match-expressions-success
spec:
  namespaceSelector: {matchExpressions: []}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["192.168.1.0/24"]
`,
	},
	{
		Description: "valid namespaceSelector - In operator with an empty string value",
		Name:        "namespace-selector-in-empty-string-value-success",
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: namespace-selector-in-empty-string-value-success
spec:
  namespaceSelector: {matchExpressions: [{key: environment, operator: In, values: [""]}]}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["192.168.1.0/24"]
`,
	},
	{
		Description: "valid namespaceSelector - NotIn operator with non-empty values",
		Name:        "namespace-selector-not-in-non-empty-values-success",
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: namespace-selector-not-in-non-empty-values-success
spec:
  namespaceSelector: {matchExpressions: [{key: environment, operator: NotIn, values: [red]}]}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["192.168.1.0/24"]
`,
	},
	{
		Description: "valid namespaceSelector - Exists operator with unset values",
		Name:        "namespace-selector-exists-values-unset-success",
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: namespace-selector-exists-values-unset-success
spec:
  namespaceSelector: {matchExpressions: [{key: environment, operator: Exists}]}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["192.168.1.0/24"]
`,
	},
	{
		Description: "valid namespaceSelector - DoesNotExist operator with empty values",
		Name:        "namespace-selector-does-not-exist-values-empty-success",
		Manifest: `
apiVersion: k8s.ovn.org/v1
kind: ClusterUserDefinedNetwork
metadata:
  name: namespace-selector-does-not-exist-values-empty-success
spec:
  namespaceSelector: {matchExpressions: [{key: environment, operator: DoesNotExist, values: []}]}
  network:
    topology: Layer2
    layer2:
      role: Primary
      subnets: ["192.168.1.0/24"]
`,
	},
}
