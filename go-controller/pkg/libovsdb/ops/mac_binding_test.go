// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ops

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/onsi/gomega"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

type deleteAfterPredicateListClient struct {
	libovsdbclient.Client
	g *gomega.WithT
}

func (c *deleteAfterPredicateListClient) WhereCache(predicate any) libovsdbclient.ConditionalAPI {
	return &deleteAfterPredicateList{ConditionalAPI: c.Client.WhereCache(predicate), client: c}
}

type deleteAfterPredicateList struct {
	libovsdbclient.ConditionalAPI
	client *deleteAfterPredicateListClient
}

func (c *deleteAfterPredicateList) List(ctx context.Context, result any) error {
	if err := c.ConditionalAPI.List(ctx, result); err != nil {
		return err
	}
	bindings := *result.(*[]*nbdb.StaticMACBinding)
	c.client.g.Expect(bindings).To(gomega.HaveLen(1), "expected one binding before injected deletion")
	target := &nbdb.StaticMACBinding{UUID: bindings[0].UUID}
	deleteOps, err := c.client.Client.Where(target).Delete()
	c.client.g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to build injected delete")
	_, err = TransactAndCheck(c.client.Client, deleteOps)
	c.client.g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to execute injected delete")
	c.client.g.Eventually(func() error {
		return c.client.Client.Get(context.Background(), &nbdb.StaticMACBinding{UUID: target.UUID})
	}, 5*time.Second).Should(gomega.MatchError(libovsdbclient.ErrNotFound), "injected deletion did not reach the cache")
	return nil
}

func TestDeleteStaticMACBindingWithPredicate(t *testing.T) {
	for _, disappearing := range []bool{false, true} {
		name := "multiple matches"
		if disappearing {
			name = "match disappears after lookup"
		}
		t.Run(name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "failed to prepare test configuration")
			previous := config.Gateway.DisableUDNARPNDPFlood
			config.Gateway.DisableUDNARPNDPFlood = true
			t.Cleanup(func() { config.Gateway.DisableUDNARPNDPFlood = previous })
			const port = "test-port"
			first := &nbdb.StaticMACBinding{LogicalPort: port, IP: "10.0.0.1", MAC: "0a:00:00:00:00:01"}
			second := &nbdb.StaticMACBinding{LogicalPort: port, IP: "10.0.0.2", MAC: "0a:00:00:00:00:02"}
			other := &nbdb.StaticMACBinding{LogicalPort: port, IP: "10.0.0.3", MAC: "0a:00:00:00:00:03"}
			client, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{first, second, other}}, nil)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to create NB test harness")
			defer cleanup.Cleanup()
			deleteClient := client
			if disappearing {
				deleteClient = &deleteAfterPredicateListClient{Client: client, g: g}
			}
			predicate := func(binding *nbdb.StaticMACBinding) bool {
				return binding.IP == first.IP || (!disappearing && binding.IP == second.IP)
			}
			g.Expect(DeleteStaticMACBindingWithPredicate(deleteClient, predicate)).To(gomega.Succeed(), "failed to delete bindings by predicate")
			if disappearing {
				g.Eventually(client, 5*time.Second).Should(libovsdbtest.HaveDataIgnoringUUIDs(second, other), "disappearing match affected unrelated bindings")
			} else {
				g.Eventually(client, 5*time.Second).Should(libovsdbtest.HaveDataIgnoringUUIDs(other), "predicate deletion did not preserve the unrelated binding")
			}
		})
	}
}

// TestIsMacBindingControllerOwned covers the ownership predicate: a binding is
// owned only on a gateway router external port and only for a non-masquerade IP.
func TestIsMacBindingControllerOwned(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "failed to prepare test configuration")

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
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "failed to prepare test configuration")

	nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{}, nil)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to create NB test harness")
	defer cleanup.Cleanup()

	gwPort := types.GWRouterToExtSwitchPrefix + "GR_udnA_node1"
	masqIP := config.Gateway.MasqueradeIPs.V4HostMasqueradeIP.String()

	// Reject the entire batch before assigning UUIDs or writing any rows.
	pending := &nbdb.StaticMACBinding{LogicalPort: gwPort, IP: masqIP, MAC: "0a:00:00:00:00:01"}
	err = CreateOrUpdateStaticMacBinding(nbClient, pending, &nbdb.StaticMACBinding{
		LogicalPort: gwPort, IP: "10.0.0.10", MAC: "0a:00:00:00:00:01", OverrideDynamicMAC: true,
	})
	g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("managed by the MAC binding controller")), "expected rejection of a controller-owned binding")
	g.Expect(pending.UUID).To(gomega.BeEmpty(), "rejected batch assigned a UUID")
	g.Eventually(nbClient, 5*time.Second).Should(libovsdbtest.HaveEmptyData(), "expected no static MAC bindings")

	// Both gateway bindings are committed together and return their real UUIDs.
	masquerade := &nbdb.StaticMACBinding{
		LogicalPort: gwPort, IP: masqIP, MAC: "0a:00:00:00:00:02", OverrideDynamicMAC: true,
	}
	dummy := &nbdb.StaticMACBinding{
		LogicalPort: gwPort, IP: config.Gateway.MasqueradeIPs.V4DummyNextHopMasqueradeIP.String(), MAC: "0a:00:00:00:00:03", OverrideDynamicMAC: true,
	}
	g.Expect(CreateOrUpdateStaticMacBinding(nbClient, masquerade, dummy)).To(gomega.Succeed(), "failed to create gateway bindings")
	g.Eventually(nbClient, 5*time.Second).Should(libovsdbtest.HaveDataIgnoringUUIDs(masquerade, dummy), "gateway bindings were not created")
	g.Expect(ovsdb.IsValidUUID(masquerade.UUID)).To(gomega.BeTrue(), "masquerade binding has no valid UUID")
	g.Expect(ovsdb.IsValidUUID(dummy.UUID)).To(gomega.BeTrue(), "dummy binding has no valid UUID")
	g.Expect(DeleteStaticMacBindings(nbClient, masquerade, dummy)).To(gomega.Succeed(), "failed to delete gateway bindings")
	g.Eventually(nbClient, 5*time.Second).Should(libovsdbtest.HaveEmptyData(), "expected no static MAC bindings")
}

// TestStaticMACBindingOperationsOnPopulatedPort verifies that missing gateway
// bindings never match node-IP bindings through the port-only client index.
func TestStaticMACBindingOperationsOnPopulatedPort(t *testing.T) {
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d node bindings", count), func(t *testing.T) {
			g := gomega.NewWithT(t)
			g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "failed to prepare test configuration")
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
			g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to create NB test harness")
			t.Cleanup(cleanup.Cleanup)

			// An absent pair must not delete another IP on the port or the same IP on another port.
			g.Expect(DeleteStaticMacBindings(nbClient, &nbdb.StaticMACBinding{LogicalPort: port, IP: ip})).To(gomega.Succeed(), "failed to delete absent binding")
			g.Eventually(nbClient, 5*time.Second).Should(libovsdbtest.HaveDataIgnoringUUIDs(initial), "unrelated bindings changed")

			binding := &nbdb.StaticMACBinding{LogicalPort: port, IP: ip, MAC: "0a:00:00:00:00:03", OverrideDynamicMAC: true}
			masquerade := &nbdb.StaticMACBinding{LogicalPort: port, IP: masqIP, MAC: "0a:00:00:00:00:05", OverrideDynamicMAC: true}
			g.Expect(CreateOrUpdateStaticMacBinding(nbClient, binding, masquerade)).To(gomega.Succeed(), "failed to create bindings on populated port")
			expected := append(append([]libovsdbtest.TestData{}, initial...), binding.DeepCopy(), masquerade.DeepCopy())
			g.Eventually(nbClient, 5*time.Second).Should(libovsdbtest.HaveDataIgnoringUUIDs(expected), "bindings differ after create or update")
			g.Expect(ovsdb.IsValidUUID(binding.UUID)).To(gomega.BeTrue(), "binding has no valid UUID")
			g.Expect(ovsdb.IsValidUUID(masquerade.UUID)).To(gomega.BeTrue(), "masquerade binding has no valid UUID")

			// Match the existing update semantics: omitted strings are preserved, but false booleans are written.
			partial := &nbdb.StaticMACBinding{LogicalPort: port, IP: ip, MAC: "0a:00:00:00:00:04"}
			g.Expect(CreateOrUpdateStaticMacBinding(nbClient, partial)).To(gomega.Succeed(), "failed to apply partial binding update")
			binding.MAC = partial.MAC
			binding.OverrideDynamicMAC = false
			expected[len(initial)] = binding.DeepCopy()
			g.Eventually(nbClient, 5*time.Second).Should(libovsdbtest.HaveDataIgnoringUUIDs(expected), "bindings differ after create or update")
			g.Expect(partial.UUID).To(gomega.Equal(binding.UUID), "partial update returned a different UUID")

			// A UUID-only partial update must preserve the omitted logical port and IP.
			partial = &nbdb.StaticMACBinding{UUID: binding.UUID, MAC: "0a:00:00:00:00:06"}
			g.Expect(CreateOrUpdateStaticMacBinding(nbClient, partial)).To(gomega.Succeed(), "failed to apply partial binding update")
			binding.MAC = partial.MAC
			expected[len(initial)] = binding.DeepCopy()
			g.Eventually(nbClient, 5*time.Second).Should(libovsdbtest.HaveDataIgnoringUUIDs(expected), "bindings differ after create or update")
			g.Expect(partial).To(gomega.Equal(&nbdb.StaticMACBinding{UUID: binding.UUID, MAC: binding.MAC}), "UUID-only update changed the input")

			// Gateway cleanup deletes both pairs together while retaining the node-IP bindings.
			deleteBinding := &nbdb.StaticMACBinding{LogicalPort: port, IP: ip}
			deleteMasquerade := &nbdb.StaticMACBinding{LogicalPort: port, IP: masqIP}
			g.Expect(DeleteStaticMacBindings(nbClient, deleteBinding, deleteMasquerade)).To(gomega.Succeed(), "failed to delete gateway bindings")
			g.Eventually(nbClient, 5*time.Second).Should(libovsdbtest.HaveDataIgnoringUUIDs(initial), "unrelated bindings changed")
			g.Expect(deleteBinding.UUID).To(gomega.BeEmpty(), "delete modified the binding input")
			g.Expect(deleteMasquerade.UUID).To(gomega.BeEmpty(), "delete modified the masquerade input")

			// Neither a deleted UUID with its old pair nor an absent pair may match the remaining rows.
			g.Expect(DeleteStaticMacBindings(nbClient, binding)).To(gomega.Succeed(), "failed to delete already-removed binding")
			g.Eventually(nbClient, 5*time.Second).Should(libovsdbtest.HaveDataIgnoringUUIDs(initial), "unrelated bindings changed")
			g.Expect(DeleteStaticMacBindings(nbClient, &nbdb.StaticMACBinding{LogicalPort: port, IP: ip})).To(gomega.Succeed(), "failed to delete absent binding")
			g.Eventually(nbClient, 5*time.Second).Should(libovsdbtest.HaveDataIgnoringUUIDs(initial), "unrelated bindings changed")
		})
	}
}

// TestStaticMACBindingUUIDPrecedence verifies that UUID selection wins over a
// conflicting pair. A non-gateway port lets these ordinary IPs pass the ownership guard.
func TestStaticMACBindingUUIDPrecedence(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "failed to prepare test configuration")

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
	g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to create NB test harness")
	t.Cleanup(cleanup.Cleanup)

	// An existing UUID selects the row even when the supplied pair is absent.
	relocated := binding.DeepCopy()
	relocated.IP = "10.0.0.3"
	relocated.MAC = "0a:00:00:00:00:03"
	g.Expect(CreateOrUpdateStaticMacBinding(nbClient, relocated)).To(gomega.Succeed(), "failed to update binding by UUID")
	g.Eventually(nbClient, 5*time.Second).Should(libovsdbtest.HaveDataExact(relocated, occupied), "bindings differ after UUID update or rejected conflict")
	g.Expect(relocated.UUID).To(gomega.Equal(binding.UUID), "UUID update selected a different row")

	// Moving the UUID-selected row to an occupied pair rejects the entire transaction.
	conflicting := relocated.DeepCopy()
	conflicting.IP = occupied.IP
	conflicting.MAC = "0a:00:00:00:00:04"
	before := conflicting.DeepCopy()
	err = CreateOrUpdateStaticMacBinding(nbClient, conflicting)
	var violation *ovsdb.ConstraintViolation
	g.Expect(errors.As(err, &violation)).To(gomega.BeTrue(), "expected a schema-index constraint violation, got %v", err)
	g.Eventually(nbClient, 5*time.Second).Should(libovsdbtest.HaveDataExact(relocated, occupied), "bindings differ after UUID update or rejected conflict")
	g.Expect(conflicting).To(gomega.Equal(before), "operation modified the input binding")

	// Delete chooses that same UUID and preserves the row matching the supplied pair.
	g.Expect(DeleteStaticMacBindings(nbClient, conflicting)).To(gomega.Succeed(), "failed to delete binding by UUID")
	g.Eventually(nbClient, 5*time.Second).Should(libovsdbtest.HaveDataExact(occupied), "UUID deletion affected the other binding")
	g.Expect(conflicting).To(gomega.Equal(before), "operation modified the input binding")
}
