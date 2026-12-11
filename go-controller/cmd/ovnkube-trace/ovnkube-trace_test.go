// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"
)

func TestCommandString(t *testing.T) {
	tests := []struct {
		name string
		cmd  []string
		want string
	}{
		{
			name: "plain arguments",
			cmd:  []string{"ovs-vsctl", "get", "Interface", "ovn-k8s-mp0", "ofport"},
			want: "ovs-vsctl get Interface ovn-k8s-mp0 ofport",
		},
		{
			name: "option with a socket path",
			cmd:  []string{"ovn-sbctl", "--db=unix:/var/run/ovn/ovnsb_db.sock", "--bare"},
			want: "ovn-sbctl --db=unix:/var/run/ovn/ovnsb_db.sock --bare",
		},
		{
			name: "trace expression",
			cmd:  []string{"ovn-trace", "node1", `inport=="ns_pod" && ip.ttl==64`},
			want: `ovn-trace node1 'inport=="ns_pod" && ip.ttl==64'`,
		},
		{
			name: "single quote",
			cmd:  []string{"echo", "it's"},
			want: `echo 'it'\''s'`,
		},
		{
			name: "command substitution",
			cmd:  []string{"echo", "$(id)"},
			want: "echo '$(id)'",
		},
		{
			name: "empty argument",
			cmd:  []string{"echo", ""},
			want: "echo ''",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := commandString(tt.cmd); got != tt.want {
				t.Errorf("commandString(%q) = %q, want %q", tt.cmd, got, tt.want)
			}
		})
	}
}
