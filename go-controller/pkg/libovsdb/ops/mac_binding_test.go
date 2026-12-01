// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ops

import (
	"errors"
	"fmt"
	"testing"

	"github.com/onsi/gomega"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

// TestIsMacBindingControllerOwned covers the ownership predicate: a binding is
// owned only on a gateway router external port and only for a non-masquerade IP.
func TestIsMacBindingControllerOwned(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())

	gwPort := types.GWRouterToExtSwitchPrefix + "GR_udnA_node1"
	masqIP := config.Gateway.MasqueradeIPs.V4HostMasqueradeIP.String()

	tests := []struct {
		name string
		port string
		ip   string
		want bool
	}{
		{"gateway external port, regular IP is owned", gwPort, "10.0.0.10", true},
		{"gateway external port, gateway masquerade IP is not owned", gwPort, masqIP, false},
		{"non-gateway port, regular IP is not owned", "some-other-port", "10.0.0.10", false},
		{"non-gateway port, masquerade IP is not owned", "some-other-port", masqIP, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			g.Expect(IsMacBindingControllerOwned(tt.port, tt.ip)).To(gomega.Equal(tt.want))
		})
	}
}

// TestCreateOrUpdateStaticMacBinding verifies the guard rejects controller-owned
// bindings (which must go through the MAC binding controller) while still writing
// the gateway's own masquerade bindings.
func TestCreateOrUpdateStaticMacBinding(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())

	nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{}, nil)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	defer cleanup.Cleanup()

	gwPort := types.GWRouterToExtSwitchPrefix + "GR_udnA_node1"
	masqIP := config.Gateway.MasqueradeIPs.V4HostMasqueradeIP.String()

	// Reject the entire batch before assigning UUIDs or writing any rows.
	pending := &nbdb.StaticMACBinding{LogicalPort: gwPort, IP: masqIP, MAC: "0a:00:00:00:00:01"}
	err = CreateOrUpdateStaticMacBinding(nbClient, pending, &nbdb.StaticMACBinding{
		LogicalPort: gwPort, IP: "10.0.0.10", MAC: "0a:00:00:00:00:01", OverrideDynamicMAC: true,
	})
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("managed by the MAC binding controller")))
	g.Expect(pending.UUID).To(gomega.BeEmpty())
	g.Eventually(nbClient).Should(libovsdbtest.HaveEmptyData())

	// Both gateway bindings are committed together and return their real UUIDs.
	masquerade := &nbdb.StaticMACBinding{
		LogicalPort: gwPort, IP: masqIP, MAC: "0a:00:00:00:00:02", OverrideDynamicMAC: true,
	}
	dummy := &nbdb.StaticMACBinding{
		LogicalPort: gwPort, IP: config.Gateway.MasqueradeIPs.V4DummyNextHopMasqueradeIP.String(), MAC: "0a:00:00:00:00:03", OverrideDynamicMAC: true,
	}
	g.Expect(CreateOrUpdateStaticMacBinding(nbClient, masquerade, dummy)).To(gomega.Succeed())
	g.Eventually(nbClient).Should(libovsdbtest.HaveDataIgnoringUUIDs(masquerade, dummy))
	g.Expect(ovsdb.IsValidUUID(masquerade.UUID)).To(gomega.BeTrue())
	g.Expect(ovsdb.IsValidUUID(dummy.UUID)).To(gomega.BeTrue())
	g.Expect(DeleteStaticMacBindings(nbClient, masquerade, dummy)).To(gomega.Succeed())
	g.Eventually(nbClient).Should(libovsdbtest.HaveEmptyData())
}

// TestStaticMACBindingOperationsOnPopulatedPort verifies that missing gateway
// bindings never match node-IP bindings through the port-only client index.
func TestStaticMACBindingOperationsOnPopulatedPort(t *testing.T) {
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d node bindings", count), func(t *testing.T) {
			g := gomega.NewWithT(t)
			g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
			previous := config.Gateway.DisableUDNARPNDPFlood
			config.Gateway.DisableUDNARPNDPFlood = true
			t.Cleanup(func() { config.Gateway.DisableUDNARPNDPFlood = previous })

			port := types.GWRouterToExtSwitchPrefix + "GR_udnA_node1"
			ip := config.Gateway.MasqueradeIPs.V4DummyNextHopMasqueradeIP.String()
			masqIP := config.Gateway.MasqueradeIPs.V4HostMasqueradeIP.String()
			initial := []libovsdbtest.TestData{
				&nbdb.StaticMACBinding{LogicalPort: port + "_other", IP: ip, MAC: "0a:00:00:00:00:01"},
			}
			for i := range count {
				initial = append(initial, &nbdb.StaticMACBinding{
					LogicalPort: port, IP: fmt.Sprintf("172.18.0.%d", i+4), MAC: "0a:00:00:00:00:02", OverrideDynamicMAC: true,
				})
			}
			nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: initial}, nil)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			t.Cleanup(cleanup.Cleanup)

			// An absent pair must not delete another IP on the port or the same IP on another port.
			g.Expect(DeleteStaticMacBindings(nbClient, &nbdb.StaticMACBinding{LogicalPort: port, IP: ip})).To(gomega.Succeed())
			g.Eventually(nbClient).Should(libovsdbtest.HaveDataIgnoringUUIDs(initial))

			binding := &nbdb.StaticMACBinding{LogicalPort: port, IP: ip, MAC: "0a:00:00:00:00:03", OverrideDynamicMAC: true}
			masquerade := &nbdb.StaticMACBinding{LogicalPort: port, IP: masqIP, MAC: "0a:00:00:00:00:05", OverrideDynamicMAC: true}
			g.Expect(CreateOrUpdateStaticMacBinding(nbClient, binding, masquerade)).To(gomega.Succeed())
			expected := append(append([]libovsdbtest.TestData{}, initial...), binding.DeepCopy(), masquerade.DeepCopy())
			g.Eventually(nbClient).Should(libovsdbtest.HaveDataIgnoringUUIDs(expected))
			g.Expect(ovsdb.IsValidUUID(binding.UUID)).To(gomega.BeTrue())
			g.Expect(ovsdb.IsValidUUID(masquerade.UUID)).To(gomega.BeTrue())

			// Match the existing update semantics: omitted strings are preserved, but false booleans are written.
			partial := &nbdb.StaticMACBinding{LogicalPort: port, IP: ip, MAC: "0a:00:00:00:00:04"}
			g.Expect(CreateOrUpdateStaticMacBinding(nbClient, partial)).To(gomega.Succeed())
			binding.MAC = partial.MAC
			binding.OverrideDynamicMAC = false
			expected[len(initial)] = binding.DeepCopy()
			g.Eventually(nbClient).Should(libovsdbtest.HaveDataIgnoringUUIDs(expected))
			g.Expect(partial.UUID).To(gomega.Equal(binding.UUID))

			// A UUID-only partial update must preserve the omitted logical port and IP.
			partial = &nbdb.StaticMACBinding{UUID: binding.UUID, MAC: "0a:00:00:00:00:06"}
			g.Expect(CreateOrUpdateStaticMacBinding(nbClient, partial)).To(gomega.Succeed())
			binding.MAC = partial.MAC
			expected[len(initial)] = binding.DeepCopy()
			g.Eventually(nbClient).Should(libovsdbtest.HaveDataIgnoringUUIDs(expected))
			g.Expect(partial).To(gomega.Equal(&nbdb.StaticMACBinding{UUID: binding.UUID, MAC: binding.MAC}))

			// Gateway cleanup deletes both pairs together while retaining the node-IP bindings.
			deleteBinding := &nbdb.StaticMACBinding{LogicalPort: port, IP: ip}
			deleteMasquerade := &nbdb.StaticMACBinding{LogicalPort: port, IP: masqIP}
			g.Expect(DeleteStaticMacBindings(nbClient, deleteBinding, deleteMasquerade)).To(gomega.Succeed())
			g.Eventually(nbClient).Should(libovsdbtest.HaveDataIgnoringUUIDs(initial))
			g.Expect(deleteBinding.UUID).To(gomega.BeEmpty())
			g.Expect(deleteMasquerade.UUID).To(gomega.BeEmpty())

			// Neither a deleted UUID with its old pair nor an absent pair may match the remaining rows.
			g.Expect(DeleteStaticMacBindings(nbClient, binding)).To(gomega.Succeed())
			g.Eventually(nbClient).Should(libovsdbtest.HaveDataIgnoringUUIDs(initial))
			g.Expect(DeleteStaticMacBindings(nbClient, &nbdb.StaticMACBinding{LogicalPort: port, IP: ip})).To(gomega.Succeed())
			g.Eventually(nbClient).Should(libovsdbtest.HaveDataIgnoringUUIDs(initial))
		})
	}
}

// TestStaticMACBindingUUIDPrecedence verifies that UUID selection wins over a
// conflicting pair. A non-gateway port lets these ordinary IPs pass the ownership guard.
func TestStaticMACBindingUUIDPrecedence(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())

	const port = "static-mac-binding-test"
	binding := &nbdb.StaticMACBinding{
		UUID: "00000000-0000-0000-0000-000000000001", LogicalPort: port,
		IP: "10.0.0.1", MAC: "0a:00:00:00:00:01", OverrideDynamicMAC: true,
	}
	occupied := &nbdb.StaticMACBinding{
		UUID: "00000000-0000-0000-0000-000000000002", LogicalPort: port,
		IP: "10.0.0.2", MAC: "0a:00:00:00:00:02", OverrideDynamicMAC: true,
	}
	nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{
		NBData: []libovsdbtest.TestData{binding.DeepCopy(), occupied.DeepCopy()},
	}, nil)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	t.Cleanup(cleanup.Cleanup)

	// An existing UUID selects the row even when the supplied pair is absent.
	relocated := binding.DeepCopy()
	relocated.IP = "10.0.0.3"
	relocated.MAC = "0a:00:00:00:00:03"
	g.Expect(CreateOrUpdateStaticMacBinding(nbClient, relocated)).To(gomega.Succeed())
	g.Eventually(nbClient).Should(libovsdbtest.HaveDataExact(relocated, occupied))
	g.Expect(relocated.UUID).To(gomega.Equal(binding.UUID))

	// Moving the UUID-selected row to an occupied pair rejects the entire transaction.
	conflicting := relocated.DeepCopy()
	conflicting.IP = occupied.IP
	conflicting.MAC = "0a:00:00:00:00:04"
	before := conflicting.DeepCopy()
	err = CreateOrUpdateStaticMacBinding(nbClient, conflicting)
	var violation *ovsdb.ConstraintViolation
	g.Expect(errors.As(err, &violation)).To(gomega.BeTrue(), "expected a schema-index constraint violation, got %v", err)
	g.Eventually(nbClient).Should(libovsdbtest.HaveDataExact(relocated, occupied))
	g.Expect(conflicting).To(gomega.Equal(before))

	// Delete chooses that same UUID and preserves the row matching the supplied pair.
	g.Expect(DeleteStaticMacBindings(nbClient, conflicting)).To(gomega.Succeed())
	g.Eventually(nbClient).Should(libovsdbtest.HaveDataExact(occupied))
	g.Expect(conflicting).To(gomega.Equal(before))
}
