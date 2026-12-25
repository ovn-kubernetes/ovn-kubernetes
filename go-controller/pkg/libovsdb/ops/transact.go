// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ops

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"

	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
)

const transactRetryInterval = 200 * time.Millisecond

// TransactWithRetry will attempt a transaction several times if it receives an error indicating that the client
// was not connected when the transaction occurred.
func TransactWithRetry(ctx context.Context, c client.Client, ops []ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	var results []ovsdb.OperationResult
	resultErr := wait.PollUntilContextCancel(ctx, transactRetryInterval, true, func(ctx context.Context) (bool, error) {
		var err error
		results, err = c.Transact(ctx, ops...)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, client.ErrNotConnected) {
			klog.V(5).Infof("Unable to execute transaction: %+v. Client is disconnected, will retry...", ops)
			return false, nil
		}
		return false, err
	})
	return results, resultErr
}

func TransactAndCheck(c client.Client, ops []ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	return TransactAndCheckWithContext(context.Background(), c, ops)
}

// TransactAndCheckWithContext transacts ops and checks their results, honoring
// caller cancellation and limiting the transaction to OVSDBTxnTimeout.
// Cancellation does not roll back a transaction that has already committed.
func TransactAndCheckWithContext(ctx context.Context, c client.Client, ops []ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ops) <= 0 {
		return []ovsdb.OperationResult{{}}, nil
	}

	klog.V(5).Infof("Configuring OVN: %+v", ops)

	db := c.Schema().Name
	metricTxnOps.WithLabelValues(db).Observe(float64(len(ops)))
	start := time.Now()
	result := txnResultSuccess
	defer func() {
		metricTxnDuration.WithLabelValues(db, result).Observe(time.Since(start).Seconds())
	}()

	ctx, cancel := context.WithTimeout(ctx, config.Default.OVSDBTxnTimeout)
	defer cancel()

	results, err := TransactWithRetry(ctx, c, ops)
	if err != nil {
		result = txnResultError
		return nil, fmt.Errorf("error in transact with ops %+v: %w", ops, err)
	}

	opErrors, err := ovsdb.CheckOperationResults(results, ops)
	if err != nil {
		result = txnResultError
		return nil, fmt.Errorf("error in transact with ops %+v results %+v and errors %+v: %w", ops, results, opErrors, err)
	}

	return results, nil
}

// TransactAndCheckAndSetUUIDs transacts the given ops against client and returns
// results if no error occurred or an error otherwise. It sets the real uuids for
// the passed models if they were inserted and have a named-uuid (as built by
// BuildNamedUUID)
func TransactAndCheckAndSetUUIDs(client client.Client, models interface{}, ops []ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	return transactAndSetUUIDs(context.Background(), client, models, ops)
}

// TransactAndCheckAndSetUUIDsWithContext stops retries on cancellation.
// A connected insert can still return its UUID until the transaction deadline.
func TransactAndCheckAndSetUUIDsWithContext(ctx context.Context, c client.Client, models interface{}, ops []ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	return transactAndSetUUIDs(ctx, insertClient{c}, models, ops)
}

type insertClient struct {
	client.Client
}

func (c insertClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	if !c.Connected() {
		return nil, client.ErrNotConnected
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Dropping a committed insert's reply would lose the port UUID. Keep
	// the transaction deadline, but let the outer retry loop handle shutdown.
	deadline, _ := ctx.Deadline()
	attempt, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()
	// libovsdb can enter its reconnect wait even after cancellation.
	// It holds the connection lock throughout an RPC. While draining,
	// check for a disconnect until the call returns or times out.
	stop := context.AfterFunc(ctx, func() {
		wait.UntilWithContext(attempt, func(context.Context) {
			if !c.Connected() {
				cancel()
			}
		}, 10*time.Millisecond)
	})
	defer stop()
	return c.Client.Transact(attempt, ops...)
}

func transactAndSetUUIDs(ctx context.Context, c client.Client, models interface{}, ops []ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	results, err := TransactAndCheckWithContext(ctx, c, ops)
	if err != nil {
		return nil, err
	}

	namedModelMap := map[string]model.Model{}
	_ = onModels(models, func(model interface{}) error {
		uuid := getUUID(model)
		if isNamedUUID(uuid) {
			namedModelMap[uuid] = model
		}
		return nil
	})

	if len(namedModelMap) == 0 {
		return results, nil
	}

	for i, op := range ops {
		if op.Op != ovsdb.OperationInsert {
			continue
		}

		if !isNamedUUID(op.UUIDName) {
			continue
		}

		if model, ok := namedModelMap[op.UUIDName]; ok {
			setUUID(model, results[i].UUID.GoUUID)
		}
	}

	return results, nil
}
