// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ops

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/sbdb"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
)

func TestChassisSnapshotOtherConfig(t *testing.T) {
	for _, tt := range []struct {
		name        string
		before      map[string]string
		after       map[string]string
		wantBlocked bool
	}{
		{
			name:   "unrelated key changes with explicit zone state",
			before: map[string]string{"is-remote": "TRUE", "datapath-type": "system"},
			after:  map[string]string{"is-remote": "TRUE", "datapath-type": "netdev"},
		},
		{
			name:        "zone state changes",
			before:      map[string]string{"is-remote": "true"},
			after:       map[string]string{"is-remote": "false"},
			wantBlocked: true,
		},
		{
			name:        "explicit zone state is removed",
			before:      map[string]string{"is-remote": "true", "datapath-type": "system"},
			after:       map[string]string{"datapath-type": "system"},
			wantBlocked: true,
		},
		{
			name:        "zone state is added to legacy row",
			before:      map[string]string{"datapath-type": "system"},
			after:       map[string]string{"is-remote": "true", "datapath-type": "system"},
			wantBlocked: true,
		},
		{
			name:        "unrelated key changes on legacy row",
			before:      map[string]string{"datapath-type": "system"},
			after:       map[string]string{"datapath-type": "netdev"},
			wantBlocked: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			chassis := &sbdb.Chassis{Name: "chassis", Hostname: "node", OtherConfig: tt.before}
			sb, cleanup, err := libovsdbtest.NewSBTestHarness(libovsdbtest.TestSetup{SBData: []libovsdbtest.TestData{chassis}}, nil)
			if err != nil {
				t.Fatalf("start SBDB test harness: %v", err)
			}
			t.Cleanup(cleanup.Cleanup)

			snapshot, err := GetChassis(sb, chassis)
			if err != nil {
				t.Fatalf("read the initial chassis snapshot: %v", err)
			}
			guard, err := chassisSnapshotOps(sb, snapshot)
			if err != nil {
				t.Fatalf("build the chassis snapshot guard: %v", err)
			}
			if _, err := TransactAndCheck(sb, guard); err != nil {
				t.Fatalf("guard rejected the original row: %v", err)
			}

			changed := &sbdb.Chassis{UUID: snapshot.UUID, OtherConfig: tt.after}
			update, err := sb.Where(changed).Update(changed, &changed.OtherConfig)
			if err != nil {
				t.Fatalf("build the chassis OtherConfig update: %v", err)
			}
			if _, err := TransactAndCheck(sb, update); err != nil {
				t.Fatalf("commit the chassis OtherConfig update: %v", err)
			}

			_, err = TransactAndCheck(sb, guard)
			if (err != nil) != tt.wantBlocked {
				t.Fatalf("guard error = %v, want blocked = %t", err, tt.wantBlocked)
			}
		})
	}
}

func TestDeleteChassis(t *testing.T) {
	uuid := "b9998337-2498-4d1e-86e6-fc0417abb2f0"
	uuid2 := "b9998337-2498-4d1e-86e6-fc0417abb2f1"
	uuid3 := "b9998337-2498-4d1e-86e6-fc0417abb2f2"
	fakeDatapathUUID := "datapath-uuid"
	tests := []struct {
		desc             string
		chassis          *sbdb.Chassis
		chassisPredicate chassisPredicate
		initialDB        []libovsdbtest.TestData
		expectedDB       []libovsdbtest.TestData
	}{
		{
			desc:    "delete chassis and chassis private",
			chassis: &sbdb.Chassis{Name: "test"},
			initialDB: []libovsdbtest.TestData{
				&sbdb.Chassis{Name: "test"},
				&sbdb.ChassisPrivate{Name: "test"},
				&sbdb.Chassis{Name: "test2"},
				&sbdb.ChassisPrivate{Name: "test2"},
			},
			expectedDB: []libovsdbtest.TestData{
				&sbdb.Chassis{Name: "test2"},
				&sbdb.ChassisPrivate{Name: "test2"},
			},
		},
		{
			desc:    "delete chassis and igmp group by chassis UUID",
			chassis: &sbdb.Chassis{UUID: uuid},
			initialDB: []libovsdbtest.TestData{
				&sbdb.Chassis{UUID: uuid, Name: "test"},
				&sbdb.IGMPGroup{Address: "1.1.1.1", Chassis: &uuid, Datapath: &fakeDatapathUUID},
				&sbdb.IGMPGroup{Address: "1.1.1.2", Chassis: &uuid, Datapath: &fakeDatapathUUID},

				&sbdb.Chassis{UUID: uuid2, Name: "test2"},
				&sbdb.IGMPGroup{Chassis: &uuid2, Datapath: &fakeDatapathUUID},
			},
			expectedDB: []libovsdbtest.TestData{
				&sbdb.Chassis{UUID: uuid2, Name: "test2"},
				&sbdb.IGMPGroup{Chassis: &uuid2, Datapath: &fakeDatapathUUID},
			},
		},
		{
			desc:    "delete chassis and igmp group by chassis Name",
			chassis: &sbdb.Chassis{Name: "test"},
			initialDB: []libovsdbtest.TestData{
				&sbdb.Chassis{UUID: uuid, Name: "test"},
				&sbdb.IGMPGroup{Address: "1.1.1.1", Chassis: &uuid, Datapath: &fakeDatapathUUID},
				&sbdb.IGMPGroup{Address: "1.1.1.2", Chassis: &uuid, Datapath: &fakeDatapathUUID},

				&sbdb.Chassis{UUID: uuid2, Name: "test2"},
				&sbdb.IGMPGroup{Chassis: &uuid2, Datapath: &fakeDatapathUUID},
			},
			expectedDB: []libovsdbtest.TestData{
				&sbdb.Chassis{UUID: uuid2, Name: "test2"},
				&sbdb.IGMPGroup{Chassis: &uuid2, Datapath: &fakeDatapathUUID},
			},
		},
		{
			desc:    "delete chassis and chassis private by UUID",
			chassis: &sbdb.Chassis{UUID: uuid},
			initialDB: []libovsdbtest.TestData{
				&sbdb.Chassis{UUID: uuid, Name: "test"},
				&sbdb.ChassisPrivate{Name: "test"},
			},
			expectedDB: []libovsdbtest.TestData{},
		},
		{
			desc:    "delete chassis when chassis private and igmp group do not exist",
			chassis: &sbdb.Chassis{Name: "test"},
			initialDB: []libovsdbtest.TestData{
				&sbdb.Chassis{Name: "test"},
				&sbdb.Chassis{UUID: uuid2, Name: "test2"},
				&sbdb.ChassisPrivate{Name: "test2"},
				&sbdb.IGMPGroup{Chassis: &uuid2, Datapath: &fakeDatapathUUID},
			},
			expectedDB: []libovsdbtest.TestData{
				&sbdb.Chassis{UUID: uuid2, Name: "test2"},
				&sbdb.ChassisPrivate{Name: "test2"},
				&sbdb.IGMPGroup{Chassis: &uuid2, Datapath: &fakeDatapathUUID},
			},
		},
		{
			desc:    "delete chassis private when chassis does not exist",
			chassis: &sbdb.Chassis{Name: "test"},
			initialDB: []libovsdbtest.TestData{
				&sbdb.ChassisPrivate{Name: "test"},
				&sbdb.Chassis{Name: "test2"},
				&sbdb.ChassisPrivate{Name: "test2"},
			},
			expectedDB: []libovsdbtest.TestData{
				&sbdb.Chassis{Name: "test2"},
				&sbdb.ChassisPrivate{Name: "test2"},
			},
		},
		{
			desc:             "delete chassis and chassis private by predicate",
			chassisPredicate: func(c *sbdb.Chassis) bool { return c.Hostname == "testNode" },
			initialDB: []libovsdbtest.TestData{
				&sbdb.Chassis{Name: "test", Hostname: "testNode"},
				&sbdb.ChassisPrivate{Name: "test"},
				&sbdb.Chassis{Name: "test2", Hostname: "testNode"},
				&sbdb.ChassisPrivate{Name: "test2"},
				&sbdb.Chassis{Name: "test3", Hostname: "testNode3"},
				&sbdb.ChassisPrivate{Name: "test3"},
			},
			expectedDB: []libovsdbtest.TestData{
				&sbdb.Chassis{Name: "test3", Hostname: "testNode3"},
				&sbdb.ChassisPrivate{Name: "test3"},
			},
		},
		{
			desc:             "delete chassis and igmp group by predicate",
			chassisPredicate: func(c *sbdb.Chassis) bool { return c.Hostname == "testNode" },
			initialDB: []libovsdbtest.TestData{
				&sbdb.Chassis{UUID: uuid, Hostname: "testNode", Name: "test"},
				&sbdb.IGMPGroup{Address: "1.1.1.1", Chassis: &uuid, Datapath: &fakeDatapathUUID},
				&sbdb.IGMPGroup{Address: "1.1.1.2", Chassis: &uuid, Datapath: &fakeDatapathUUID},
				&sbdb.Chassis{UUID: uuid2, Hostname: "testNode", Name: "test2"},
				&sbdb.IGMPGroup{Chassis: &uuid2, Datapath: &fakeDatapathUUID},
				&sbdb.Chassis{UUID: uuid3, Hostname: "testNode3", Name: "test3"},
				&sbdb.IGMPGroup{Chassis: &uuid3, Datapath: &fakeDatapathUUID},
			},
			expectedDB: []libovsdbtest.TestData{
				&sbdb.Chassis{UUID: uuid3, Hostname: "testNode3", Name: "test3"},
				&sbdb.IGMPGroup{Chassis: &uuid3, Datapath: &fakeDatapathUUID},
			},
		},
		{
			desc:             "delete chassis by predicate when chassis private does not exist",
			chassisPredicate: func(c *sbdb.Chassis) bool { return c.Hostname == "testNode" },
			initialDB: []libovsdbtest.TestData{
				&sbdb.Chassis{Name: "test", Hostname: "testNode"},
			},
			expectedDB: []libovsdbtest.TestData{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			fakeDatapath := &sbdb.DatapathBinding{
				UUID: fakeDatapathUUID,
			}
			dbSetup := libovsdbtest.TestSetup{
				SBData: append(tt.initialDB, fakeDatapath),
			}
			sbClient, cleanup, err := libovsdbtest.NewSBTestHarness(dbSetup, nil)
			if err != nil {
				t.Fatalf("%s: failed to set up test harness: %v", tt.desc, err)
			}
			t.Cleanup(cleanup.Cleanup)

			if tt.chassis != nil {
				err = DeleteChassis(sbClient, tt.chassis)
			} else if tt.chassisPredicate != nil {
				err = DeleteChassisWithPredicate(sbClient, tt.chassisPredicate)
			}

			if err != nil {
				t.Fatal(fmt.Errorf("%s: got unexpected error: %v", tt.desc, err))
			}

			expectedDB := append(tt.expectedDB, fakeDatapath)
			matcher := libovsdbtest.HaveDataIgnoringUUIDs(expectedDB)
			match, err := matcher.Match(sbClient)
			if err != nil {
				t.Fatalf("%s: matcher error: %v", tt.desc, err)
			}
			if !match {
				t.Fatalf("%s: DB state did not match: %s", tt.desc, matcher.FailureMessage(sbClient))
			}
		})
	}
}

func TestCreateOrUpdateChassis(t *testing.T) {
	owner := map[string]string{ChassisNodeNameExternalID: "node-a"}
	uuid1 := "b9998337-2498-4d1e-86e6-fc0417abb2f0"
	uuid2 := "b9998337-2498-4d1e-86e6-fc0417abb2f1"
	uuid3 := "b9998337-2498-4d1e-86e6-fc0417abb2f2"
	tests := []struct {
		desc       string
		chassis    *sbdb.Chassis
		encaps     []*sbdb.Encap
		initialDB  []libovsdbtest.TestData
		expectedDB []libovsdbtest.TestData
	}{
		{
			desc:    "create new chassis with encap records",
			chassis: &sbdb.Chassis{Name: "test1", ExternalIDs: owner},
			encaps: []*sbdb.Encap{{ChassisName: "test1", IP: "10.0.0.10", Type: "geneve"},
				{ChassisName: "test1", IP: "10.0.0.11", Type: "geneve"}},
			initialDB: []libovsdbtest.TestData{},
			expectedDB: []libovsdbtest.TestData{
				&sbdb.Chassis{UUID: uuid1, Name: "test1", ExternalIDs: owner, Encaps: []string{uuid2, uuid3}},
				&sbdb.Encap{UUID: uuid2, ChassisName: "test1", IP: "10.0.0.10", Type: "geneve"},
				&sbdb.Encap{UUID: uuid3, ChassisName: "test1", IP: "10.0.0.11", Type: "geneve"},
			},
		},
		{
			desc:    "update chassis by inserting new encap record",
			chassis: &sbdb.Chassis{Name: "test2", ExternalIDs: owner},
			encaps: []*sbdb.Encap{{ChassisName: "test2", IP: "10.0.0.10", Type: "geneve"},
				{ChassisName: "test2", IP: "10.0.0.11", Type: "geneve"}},
			initialDB: []libovsdbtest.TestData{
				&sbdb.Chassis{UUID: uuid1, Name: "test2", ExternalIDs: owner, Encaps: []string{uuid2}},
				&sbdb.Encap{UUID: uuid2, ChassisName: "test2", IP: "10.0.0.10", Type: "geneve"},
			},
			expectedDB: []libovsdbtest.TestData{
				&sbdb.Chassis{UUID: uuid1, Name: "test2", ExternalIDs: owner, Encaps: []string{uuid2, uuid3}},
				&sbdb.Encap{UUID: uuid2, ChassisName: "test2", IP: "10.0.0.10", Type: "geneve"},
				&sbdb.Encap{UUID: uuid3, ChassisName: "test2", IP: "10.0.0.11", Type: "geneve"},
			},
		},
		{
			desc:    "update chassis by removing obsolete encap record",
			chassis: &sbdb.Chassis{Name: "test3", ExternalIDs: owner},
			encaps:  []*sbdb.Encap{{ChassisName: "test3", IP: "10.0.0.11", Type: "geneve"}},
			initialDB: []libovsdbtest.TestData{
				&sbdb.Chassis{UUID: uuid1, Name: "test3", ExternalIDs: owner, Encaps: []string{uuid2, uuid3}},
				&sbdb.Encap{UUID: uuid2, ChassisName: "test3", IP: "10.0.0.10", Type: "geneve"},
				&sbdb.Encap{UUID: uuid3, ChassisName: "test3", IP: "10.0.0.11", Type: "geneve"},
			},
			expectedDB: []libovsdbtest.TestData{
				&sbdb.Chassis{UUID: uuid1, Name: "test3", ExternalIDs: owner, Encaps: []string{uuid3}},
				&sbdb.Encap{UUID: uuid3, ChassisName: "test3", IP: "10.0.0.11", Type: "geneve"},
			},
		},
		{
			desc:    "update chassis by adding new encap record and deleting the old one",
			chassis: &sbdb.Chassis{Name: "test4", ExternalIDs: owner},
			encaps:  []*sbdb.Encap{{ChassisName: "test4", IP: "10.0.0.11", Type: "geneve"}},
			initialDB: []libovsdbtest.TestData{
				&sbdb.Chassis{UUID: uuid1, Name: "test4", ExternalIDs: owner, Encaps: []string{uuid2}},
				&sbdb.Encap{UUID: uuid2, ChassisName: "test4", IP: "10.0.0.10", Type: "geneve"},
			},
			expectedDB: []libovsdbtest.TestData{
				&sbdb.Chassis{UUID: uuid1, Name: "test4", ExternalIDs: owner, Encaps: []string{uuid3}},
				&sbdb.Encap{UUID: uuid3, ChassisName: "test4", IP: "10.0.0.11", Type: "geneve"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			dbSetup := libovsdbtest.TestSetup{
				SBData: tt.initialDB,
			}
			sbClient, cleanup, err := libovsdbtest.NewSBTestHarness(dbSetup, nil)
			if err != nil {
				t.Fatalf("%s: failed to set up test harness: %v", tt.desc, err)
			}
			t.Cleanup(cleanup.Cleanup)

			client := &chassisOperationClient{Client: sbClient}
			if err := CreateOrUpdateChassis(client, tt.chassis, tt.encaps...); err != nil {
				t.Fatalf("failed to reconcile chassis: %v", err)
			}
			if client.nameLookups != 1 {
				t.Fatalf("looked up chassis by name %d times, want 1", client.nameLookups)
			}
			if len(client.ops) < 2 {
				t.Fatalf("expected a guard and chassis write, got %+v", client.ops)
			}
			if len(tt.initialDB) == 0 {
				guard := client.ops[0]
				wantName := ovsdb.NewCondition("name", ovsdb.ConditionEqual, tt.chassis.Name)
				wantRows := []ovsdb.Row{{"name": tt.chassis.Name}}
				if guard.Op != ovsdb.OperationWait || guard.Table != sbdb.ChassisTable ||
					guard.Until != string(ovsdb.WaitConditionNotEqual) ||
					!reflect.DeepEqual(guard.Where, []ovsdb.Condition{wantName}) || !reflect.DeepEqual(guard.Rows, wantRows) {
					t.Fatalf("new claim must wait for the chassis name to be free, got %+v", guard)
				}
				insert := client.ops[len(client.ops)-1]
				if insert.Op != ovsdb.OperationInsert || insert.Table != sbdb.ChassisTable {
					t.Fatalf("new claim must insert the chassis, got %+v", insert)
				}
			} else {
				// Both the update and map mutations must use the UUID checked by the wait.
				wantWhere := []ovsdb.Condition{ovsdb.NewCondition("_uuid", ovsdb.ConditionEqual, ovsdb.UUID{GoUUID: uuid1})}
				for _, op := range client.ops {
					if op.Table == sbdb.ChassisTable && !reflect.DeepEqual(op.Where, wantWhere) {
						t.Fatalf("existing chassis operation must target the checked UUID, got %+v", op)
					}
				}
			}

			matcher := libovsdbtest.HaveDataIgnoringUUIDs(tt.expectedDB)
			match, err := matcher.Match(sbClient)
			if err != nil {
				t.Fatalf("%s: matcher error: %v", tt.desc, err)
			}
			if !match {
				t.Fatalf("%s: DB state did not match: %s", tt.desc, matcher.FailureMessage(sbClient))
			}
		})
	}
}

type chassisOperationClient struct {
	libovsdbclient.Client
	nameLookups int
	ops         []ovsdb.Operation
}

func (c *chassisOperationClient) Where(models ...model.Model) libovsdbclient.ConditionalAPI {
	for _, m := range models {
		if chassis, ok := m.(*sbdb.Chassis); ok && chassis.UUID == "" && chassis.Name != "" {
			c.nameLookups++
		}
	}
	return c.Client.Where(models...)
}

func (c *chassisOperationClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	c.ops = ops
	return c.Client.Transact(ctx, ops...)
}

func TestCreateOrUpdateChassisRequiresOwner(t *testing.T) {
	// A missing owner must be rejected before touching the client.
	if err := CreateOrUpdateChassis(nil, &sbdb.Chassis{Name: "chassis"}); err == nil {
		t.Fatal("accepted a chassis with no node owner")
	}
}
