// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package macbinding

import (
	"context"
	"testing"
	"time"

	"github.com/onsi/gomega"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/sbdb"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
)

// deleteAfterGetClient simulates a row disappearing between the controller's
// lookup and its construction of the update operation.
type deleteAfterGetClient struct {
	libovsdbclient.Client
	g *gomega.WithT
}

func (c *deleteAfterGetClient) Get(ctx context.Context, m model.Model) error {
	if err := c.Client.Get(ctx, m); err != nil {
		return err
	}
	deleteOps, err := c.Client.Where(m).Delete()
	c.g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to build injected delete")
	_, err = ops.TransactAndCheck(c.Client, deleteOps)
	c.g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to execute injected delete")
	c.g.Eventually(func() error { return c.Client.Get(context.Background(), m) }, 5*time.Second).Should(gomega.MatchError(libovsdbclient.ErrNotFound), "injected deletion did not reach the cache")
	return nil
}

func TestStaticBindingDisappearsBeforeUpdate(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "failed to prepare test configuration")
	previous := config.Gateway.DisableUDNARPNDPFlood
	config.Gateway.DisableUDNARPNDPFlood = true
	t.Cleanup(func() { config.Gateway.DisableUDNARPNDPFlood = previous })
	const port = "rtoe-GR_udnA_node1"
	target := &nbdb.StaticMACBinding{LogicalPort: port, IP: "10.0.0.1", MAC: nodeIPMAC1, OverrideDynamicMAC: true}
	other := &nbdb.StaticMACBinding{LogicalPort: port, IP: "10.0.0.2", MAC: nodeIPMAC2, OverrideDynamicMAC: true}
	client, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{NBData: []libovsdbtest.TestData{target, other}}, nil)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to create NB test harness")
	defer cleanup.Cleanup()
	c := newTestController()
	c.nbClient = &deleteAfterGetClient{Client: client, g: g}
	g.Expect(c.setStaticMacBindings(map[string]string{target.IP: nodeIPMAC3}, []string{port}, false)).To(gomega.Succeed(), "failed to update static binding")
	g.Eventually(client, 5*time.Second).Should(libovsdbtest.HaveDataIgnoringUUIDs(other), "static update affected the unrelated binding")
}

func TestDynamicBindingDisappearsBeforeUpdate(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "failed to prepare test configuration")
	previous := config.Gateway.DisableUDNARPNDPFlood
	config.Gateway.DisableUDNARPNDPFlood = true
	t.Cleanup(func() { config.Gateway.DisableUDNARPNDPFlood = previous })
	const port = "rtoe-GR_udnA_node1"
	const dp = "00000000-0000-0000-0000-000000000001"
	target := &sbdb.MACBinding{LogicalPort: port, IP: "10.0.0.1", MAC: nodeIPMAC1, Datapath: dp, Timestamp: 1}
	other := &sbdb.MACBinding{LogicalPort: port, IP: "10.0.0.2", MAC: nodeIPMAC2, Datapath: dp, Timestamp: 2}
	client, cleanup, err := libovsdbtest.NewSBTestHarness(libovsdbtest.TestSetup{SBData: []libovsdbtest.TestData{&sbdb.DatapathBinding{UUID: dp}, target, other}}, nil)
	g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to create SB test harness")
	defer cleanup.Cleanup()
	c := newTestController()
	c.sbClient = &deleteAfterGetClient{Client: client, g: g}
	g.Expect(c.setDynamicMacBindings(map[string]macTimestamp{target.IP: {mac: nodeIPMAC3, timestamp: 3}}, map[string]string{port: dp})).To(gomega.Succeed(), "failed to update dynamic binding")
	var bindings []*sbdb.MACBinding
	g.Eventually(func() []*sbdb.MACBinding {
		g.Expect(client.List(context.Background(), &bindings)).To(gomega.Succeed(), "failed to list dynamic bindings")
		return bindings
	}, 5*time.Second).Should(gomega.HaveLen(1), "expected only the unrelated binding to remain")
	g.Expect(bindings[0].IP).To(gomega.Equal(other.IP), "dynamic update selected the wrong binding")
	g.Expect(bindings[0].MAC).To(gomega.Equal(other.MAC), "dynamic update changed the unrelated MAC")
	g.Expect(bindings[0].Timestamp).To(gomega.Equal(other.Timestamp), "dynamic update changed the unrelated timestamp")
}
