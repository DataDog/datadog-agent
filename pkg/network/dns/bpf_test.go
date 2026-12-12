// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package dns

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/bpf"

	"github.com/DataDog/datadog-agent/pkg/network/config"
)

func TestGenerateBPFFilter(t *testing.T) {
	tests := []struct {
		name             string
		ports            []int
		collectDNSStats  bool
		expectAssembleOK bool
	}{
		{
			name:             "default port 53",
			ports:            []int{53},
			collectDNSStats:  true,
			expectAssembleOK: true,
		},
		{
			name:             "multiple ports",
			ports:            []int{53, 5353},
			collectDNSStats:  true,
			expectAssembleOK: true,
		},
		{
			name:             "custom port only",
			ports:            []int{8053},
			collectDNSStats:  true,
			expectAssembleOK: true,
		},
		{
			name:             "stats disabled",
			ports:            []int{53},
			collectDNSStats:  false,
			expectAssembleOK: true,
		},
		{
			name:             "multiple ports stats disabled",
			ports:            []int{53, 5353, 8053},
			collectDNSStats:  false,
			expectAssembleOK: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{
				DNSMonitoringPortList: tt.ports,
				CollectDNSStats:       tt.collectDNSStats,
			}

			rawIns, err := generateBPFFilter(cfg)
			if tt.expectAssembleOK {
				require.NoError(t, err)
				require.NotEmpty(t, rawIns)
			}
		})
	}
}

func TestBPFFilterMatchesPackets(t *testing.T) {
	tests := []struct {
		name            string
		ports           []int
		collectDNSStats bool
		packets         []testPacket
	}{
		{
			name:            "default port 53 with stats",
			ports:           []int{53},
			collectDNSStats: true,
			packets: []testPacket{
				{desc: "IPv4 UDP src port 53", ipv6: false, proto: 0x11, srcPort: 53, dstPort: 12345, shouldMatch: true},
				{desc: "IPv4 UDP dst port 53", ipv6: false, proto: 0x11, srcPort: 12345, dstPort: 53, shouldMatch: true},
				{desc: "IPv4 UDP port 80", ipv6: false, proto: 0x11, srcPort: 80, dstPort: 8080, shouldMatch: false},
				{desc: "IPv4 TCP src port 53", ipv6: false, proto: 0x6, srcPort: 53, dstPort: 12345, shouldMatch: true},
				{desc: "IPv4 TCP dst port 53", ipv6: false, proto: 0x6, srcPort: 12345, dstPort: 53, shouldMatch: true},
				{desc: "IPv6 UDP src port 53", ipv6: true, proto: 0x11, srcPort: 53, dstPort: 12345, shouldMatch: true},
				{desc: "IPv6 UDP dst port 53", ipv6: true, proto: 0x11, srcPort: 12345, dstPort: 53, shouldMatch: true},
				{desc: "IPv6 UDP port 80", ipv6: true, proto: 0x11, srcPort: 80, dstPort: 8080, shouldMatch: false},
				{desc: "IPv4 TCP src port 80", ipv6: false, proto: 0x6, srcPort: 80, dstPort: 12345, shouldMatch: false},
				{desc: "IPv4 TCP dst port 80", ipv6: false, proto: 0x6, srcPort: 12345, dstPort: 80, shouldMatch: false},
				{desc: "IPv4 TCP src port 443", ipv6: false, proto: 0x6, srcPort: 80, dstPort: 12345, shouldMatch: false},
				{desc: "IPv4 TCP dst port 443", ipv6: false, proto: 0x6, srcPort: 12345, dstPort: 80, shouldMatch: false},
			},
		},
		{
			name:            "default port 53 stats disabled",
			ports:           []int{53},
			collectDNSStats: false,
			packets: []testPacket{
				{desc: "IPv4 UDP src port 53", ipv6: false, proto: 0x11, srcPort: 53, dstPort: 12345, shouldMatch: true},
				{desc: "IPv4 UDP dst port 53 only", ipv6: false, proto: 0x11, srcPort: 12345, dstPort: 53, shouldMatch: false},
			},
		},
		{
			name:            "multiple ports",
			ports:           []int{53, 5353},
			collectDNSStats: true,
			packets: []testPacket{
				{desc: "IPv4 UDP src port 53", ipv6: false, proto: 0x11, srcPort: 53, dstPort: 12345, shouldMatch: true},
				{desc: "IPv4 UDP src port 5353", ipv6: false, proto: 0x11, srcPort: 5353, dstPort: 12345, shouldMatch: true},
				{desc: "IPv4 UDP dst port 53", ipv6: false, proto: 0x11, srcPort: 12345, dstPort: 53, shouldMatch: true},
				{desc: "IPv4 UDP dst port 5353", ipv6: false, proto: 0x11, srcPort: 12345, dstPort: 5353, shouldMatch: true},
				{desc: "IPv4 UDP no match", ipv6: false, proto: 0x11, srcPort: 80, dstPort: 8080, shouldMatch: false},
				{desc: "IPv6 UDP src port 5353", ipv6: true, proto: 0x11, srcPort: 5353, dstPort: 12345, shouldMatch: true},
				{desc: "IPv4 TCP src port 80", ipv6: false, proto: 0x6, srcPort: 80, dstPort: 12345, shouldMatch: false},
				{desc: "IPv4 TCP dst port 80", ipv6: false, proto: 0x6, srcPort: 12345, dstPort: 80, shouldMatch: false},
				{desc: "IPv4 TCP src port 443", ipv6: false, proto: 0x6, srcPort: 80, dstPort: 12345, shouldMatch: false},
				{desc: "IPv4 TCP dst port 443", ipv6: false, proto: 0x6, srcPort: 12345, dstPort: 80, shouldMatch: false},
			},
		},
		{
			name:            "custom port 8053",
			ports:           []int{8053},
			collectDNSStats: true,
			packets: []testPacket{
				{desc: "IPv4 UDP src port 8053", ipv6: false, proto: 0x11, srcPort: 8053, dstPort: 12345, shouldMatch: true},
				{desc: "IPv4 UDP dst port 8053", ipv6: false, proto: 0x11, srcPort: 12345, dstPort: 8053, shouldMatch: true},
				{desc: "IPv4 UDP port 53 no match", ipv6: false, proto: 0x11, srcPort: 53, dstPort: 12345, shouldMatch: false},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{
				DNSMonitoringPortList: tt.ports,
				CollectDNSStats:       tt.collectDNSStats,
			}

			rawIns, err := generateBPFFilter(cfg)
			require.NoError(t, err)

			// Convert RawInstruction to Instruction for VM
			ins := make([]bpf.Instruction, len(rawIns))
			for i, raw := range rawIns {
				ins[i] = raw.Disassemble()
			}

			for _, pkt := range tt.packets {
				vm := newFilterVM(t, ins, l3Proto(pkt.ipv6))
				packet := buildTestPacket(pkt.ipv6, pkt.proto, pkt.srcPort, pkt.dstPort)
				result, err := vm.Run(packet)
				require.NoError(t, err, pkt.desc)

				if pkt.shouldMatch {
					assert.Greater(t, result, 0, "expected match for: %s", pkt.desc)
				} else {
					assert.Equal(t, 0, result, "expected no match for: %s", pkt.desc)
				}
			}
		})
	}
}

type testPacket struct {
	desc        string
	ipv6        bool
	proto       uint8 // 0x6=TCP, 0x11=UDP
	srcPort     uint16
	dstPort     uint16
	shouldMatch bool
}

func buildTestPacket(ipv6 bool, proto uint8, srcPort, dstPort uint16) []byte {
	if ipv6 {
		return buildIPv6Packet(proto, srcPort, dstPort)
	}
	return buildIPv4Packet(proto, srcPort, dstPort)
}

func TestBPFFilterNetworkHeaderEdgeCases(t *testing.T) {
	cfg := &config.Config{
		DNSMonitoringPortList: []int{53},
		CollectDNSStats:       true,
	}
	rawIns, err := generateBPFFilter(cfg)
	require.NoError(t, err)
	ins := make([]bpf.Instruction, len(rawIns))
	for i, raw := range rawIns {
		ins[i] = raw.Disassemble()
	}

	// IPv4 header with one 4-byte option: the ports come after IHL*4 = 24 bytes.
	withOptions := make([]byte, 44)
	withOptions[0] = 0x46 // version=4, IHL=6
	withOptions[9] = 0x11 // UDP
	binary.BigEndian.PutUint16(withOptions[24:26], 53)
	binary.BigEndian.PutUint16(withOptions[26:28], 12345)
	// A port 53 at the offset the ports have without options must be ignored.
	withOptionsWrongOffset := slices.Clone(withOptions)
	binary.BigEndian.PutUint16(withOptionsWrongOffset[20:22], 53)
	binary.BigEndian.PutUint16(withOptionsWrongOffset[24:26], 80)

	nonFirstFragment := buildIPv4Packet(0x11, 53, 12345)
	binary.BigEndian.PutUint16(nonFirstFragment[6:8], 0x00b9) // fragment offset 185

	tests := []struct {
		desc        string
		l3Proto     uint32
		packet      []byte
		shouldMatch bool
	}{
		{desc: "IPv4 with options, src port 53", l3Proto: 0x0800, packet: withOptions, shouldMatch: true},
		{desc: "IPv4 with options, port 53 only where it would be without options", l3Proto: 0x0800, packet: withOptionsWrongOffset, shouldMatch: false},
		{desc: "IPv4 non-first fragment", l3Proto: 0x0800, packet: nonFirstFragment, shouldMatch: false},
		{desc: "IPv4 DNS packet with a non-IP skb->protocol (ARP)", l3Proto: 0x0806, packet: buildIPv4Packet(0x11, 53, 12345), shouldMatch: false},
	}
	for _, tt := range tests {
		vm := newFilterVM(t, ins, tt.l3Proto)
		result, err := vm.Run(tt.packet)
		require.NoError(t, err, tt.desc)
		if tt.shouldMatch {
			assert.Greater(t, result, 0, "expected match for: %s", tt.desc)
		} else {
			assert.Equal(t, 0, result, "expected no match for: %s", tt.desc)
		}
	}
}

// l3Proto returns the skb->protocol value (in host byte order, as the
// ancillary load returns it) of an IPv6 or IPv4 packet.
func l3Proto(ipv6 bool) uint32 {
	if ipv6 {
		return 0x86dd
	}
	return 0x0800
}

// newFilterVM returns a VM running the filter on a packet whose skb->protocol
// is l3Proto. The filter reads skb->protocol with an ancillary load in its
// first instruction, which bpf.VM doesn't implement, so the VM runs the filter
// with that instruction replaced by a constant load of the protocol. Jump
// offsets are unchanged, since the instruction count is.
func newFilterVM(t *testing.T, ins []bpf.Instruction, l3Proto uint32) *bpf.VM {
	t.Helper()
	require.Equal(t, bpf.LoadExtension{Num: bpf.ExtProto}, ins[0], "the filter must start by loading skb->protocol")
	for i, in := range ins[1:] {
		require.NotEqual(t, bpf.LoadExtension{Num: bpf.ExtProto}, in, "unexpected skb->protocol load at instruction %d", i+1)
	}

	vmIns := slices.Clone(ins)
	vmIns[0] = bpf.LoadConstant{Dst: bpf.RegA, Val: l3Proto}

	vm, err := bpf.NewVM(vmIns)
	require.NoError(t, err)
	return vm
}

// buildIPv4Packet returns an IPv4 packet as the DNS monitor's SOCK_DGRAM
// socket delivers it: starting at its network header, without a link-layer
// header.
func buildIPv4Packet(proto uint8, srcPort, dstPort uint16) []byte {
	packet := make([]byte, 40) // 20 (IP) + 20 (TCP/UDP header space)

	packet[0] = 0x45  // version=4, IHL=5 (20 bytes)
	packet[9] = proto // Protocol (TCP=6, UDP=17)
	packet[6] = 0     // Fragment offset = 0 (no fragmentation)
	packet[7] = 0     // Fragment offset (low bits)

	// TCP/UDP ports start at offset 20
	binary.BigEndian.PutUint16(packet[20:22], srcPort)
	binary.BigEndian.PutUint16(packet[22:24], dstPort)

	return packet
}

// buildIPv6Packet returns an IPv6 packet starting at its network header, as
// buildIPv4Packet does.
func buildIPv6Packet(proto uint8, srcPort, dstPort uint16) []byte {
	packet := make([]byte, 60) // 40 (IPv6) + 20 (TCP/UDP header space)

	packet[0] = 0x60  // version=6
	packet[6] = proto // Next Header (TCP=6, UDP=17)

	// TCP/UDP ports start at offset 40
	binary.BigEndian.PutUint16(packet[40:42], srcPort)
	binary.BigEndian.PutUint16(packet[42:44], dstPort)

	return packet
}
