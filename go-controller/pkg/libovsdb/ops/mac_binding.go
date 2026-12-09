// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

// IsMacBindingControllerOwned reports whether a static MAC binding for ip on
// the given logical port is one the node MAC binding controller manages: any
// binding on a gateway router external port other than the gateway's own
// masquerade IPs. The controller may reap any such binding it does not
// currently recognize, and CreateOrUpdateStaticMacBinding rejects any other
// component writing one there. This goes away with the MACBindingController
// (hopefully soon) or when ExternalIDs are supported on the Static_Mac_Binding
// table.
func IsMacBindingControllerOwned(port, ip string) bool {
	return strings.HasPrefix(port, types.GWRouterToExtSwitchPrefix) &&
		!config.IsGatewayStaticMACBindingIP(ip)
}

// getStaticMacBindingUUID resolves a binding by UUID, then by (logical port, IP).
// If neither matches, it returns an error wrapping libovsdbclient.ErrNotFound.
func getStaticMacBindingUUID(nbClient libovsdbclient.Client, smb *nbdb.StaticMACBinding) (string, error) {
	existing := *smb
	ctx, cancel := context.WithTimeout(context.Background(), config.Default.OVSDBTxnTimeout)
	defer cancel()
	if err := nbClient.Get(ctx, &existing); err != nil {
		return "", fmt.Errorf("unable to look up static MAC binding (UUID %q, port %q, IP %q): %w",
			smb.UUID, smb.LogicalPort, smb.IP, err)
	}
	return existing.UUID, nil
}

// CreateOrUpdateStaticMacBinding creates or updates bindings. Updates preserve
// omitted strings and always write boolean fields. A supplied UUID takes
// precedence over (logical port, IP) when selecting the row; non-empty strings
// can change its key. On success, the provided models receive their row UUIDs.
func CreateOrUpdateStaticMacBinding(nbClient libovsdbclient.Client, smbs ...*nbdb.StaticMACBinding) error {
	bindings := make([]*nbdb.StaticMACBinding, len(smbs))
	for i, smb := range smbs {
		if IsMacBindingControllerOwned(smb.LogicalPort, smb.IP) {
			return fmt.Errorf("program error: static MAC binding for IP %q on gateway port %q should be managed by the MAC binding controller",
				smb.IP, smb.LogicalPort)
		}
		bindings[i] = smb.DeepCopy()
	}
	var ops []ovsdb.Operation
	for _, smb := range bindings {
		// When (port, IP) is absent, Where(...).List() can fall back to
		// the nonunique port-only client index to match other bindings.
		// One match updates the wrong row; multiple matches fail the
		// operation. Use Get's UUID/schema indexes and write by UUID to
		// avoid this fallback.
		uuid, err := getStaticMacBindingUUID(nbClient, smb)
		var bindingOps []ovsdb.Operation
		switch {
		case errors.Is(err, libovsdbclient.ErrNotFound):
			if smb.UUID == "" {
				smb.UUID = buildNamedUUID()
			}
			bindingOps, err = nbClient.Create(smb)
		case err != nil:
			return err
		default:
			smb.UUID = uuid
			bindingOps, err = nbClient.Where(&nbdb.StaticMACBinding{UUID: uuid}).Update(smb)
		}
		if err != nil {
			return fmt.Errorf("unable to create or update static MAC binding (UUID %q, port %q, IP %q): %w",
				smb.UUID, smb.LogicalPort, smb.IP, err)
		}
		ops = append(ops, bindingOps...)
	}
	if _, err := TransactAndCheckAndSetUUIDs(nbClient, bindings, ops); err != nil {
		return fmt.Errorf("unable to create or update static MAC bindings: %w", err)
	}
	for i, smb := range bindings {
		smbs[i].UUID = smb.UUID
	}
	return nil
}

// DeleteStaticMacBindings deletes the provided static MAC bindings without
// modifying the models. A supplied UUID takes precedence over (logical port, IP).
func DeleteStaticMacBindings(nbClient libovsdbclient.Client, smbs ...*nbdb.StaticMACBinding) error {
	var ops []ovsdb.Operation
	for _, smb := range smbs {
		// Resolve the UUID first: a UUID-only delete cannot fall back
		// to the port-only index.
		uuid, err := getStaticMacBindingUUID(nbClient, smb)
		if errors.Is(err, libovsdbclient.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		bindingOps, err := nbClient.Where(&nbdb.StaticMACBinding{UUID: uuid}).Delete()
		if err != nil {
			return fmt.Errorf("unable to delete static MAC binding (UUID %q, port %q, IP %q): %w",
				uuid, smb.LogicalPort, smb.IP, err)
		}
		ops = append(ops, bindingOps...)
	}
	if _, err := TransactAndCheck(nbClient, ops); err != nil {
		return fmt.Errorf("unable to delete static MAC bindings: %w", err)
	}
	return nil
}

type staticMACBindingPredicate func(*nbdb.StaticMACBinding) bool

// DeleteStaticMACBindingWithPredicateOps returns ops to delete Static MAC entries matching the predicate
func DeleteStaticMACBindingWithPredicateOps(nbClient libovsdbclient.Client, ops []ovsdb.Operation, p staticMACBindingPredicate) ([]ovsdb.Operation, error) {
	found := []*nbdb.StaticMACBinding{}
	ctx, cancel := context.WithTimeout(context.Background(), config.Default.OVSDBTxnTimeout)
	defer cancel()
	if err := nbClient.WhereCache(p).List(ctx, &found); err != nil {
		return nil, fmt.Errorf("unable to list static MAC bindings: %w", err)
	}
	for _, binding := range found {
		// A row that disappeared after the predicate lookup must not cause a
		// delete of other bindings on the same port.
		deleteOps, err := nbClient.Where(&nbdb.StaticMACBinding{UUID: binding.UUID}).Delete()
		if err != nil {
			return nil, fmt.Errorf("unable to delete static MAC binding %q: %w", binding.UUID, err)
		}
		ops = append(ops, deleteOps...)
	}
	return ops, nil
}

// DeleteStaticMACBindingWithPredicate deletes a Static MAC entry for a logical port from the cache
func DeleteStaticMACBindingWithPredicate(nbClient libovsdbclient.Client, p staticMACBindingPredicate) error {
	ops, err := DeleteStaticMACBindingWithPredicateOps(nbClient, nil, p)
	if err != nil {
		return err
	}
	_, err = TransactAndCheck(nbClient, ops)
	return err
}
