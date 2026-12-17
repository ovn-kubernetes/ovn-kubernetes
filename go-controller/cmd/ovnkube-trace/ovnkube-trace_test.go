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

// malformedCases returns valid with text added that does not belong in a MAC
// address or a number.
func malformedCases(valid string) map[string]string {
	return map[string]string{
		"single quote":         valid + "'",
		"double quote":         valid + `"`,
		"backtick":             valid + "`id`",
		"command substitution": valid + "$(id)",
		"semicolon":            valid + ";id",
		"space":                valid + " id",
		"leading space":        " " + valid,
		"newline":              valid + "\nid",
		"trailing newline":     valid + "\n",
		"empty":                "",
	}
}

func TestParseMAC(t *testing.T) {
	valid := map[string]string{
		"0a:58:0a:f4:00:02": "0a:58:0a:f4:00:02",
		"0A:58:0A:F4:00:02": "0a:58:0a:f4:00:02",
		"0a-58-0a-f4-00-02": "0a:58:0a:f4:00:02",
		"0a58.0af4.0002":    "0a:58:0a:f4:00:02",
	}
	for in, want := range valid {
		t.Run(in, func(t *testing.T) {
			got, err := parseMAC(in)
			if err != nil {
				t.Fatalf("parseMAC(%q) returned an unexpected error: %v", in, err)
			}
			if got != want {
				t.Errorf("parseMAC(%q) = %q, want %q", in, got, want)
			}
		})
	}

	invalid := malformedCases("0a:58:0a:f4:00:02")
	invalid["quoted"] = `"0a:58:0a:f4:00:02"`
	invalid["too short"] = "0a:58:0a:f4:00"
	invalid["64-bit address"] = "02:00:5e:10:00:00:00:01"
	invalid["with IP address"] = "0a:58:0a:f4:00:02 10.244.0.2/24"
	for name, in := range invalid {
		t.Run(name, func(t *testing.T) {
			if got, err := parseMAC(in); err == nil {
				t.Errorf("parseMAC(%q) = %q, want an error", in, got)
			}
		})
	}
}

func TestParseInterfaceMAC(t *testing.T) {
	const want = "0a:58:0a:f4:00:02"
	got, err := parseInterfaceMAC("\"0a:58:0a:f4:00:02\"\n")
	if err != nil {
		t.Fatalf("parseInterfaceMAC returned an unexpected error on ovs-vsctl output: %v", err)
	}
	if got != want {
		t.Errorf("parseInterfaceMAC = %q, want %q", got, want)
	}

	invalid := map[string]string{
		"empty":                "",
		"empty set":            "[]\n",
		"two lines":            "\"0a:58:0a:f4:00:02\"\n\"0a:58:0a:f4:00:03\"\n",
		"command substitution": "\"0a:58:0a:f4:00:02$(id)\"\n",
		"closing single quote": "\"0a:58:0a:f4:00:02';id;'\"\n",
	}
	for name, in := range invalid {
		t.Run(name, func(t *testing.T) {
			if got, err := parseInterfaceMAC(in); err == nil {
				t.Errorf("parseInterfaceMAC(%q) = %q, want an error", in, got)
			}
		})
	}
}

func TestParsePortBindingMAC(t *testing.T) {
	const want = "0a:58:0a:f4:02:01"
	valid := map[string]string{
		"single stack": "0a:58:0a:f4:02:01 10.244.2.1/24\n",
		"dual stack":   "0a:58:0a:f4:02:01 10.244.2.1/24 fd00:10:244:3::1/64\n",
		"MAC only":     "0a:58:0a:f4:02:01\n",
	}
	for name, in := range valid {
		t.Run(name, func(t *testing.T) {
			got, err := parsePortBindingMAC(in)
			if err != nil {
				t.Fatalf("parsePortBindingMAC(%q) returned an unexpected error: %v", in, err)
			}
			if got != want {
				t.Errorf("parsePortBindingMAC(%q) = %q, want %q", in, got, want)
			}
		})
	}

	invalid := map[string]string{
		"empty":                "",
		"blank line":           "\n",
		"command substitution": "0a:58:0a:f4:02:01$(id) 10.244.2.1/24\n",
		"closing single quote": "0a:58:0a:f4:02:01';id;' 10.244.2.1/24\n",
		"networks only":        "10.244.2.1/24\n",
	}
	for name, in := range invalid {
		t.Run(name, func(t *testing.T) {
			if got, err := parsePortBindingMAC(in); err == nil {
				t.Errorf("parsePortBindingMAC(%q) = %q, want an error", in, got)
			}
		})
	}
}

func TestParseOfport(t *testing.T) {
	valid := map[string]string{
		"0":     "0",
		"7":     "7",
		"007":   "7",
		"+7":    "7",
		"65535": "65535",
		"-1":    "-1",
	}
	for in, want := range valid {
		t.Run(in, func(t *testing.T) {
			got, err := parseOfport(in)
			if err != nil {
				t.Fatalf("parseOfport(%q) returned an unexpected error: %v", in, err)
			}
			if got != want {
				t.Errorf("parseOfport(%q) = %q, want %q", in, got, want)
			}
		})
	}

	invalid := malformedCases("7")
	invalid["below -1"] = "-2"
	invalid["empty set"] = "[]"
	invalid["hexadecimal"] = "0x7"
	invalid["above 16 bits"] = "65536"
	invalid["above 32 bits"] = "4294967296"
	for name, in := range invalid {
		t.Run(name, func(t *testing.T) {
			if got, err := parseOfport(in); err == nil {
				t.Errorf("parseOfport(%q) = %q, want an error", in, got)
			}
		})
	}
}

func TestParsePort(t *testing.T) {
	valid := map[string]string{
		"1":     "1",
		"80":    "80",
		"0080":  "80",
		"65535": "65535",
	}
	for in, want := range valid {
		t.Run(in, func(t *testing.T) {
			got, err := parsePort(in)
			if err != nil {
				t.Fatalf("parsePort(%q) returned an unexpected error: %v", in, err)
			}
			if got != want {
				t.Errorf("parsePort(%q) = %q, want %q", in, got, want)
			}
		})
	}

	invalid := malformedCases("80")
	invalid["zero"] = "0"
	invalid["negative"] = "-1"
	invalid["above 16 bits"] = "65536"
	invalid["service name"] = "http"
	invalid["trace expression"] = "80 || tcp.dst==443"
	for name, in := range invalid {
		t.Run(name, func(t *testing.T) {
			if got, err := parsePort(in); err == nil {
				t.Errorf("parsePort(%q) = %q, want an error", in, got)
			}
		})
	}
}
