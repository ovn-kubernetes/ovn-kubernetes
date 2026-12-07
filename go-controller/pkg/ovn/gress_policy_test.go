// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"testing"

	cnitypes "github.com/containernetworking/cni/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	knet "k8s.io/api/networking/v1"

	ovncnitypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/cni/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func TestGetMatchFromIPBlock(t *testing.T) {
	testcases := []struct {
		desc       string
		ipBlocks   []*knet.IPBlock
		lportMatch string
		l4Match    string
		expected   string
	}{
		{
			desc: "IPv4 only no except",
			ipBlocks: []*knet.IPBlock{
				{
					CIDR: "0.0.0.0/0",
				},
			},
			lportMatch: "fake",
			l4Match:    "input",
			expected:   "ip4.src == 0.0.0.0/0 && input && fake",
		},
		{
			desc: "multiple IPv4 only no except",
			ipBlocks: []*knet.IPBlock{
				{
					CIDR: "0.0.0.0/0",
				},
				{
					CIDR: "10.1.0.0/16",
				},
			},
			lportMatch: "fake",
			l4Match:    "input",
			expected:   "(ip4.src == 0.0.0.0/0 || ip4.src == 10.1.0.0/16) && input && fake",
		},
		{
			desc: "IPv6 only no except",
			ipBlocks: []*knet.IPBlock{
				{
					CIDR: "fd00:10:244:3::49/32",
				},
			},
			lportMatch: "fake",
			l4Match:    "input",
			expected:   "ip6.src == fd00:10:244:3::49/32 && input && fake",
		},
		{
			desc: "mixed IPv4 and IPv6  no except",
			ipBlocks: []*knet.IPBlock{
				{
					CIDR: "::/0",
				},
				{
					CIDR: "0.0.0.0/0",
				},
			},
			lportMatch: "fake",
			l4Match:    "input",
			expected:   "(ip6.src == ::/0 || ip4.src == 0.0.0.0/0) && input && fake",
		},
		{
			desc: "IPv4 only with except",
			ipBlocks: []*knet.IPBlock{
				{
					CIDR:   "0.0.0.0/0",
					Except: []string{"10.1.0.0/16"},
				},
			},
			lportMatch: "fake",
			l4Match:    "input",
			expected:   "(ip4.src == 0.0.0.0/0 && ip4.src != {10.1.0.0/16}) && input && fake",
		},
		{
			desc: "multiple IPv4 with except",
			ipBlocks: []*knet.IPBlock{
				{
					CIDR:   "0.0.0.0/0",
					Except: []string{"10.1.0.0/16"},
				},
				{
					CIDR: "10.1.0.0/16",
				},
			},
			lportMatch: "fake",
			l4Match:    "input",
			expected:   "((ip4.src == 0.0.0.0/0 && ip4.src != {10.1.0.0/16}) || ip4.src == 10.1.0.0/16) && input && fake",
		},
		{
			desc: "IPv4 with IPv4 except",
			ipBlocks: []*knet.IPBlock{
				{
					CIDR:   "0.0.0.0/0",
					Except: []string{"10.1.0.0/16"},
				},
			},
			lportMatch: "fake",
			l4Match:    "input",
			expected:   "(ip4.src == 0.0.0.0/0 && ip4.src != {10.1.0.0/16}) && input && fake",
		},
	}

	for _, tc := range testcases {
		gressPolicy := newGressPolicy(knet.PolicyTypeIngress, 5, "testing", "test",
			types.DefaultNetworkControllerName, false, &util.DefaultNetInfo{})
		for _, ipBlock := range tc.ipBlocks {
			gressPolicy.addIPBlock(ipBlock)
		}
		output := gressPolicy.getMatchFromIPBlock(tc.lportMatch, tc.l4Match)
		assert.Equal(t, tc.expected, output)
	}
}

func TestLocalPodsMatch(t *testing.T) {
	// a layer2 network without subnets has no IPAM
	noIPAMNetInfo, err := util.NewNetInfo(&ovncnitypes.NetConf{
		NetConf:  cnitypes.NetConf{Name: "no-ipam"},
		Topology: types.Layer2Topology,
		Role:     types.NetworkRoleSecondary,
	})
	require.NoError(t, err)

	testcases := []struct {
		desc       string
		byAddress  bool
		ipv4Mode   bool
		ipv6Mode   bool
		netInfo    util.NetInfo
		policyType knet.PolicyType
		expected   string
	}{
		{
			desc:       "ingress by port",
			ipv4Mode:   true,
			netInfo:    &util.DefaultNetInfo{},
			policyType: knet.PolicyTypeIngress,
			expected:   "outport == @pg",
		},
		{
			desc:       "egress by port",
			ipv4Mode:   true,
			netInfo:    &util.DefaultNetInfo{},
			policyType: knet.PolicyTypeEgress,
			expected:   "inport == @pg",
		},
		{
			desc:       "IPv4 ingress by address",
			byAddress:  true,
			ipv4Mode:   true,
			netInfo:    &util.DefaultNetInfo{},
			policyType: knet.PolicyTypeIngress,
			expected:   "ip4.dst == $pg_ip4",
		},
		{
			desc:       "IPv4 egress by address",
			byAddress:  true,
			ipv4Mode:   true,
			netInfo:    &util.DefaultNetInfo{},
			policyType: knet.PolicyTypeEgress,
			expected:   "ip4.src == $pg_ip4",
		},
		{
			desc:       "IPv6 ingress by address",
			byAddress:  true,
			ipv6Mode:   true,
			netInfo:    &util.DefaultNetInfo{},
			policyType: knet.PolicyTypeIngress,
			expected:   "ip6.dst == $pg_ip6",
		},
		{
			desc:       "dual-stack egress by address",
			byAddress:  true,
			ipv4Mode:   true,
			ipv6Mode:   true,
			netInfo:    &util.DefaultNetInfo{},
			policyType: knet.PolicyTypeEgress,
			expected:   "(ip4.src == $pg_ip4 || ip6.src == $pg_ip6)",
		},
		{
			desc:       "network without IPAM is always selected by port",
			byAddress:  true,
			netInfo:    noIPAMNetInfo,
			policyType: knet.PolicyTypeIngress,
			expected:   "outport == @pg",
		},
	}

	byAddress, ipv4Mode, ipv6Mode := config.OVNKubernetesFeature.EnableNetPolPortGroupAddressSets,
		config.IPv4Mode, config.IPv6Mode
	t.Cleanup(func() {
		config.OVNKubernetesFeature.EnableNetPolPortGroupAddressSets = byAddress
		config.IPv4Mode, config.IPv6Mode = ipv4Mode, ipv6Mode
	})

	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			config.OVNKubernetesFeature.EnableNetPolPortGroupAddressSets = tc.byAddress
			config.IPv4Mode = tc.ipv4Mode
			config.IPv6Mode = tc.ipv6Mode

			gressPolicy := newGressPolicy(tc.policyType, 0, "testing", "test",
				types.DefaultNetworkControllerName, false, tc.netInfo)
			assert.Equal(t, tc.expected, gressPolicy.localPodsMatch("pg"))
		})
	}
}
