// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package container

import (
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider/api"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider/engine/testcontext"
)

type ExternalWorkloads struct {
	*Engine
	primaryNetwork string
}

// NewExternalWorkloads runs external containers on engine. primaryNetwork is
// the network the containers use to reach the Nodes.
func NewExternalWorkloads(engine *Engine, primaryNetwork string) *ExternalWorkloads {
	return &ExternalWorkloads{Engine: engine, primaryNetwork: primaryNetwork}
}

func (w *ExternalWorkloads) PrimaryNetwork() (api.Network, error) {
	return w.GetNetwork(w.primaryNetwork)
}

func (w *ExternalWorkloads) WithTestContext(context *testcontext.TestContext) api.ExternalContainerContextProvider {
	return w.Engine.WithTestContext(context)
}
