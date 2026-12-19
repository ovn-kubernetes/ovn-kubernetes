// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package podrelay

import (
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"os"
	"path/filepath"
	"testing"

	"k8s.io/client-go/util/cert"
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

func TestRelayTrustsOnlyConfiguredProxy(t *testing.T) {
	dir := t.TempDir()
	ca, _, err := cert.GenerateSelfSignedCertKey("proxy", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "requestheader-client-ca-file"), ca, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "requestheader-allowed-names"), []byte(`["front-proxy-client"]`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := serverTLSConfig(dir, "aggregate", tls.Certificate{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"front-proxy-client": true, "system:ovn-node:worker": false} {
		peer := &x509.Certificate{Subject: pkix.Name{CommonName: name}}
		err := cfg.VerifyConnection(tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{peer}}})
		if (err == nil) != want {
			t.Errorf("front proxy %q accepted=%t, want %t", name, err == nil, want)
		}
	}
}
