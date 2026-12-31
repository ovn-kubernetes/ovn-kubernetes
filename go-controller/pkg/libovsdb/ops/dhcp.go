// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ops

import (
	"context"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
)

type DHCPOptionsPredicate func(*nbdb.DHCPOptions) bool

// CreateOrUpdateDhcpOptionsOps will configure logical switch port DHCPv4Options and DHCPv6Options fields with
// options at dhcpv4Options and dhcpv6Options arguments and create/update DHCPOptions objects that matches the
// pv4 and pv6 predicates. The missing DHCP options will default to nil in the LSP attributes.
func CreateOrUpdateDhcpOptionsOps(ctx context.Context, nbClient libovsdbclient.Client, ops []ovsdb.Operation, lsp *nbdb.LogicalSwitchPort, dhcpIPv4Options, dhcpIPv6Options *nbdb.DHCPOptions) ([]ovsdb.Operation, error) {
	opModels := []operationModel{}
	if dhcpIPv4Options != nil {
		opModel := operationModel{
			Model:          dhcpIPv4Options,
			OnModelUpdates: onModelUpdatesAllNonDefault(),
			DoAfter:        func() { lsp.Dhcpv4Options = &dhcpIPv4Options.UUID },
			ErrNotFound:    false,
			BulkOp:         false,
		}
		opModels = append(opModels, opModel)
	}
	if dhcpIPv6Options != nil {
		opModel := operationModel{
			Model:          dhcpIPv6Options,
			OnModelUpdates: onModelUpdatesAllNonDefault(),
			DoAfter:        func() { lsp.Dhcpv6Options = &dhcpIPv6Options.UUID },
			ErrNotFound:    false,
			BulkOp:         false,
		}
		opModels = append(opModels, opModel)
	}
	opModels = append(opModels, operationModel{
		Model: lsp,
		OnModelUpdates: []interface{}{
			&lsp.Dhcpv4Options,
			&lsp.Dhcpv6Options,
		},
		ErrNotFound: true,
		BulkOp:      false,
	})

	m := newModelClient(nbClient)
	_, ops, err := m.createOrUpdateOps(ctx, ops, opModels...)
	return ops, err
}

// CreateOrUpdateDhcpOptions applies DHCP options to the logical switch port.
func CreateOrUpdateDhcpOptions(ctx context.Context, nbClient libovsdbclient.Client, lsp *nbdb.LogicalSwitchPort, dhcpIPv4Options, dhcpIPv6Options *nbdb.DHCPOptions) error {
	ops, err := CreateOrUpdateDhcpOptionsOps(ctx, nbClient, nil, lsp, dhcpIPv4Options, dhcpIPv6Options)
	if err != nil {
		return err
	}
	_, err = TransactAndCheckWithContext(ctx, nbClient, ops)
	return err
}

func DeleteDHCPOptions(nbClient libovsdbclient.Client, dhcpOptions *nbdb.DHCPOptions) error {
	opModels := []operationModel{}
	opModel := operationModel{
		Model:       dhcpOptions,
		ErrNotFound: false,
		BulkOp:      true,
	}
	opModels = append(opModels, opModel)
	m := newModelClient(nbClient)
	return m.Delete(opModels...)

}

func DeleteDHCPOptionsWithPredicate(ctx context.Context, nbClient libovsdbclient.Client, p DHCPOptionsPredicate) error {
	m := newModelClient(nbClient)
	return m.DeleteWithContext(ctx, operationModel{
		Model:          &nbdb.DHCPOptions{},
		ModelPredicate: p,
		ErrNotFound:    false,
		BulkOp:         true,
	})
}
