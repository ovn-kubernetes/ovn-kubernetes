// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ops

import (
	"context"
	"errors"
	"fmt"
	"testing"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
)

func TestRemoveACLsFromSwitches(t *testing.T) {
	fakeACL1 := nbdb.ACL{
		UUID: buildNamedUUID(),
	}

	fakeACL2 := nbdb.ACL{
		UUID: buildNamedUUID(),
	}

	fakeSwitch1 := nbdb.LogicalSwitch{
		Name: "sw1",
		UUID: buildNamedUUID(),
		ACLs: []string{fakeACL1.UUID},
	}

	fakeSwitch2 := nbdb.LogicalSwitch{
		Name: "sw2",
		UUID: buildNamedUUID(),
		ACLs: []string{fakeACL1.UUID, fakeACL2.UUID},
	}

	// Add switch without ACL to ensure the delete function
	// can handle this case
	fakeSwitch3 := nbdb.LogicalSwitch{
		Name: "sw3",
		UUID: buildNamedUUID(),
	}

	tests := []struct {
		desc         string
		expectErr    bool
		initialNbdb  libovsdbtest.TestSetup
		expectedNbdb libovsdbtest.TestSetup
	}{
		{
			desc:      "remove acl on two switches",
			expectErr: false,
			initialNbdb: libovsdbtest.TestSetup{
				NBData: []libovsdbtest.TestData{
					fakeSwitch1.DeepCopy(),
					fakeSwitch2.DeepCopy(),
					fakeSwitch3.DeepCopy(),
					fakeACL1.DeepCopy(),
					fakeACL2.DeepCopy(),
				},
			},
			expectedNbdb: libovsdbtest.TestSetup{
				NBData: []libovsdbtest.TestData{
					&nbdb.LogicalSwitch{
						Name: "sw1",
						UUID: fakeSwitch1.UUID,
					},
					&nbdb.LogicalSwitch{
						Name: "sw2",
						UUID: fakeSwitch2.UUID,
					},
					fakeSwitch3.DeepCopy(),
				},
			},
		},
		{
			desc:      "remove acl on no switches",
			expectErr: true,
			initialNbdb: libovsdbtest.TestSetup{
				NBData: []libovsdbtest.TestData{
					fakeSwitch3.DeepCopy(),
				},
			},
			expectedNbdb: libovsdbtest.TestSetup{
				NBData: []libovsdbtest.TestData{
					fakeSwitch3.DeepCopy(),
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(tt.initialNbdb, nil)
			if err != nil {
				t.Fatalf("test: \"%s\" failed to set up test harness: %v", tt.desc, err)
			}
			t.Cleanup(cleanup.Cleanup)

			var ACLs []*nbdb.ACL
			err = nbClient.List(context.Background(), &ACLs)
			if err != nil {
				t.Fatalf("test: \"%s\" failed to list ACLs: %v", tt.desc, err)
			}
			if len(ACLs) == 0 {
				ACLs = []*nbdb.ACL{
					&fakeACL1,
					&fakeACL2,
				}
			}

			p := func(*nbdb.LogicalSwitch) bool { return true }
			err = RemoveACLsFromLogicalSwitchesWithPredicate(nbClient, p, ACLs...)
			if err != nil && !tt.expectErr {
				t.Fatal(fmt.Errorf("RemoveACLFromNodeSwitches() error = %v", err))
			}

			matcher := libovsdbtest.HaveData(tt.expectedNbdb.NBData)
			success, err := matcher.Match(nbClient)

			if !success {
				t.Fatal(fmt.Errorf("test: \"%s\" didn't match expected with actual, err: %v", tt.desc, matcher.FailureMessage(nbClient)))
			}
			if err != nil {
				t.Fatal(fmt.Errorf("test: \"%s\" encountered error: %v", tt.desc, err))
			}
		})
	}
}

func TestDeleteSwitchesWithPredicateOps(t *testing.T) {
	fakeSwitch1 := nbdb.LogicalSwitch{
		Name:        "sw1",
		UUID:        buildNamedUUID(),
		ExternalIDs: map[string]string{"key": "a"},
	}

	fakeSwitch2 := nbdb.LogicalSwitch{
		Name:        "sw2",
		UUID:        buildNamedUUID(),
		ExternalIDs: map[string]string{"key": "a"},
	}

	fakeSwitch3 := nbdb.LogicalSwitch{
		Name:        "sw3",
		UUID:        buildNamedUUID(),
		ExternalIDs: map[string]string{"key": "b"},
	}

	tests := []struct {
		desc         string
		expectErr    bool
		initialNbdb  libovsdbtest.TestSetup
		expectedNbdb libovsdbtest.TestSetup
		p            logicalSwitchPredicate
	}{
		{
			desc:      "remove switches of specified external_id key",
			expectErr: false,
			initialNbdb: libovsdbtest.TestSetup{
				NBData: []libovsdbtest.TestData{
					fakeSwitch1.DeepCopy(),
					fakeSwitch2.DeepCopy(),
					fakeSwitch3.DeepCopy(),
				},
			},
			expectedNbdb: libovsdbtest.TestSetup{
				NBData: []libovsdbtest.TestData{
					fakeSwitch3.DeepCopy(),
				},
			},
			p: func(item *nbdb.LogicalSwitch) bool { return item.ExternalIDs["key"] == "a" },
		},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(tt.initialNbdb, nil)
			if err != nil {
				t.Fatalf("test: \"%s\" failed to set up test harness: %v", tt.desc, err)
			}
			t.Cleanup(cleanup.Cleanup)

			ops, err := DeleteLogicalSwitchesWithPredicateOps(nbClient, nil, tt.p)
			if err != nil && !tt.expectErr {
				t.Fatal(fmt.Errorf("DeleteLogicalSwitchesWithPredicateOps() error = %v", err))
			}

			_, err = TransactAndCheck(nbClient, ops)
			if err != nil && !tt.expectErr {
				t.Fatal(fmt.Errorf("TransactAndCheck() error = %v", err))
			}

			matcher := libovsdbtest.HaveData(tt.expectedNbdb.NBData)
			success, err := matcher.Match(nbClient)

			if !success {
				t.Fatal(fmt.Errorf("test: \"%s\" didn't match expected with actual, err: %v", tt.desc, matcher.FailureMessage(nbClient)))
			}
			if err != nil {
				t.Fatal(fmt.Errorf("test: \"%s\" encountered error: %v", tt.desc, err))
			}
		})
	}
}

func TestUpdateLogicalSwitchSetOtherConfig(t *testing.T) {
	swUUID := buildNamedUUID()
	initial := nbdb.LogicalSwitch{
		Name: "sw1",
		UUID: swUUID,
		OtherConfig: map[string]string{
			"mcast_querier": "false",
			"mcast_snoop":   "true",
			"exclude_ips":   "192.168.126.202",
		},
	}

	tests := []struct {
		desc        string
		name        string
		otherConfig map[string]string
		expectErr   error
		expected    *nbdb.LogicalSwitch
	}{
		{
			desc: "updates one key and keeps unrelated keys",
			name: initial.Name,
			otherConfig: map[string]string{
				"mcast_querier": "true",
			},
			expected: &nbdb.LogicalSwitch{
				Name: initial.Name,
				UUID: swUUID,
				OtherConfig: map[string]string{
					"mcast_querier": "true",
					"mcast_snoop":   "true",
					"exclude_ips":   "192.168.126.202",
				},
			},
		},
		{
			desc: "removes a key and keeps unrelated keys",
			name: initial.Name,
			otherConfig: map[string]string{
				"mcast_querier": "",
			},
			expected: &nbdb.LogicalSwitch{
				Name: initial.Name,
				UUID: swUUID,
				OtherConfig: map[string]string{
					"mcast_snoop": "true",
					"exclude_ips": "192.168.126.202",
				},
			},
		},
		{
			desc: "sets one key and removes another",
			name: initial.Name,
			otherConfig: map[string]string{
				"mcast_querier": "true",
				"mcast_snoop":   "",
			},
			expected: &nbdb.LogicalSwitch{
				Name: initial.Name,
				UUID: swUUID,
				OtherConfig: map[string]string{
					"mcast_querier": "true",
					"exclude_ips":   "192.168.126.202",
				},
			},
		},
		{
			desc:        "returns ErrNotFound when the switch is missing",
			name:        "missing",
			otherConfig: map[string]string{"mcast_querier": "true"},
			expectErr:   libovsdbclient.ErrNotFound,
			expected:    initial.DeepCopy(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			nbClient, cleanup, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{
				NBData: []libovsdbtest.TestData{initial.DeepCopy()},
			}, nil)
			if err != nil {
				t.Fatalf("test: %q failed to set up test harness: %v", tt.desc, err)
			}
			t.Cleanup(cleanup.Cleanup)

			err = UpdateLogicalSwitchSetOtherConfig(nbClient, &nbdb.LogicalSwitch{
				Name:        tt.name,
				OtherConfig: tt.otherConfig,
			})
			if tt.expectErr != nil {
				if !errors.Is(err, tt.expectErr) {
					t.Fatalf("test: %q error = %v, want %v", tt.desc, err, tt.expectErr)
				}
			} else if err != nil {
				t.Fatalf("test: %q UpdateLogicalSwitchSetOtherConfig() error = %v", tt.desc, err)
			}

			matcher := libovsdbtest.HaveData([]libovsdbtest.TestData{tt.expected})
			success, err := matcher.Match(nbClient)
			if !success {
				t.Fatal(fmt.Errorf("test: %q didn't match expected with actual, err: %v", tt.desc, matcher.FailureMessage(nbClient)))
			}
			if err != nil {
				t.Fatal(fmt.Errorf("test: %q encountered error: %v", tt.desc, err))
			}
		})
	}
}
