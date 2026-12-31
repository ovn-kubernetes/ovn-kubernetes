// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

// Package base composes an infrastructure provider from its parts and
// implements the provider behavior that only needs Kubernetes access.
package base

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/allocators"
	deploymentconfigapi "github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig/api"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider/api"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider/engine/testcontext"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/kubernetes/test/e2e/framework"
)

// NodeAccess runs commands on Nodes and looks up their network interfaces,
// for example to attach an underlay network to the OVS bridge.
type NodeAccess interface {
	ExecK8NodeCommand(nodeName string, cmd []string) (string, error)
	GetK8NodeNetworkInterface(instance string, network api.Network) (api.NetworkInterface, error)
}

// NodeInfrastructure embeds api.NodeInfrastructure, so every composed provider
// runs the node shutdown/startup spec. An implementation must really stop and
// start Nodes: the spec does not skip a provider that cannot.
type NodeInfrastructure interface {
	api.NodeInfrastructure
	PreloadImages(images []deploymentconfigapi.ImageConfig)
	UnderlayNetwork(name string) (api.Network, error)
}

// ExternalWorkloads owns the networks of external test endpoints, including
// the primary network they use to reach the Nodes.
type ExternalWorkloads interface {
	api.ExternalContainerProvider
	PrimaryNetwork() (api.Network, error)
	// WithTestContext returns operations that clean up after themselves at
	// the end of the test that owns context.
	WithTestContext(context *testcontext.TestContext) api.ExternalContainerContextProvider
}

// Provider embeds its parts, so each method must belong to exactly one part:
// a method declared by two parts is ambiguous, and Provider would no longer
// implement api.Provider.
type Provider struct {
	NodeAccess
	NodeInfrastructure
	ExternalWorkloads
	name string
}

var _ api.Provider = &Provider{}

// New builds a provider named name from its three parts.
func New(name string, nodeAccess NodeAccess, nodeInfrastructure NodeInfrastructure, externalWorkloads ExternalWorkloads) *Provider {
	return &Provider{
		NodeAccess:         nodeAccess,
		NodeInfrastructure: nodeInfrastructure,
		ExternalWorkloads:  externalWorkloads,
		name:               name,
	}
}

func (p Provider) Name() string {
	return p.name
}

func (p Provider) NewTestContext() api.Context {
	context := &testcontext.TestContext{}
	ginkgo.DeferCleanup(context.CleanUp)
	return &Context{
		TestContext:                      context,
		ExternalContainerContextProvider: p.WithTestContext(context),
		nodeAccess:                       p.NodeAccess,
		nodeInfrastructure:               p.NodeInfrastructure,
	}
}

func (Provider) GetDefaultTimeoutContext() *framework.TimeoutContext {
	return framework.NewTimeoutContext()
}

func (Provider) GetK8HostPort(f *framework.Framework, cleanup api.ContextCleanUp) uint16 {
	// Cap below 10250 (kubelet default) and the ephemeral range (ip_local_port_range).
	port, err := allocators.AllocateHostPort(f, cleanup, 1024, 10249)
	framework.ExpectNoError(err)
	return port
}

func (Provider) InfrastructureNetworkExclusions() (ipv4, ipv6 sets.Set[string]) {
	return nil, nil
}
