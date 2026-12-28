// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"path/filepath"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/kubernetes/test/e2e/framework"

	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig"
	deploymentkind "github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig/configs/kind"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider"
	infraproviderkind "github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider/providers/kind"
)

// buildConfig keeps the monitors, e2e framework and kubectl on the same cluster.
func buildConfig(path string) (*rest.Config, error) {
	// The collector changes directories after loading the configuration.
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolving kubeconfig path: %w", err)
	}
	config, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		return nil, fmt.Errorf("loading kubeconfig %q: %w", path, err)
	}
	if err := os.Setenv(clientcmd.RecommendedConfigPathEnvVar, path); err != nil {
		return nil, fmt.Errorf("setting KUBECONFIG: %w", err)
	}
	framework.TestContext.KubeConfig = path
	framework.TestContext.VerifyServiceAccount = true
	infraprovider.Set(infraproviderkind.New())
	deploymentconfig.Set(deploymentkind.New(config))
	return config, nil
}
