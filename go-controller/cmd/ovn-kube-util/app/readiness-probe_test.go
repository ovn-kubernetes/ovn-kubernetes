// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

func TestCheckCNIReadinessMissingConfig(t *testing.T) {
	for _, mode := range []string{types.NodeModeFull, types.NodeModeDPUHost} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("OVNKUBE_NODE_MODE", mode)

			err := checkCNIReadiness(filepath.Join(dir, "missing.conf"), dir)
			require.ErrorIs(t, err, fs.ErrNotExist, "missing CNI config should prevent readiness")
			require.ErrorContains(t, err, "reading CNI configuration", "the error should identify the missing config")
		})
	}
}

func TestCheckCNIReadinessMissingPlugin(t *testing.T) {
	dir := t.TempDir()
	confFile := filepath.Join(dir, "cni.conf")
	t.Setenv("OVNKUBE_NODE_MODE", types.NodeModeDPUHost)

	require.NoError(t, os.WriteFile(confFile, []byte("{}"), 0o600), "failed to write CNI config")
	err := checkCNIReadiness(confFile, dir)
	require.ErrorContains(t, err, "CNI STATUS failed", "a config file alone must not make a DPU host ready")
	require.ErrorContains(t, err, "no such file or directory", "the error should identify the missing plugin")
}

func TestCheckCNIReadinessStatus(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       string
		response   string
		wantErrMsg string
	}{
		{name: "ready"},
		{name: "explicit full mode", mode: types.NodeModeFull},
		{name: "DPU host ready", mode: types.NodeModeDPUHost},
		{
			name:     "server not ready",
			response: "printf '%s' '{\"code\":50,\"msg\":\"DPU is not ready\"}'; exit 1",
		},
		{
			name:     "DPU host server not ready",
			mode:     types.NodeModeDPUHost,
			response: "printf '%s' '{\"code\":50,\"msg\":\"DPU is not ready\"}'; exit 1",
		},
		{
			name:       "plugin error",
			response:   "printf '%s' '{\"code\":999,\"msg\":\"CNI unavailable\"}'; exit 1",
			wantErrMsg: "CNI unavailable",
		},
		{
			name:       "DPU host connection refused",
			mode:       types.NodeModeDPUHost,
			response:   "printf '%s' '{\"code\":999,\"msg\":\"failed to send CNI request: connection refused\"}'; exit 1",
			wantErrMsg: "connection refused",
		},
		{
			name:       "invalid configuration",
			response:   "printf '%s' '{\"code\":6,\"msg\":\"error parsing configuration\"}'; exit 1",
			wantErrMsg: "error parsing configuration",
		},
		{
			name:       "DPU host timeout",
			mode:       types.NodeModeDPUHost,
			response:   "exec sleep 30",
			wantErrMsg: "CNI STATUS timed out",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OVNKUBE_NODE_MODE", tc.mode)
			dir := t.TempDir()
			confFile := filepath.Join(dir, "cni.conf")
			const conf = `{"cniVersion":"1.1.0","name":"ovn-kubernetes","type":"ovn-k8s-cni-overlay"}`
			require.NoError(t, os.WriteFile(confFile, []byte(conf), 0o600), "failed to write CNI config")

			request := filepath.Join(dir, "request")
			t.Setenv("CNI_COMMAND", "ADD")
			t.Setenv("OVN_TEST_CNI_REQUEST", request)

			plugin := `#!/bin/sh
set -eu
{ printf '%s\n' "$CNI_COMMAND" "$CNI_PATH"; cat; } > "$OVN_TEST_CNI_REQUEST"
` + tc.response + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "ovn-k8s-cni-overlay"), []byte(plugin), 0o700), "failed to write fake CNI plugin")

			err := checkCNIReadiness(confFile, dir)
			if tc.wantErrMsg == "" {
				require.NoError(t, err, "a responding CNI plugin should be ready")
			} else {
				require.ErrorContains(t, err, tc.wantErrMsg, "a CNI failure should prevent readiness")
			}

			got, err := os.ReadFile(request)
			require.NoError(t, err, "failed to read recorded CNI request")
			require.Equal(t, "STATUS\n"+dir+"\n"+conf, string(got), "the probe should send STATUS with the CNI config")
		})
	}
}
