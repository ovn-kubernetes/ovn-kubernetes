// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/sbdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

// ChassisNodeNameExternalID is the external ID key for the owning Kubernetes
// Node name. A DPU chassis can have a different hostname.
const ChassisNodeNameExternalID = "k8s.ovn.org/node-name"

// ChassisOwnedByNode checks ownership, including remote chassis created before
// the explicit owner was recorded, using their Kubernetes node hostname.
func ChassisOwnedByNode(chassis *sbdb.Chassis, nodeName string) bool {
	if owner := chassis.ExternalIDs[ChassisNodeNameExternalID]; owner != "" {
		return owner == nodeName
	}
	return chassis.Hostname == nodeName
}

// chassisSnapshotOps prevents a cached ownership or zone-state check from being
// invalidated before the transaction commits.
func chassisSnapshotOps(sbClient libovsdbclient.Client, chassis *sbdb.Chassis) ([]ovsdb.Operation, error) {
	timeout := types.OVSDBWaitTimeout
	fields := []any{&chassis.UUID, &chassis.Name, &chassis.Hostname, &chassis.ExternalIDs}
	isRemote, hasZoneState := chassis.OtherConfig["is-remote"]
	if !hasZoneState {
		// OVSDB compares map entries as key-value pairs. Compare the whole
		// map to preserve the absent key on legacy rows.
		fields = append(fields, &chassis.OtherConfig)
	}
	ops, err := sbClient.WhereAll(chassis, model.Condition{Field: &chassis.UUID, Function: ovsdb.ConditionEqual, Value: chassis.UUID}).Wait(
		ovsdb.WaitConditionEqual, &timeout, chassis, fields...)
	if err != nil || !hasZoneState {
		return ops, err
	}

	// Libovsdb can reduce a cached match to just the UUID. Add the zone
	// condition to the generated wait so SBDB checks it at transaction time.
	zoneState := ovsdb.OvsMap{GoMap: map[any]any{"is-remote": isRemote}}
	ops[0].Where = append(ops[0].Where, ovsdb.NewCondition("other_config", ovsdb.ConditionIncludes, zoneState))
	return ops, nil
}

// ListChassis looks up all chassis from the cache
func ListChassis(sbClient libovsdbclient.Client) ([]*sbdb.Chassis, error) {
	ctx, cancel := context.WithTimeout(context.Background(), config.Default.OVSDBTxnTimeout)
	defer cancel()
	searchedChassis := []*sbdb.Chassis{}
	err := sbClient.List(ctx, &searchedChassis)
	return searchedChassis, err
}

// ListChassisPrivate looks up all chassis private models from the cache
func ListChassisPrivate(sbClient libovsdbclient.Client) ([]*sbdb.ChassisPrivate, error) {
	ctx, cancel := context.WithTimeout(context.Background(), config.Default.OVSDBTxnTimeout)
	defer cancel()
	found := []*sbdb.ChassisPrivate{}
	err := sbClient.List(ctx, &found)
	return found, err
}

// GetChassis looks up a chassis from the cache using the 'Name' column which is an indexed
// column.
func GetChassis(sbClient libovsdbclient.Client, chassis *sbdb.Chassis) (*sbdb.Chassis, error) {
	found := []*sbdb.Chassis{}
	opModel := operationModel{
		Model:          chassis,
		ExistingResult: &found,
		ErrNotFound:    true,
		BulkOp:         false,
	}

	m := newModelClient(sbClient)
	err := m.Lookup(opModel)
	if err != nil {
		return nil, err
	}

	return found[0], nil
}

// DeleteChassis deletes the provided chassis and associated private chassis
func DeleteChassis(sbClient libovsdbclient.Client, chassis ...*sbdb.Chassis) error {
	opModels := make([]operationModel, 0, len(chassis))
	for i := range chassis {
		foundChassis := []*sbdb.Chassis{}
		chassisPrivate := sbdb.ChassisPrivate{
			Name: chassis[i].Name,
		}
		chassisUUID := ""
		opModel := []operationModel{
			{
				Model:          chassis[i],
				ExistingResult: &foundChassis,
				ErrNotFound:    false,
				BulkOp:         false,
				DoAfter: func() {
					if len(foundChassis) > 0 {
						chassisPrivate.Name = foundChassis[0].Name
						chassisUUID = foundChassis[0].UUID
					}
				},
			},
			{
				Model:       &chassisPrivate,
				ErrNotFound: false,
				BulkOp:      false,
			},
			// IGMPGroup has a weak link to chassis, deleting multiple chassis may result in IGMP_Groups
			// with identical values on columns "address", "datapath", and "chassis", when "chassis" goes empty
			{
				Model: &sbdb.IGMPGroup{},
				ModelPredicate: func(group *sbdb.IGMPGroup) bool {
					return group.Chassis != nil && chassisUUID != "" && *group.Chassis == chassisUUID
				},
				ErrNotFound: false,
				BulkOp:      true,
			},
		}
		opModels = append(opModels, opModel...)
	}

	m := newModelClient(sbClient)
	err := m.Delete(opModels...)
	return err
}

type chassisPredicate func(*sbdb.Chassis) bool

// DeleteChassisWithPredicate looks up chassis from the cache based on a given
// predicate and deletes them as well as the associated private chassis
func DeleteChassisWithPredicate(sbClient libovsdbclient.Client, p chassisPredicate) error {
	foundChassis := []*sbdb.Chassis{}
	foundChassisNames := sets.NewString()
	foundChassisUUIDS := sets.NewString()
	opModels := []operationModel{
		{
			Model:          &sbdb.Chassis{},
			ModelPredicate: p,
			ExistingResult: &foundChassis,
			ErrNotFound:    false,
			BulkOp:         true,
			DoAfter: func() {
				for _, chassis := range foundChassis {
					foundChassisNames.Insert(chassis.Name)
					foundChassisUUIDS.Insert(chassis.UUID)
				}
			},
		},
		{
			Model:          &sbdb.ChassisPrivate{},
			ModelPredicate: func(item *sbdb.ChassisPrivate) bool { return foundChassisNames.Has(item.Name) },
			ErrNotFound:    false,
			BulkOp:         true,
		},
		// IGMPGroup has a weak link to chassis, deleting multiple chassis may result in IGMP_Groups
		// with identical values on columns "address", "datapath", and "chassis", when "chassis" goes empty
		{
			Model:          &sbdb.IGMPGroup{},
			ModelPredicate: func(group *sbdb.IGMPGroup) bool { return group.Chassis != nil && foundChassisUUIDS.Has(*group.Chassis) },
			ErrNotFound:    false,
			BulkOp:         true,
		},
	}
	m := newModelClient(sbClient)
	ops, err := m.DeleteOps(nil, opModels...)
	if err != nil {
		return err
	}
	var guards []ovsdb.Operation
	for _, chassis := range foundChassis {
		guard, err := chassisSnapshotOps(sbClient, chassis)
		if err != nil {
			return err
		}
		guards = append(guards, guard...)
	}
	_, err = TransactAndCheck(sbClient, append(guards, ops...))
	return err
}

// CreateOrUpdateChassis creates or updates a chassis and its encap records.
// The incoming chassis must identify its owning Kubernetes Node.
func CreateOrUpdateChassis(sbClient libovsdbclient.Client, chassis *sbdb.Chassis, encaps ...*sbdb.Encap) error {
	return createOrUpdateChassis(sbClient, chassis, nil, nil, encaps...)
}

// CreateOrUpdateNodeChassis updates an owned chassis or validates a new claim
// before reserving its name in the Southbound database.
func CreateOrUpdateNodeChassis(sbClient libovsdbclient.Client, chassis *sbdb.Chassis, validateNew func() error, encaps ...*sbdb.Encap) error {
	return createOrUpdateChassis(sbClient, chassis, nil, validateNew, encaps...)
}

// CreateOrUpdateLocalChassis permits adoption only for the configured controller
// node and the ID read from its local OVS instance. If a previous owner is
// recorded, ownerIsGone must confirm that the owner no longer exists.
func CreateOrUpdateLocalChassis(sbClient libovsdbclient.Client, chassis *sbdb.Chassis, localNodeName, localChassisID string, ownerIsGone func(string) (bool, error), validateNew func() error, encaps ...*sbdb.Encap) error {
	if localNodeName == "" || localChassisID == "" ||
		chassis.ExternalIDs[ChassisNodeNameExternalID] != localNodeName || chassis.Name != localChassisID ||
		chassis.OtherConfig["is-remote"] != "false" {
		return fmt.Errorf("chassis %q does not match the local node and OVS identity", chassis.Name)
	}
	canAdoptLocal := func(previousOwner string) (bool, error) {
		if previousOwner == "" {
			return true, nil
		}
		if ownerIsGone == nil {
			return false, nil
		}
		return ownerIsGone(previousOwner)
	}
	return createOrUpdateChassis(sbClient, chassis, canAdoptLocal, validateNew, encaps...)
}

func createOrUpdateChassis(sbClient libovsdbclient.Client, chassis *sbdb.Chassis, canAdoptLocal func(string) (bool, error), validateNew func() error, encaps ...*sbdb.Encap) error {
	owner := chassis.ExternalIDs[ChassisNodeNameExternalID]
	if owner == "" {
		return fmt.Errorf("chassis %q requires a node owner in external ID %q", chassis.Name, ChassisNodeNameExternalID)
	}

	var guards []ovsdb.Operation
	existing, err := GetChassis(sbClient, &sbdb.Chassis{Name: chassis.Name})
	switch {
	case errors.Is(err, libovsdbclient.ErrNotFound):
		if validateNew != nil {
			if err := validateNew(); err != nil {
				return err
			}
		}
		// Keep the name predicate even if the cache gains a matching row.
		// A chassis name is unique, so any match fails the wait.
		timeout := types.OVSDBWaitTimeout
		guards = []ovsdb.Operation{{
			Op:      ovsdb.OperationWait,
			Table:   sbdb.ChassisTable,
			Timeout: &timeout,
			Where:   []ovsdb.Condition{ovsdb.NewCondition("name", ovsdb.ConditionEqual, chassis.Name)},
			Columns: []string{"name"},
			Until:   string(ovsdb.WaitConditionNotEqual),
			Rows:    []ovsdb.Row{{"name": chassis.Name}},
		}}
	case err != nil:
		return err
	default:
		if !ChassisOwnedByNode(existing, owner) {
			previousOwner := existing.ExternalIDs[ChassisNodeNameExternalID]
			adoptLocal := false
			if canAdoptLocal != nil && !strings.EqualFold(existing.OtherConfig["is-remote"], "true") &&
				chassis.OtherConfig["is-remote"] == "false" {
				// Verify the owner from the same snapshot the transaction guards.
				adoptLocal, err = canAdoptLocal(previousOwner)
				if err != nil {
					return err
				}
			}
			if !adoptLocal {
				err = fmt.Errorf("chassis %q belongs to another node (owner %q, hostname %q), not %q", chassis.Name, previousOwner, existing.Hostname, owner)
				klog.Warning(err)
				return err
			}
		}
		guards, err = chassisSnapshotOps(sbClient, existing)
		if err != nil {
			return err
		}
	}
	m := newModelClient(sbClient)
	encapModels := make([]operationModel, 0, len(encaps))
	for _, encap := range encaps {
		encapModels = append(encapModels, operationModel{
			Model: encap,
			DoAfter: func() {
				chassis.Encaps = sets.New(append(chassis.Encaps, encap.UUID)...).UnsortedList()
			},
		})
	}
	created, ops, err := m.createOrUpdateOps(context.Background(), guards, encapModels...)
	if err != nil {
		return err
	}

	// Use the chassis lookup that authorized the write. If the checked row
	// disappears, the wait fails and a retry can validate a fresh claim.
	chassisModel := operationModel{
		Model:            chassis,
		OnModelMutations: []interface{}{&chassis.OtherConfig, &chassis.ExternalIDs},
		OnModelUpdates:   []interface{}{&chassis.Encaps},
	}
	if existing == nil {
		inserts, err := m.create(&chassisModel)
		if err != nil {
			return err
		}
		ops = append(ops, inserts...)
		created = append(created, chassis)
	} else {
		chassis.UUID = existing.UUID
		target := &sbdb.Chassis{UUID: existing.UUID}
		updates, err := m.update(target, &chassisModel)
		if err != nil {
			return err
		}
		mutations, err := m.mutate(target, &chassisModel, ovsdb.MutateOperationInsert)
		if err != nil {
			return err
		}
		ops = append(ops, updates...)
		ops = append(ops, mutations...)
	}
	_, err = TransactAndCheckAndSetUUIDs(sbClient, created, ops)
	return err
}
