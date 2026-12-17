// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

// Package registry collects monitor definitions during package initialization.
package registry

import (
	"fmt"
	"slices"

	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/monitor/api"
)

var definitions []api.MonitorDefinition

// Register adds a monitor during package initialization. It panics if the
// name is already in use so a name filter selects at most one monitor.
// It returns true to allow package-level declarations using var _ = Register(...).
func Register(def api.MonitorDefinition) bool {
	for _, registered := range definitions {
		if registered.Name == def.Name {
			panic(fmt.Sprintf("duplicate monitor name %q", def.Name))
		}
	}
	def.Labels = slices.Clone(def.Labels)
	definitions = append(definitions, def)
	return true
}

// Monitors returns the registered monitors in registration order.
// Runners can filter the list and adjust labels without changing the registry.
func Monitors() []api.MonitorDefinition {
	defs := slices.Clone(definitions)
	for i := range defs {
		defs[i].Labels = slices.Clone(defs[i].Labels)
	}
	return defs
}
