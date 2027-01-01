// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"fmt"
	"testing"
	"time"

	cnitypes "github.com/containernetworking/cni/pkg/types"
	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ovncnitypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/cni/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	nodecontroller "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controllers/node"
	uplinkv1alpha1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/uplink/v1alpha1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	uplinkutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/uplink"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func TestResolvedUplinkL3GatewayConfig(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "failed to prepare test config")
	config.Gateway.Mode = config.GatewayModeShared
	config.Gateway.NodeportEnable = true

	gwConfig, err := resolvedUplinkL3GatewayConfig(testUplinkState(metav1.ConditionTrue), "node-a", "chassis-a")

	g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to resolve UplinkState gateway config")
	g.Expect(gwConfig.Mode).To(gomega.Equal(config.GatewayModeShared))
	g.Expect(gwConfig.ChassisID).To(gomega.Equal("chassis-a"))
	g.Expect(gwConfig.BridgeID).To(gomega.Equal("breth0"))
	g.Expect(gwConfig.InterfaceID).To(gomega.Equal("breth0_node-a"))
	g.Expect(gwConfig.MACAddress.String()).To(gomega.Equal("02:42:ac:12:00:02"))
	g.Expect(gwConfig.IPAddresses).To(gomega.HaveLen(1))
	g.Expect(gwConfig.IPAddresses[0].String()).To(gomega.Equal("192.0.2.10/24"))
	g.Expect(gwConfig.NextHops).To(gomega.HaveLen(1))
	g.Expect(gwConfig.NextHops[0].String()).To(gomega.Equal("192.0.2.1"))
	g.Expect(gwConfig.NodePortEnable).To(gomega.BeTrue())
}

func TestUplinkStateResolved(t *testing.T) {
	g := gomega.NewWithT(t)

	g.Expect(uplinkutil.StateResolved(testUplinkState(metav1.ConditionTrue))).To(gomega.BeTrue())
	g.Expect(uplinkutil.StateResolved(testUplinkState(metav1.ConditionFalse))).To(gomega.BeFalse())
}

func testUplinkState(resolvedStatus metav1.ConditionStatus) *uplinkv1alpha1.UplinkState {
	return &uplinkv1alpha1.UplinkState{
		ObjectMeta: metav1.ObjectMeta{Name: "blue-node-a"},
		Spec: uplinkv1alpha1.UplinkStateSpec{
			UplinkName: "blue",
			NodeName:   "node-a",
		},
		Status: uplinkv1alpha1.UplinkStateStatus{
			Type:              uplinkv1alpha1.UplinkTypeOVSBridge,
			HostInterfaceName: "breth0",
			OVSBridge: &uplinkv1alpha1.OVSBridgeStatus{
				Name: "breth0",
			},
			MACAddress:      "02:42:ac:12:00:02",
			IPAddresses:     []uplinkv1alpha1.IPAddressCIDR{"192.0.2.10/24"},
			DefaultGateways: []uplinkv1alpha1.IPAddress{"192.0.2.1"},
			Conditions: []metav1.Condition{
				{
					Type:               uplinkv1alpha1.UplinkStateConditionResolved,
					Status:             resolvedStatus,
					Reason:             uplinkv1alpha1.UplinkStateReasonResolved,
					LastTransitionTime: metav1.NewTime(time.Now()),
				},
			},
		},
	}
}

func TestGatewayChangedUsesEffectiveGatewayConfig(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "failed to prepare test config")
	t.Cleanup(func() {
		if err := config.PrepareTestConfig(); err != nil {
			t.Errorf("failed to restore test config: %v", err)
		}
	})

	config.IPv4Mode = true
	config.IPv6Mode = false
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.OVNKubernetesFeature.EnableUplink = true

	noUplinkNetInfo := newGatewayChangedTestNetInfo(g, "")
	dedicatedUplinkNetInfo := newGatewayChangedTestNetInfo(g, "blue-uplink")

	tests := []struct {
		name                string
		oldNode             *corev1.Node
		newNode             *corev1.Node
		wantNoUplink        bool
		wantDedicatedUplink bool
	}{
		{
			name:                "default gateway MAC changes",
			oldNode:             gatewayChangedTestNode("02:42:ac:12:00:02", "198.51.100.10/24"),
			newNode:             gatewayChangedTestNode("02:42:ac:12:00:03", "198.51.100.10/24"),
			wantNoUplink:        true,
			wantDedicatedUplink: false,
		},
		{
			name:                "unrelated per-network gateway config changes",
			oldNode:             gatewayChangedTestNode("02:42:ac:12:00:02", "198.51.100.10/24"),
			newNode:             gatewayChangedTestNode("02:42:ac:12:00:02", "198.51.100.11/24"),
			wantNoUplink:        false,
			wantDedicatedUplink: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := gomega.NewWithT(t)
			cache := nodecontroller.NewNodeAnnotationCache()
			oldState := cache.UpdateNodeAnnotationState(tc.oldNode, false)
			g.Expect(oldState).NotTo(gomega.BeNil(), "failed to parse old gateway annotation for case %q", tc.name)
			newState := cache.UpdateNodeAnnotationState(tc.newNode, true)
			g.Expect(newState).NotTo(gomega.BeNil(), "failed to parse new gateway annotation for case %q", tc.name)

			noUplinkController := &BaseNetworkController{
				ReconcilableNetInfo: util.NewReconcilableNetInfo(noUplinkNetInfo),
			}
			dedicatedUplinkController := &BaseNetworkController{
				ReconcilableNetInfo: util.NewReconcilableNetInfo(dedicatedUplinkNetInfo),
			}

			g.Expect(noUplinkController.gatewayChanged(oldState, newState)).
				To(gomega.Equal(tc.wantNoUplink), "unexpected no-uplink gatewayChanged result for case %q", tc.name)
			g.Expect(dedicatedUplinkController.gatewayChanged(oldState, newState)).
				To(gomega.Equal(tc.wantDedicatedUplink), "unexpected dedicated-uplink gatewayChanged result for case %q", tc.name)
		})
	}
}

func newGatewayChangedTestNetInfo(g gomega.Gomega, uplink string) util.NetInfo {
	netInfo, err := util.NewNetInfo(&ovncnitypes.NetConf{
		NetConf:  cnitypes.NetConf{Name: "tenantred", Type: "ovn-k8s-cni-overlay"},
		Role:     types.NetworkRolePrimary,
		Topology: types.Layer2Topology,
		NADName:  "red/tenantred",
		Subnets:  "192.168.0.0/16",
		MTU:      1400,
		Uplink:   uplink,
	})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "failed to create NetInfo for uplink %q", uplink)
	return netInfo
}

func gatewayChangedTestNode(defaultMAC, blueIPAddress string) *corev1.Node {
	annotation := fmt.Sprintf(
		`{"default":{"mode":"shared","mac-address":%q,"ip-address":"192.0.2.10/24","next-hop":"192.0.2.1"},`+
			`"blue":{"mode":"shared","mac-address":"02:42:ac:12:00:04","ip-address":%q,"next-hop":"198.51.100.1"}}`,
		defaultMAC,
		blueIPAddress,
	)
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-a",
			Annotations: map[string]string{
				util.OvnNodeL3GatewayConfig: annotation,
			},
		},
	}
}
