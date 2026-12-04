// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"fmt"
	"net"
	"testing"

	"github.com/google/go-cmp/cmp"

	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	libovsdbutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

func Test_getDenyARPOnMACVRF(t *testing.T) {
	controllerName := "testController"
	macvrfportName := "testmacvrfportName"
	mac := "00:11:22:33:44:55"
	gwIPv4 := "100.200.0.1"
	expectACL := libovsdbutil.BuildACLWithDefaultTier(
		libovsdbops.NewDbObjectIDs(
			libovsdbops.ACLUDN,
			controllerName,
			map[libovsdbops.ExternalIDKey]string{
				libovsdbops.ObjectNameKey:      "DenyOnMACVRF-GatewayARP",
				libovsdbops.PolicyDirectionKey: string(libovsdbutil.ACLIngress),
			},
		),
		types.DefaultDenyPriority,
		fmt.Sprintf(
			"outport==%q && eth.dst==%s && arp && arp.op==1 && arp.tpa==%s",
			macvrfportName,
			mac,
			gwIPv4,
		),
		nbdb.ACLActionDrop,
		nil,
		libovsdbutil.LportIngress,
	)
	tests := []struct {
		name       string
		gwIfAddrv4 *net.IPNet
		want       []*nbdb.ACL
	}{
		{
			name:       "IPv4 gateway",
			gwIfAddrv4: &net.IPNet{IP: ovntest.MustParseIP(gwIPv4)},
			want:       []*nbdb.ACL{expectACL},
		},
		{
			name: "no IPv4 gateway",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getDenyARPOnMACVRF(
				controllerName,
				macvrfportName,
				ovntest.MustParseMAC(mac),
				tt.gwIfAddrv4,
			)
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("getDenyARPOnMACVRF() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
