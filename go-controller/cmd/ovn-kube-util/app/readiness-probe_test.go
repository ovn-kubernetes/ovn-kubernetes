// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckCNIReadinessMissingConfig(t *testing.T) {
	dir := t.TempDir()

	err := checkCNIReadiness(filepath.Join(dir, "missing.conf"), dir)
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.ErrorContains(t, err, "reading CNI configuration")
}

func TestCheckCNIReadinessStatus(t *testing.T) {
	for _, tc := range []struct {
		name       string
		response   string
		wantErrMsg string
	}{
		{name: "ready"},
		{
			name:       "plugin error",
			response:   "printf '%s' '{\"code\":50,\"msg\":\"CNI unavailable\"}'; exit 1",
			wantErrMsg: "CNI unavailable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			confFile := filepath.Join(dir, "cni.conf")
			const conf = `{"cniVersion":"1.1.0","name":"ovn-kubernetes","type":"ovn-k8s-cni-overlay"}`
			require.NoError(t, os.WriteFile(confFile, []byte(conf), 0o600))

			request := filepath.Join(dir, "request")
			t.Setenv("CNI_COMMAND", "ADD")
			t.Setenv("OVN_TEST_CNI_REQUEST", request)

			plugin := `#!/bin/sh
set -eu
{ printf '%s\n' "$CNI_COMMAND" "$CNI_PATH"; cat; } > "$OVN_TEST_CNI_REQUEST"
` + tc.response + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "ovn-k8s-cni-overlay"), []byte(plugin), 0o700))

			err := checkCNIReadiness(confFile, dir)
			if tc.wantErrMsg == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErrMsg)
			}

			got, err := os.ReadFile(request)
			require.NoError(t, err)
			require.Equal(t, "STATUS\n"+dir+"\n"+conf, string(got))
		})
	}
}
