// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package observability_lib

import (
	"fmt"
	"net"
	"syscall"
	"testing"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink/nl"
)

// sampleMsg builds a psample netlink message carrying frame as the sampled packet.
func sampleMsg(frame []byte) []syscall.NetlinkMessage {
	data := make([]byte, nl.SizeofGenlmsg)
	data = append(data, nl.NewRtAttr(PSAMPLE_ATTR_DATA, frame).Serialize()...)
	return []syscall.NetlinkMessage{{Data: data}}
}

func serialize(t *testing.T, l ...gopacket.SerializableLayer) []byte {
	t.Helper()
	buf := gopacket.NewSerializeBuffer()
	opts := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	require.NoError(t, gopacket.SerializeLayers(buf, opts, l...), "failed to serialize test frame")
	return buf.Bytes()
}

func TestParseMsg(t *testing.T) {
	srcMAC := net.HardwareAddr{0x0a, 0x58, 0x0a, 0xf4, 0x00, 0x05}
	dstMAC := net.HardwareAddr{0x0a, 0x58, 0x0a, 0xf4, 0x00, 0x06}
	arpFrame := serialize(t,
		&layers.Ethernet{SrcMAC: srcMAC, DstMAC: layers.EthernetBroadcast, EthernetType: layers.EthernetTypeARP},
		&layers.ARP{
			AddrType:          layers.LinkTypeEthernet,
			Protocol:          layers.EthernetTypeIPv4,
			HwAddressSize:     6,
			ProtAddressSize:   4,
			Operation:         layers.ARPRequest,
			SourceHwAddress:   srcMAC,
			SourceProtAddress: net.IP{10, 244, 0, 5},
			DstHwAddress:      net.HardwareAddr{0, 0, 0, 0, 0, 0},
			DstProtAddress:    net.IP{10, 244, 0, 6},
		})
	ipFrame := serialize(t,
		&layers.Ethernet{SrcMAC: srcMAC, DstMAC: dstMAC, EthernetType: layers.EthernetTypeIPv4},
		&layers.IPv4{Version: 4, IHL: 5, TTL: 64, Protocol: layers.IPProtocolUDP,
			SrcIP: net.IP{10, 244, 0, 5}, DstIP: net.IP{10, 244, 0, 6}})
	ipv6Frame := serialize(t,
		&layers.Ethernet{SrcMAC: srcMAC, DstMAC: dstMAC, EthernetType: layers.EthernetTypeIPv6},
		&layers.IPv6{Version: 6, HopLimit: 64, NextHeader: layers.IPProtocolNoNextHeader,
			SrcIP: net.ParseIP("fd00:10:244::5"), DstIP: net.ParseIP("fd00:10:244::6")})

	tests := []struct {
		name            string
		frame           []byte
		printFullPacket bool
		srcIP, dstIP    string
		expected        []string
		expectedContain string
	}{
		{
			name:     "IP packet prints its addresses",
			frame:    ipFrame,
			expected: []string{"src=10.244.0.5, dst=10.244.0.6\n"},
		},
		{
			name:     "IPv6 packet prints its addresses",
			frame:    ipv6Frame,
			expected: []string{"src=fd00:10:244::5, dst=fd00:10:244::6\n"},
		},
		{
			name:     "IP packet matching both filters is printed",
			frame:    ipFrame,
			srcIP:    "10.244.0.5",
			dstIP:    "10.244.0.6",
			expected: []string{"src=10.244.0.5, dst=10.244.0.6\n"},
		},
		{
			name:  "IP packet not matching the source filter is skipped",
			frame: ipFrame,
			srcIP: "10.244.0.7",
		},
		{
			name:  "IP packet not matching the destination filter is skipped",
			frame: ipFrame,
			dstIP: "10.244.0.7",
		},
		{
			name:     "ARP packet is reported without addresses",
			frame:    arpFrame,
			expected: []string{"non-IP packet\n"},
		},
		{
			name:            "ARP packet is printed in full",
			frame:           arpFrame,
			printFullPacket: true,
			expectedContain: "ARP",
		},
		{
			name:  "ARP packet never matches a source filter",
			frame: arpFrame,
			srcIP: "10.244.0.5",
		},
		{
			name:  "ARP packet never matches a destination filter",
			frame: arpFrame,
			dstIP: "10.244.0.6",
		},
		{
			name:     "frame cut short in its Ethernet header is reported without addresses",
			frame:    ipFrame[:10],
			expected: []string{"non-IP packet\n"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewSampleReader(false, false, tt.printFullPacket, false, 1, 123, tt.srcIP, tt.dstIP, "")
			var printed []string
			err := r.parseMsg(sampleMsg(tt.frame), func(a ...any) {
				printed = append(printed, fmt.Sprint(a...))
			})
			require.NoError(t, err, "failed to parse sample message")
			if tt.expectedContain != "" {
				require.Len(t, printed, 1, "expected one printed line")
				assert.Contains(t, printed[0], tt.expectedContain, "unexpected full packet dump")
				return
			}
			assert.Equal(t, tt.expected, printed, "unexpected printed output")
		})
	}
}
