// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ops

import (
	"fmt"
	"testing"
	"time"

	"github.com/onsi/gomega"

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

	// A controller-owned binding (gateway external port, non-masquerade IP) is rejected.
	err = CreateOrUpdateStaticMacBinding(nbClient, &nbdb.StaticMACBinding{
		LogicalPort: gwPort, IP: "10.0.0.10", MAC: "0a:00:00:00:00:01", OverrideDynamicMAC: true,
	})
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("managed by the MAC binding controller")))

	// The gateway's own masquerade binding on the same port is written.
	g.Expect(CreateOrUpdateStaticMacBinding(nbClient, &nbdb.StaticMACBinding{
		LogicalPort: gwPort, IP: masqIP, MAC: "0a:00:00:00:00:02", OverrideDynamicMAC: true,
	})).To(gomega.Succeed())
	g.Eventually(nbClient).Should(libovsdbtest.HaveDataIgnoringUUIDs(
		&nbdb.StaticMACBinding{LogicalPort: gwPort, IP: masqIP, MAC: "0a:00:00:00:00:02", OverrideDynamicMAC: true},
	))
}

// TestStaticMACBindingOperationsOnPopulatedPort checks that missing gateway
// bindings do not match node-IP bindings sharing their logical port.
func TestStaticMACBindingOperationsOnPopulatedPort(t *testing.T) {
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d node bindings", count), func(t *testing.T) {
			g := gomega.NewWithT(t)
			previous := config.Gateway.DisableUDNARPNDPFlood
			t.Cleanup(func() { config.Gateway.DisableUDNARPNDPFlood = previous })
			g.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
			// Keep enabled to catch regressions if flag-gated port indexes return.
			config.Gateway.DisableUDNARPNDPFlood = true

			port := types.GWRouterToExtSwitchPrefix + "GR_udnA_node1"
			ip := config.Gateway.MasqueradeIPs.V4DummyNextHopMasqueradeIP.String()
			initial := []libovsdbtest.TestData{
				&nbdb.StaticMACBinding{LogicalPort: port + "_other", IP: ip, MAC: "0a:00:00:00:00:01"},
			}
			for i := range count {
				initial = append(initial, &nbdb.StaticMACBinding{
					LogicalPort: port, IP: fmt.Sprintf("192.0.2.%d", i+1), MAC: "0a:00:00:00:00:02", OverrideDynamicMAC: true,
				})
			}
			nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: initial}, nil)
			g.Expect(err).NotTo(gomega.HaveOccurred())
			t.Cleanup(cleanup.Cleanup)

			// Deleting an absent pair must preserve every existing binding.
			g.Expect(DeleteStaticMacBindings(nbClient, &nbdb.StaticMACBinding{LogicalPort: port, IP: ip})).To(gomega.Succeed())
			g.Eventually(nbClient).Should(libovsdbtest.HaveDataIgnoringUUIDs(initial))

			binding := &nbdb.StaticMACBinding{LogicalPort: port, IP: ip, MAC: "0a:00:00:00:00:03", OverrideDynamicMAC: true}
			g.Expect(CreateOrUpdateStaticMacBinding(nbClient, binding)).To(gomega.Succeed())
			expected := append(append([]libovsdbtest.TestData{}, initial...), binding.DeepCopy())
			g.Eventually(nbClient).Should(libovsdbtest.HaveDataIgnoringUUIDs(expected))

			binding.MAC = "0a:00:00:00:00:04"
			g.Expect(CreateOrUpdateStaticMacBinding(nbClient, binding)).To(gomega.Succeed())
			expected[len(initial)] = binding.DeepCopy()
			g.Eventually(nbClient).Should(libovsdbtest.HaveDataIgnoringUUIDs(expected))

			g.Expect(DeleteStaticMacBindings(nbClient, &nbdb.StaticMACBinding{LogicalPort: port, IP: ip})).To(gomega.Succeed())
			g.Eventually(nbClient).Should(libovsdbtest.HaveDataIgnoringUUIDs(initial))
		})
	}
}

func TestDeleteStaticMACBindingWithPredicate(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "prepare the MAC binding test configuration")
	keep := &nbdb.StaticMACBinding{LogicalPort: "rtos-node2", IP: "10.0.0.3", MAC: "0a:00:00:00:00:03"}
	nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{
		&nbdb.StaticMACBinding{LogicalPort: "rtos-node1", IP: "10.0.0.3", MAC: "0a:00:00:00:00:03"},
		&nbdb.StaticMACBinding{LogicalPort: "rtos-node1", IP: "fd00::3", MAC: "0a:00:00:00:00:04"},
		keep,
	}}, nil)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "seed two ports with static MAC bindings")
	t.Cleanup(cleanup.Cleanup)

	g.Expect(DeleteStaticMACBindingWithPredicate(nbClient, func(binding *nbdb.StaticMACBinding) bool {
		return binding.LogicalPort == "rtos-node1"
	})).To(gomega.Succeed(), "delete both bindings on node1")
	g.Eventually(nbClient, 3*time.Second).Should(libovsdbtest.HaveDataIgnoringUUIDs(keep), "only node2's binding should remain")
}
