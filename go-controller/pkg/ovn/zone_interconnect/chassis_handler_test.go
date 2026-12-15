// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package zoneinterconnect

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/urfave/cli/v2"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/sbdb"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/vswitchd"
)

func TestReadLocalChassisID(t *testing.T) {
	const systemID = "local-system-id"
	ovsClient, ovsCtx, err := libovsdbtest.NewOVSTestHarness(libovsdbtest.TestSetup{
		OVSData: []libovsdbtest.TestData{
			&vswitchd.OpenvSwitch{UUID: "root", ExternalIDs: map[string]string{"system-id": systemID}},
		},
	})
	if err != nil {
		t.Fatalf("start OVS test harness: %v", err)
	}
	t.Cleanup(ovsCtx.Cleanup)

	runDir := t.TempDir()
	if err := os.Symlink(strings.TrimPrefix(ovsClient.CurrentEndpoint(), "unix:"), filepath.Join(runDir, "db.sock")); err != nil {
		t.Fatalf("link the test OVS socket: %v", err)
	}
	oldRunDir := config.OvsPaths.RunDir
	t.Cleanup(func() { config.OvsPaths.RunDir = oldRunDir })
	config.OvsPaths.RunDir = runDir

	id, err := readLocalChassisID()
	if err != nil {
		t.Fatalf("read the local OVS system ID: %v", err)
	}
	if id != systemID {
		t.Fatalf("got local OVS system ID %q, want %q", id, systemID)
	}
}

var _ = ginkgo.Describe("Zone Interconnect Chassis Operations", func() {
	var (
		app             *cli.App
		libovsdbCleanup *libovsdbtest.Context
		testNode1       corev1.Node
		testNode2       corev1.Node
		testNode3       corev1.Node
		testNode4       corev1.Node
		testNode5       corev1.Node
		node1Chassis    sbdb.Chassis
		node2Chassis    sbdb.Chassis
		node3Chassis    sbdb.Chassis
		node4Chassis    sbdb.Chassis
		node5Chassis    sbdb.Chassis
		node5Encap      sbdb.Encap
		initialSBDB     []libovsdbtest.TestData
	)

	const (
		clusterIPNet   string = "10.1.0.0"
		clusterCIDR    string = clusterIPNet + "/16"
		joinSubnetCIDR string = "100.64.0.0/16/19"
		vlanID                = 1024
	)

	ginkgo.BeforeEach(func() {
		// Restore global default values before each testcase
		gomega.Expect(config.PrepareTestConfig()).To(gomega.Succeed())

		app = cli.NewApp()
		app.Name = "test"
		app.Flags = config.Flags
		libovsdbCleanup = nil

		node1Chassis = sbdb.Chassis{Name: "cb9ec8fa-b409-4ef3-9f42-d9283c47aac6", Hostname: "node1", UUID: "cb9ec8fa-b409-4ef3-9f42-d9283c47aac6"}
		node2Chassis = sbdb.Chassis{Name: "cb9ec8fa-b409-4ef3-9f42-d9283c47aac7", Hostname: "node2", UUID: "cb9ec8fa-b409-4ef3-9f42-d9283c47aac7"}
		node3Chassis = sbdb.Chassis{Name: "cb9ec8fa-b409-4ef3-9f42-d9283c47aac8", Hostname: "node3", UUID: "cb9ec8fa-b409-4ef3-9f42-d9283c47aac8"}
		node4Chassis = sbdb.Chassis{Name: "cb9ec8fa-b409-4ef3-9f42-d9283c47aac9", Hostname: "node4", UUID: "cb9ec8fa-b409-4ef3-9f42-d9283c47aac9"}
		node5Chassis = sbdb.Chassis{Name: "cb9ec8fa-b409-4ef3-9f42-d9283c47aaca", Hostname: "node5", UUID: "cb9ec8fa-b409-4ef3-9f42-d9283c47aac9a",
			Encaps: []string{"cb9ec8fa-b409-4ef3-9f42-d9283c47aacb"}}
		node5Encap = sbdb.Encap{ChassisName: "cb9ec8fa-b409-4ef3-9f42-d9283c47aaca", IP: "10.0.0.16", Type: "geneve",
			UUID: "cb9ec8fa-b409-4ef3-9f42-d9283c47aacb"}

		testNode1 = corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node1",
				Annotations: map[string]string{"k8s.ovn.org/node-chassis-id": "cb9ec8fa-b409-4ef3-9f42-d9283c47aac6",
					"k8s.ovn.org/node-encap-ips": "[\"10.0.0.10\"]"},
			},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.10"}},
			},
		}
		testNode2 = corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node2",
				Annotations: map[string]string{"k8s.ovn.org/node-chassis-id": "cb9ec8fa-b409-4ef3-9f42-d9283c47aac7",
					"k8s.ovn.org/node-encap-ips": "[\"10.0.0.11\"]"},
			},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.11"}},
			},
		}
		testNode3 = corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node3",
				Annotations: map[string]string{"k8s.ovn.org/node-chassis-id": "cb9ec8fa-b409-4ef3-9f42-d9283c47aac8",
					"k8s.ovn.org/node-encap-ips": "[\"10.0.0.12\"]"},
			},
			Status: corev1.NodeStatus{
				Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.12"}},
			},
		}
		testNode4 = corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node4",
				Annotations: map[string]string{"k8s.ovn.org/node-chassis-id": "cb9ec8fa-b409-4ef3-9f42-d9283c47aac9",
					"k8s.ovn.org/node-encap-ips": "[\"10.0.0.14\", \"10.0.0.15\"]"},
			},
		}
		testNode5 = corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node5",
				Annotations: map[string]string{"k8s.ovn.org/node-chassis-id": "cb9ec8fa-b409-4ef3-9f42-d9283c47aaca",
					"k8s.ovn.org/node-encap-ips": "[\"10.0.0.11\"]"},
			},
		}

		initialSBDB = []libovsdbtest.TestData{
			&node1Chassis, &node2Chassis, &node5Chassis, &node5Encap}
	})

	ginkgo.AfterEach(func() {
		if libovsdbCleanup != nil {
			libovsdbCleanup.Cleanup()
		}
	})

	ginkgo.It("chassis is-remote check", func() {
		app.Action = func(ctx *cli.Context) error {
			dbSetup := libovsdbtest.TestSetup{
				SBData: initialSBDB,
			}

			_, err := config.InitConfig(ctx, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			var libovsdbOvnSBClient libovsdbclient.Client
			_, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			zoneChassisHandler := NewZoneChassisHandler(libovsdbOvnSBClient, "node1", func(_ string) ([]*corev1.Node, error) {
				return []*corev1.Node{&testNode1, &testNode2, &testNode3, &testNode4, &testNode5}, nil
			}, nil)
			err = zoneChassisHandler.AddLocalZoneNode(&testNode1)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			// Check the SB Chassis.
			nodeCh, err := libovsdbops.GetChassis(libovsdbOvnSBClient, &node1Chassis)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(nodeCh.OtherConfig).Should(gomega.HaveKeyWithValue("is-remote", "false"))

			err = zoneChassisHandler.AddLocalZoneNode(&testNode2)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			nodeCh, err = libovsdbops.GetChassis(libovsdbOvnSBClient, &node2Chassis)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(nodeCh.OtherConfig).Should(gomega.HaveKeyWithValue("is-remote", "false"))

			err = zoneChassisHandler.AddRemoteZoneNode(&testNode3)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			nodeCh, err = libovsdbops.GetChassis(libovsdbOvnSBClient, &node3Chassis)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(nodeCh.OtherConfig).Should(gomega.HaveKeyWithValue("is-remote", "true"))
			return nil
		}

		err := app.Run([]string{
			app.Name,
			"-cluster-subnets=" + clusterCIDR,
			"-init-cluster-manager",
			"-zone-join-switch-subnets=" + joinSubnetCIDR,
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})

	ginkgo.It("encap dst-port check", func() {
		app.Action = func(ctx *cli.Context) error {
			dbSetup := libovsdbtest.TestSetup{
				SBData: initialSBDB,
			}

			_, err := config.InitConfig(ctx, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			config.Default.EncapPort = 9880

			var libovsdbOvnSBClient libovsdbclient.Client
			_, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			zoneChassisHandler := NewZoneChassisHandler(libovsdbOvnSBClient, "node1", func(_ string) ([]*corev1.Node, error) {
				return []*corev1.Node{&testNode1, &testNode2, &testNode3, &testNode4, &testNode5}, nil
			}, nil)
			err = zoneChassisHandler.AddRemoteZoneNode(&testNode3)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			encapIP, err := util.ParseNodeEncapIPsAnnotation(&testNode3)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			encap := &sbdb.Encap{
				Type: "geneve",
				IP:   encapIP[0],
			}
			err = libovsdbOvnSBClient.Get(context.Background(), encap)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(encap.Options["dst_port"]).Should(gomega.Equal("9880"))
			return nil
		}

		err := app.Run([]string{
			app.Name,
			"-cluster-subnets=" + clusterCIDR,
			"-init-cluster-manager",
			"-zone-join-switch-subnets=" + joinSubnetCIDR,
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})

	ginkgo.It("Add multiple encap records", func() {
		app.Action = func(ctx *cli.Context) error {
			dbSetup := libovsdbtest.TestSetup{
				SBData: initialSBDB,
			}

			_, err := config.InitConfig(ctx, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			var libovsdbOvnSBClient libovsdbclient.Client
			_, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			zoneChassisHandler := NewZoneChassisHandler(libovsdbOvnSBClient, "node1", func(_ string) ([]*corev1.Node, error) {
				return []*corev1.Node{&testNode1, &testNode2, &testNode3, &testNode4, &testNode5}, nil
			}, nil)
			err = zoneChassisHandler.AddRemoteZoneNode(&testNode4)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			encapIP, err := util.ParseNodeEncapIPsAnnotation(&testNode4)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			encap1 := &sbdb.Encap{
				Type: "geneve",
				IP:   encapIP[0],
			}

			encap2 := &sbdb.Encap{
				Type: "geneve",
				IP:   encapIP[1],
			}

			err = libovsdbOvnSBClient.Get(context.Background(), encap1)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			err = libovsdbOvnSBClient.Get(context.Background(), encap2)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			nodeCh, err := libovsdbops.GetChassis(libovsdbOvnSBClient, &node4Chassis)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(nodeCh.Encaps).To(gomega.HaveLen(2))
			gomega.Expect(nodeCh.Encaps).To(gomega.ContainElements(string(encap1.UUID)), string(encap2.UUID))

			return nil
		}
		err := app.Run([]string{
			app.Name,
			"-cluster-subnets=" + clusterCIDR,
			"-init-cluster-manager",
			"-zone-join-switch-subnets=" + joinSubnetCIDR,
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})

	ginkgo.It("Update encap record when chassis exists", func() {
		app.Action = func(ctx *cli.Context) error {
			dbSetup := libovsdbtest.TestSetup{
				SBData: initialSBDB,
			}

			_, err := config.InitConfig(ctx, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			var libovsdbOvnSBClient libovsdbclient.Client
			_, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			zoneChassisHandler := NewZoneChassisHandler(libovsdbOvnSBClient, "node1", func(_ string) ([]*corev1.Node, error) {
				return []*corev1.Node{&testNode1, &testNode2, &testNode3, &testNode4, &testNode5}, nil
			}, nil)
			err = zoneChassisHandler.AddRemoteZoneNode(&testNode5)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			encapIP, err := util.ParseNodeEncapIPsAnnotation(&testNode5)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			encap := &sbdb.Encap{
				Type: "geneve",
				IP:   encapIP[0],
			}

			err = libovsdbOvnSBClient.Get(context.Background(), encap)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			nodeCh, err := libovsdbops.GetChassis(libovsdbOvnSBClient, &node5Chassis)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(nodeCh.Encaps).To(gomega.HaveLen(1))
			gomega.Expect(nodeCh.Encaps).To(gomega.ContainElements(string(encap.UUID)))

			err = libovsdbOvnSBClient.Get(context.Background(), &node5Encap)
			gomega.Expect(err).To(gomega.SatisfyAny(gomega.BeNil(), gomega.MatchError(libovsdbclient.ErrNotFound)))

			return nil
		}
		err := app.Run([]string{
			app.Name,
			"-cluster-subnets=" + clusterCIDR,
			"-init-cluster-manager",
			"-zone-join-switch-subnets=" + joinSubnetCIDR,
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})

	ginkgo.It("Move chassis zone", func() {
		app.Action = func(ctx *cli.Context) error {
			dbSetup := libovsdbtest.TestSetup{
				SBData: initialSBDB,
			}

			_, err := config.InitConfig(ctx, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			var libovsdbOvnSBClient libovsdbclient.Client
			_, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			zoneChassisHandler := NewZoneChassisHandler(libovsdbOvnSBClient, "node1", func(_ string) ([]*corev1.Node, error) {
				return []*corev1.Node{&testNode1, &testNode2, &testNode3, &testNode4, &testNode5}, nil
			}, nil)
			err = zoneChassisHandler.AddLocalZoneNode(&testNode1)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			// Check the SB Chassis.
			nodeCh, err := libovsdbops.GetChassis(libovsdbOvnSBClient, &node1Chassis)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(nodeCh.OtherConfig).Should(gomega.HaveKeyWithValue("is-remote", "false"))

			// Move the node1 chassis to remote
			err = zoneChassisHandler.AddRemoteZoneNode(&testNode1)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			// Check the SB Chassis.
			nodeCh, err = libovsdbops.GetChassis(libovsdbOvnSBClient, &node1Chassis)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(nodeCh.OtherConfig).Should(gomega.HaveKeyWithValue("is-remote", "true"))

			// Move the chassis back to local zone
			err = zoneChassisHandler.AddLocalZoneNode(&testNode1)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			// Check the SB Chassis.
			nodeCh, err = libovsdbops.GetChassis(libovsdbOvnSBClient, &node1Chassis)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(nodeCh.OtherConfig).Should(gomega.HaveKeyWithValue("is-remote", "false"))

			return nil
		}

		err := app.Run([]string{
			app.Name,
			"-cluster-subnets=" + clusterCIDR,
			"-init-cluster-manager",
			"-zone-join-switch-subnets=" + joinSubnetCIDR,
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})

	ginkgo.It("Delete remote zone node", func() {
		app.Action = func(ctx *cli.Context) error {
			dbSetup := libovsdbtest.TestSetup{
				SBData: initialSBDB,
			}

			_, err := config.InitConfig(ctx, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			var libovsdbOvnSBClient libovsdbclient.Client
			_, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			zoneChassisHandler := NewZoneChassisHandler(libovsdbOvnSBClient, "node1", func(_ string) ([]*corev1.Node, error) {
				return []*corev1.Node{&testNode1, &testNode2, &testNode3, &testNode4, &testNode5}, nil
			}, nil)
			err = zoneChassisHandler.AddLocalZoneNode(&testNode1)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			// Check the SB Chassis.
			nodeCh, err := libovsdbops.GetChassis(libovsdbOvnSBClient, &node1Chassis)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(nodeCh.OtherConfig).Should(gomega.HaveKeyWithValue("is-remote", "false"))

			// Call DeleteRemoteZoneNode for local zone node.  The chassis entry should be still there
			// as its not a remote zone node.
			err = zoneChassisHandler.DeleteRemoteZoneNode(&testNode1)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			// Check the SB Chassis.
			nodeCh, err = libovsdbops.GetChassis(libovsdbOvnSBClient, &node1Chassis)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(nodeCh.OtherConfig).Should(gomega.HaveKeyWithValue("is-remote", "false"))

			// Make the testNode1 as remote zone
			err = zoneChassisHandler.AddRemoteZoneNode(&testNode1)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			// Check the SB Chassis.
			nodeCh, err = libovsdbops.GetChassis(libovsdbOvnSBClient, &node1Chassis)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(nodeCh.OtherConfig).Should(gomega.HaveKeyWithValue("is-remote", "true"))

			// Call DeleteRemoteZoneNode for remote zone node.  The chassis entry should be deleted
			err = zoneChassisHandler.DeleteRemoteZoneNode(&testNode1)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			// Check the SB Chassis.
			_, err = libovsdbops.GetChassis(libovsdbOvnSBClient, &node1Chassis)
			gomega.Expect(err).To(gomega.HaveOccurred())

			return nil
		}

		err := app.Run([]string{
			app.Name,
			"-cluster-subnets=" + clusterCIDR,
			"-init-cluster-manager",
			"-zone-join-switch-subnets=" + joinSubnetCIDR,
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})

	ginkgo.It("Delete remote zone node with no chassis id", func() {
		app.Action = func(ctx *cli.Context) error {
			dbSetup := libovsdbtest.TestSetup{
				SBData: initialSBDB,
			}

			_, err := config.InitConfig(ctx, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			var libovsdbOvnSBClient libovsdbclient.Client
			_, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			zoneChassisHandler := NewZoneChassisHandler(libovsdbOvnSBClient, "node1", func(_ string) ([]*corev1.Node, error) {
				return []*corev1.Node{&testNode1, &testNode2, &testNode3, &testNode4, &testNode5}, nil
			}, nil)

			// Add testNode1 as a remote node
			err = zoneChassisHandler.AddRemoteZoneNode(&testNode1)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			// Check the SB Chassis.
			nodeCh, err := libovsdbops.GetChassis(libovsdbOvnSBClient, &node1Chassis)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(nodeCh.OtherConfig).Should(gomega.HaveKeyWithValue("is-remote", "true"))

			// Remove chassis ID from the node (unfortunate action from cluster admin)
			testNode1.Annotations = make(map[string]string)

			// Call DeleteRemoteZoneNode for remote zone node.  The chassis entry should still be deleted
			err = zoneChassisHandler.DeleteRemoteZoneNode(&testNode1)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			// Check the SB Chassis.
			_, err = libovsdbops.GetChassis(libovsdbOvnSBClient, &node1Chassis)
			gomega.Expect(err).To(gomega.HaveOccurred())

			return nil
		}

		err := app.Run([]string{
			app.Name,
			"-cluster-subnets=" + clusterCIDR,
			"-init-cluster-manager",
			"-zone-join-switch-subnets=" + joinSubnetCIDR,
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})

	ginkgo.It("Sync nodes", func() {
		app.Action = func(ctx *cli.Context) error {
			dbSetup := libovsdbtest.TestSetup{
				SBData: initialSBDB,
			}

			_, err := config.InitConfig(ctx, nil, nil)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			var libovsdbOvnSBClient libovsdbclient.Client
			_, libovsdbOvnSBClient, libovsdbCleanup, err = libovsdbtest.NewNBSBTestHarness(dbSetup)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			zoneChassisHandler := NewZoneChassisHandler(libovsdbOvnSBClient, "node1", func(_ string) ([]*corev1.Node, error) {
				return []*corev1.Node{&testNode1, &testNode2, &testNode3, &testNode4, &testNode5}, nil
			}, nil)
			err = zoneChassisHandler.AddLocalZoneNode(&testNode1)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			// Check the SB Chassis.
			nodeCh, err := libovsdbops.GetChassis(libovsdbOvnSBClient, &node1Chassis)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(nodeCh.OtherConfig).Should(gomega.HaveKeyWithValue("is-remote", "false"))

			err = zoneChassisHandler.AddRemoteZoneNode(&testNode2)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			nodeCh, err = libovsdbops.GetChassis(libovsdbOvnSBClient, &node2Chassis)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(nodeCh.OtherConfig).Should(gomega.HaveKeyWithValue("is-remote", "true"))

			err = zoneChassisHandler.AddRemoteZoneNode(&testNode3)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			nodeCh, err = libovsdbops.GetChassis(libovsdbOvnSBClient, &node3Chassis)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(nodeCh.OtherConfig).Should(gomega.HaveKeyWithValue("is-remote", "true"))

			// Call ICHandler SyncNodes function removing the testNode3 from the list of nodes.
			// Chassis record for testNode3 should be cleaned up SyncNodes.
			var kNodes []interface{}
			kNodes = append(kNodes, &testNode1)
			kNodes = append(kNodes, &testNode2)
			err = zoneChassisHandler.SyncNodes(kNodes)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			nodeCh, err = libovsdbops.GetChassis(libovsdbOvnSBClient, &node3Chassis)
			gomega.Expect(err).To(gomega.HaveOccurred())
			gomega.Expect(nodeCh).To(gomega.BeNil())

			// chassis entries for testNode1 and testNode2 should be present
			nodeCh, err = libovsdbops.GetChassis(libovsdbOvnSBClient, &node1Chassis)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(nodeCh.OtherConfig).Should(gomega.HaveKeyWithValue("is-remote", "false"))

			nodeCh, err = libovsdbops.GetChassis(libovsdbOvnSBClient, &node2Chassis)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(nodeCh.OtherConfig).Should(gomega.HaveKeyWithValue("is-remote", "true"))

			return nil
		}

		err := app.Run([]string{
			app.Name,
			"-cluster-subnets=" + clusterCIDR,
			"-init-cluster-manager",
			"-zone-join-switch-subnets=" + joinSubnetCIDR,
		})
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	})
})

func TestChassisOwnership(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			if err := config.PrepareTestConfig(); err != nil {
				t.Fatalf("prepare test configuration: %v", err)
			}
			victim := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "victim", Annotations: map[string]string{util.OvnNodeChassisID: "shared-chassis", util.OVNNodeEncapIPs: `["192.0.2.10"]`}}}
			attacker := victim.DeepCopy()
			attacker.Name = "attacker"
			attacker.Annotations[util.OVNNodeEncapIPs] = `["192.0.2.20"]`
			initial := []libovsdbtest.TestData{}
			if legacy {
				initial = append(initial, &sbdb.Chassis{UUID: "victim-chassis", Name: "shared-chassis", Hostname: "victim", OtherConfig: map[string]string{"is-remote": "true"}, Encaps: []string{"victim-encap"}}, &sbdb.Encap{UUID: "victim-encap", ChassisName: "shared-chassis", IP: "192.0.2.10", Type: "geneve"})
			}
			sb, cleanup, err := libovsdbtest.NewSBTestHarness(libovsdbtest.TestSetup{SBData: initial}, nil)
			if err != nil {
				t.Fatalf("start SBDB test harness: %v", err)
			}
			t.Cleanup(cleanup.Cleanup)
			nodes := []*corev1.Node{victim}
			chassisIDLookups := 0
			handler := NewZoneChassisHandler(sb, "victim", func(chassisID string) ([]*corev1.Node, error) {
				if chassisID != "shared-chassis" {
					t.Fatalf("looked up nodes for chassis ID %q, want shared-chassis", chassisID)
				}
				chassisIDLookups++
				return nodes, nil
			}, nil)
			if !legacy {
				nodes = []*corev1.Node{victim, attacker}
				for _, node := range nodes {
					if err := handler.AddRemoteZoneNode(node); err == nil {
						t.Fatalf("accepted ambiguous initial claim by %q", node.Name)
					}
				}
				chassis, err := libovsdbops.ListChassis(sb)
				if err != nil || len(chassis) != 0 {
					t.Fatalf("expected no chassis after rejected claims, got %v, error: %v", chassis, err)
				}
				nodes = []*corev1.Node{victim}
				if err := handler.AddRemoteZoneNode(victim); err != nil {
					t.Fatalf("reconcile the unique remote chassis claim: %v", err)
				}
				if chassisIDLookups != 3 {
					t.Fatalf("looked up chassis ID %d times for three new claims", chassisIDLookups)
				}
			}
			lookupsAfterClaims := chassisIDLookups
			original, err := libovsdbops.GetChassis(sb, &sbdb.Chassis{Name: "shared-chassis"})
			if err != nil {
				t.Fatalf("read chassis before conflicting claims: %v", err)
			}
			// Check both the current node cache and a stale cache missing the victim.
			for _, visible := range [][]*corev1.Node{{victim, attacker}, {attacker}} {
				nodes = visible
				if err := handler.AddRemoteZoneNode(attacker); err == nil {
					t.Fatal("accepted conflicting remote chassis")
				}
				if err := handler.AddLocalZoneNode(attacker); err == nil {
					t.Fatal("accepted conflicting local chassis")
				}
				if err := handler.DeleteRemoteZoneNode(attacker); err != nil {
					t.Fatalf("process remote Node deletion with a conflicting chassis ID: %v", err)
				}
				noID := attacker.DeepCopy()
				delete(noID.Annotations, util.OvnNodeChassisID)
				if err := handler.DeleteRemoteZoneNode(noID); err != nil {
					t.Fatalf("process remote Node deletion without a chassis ID: %v", err)
				}
				current, err := libovsdbops.GetChassis(sb, &sbdb.Chassis{Name: "shared-chassis"})
				if err != nil {
					t.Fatalf("read the established chassis after conflicting claims and deletions: %v", err)
				}
				if !original.Equals(current) {
					t.Fatalf("victim chassis changed: %+v", current)
				}
				var encaps []sbdb.Encap
				if err := sb.List(context.Background(), &encaps); err != nil {
					t.Fatalf("list encapsulations after conflicting claims and deletions: %v", err)
				}
				if len(encaps) != 1 || encaps[0].IP != "192.0.2.10" {
					t.Fatalf("victim encap changed: %+v", encaps)
				}
			}
			// Both nodes still advertise the ID, but the DB already knows the owner.
			nodes = []*corev1.Node{victim, attacker}
			victim.Annotations[util.OVNNodeEncapIPs] = `["192.0.2.11","2001:db8::11"]`
			if err := handler.AddLocalZoneNode(victim); err != nil {
				t.Fatalf("reconcile the established chassis as local: %v", err)
			}
			if err := handler.DeleteRemoteZoneNode(victim); err != nil {
				t.Fatalf("process remote Node deletion for the now-local chassis: %v", err)
			}
			if _, err := libovsdbops.GetChassis(sb, &sbdb.Chassis{Name: "shared-chassis"}); err != nil {
				t.Fatal("deleted local chassis", err)
			}
			if err := handler.AddRemoteZoneNode(victim); err != nil {
				t.Fatalf("reconcile the established chassis as remote: %v", err)
			}
			current, err := libovsdbops.GetChassis(sb, &sbdb.Chassis{Name: "shared-chassis"})
			if err != nil {
				t.Fatalf("read chassis after reconciling its owner as remote: %v", err)
			}
			if current.ExternalIDs[libovsdbops.ChassisNodeNameExternalID] != "victim" || len(current.Encaps) != 2 {
				t.Fatalf("owner update failed: %+v", current)
			}
			// Recreating the same Kubernetes node name keeps its chassis association.
			victim.UID = "recreated-node"
			if err := handler.AddRemoteZoneNode(victim); err != nil {
				t.Fatalf("reconcile chassis for the recreated Node: %v", err)
			}
			if err := handler.DeleteRemoteZoneNode(victim); err != nil {
				t.Fatalf("delete the recreated Node's remote chassis: %v", err)
			}
			if chassisIDLookups != lookupsAfterClaims {
				t.Fatalf("reconciling an existing chassis performed %d Node lookups", chassisIDLookups-lookupsAfterClaims)
			}
			if _, err := libovsdbops.GetChassis(sb, &sbdb.Chassis{Name: "shared-chassis"}); !errors.Is(err, libovsdbclient.ErrNotFound) {
				t.Fatalf("expected shared chassis to be absent after owner deletion, got lookup error %v", err)
			}
		})
	}
}

func TestLocalChassisAdoptionIdentity(t *testing.T) {
	for _, tt := range []struct {
		name           string
		controllerNode string
		ovsID          string
		ovsError       error
		remote         bool
		previousOwner  string
		remoteRow      bool
		ownerLookupErr error
		wantError      bool
		wantOVSRead    bool
		wantOwnerRead  bool
	}{
		{name: "verified DPU", controllerNode: "node", ovsID: "dpu-chassis", wantOVSRead: true},
		{name: "different controller node", controllerNode: "other", ovsID: "dpu-chassis", wantError: true},
		{name: "different OVS identity", controllerNode: "node", ovsID: "other-chassis", wantError: true, wantOVSRead: true},
		{name: "empty OVS identity", controllerNode: "node", wantError: true, wantOVSRead: true},
		{name: "OVS lookup fails", controllerNode: "node", ovsError: fmt.Errorf("OVS unavailable"), wantError: true, wantOVSRead: true},
		{name: "remote cannot adopt", controllerNode: "node", ovsID: "dpu-chassis", remote: true, wantError: true},
		{
			name:           "renamed node reclaims local chassis",
			controllerNode: "node", ovsID: "dpu-chassis", previousOwner: "old-node",
			ownerLookupErr: apierrors.NewNotFound(corev1.Resource("nodes"), "old-node"),
			wantOVSRead:    true, wantOwnerRead: true,
		},
		{
			name:           "owner still registered despite missing from the informer",
			controllerNode: "node", ovsID: "dpu-chassis", previousOwner: "old-node",
			wantError: true, wantOVSRead: true, wantOwnerRead: true,
		},
		{
			name:           "API lookup error leaves owner intact",
			controllerNode: "node", ovsID: "dpu-chassis", previousOwner: "old-node",
			ownerLookupErr: fmt.Errorf("API server unavailable"),
			wantError:      true, wantOVSRead: true, wantOwnerRead: true,
		},
		{
			name:           "remote chassis cannot be reclaimed",
			controllerNode: "node", ovsID: "dpu-chassis", previousOwner: "old-node", remoteRow: true,
			wantError: true,
		},
		{
			name:           "mismatched local OVS identity cannot reclaim a chassis",
			controllerNode: "node", ovsID: "other-chassis", previousOwner: "old-node",
			wantError: true, wantOVSRead: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := config.PrepareTestConfig(); err != nil {
				t.Fatalf("prepare test configuration: %v", err)
			}
			initialChassis := &sbdb.Chassis{UUID: "dpu", Name: "dpu-chassis", Hostname: "dpu-hostname", Encaps: []string{"encap"}}
			if tt.previousOwner != "" {
				initialChassis.ExternalIDs = map[string]string{libovsdbops.ChassisNodeNameExternalID: tt.previousOwner}
			}
			if tt.remoteRow {
				initialChassis.OtherConfig = map[string]string{"is-remote": "true"}
			}
			sb, cleanup, err := libovsdbtest.NewSBTestHarness(libovsdbtest.TestSetup{SBData: []libovsdbtest.TestData{
				initialChassis,
				&sbdb.Encap{UUID: "encap", ChassisName: "dpu-chassis", IP: "192.0.2.10", Type: "geneve"},
			}}, nil)
			if err != nil {
				t.Fatalf("start SBDB test harness: %v", err)
			}
			t.Cleanup(cleanup.Cleanup)
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Annotations: map[string]string{util.OvnNodeChassisID: "dpu-chassis", util.OVNNodeEncapIPs: `["192.0.2.20"]`}}}
			ownerRead := false
			getNode := func(_ context.Context, name string, _ metav1.GetOptions) (*corev1.Node, error) {
				ownerRead = true
				if name != tt.previousOwner {
					t.Fatalf("looked up Node %q, want %q", name, tt.previousOwner)
				}
				if tt.ownerLookupErr != nil {
					return nil, tt.ownerLookupErr
				}
				return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}, nil
			}
			handler := NewZoneChassisHandler(sb, tt.controllerNode, func(_ string) ([]*corev1.Node, error) { return []*corev1.Node{node}, nil }, getNode)
			ovsRead := false
			handler.getLocalChassisID = func() (string, error) { ovsRead = true; return tt.ovsID, tt.ovsError }
			original, err := libovsdbops.GetChassis(sb, &sbdb.Chassis{Name: "dpu-chassis"})
			if err != nil {
				t.Fatalf("read the DPU chassis before adoption: %v", err)
			}
			if tt.remote {
				err = handler.AddRemoteZoneNode(node)
			} else {
				err = handler.AddLocalZoneNode(node)
			}
			if (err != nil) != tt.wantError {
				t.Fatalf("error = %v, wantError %t", err, tt.wantError)
			}
			if ovsRead != tt.wantOVSRead {
				t.Fatalf("OVS lookup = %t, want %t", ovsRead, tt.wantOVSRead)
			}
			if ownerRead != tt.wantOwnerRead {
				t.Fatalf("old owner lookup = %t, want %t", ownerRead, tt.wantOwnerRead)
			}
			current, err := libovsdbops.GetChassis(sb, &sbdb.Chassis{Name: "dpu-chassis"})
			if err != nil {
				t.Fatalf("read the DPU chassis after the adoption attempt: %v", err)
			}
			if tt.wantError {
				if !original.Equals(current) {
					t.Fatal("rejected adoption modified chassis")
				}
				var encaps []sbdb.Encap
				if err := sb.List(context.Background(), &encaps); err != nil {
					t.Fatalf("list encapsulations after rejecting adoption: %v", err)
				}
				if len(encaps) != 1 || encaps[0].IP != "192.0.2.10" {
					t.Fatal("rejected adoption modified encaps")
				}
			} else if current.ExternalIDs[libovsdbops.ChassisNodeNameExternalID] != node.Name || current.Hostname != "dpu-hostname" {
				t.Fatalf("incorrect DPU ownership: %+v", current)
			}
		})
	}
}
