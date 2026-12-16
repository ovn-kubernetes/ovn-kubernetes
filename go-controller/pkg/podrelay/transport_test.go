// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package podrelay

import (
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"testing"
)

func TestRelayUsesOVNNodeIdentities(t *testing.T) {
	for _, tc := range []struct {
		name, group string
		accepted    bool
	}{
		{"system:ovn-node:worker", "system:ovn-nodes", true},
		{"system:ovn-node:", "system:ovn-nodes", false},
		{"system:node:worker", "system:nodes", false},
		{"system:ovn-node:worker", "other", false},
	} {
		cert := &x509.Certificate{Subject: pkix.Name{
			CommonName: tc.name, Organization: []string{tc.group},
		}}
		err := verifyNode(tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}})
		if (err == nil) != tc.accepted {
			t.Errorf("identity %q group %q: got %v, want accepted=%t", tc.name, tc.group, err, tc.accepted)
		}
	}
}
