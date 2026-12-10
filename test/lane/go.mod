// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

// Module for the tool that runs the e2e lanes (test/profiles, test/suites.yaml).
// It is separate from test/e2e so that it builds in seconds.
module github.com/ovn-kubernetes/ovn-kubernetes/test/lane

go 1.26.0

require sigs.k8s.io/yaml v1.6.0

require go.yaml.in/yaml/v2 v2.4.2 // indirect
