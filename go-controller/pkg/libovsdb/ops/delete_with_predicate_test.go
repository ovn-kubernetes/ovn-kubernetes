// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ops

import (
	"context"
	"errors"
	"testing"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
)

var errCacheList = errors.New("cache list failed")

// cacheListFailingClient fails every predicate lookup while failList is set
// and counts transactions.
type cacheListFailingClient struct {
	libovsdbclient.Client
	failList  bool
	transacts int
}

func (c *cacheListFailingClient) WhereCache(predicate any) libovsdbclient.ConditionalAPI {
	if c.failList {
		return failingListAPI{c.Client.WhereCache(predicate)}
	}
	return c.Client.WhereCache(predicate)
}

func (c *cacheListFailingClient) Transact(ctx context.Context, operations ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	c.transacts++
	return c.Client.Transact(ctx, operations...)
}

type failingListAPI struct {
	libovsdbclient.ConditionalAPI
}

func (failingListAPI) List(context.Context, any) error {
	return errCacheList
}

func TestDeleteAddressSetsWithPredicateLookupError(t *testing.T) {
	nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{
		NBData: []libovsdbtest.TestData{&nbdb.AddressSet{UUID: "as-uuid", Name: "as1"}},
	}, nil)
	if err != nil {
		t.Fatalf("start NBDB test harness: %v", err)
	}
	t.Cleanup(cleanup.Cleanup)
	client := &cacheListFailingClient{Client: nbClient, failList: true}
	deleteAll := func() error {
		return DeleteAddressSetsWithPredicate(client, func(*nbdb.AddressSet) bool { return true })
	}

	// A failed lookup must reach the caller, so it can retry the delete.
	if err := deleteAll(); !errors.Is(err, errCacheList) {
		t.Fatalf("delete error = %v, want %v", err, errCacheList)
	}
	if client.transacts != 0 {
		t.Fatalf("delete ran %d transactions after a failed lookup", client.transacts)
	}
	var addressSets []nbdb.AddressSet
	if err := nbClient.List(context.Background(), &addressSets); err != nil || len(addressSets) != 1 {
		t.Fatalf("address sets after a failed delete = %d, %v, want 1", len(addressSets), err)
	}

	client.failList = false
	if err := deleteAll(); err != nil {
		t.Fatalf("delete: %v", err)
	}
	addressSets = nil
	if err := nbClient.List(context.Background(), &addressSets); err != nil || len(addressSets) != 0 {
		t.Fatalf("address sets after the delete = %d, %v, want 0", len(addressSets), err)
	}
}

func TestDeleteQoSesWithPredicateLookupError(t *testing.T) {
	// QoS is not a root table, so the row needs a switch that references it.
	nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{
		NBData: []libovsdbtest.TestData{
			&nbdb.QoS{UUID: "qos-uuid", Direction: nbdb.QoSDirectionToLport, Match: "ip4", Priority: 1},
			&nbdb.LogicalSwitch{UUID: "switch-uuid", Name: "switch1", QOSRules: []string{"qos-uuid"}},
		},
	}, nil)
	if err != nil {
		t.Fatalf("start NBDB test harness: %v", err)
	}
	t.Cleanup(cleanup.Cleanup)
	client := &cacheListFailingClient{Client: nbClient, failList: true}

	err = DeleteQoSesWithPredicate(client, func(*nbdb.QoS) bool { return true })
	if !errors.Is(err, errCacheList) {
		t.Fatalf("delete error = %v, want %v", err, errCacheList)
	}
	if client.transacts != 0 {
		t.Fatalf("delete ran %d transactions after a failed lookup", client.transacts)
	}
	var qoses []nbdb.QoS
	if err := nbClient.List(context.Background(), &qoses); err != nil || len(qoses) != 1 {
		t.Fatalf("QoSes after a failed delete = %d, %v, want 1", len(qoses), err)
	}
}
