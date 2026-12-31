// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ops

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
)

type cancelOnCommitClient struct {
	transactMetricsClient
	cancel context.CancelFunc
}

func (c *cancelOnCommitClient) Connected() bool { return true }

func (c *cancelOnCommitClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	// The network stops after the server commits but before the client gets the UUID.
	c.cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.transactMetricsClient.Transact(ctx, ops...)
}

func TestInsertReturnsUUIDWhenNetworkStopsAfterCommit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const uuid = "fa19620d-c04b-4560-8349-9ef428be1c17"
	client := &cancelOnCommitClient{cancel: cancel}
	client.results = []ovsdb.OperationResult{{UUID: ovsdb.UUID{GoUUID: uuid}}}
	port := &nbdb.LogicalSwitchPort{UUID: buildNamedUUID()}
	ops := []ovsdb.Operation{{Op: ovsdb.OperationInsert, Table: nbdb.LogicalSwitchPortTable, UUIDName: port.UUID}}

	_, err := TransactAndCheckAndSetUUIDsWithContext(ctx, client, port, ops)
	require.ErrorIs(t, ctx.Err(), context.Canceled, "stop the network during the transaction")
	require.NoError(t, err, "wait for the committed insert's reply")
	require.Equal(t, uuid, port.UUID, "publish the inserted port's UUID")
}

type disconnectOnInsertClient struct {
	cancelOnCommitClient
	attempts int
}

func (c *disconnectOnInsertClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	c.attempts++
	if c.attempts == 1 {
		c.cancel()
		return nil, libovsdbclient.ErrNotConnected
	}
	return c.transactMetricsClient.Transact(ctx, ops...)
}

func TestInsertStopsRetryingWhenNetworkStopsDuringDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &disconnectOnInsertClient{}
	client.cancel = cancel
	client.results = []ovsdb.OperationResult{{UUID: ovsdb.UUID{GoUUID: "fa19620d-c04b-4560-8349-9ef428be1c17"}}}
	name := buildNamedUUID()
	port := &nbdb.LogicalSwitchPort{UUID: name}
	ops := []ovsdb.Operation{{Op: ovsdb.OperationInsert, Table: nbdb.LogicalSwitchPortTable, UUIDName: name}}

	_, err := TransactAndCheckAndSetUUIDsWithContext(ctx, client, port, ops)
	require.ErrorIs(t, err, context.Canceled, "stop waiting for reconnect when the network stops")
	require.Equal(t, 1, client.attempts, "do not retry a disconnected insert after shutdown")
	require.Equal(t, name, port.UUID, "a disconnected insert has no committed UUID")
}

type reconnectingInsertClient struct {
	transactMetricsClient
	cancel          context.CancelFunc
	connectedChecks int32
	checks          atomic.Int32
}

func (c *reconnectingInsertClient) Connected() bool {
	return c.checks.Add(1) <= c.connectedChecks
}

func (c *reconnectingInsertClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	c.cancel()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(2 * time.Second):
		return c.transactMetricsClient.Transact(ctx, ops...)
	}
}

func TestInsertCancelsInternalReconnectWait(t *testing.T) {
	for _, tc := range []struct {
		name            string
		connectedChecks int32
	}{
		{name: "disconnected before shutdown", connectedChecks: 1},
		{name: "disconnected after the first shutdown check", connectedChecks: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			client := &reconnectingInsertClient{cancel: cancel, connectedChecks: tc.connectedChecks}
			client.results = []ovsdb.OperationResult{{UUID: ovsdb.UUID{GoUUID: "fa19620d-c04b-4560-8349-9ef428be1c17"}}}
			name := buildNamedUUID()
			port := &nbdb.LogicalSwitchPort{UUID: name}
			ops := []ovsdb.Operation{{Op: ovsdb.OperationInsert, Table: nbdb.LogicalSwitchPortTable, UUIDName: name}}

			_, err := TransactAndCheckAndSetUUIDsWithContext(ctx, client, port, ops)
			require.ErrorIs(t, err, context.Canceled, "interrupt the client's reconnect wait")
			require.Equal(t, name, port.UUID, "do not submit the insert on reconnect")
		})
	}
}
