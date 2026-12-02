// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build darwin

package filter

import (
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
	"github.com/google/gopacket/pcap"
	"github.com/google/gopacket/pcapgo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ddsync "github.com/DataDog/datadog-agent/pkg/util/sync"
)

var serializeOpts = gopacket.SerializeOptions{FixLengths: true}

var zeroMAC = net.HardwareAddr{0, 0, 0, 0, 0, 0}

// newTestInterfaceHandle creates an interfaceHandle with dirDecoder and
// goPacketLayerType set for tests (same as production addInterface).
func newTestInterfaceHandle(ifaceName string, linkType layers.LinkType, localAddrs map[netip.Addr]struct{}) *interfaceHandle {
	return &interfaceHandle{
		ifaceName:         ifaceName,
		linkType:          linkType,
		goPacketLayerType: linkTypeToLayerType(linkType),
		dirDecoder:        newDirectionDecoder(),
		localAddrs:        localAddrs,
	}
}

func TestDarwinPacketSourceInterfaceMatrix(t *testing.T) {
	for _, tc := range []struct {
		name     string
		flags    net.Flags
		eligible bool
	}{
		{name: "lo0", flags: net.FlagLoopback, eligible: false},
		{name: "en0", eligible: true},
		{name: "en7", eligible: true},
		{name: "utun0", eligible: true},
		{name: "bridge0", eligible: false},
		{name: "vlan0", eligible: false},
		{name: "vmenet0", eligible: false},
		{name: "pktap0", eligible: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.eligible, isEligibleInterface(net.Interface{Name: tc.name, Flags: tc.flags}))
		})
	}
}

// buildIPv4Packet constructs an Ethernet + IPv4 packet using gopacket.
// srcIP and dstIP are 4-byte IPv4 addresses.
func buildIPv4Packet(srcIP, dstIP [4]byte) []byte {
	buf := gopacket.NewSerializeBuffer()
	err := gopacket.SerializeLayers(buf, serializeOpts,
		&layers.Ethernet{
			SrcMAC:       zeroMAC,
			DstMAC:       zeroMAC,
			EthernetType: layers.EthernetTypeIPv4,
		},
		&layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolTCP,
			SrcIP:    net.IP(srcIP[:]),
			DstIP:    net.IP(dstIP[:]),
		},
	)
	if err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// buildIPv6Packet constructs an Ethernet + IPv6 packet using gopacket.
// srcIP and dstIP are 16-byte IPv6 addresses.
func buildIPv6Packet(srcIP, dstIP [16]byte) []byte {
	buf := gopacket.NewSerializeBuffer()
	err := gopacket.SerializeLayers(buf, serializeOpts,
		&layers.Ethernet{
			SrcMAC:       zeroMAC,
			DstMAC:       zeroMAC,
			EthernetType: layers.EthernetTypeIPv6,
		},
		&layers.IPv6{
			Version:    6,
			NextHeader: layers.IPProtocolTCP,
			HopLimit:   64,
			SrcIP:      net.IP(srcIP[:]),
			DstIP:      net.IP(dstIP[:]),
		},
	)
	if err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func TestDeterminePacketDirection_IPv4_Outgoing(t *testing.T) {
	// Local is 192.168.1.1, remote is 10.0.0.1. Packet from local to remote = outgoing.
	local := [4]byte{192, 168, 1, 1}
	remote := [4]byte{10, 0, 0, 1}
	data := buildIPv4Packet(local, remote)

	ih := newTestInterfaceHandle("test", layers.LinkTypeEthernet, map[netip.Addr]struct{}{netip.AddrFrom4(local): {}})

	dir := ih.determinePacketDirection(data)
	assert.Equal(t, uint8(PacketOutgoing), dir, "src local, dst remote should be PACKET_OUTGOING")
}

func TestDeterminePacketDirection_IPv4_Host(t *testing.T) {
	// Remote to local = incoming (PACKET_HOST).
	local := [4]byte{192, 168, 1, 1}
	remote := [4]byte{10, 0, 0, 1}
	data := buildIPv4Packet(remote, local)

	ih := newTestInterfaceHandle("test", layers.LinkTypeEthernet, map[netip.Addr]struct{}{netip.AddrFrom4(local): {}})

	dir := ih.determinePacketDirection(data)
	assert.Equal(t, uint8(PacketHost), dir, "src remote, dst local should be PACKET_HOST")
}

func TestDeterminePacketDirection_IPv4_ShortData(t *testing.T) {
	// Truncated packet: only 20 bytes (no full IPv4 header after ethernet).
	data := make([]byte, 20)
	data[12] = 0x08
	data[13] = 0x00

	ih := newTestInterfaceHandle("test", layers.LinkTypeEthernet, map[netip.Addr]struct{}{netip.AddrFrom4([4]byte{192, 168, 1, 1}): {}})

	dir := ih.determinePacketDirection(data)
	assert.Equal(t, uint8(PacketHost), dir, "truncated packet should default to PACKET_HOST")
}

func TestDeterminePacketDirection_IPv4_VeryShort(t *testing.T) {
	// Less than 14 bytes: no ethernet.
	ih := newTestInterfaceHandle("test", layers.LinkTypeEthernet, map[netip.Addr]struct{}{})
	dir := ih.determinePacketDirection([]byte{1, 2, 3})
	assert.Equal(t, uint8(PacketHost), dir, "very short data should default to PACKET_HOST")
}

func TestDeterminePacketDirection_IPv6_Outgoing(t *testing.T) {
	var local [16]byte
	local[15] = 1 // ::1
	var remote [16]byte
	remote[15] = 2 // ::2
	data := buildIPv6Packet(local, remote)

	ih := newTestInterfaceHandle("test", layers.LinkTypeEthernet, map[netip.Addr]struct{}{netip.AddrFrom16(local): {}})

	dir := ih.determinePacketDirection(data)
	assert.Equal(t, uint8(PacketOutgoing), dir, "IPv6 src local, dst remote should be PACKET_OUTGOING")
}

func TestDeterminePacketDirection_IPv6_Host(t *testing.T) {
	var local [16]byte
	local[15] = 1
	var remote [16]byte
	remote[15] = 2
	data := buildIPv6Packet(remote, local)

	ih := newTestInterfaceHandle("test", layers.LinkTypeEthernet, map[netip.Addr]struct{}{netip.AddrFrom16(local): {}})

	dir := ih.determinePacketDirection(data)
	assert.Equal(t, uint8(PacketHost), dir, "IPv6 src remote, dst local should be PACKET_HOST")
}

func TestDeterminePacketDirection_IPv6_ShortData(t *testing.T) {
	// IPv6 header is 40 bytes; total need 14+40=54. Provide only 14+20.
	data := make([]byte, 34)
	data[12] = 0x86
	data[13] = 0xDD

	ih := newTestInterfaceHandle("test", layers.LinkTypeEthernet, map[netip.Addr]struct{}{})
	dir := ih.determinePacketDirection(data)
	assert.Equal(t, uint8(PacketHost), dir, "truncated IPv6 packet should default to PACKET_HOST")
}

func TestDeterminePacketDirection_NonIP_EtherType(t *testing.T) {
	// EtherType 0x0806 (ARP) or similar: should return PACKET_HOST.
	data := make([]byte, 14)
	data[12] = 0x08
	data[13] = 0x06

	ih := newTestInterfaceHandle("test", layers.LinkTypeEthernet, map[netip.Addr]struct{}{})
	dir := ih.determinePacketDirection(data)
	assert.Equal(t, uint8(PacketHost), dir, "non-IP ethertype should default to PACKET_HOST")
}

// ============================================================================
// Loopback (utun / VPN interface) direction tests
//
// BSD loopback format (DLT_NULL / LinkTypeNull):
//   bytes 0-3  : address family, little-endian (AF_INET=2, AF_INET6=28 on macOS)
//   bytes 4+   : raw IP header
//
// IPv4: src at offset 4+12=16, dst at 4+16=20
// IPv6: src at offset 4+8=12,  dst at 4+24=28
// ============================================================================

// buildLoopbackIPv4Packet builds a BSD loopback (DLT_NULL) + IPv4 packet using gopacket.
// The 4-byte loopback header encodes AF_INET (2) in little-endian host byte order.
func buildLoopbackIPv4Packet(srcIP, dstIP [4]byte) []byte {
	buf := gopacket.NewSerializeBuffer()
	err := gopacket.SerializeLayers(buf, serializeOpts,
		&layers.Loopback{Family: layers.ProtocolFamilyIPv4},
		&layers.IPv4{
			Version:  4,
			TTL:      64,
			Protocol: layers.IPProtocolTCP,
			SrcIP:    net.IP(srcIP[:]),
			DstIP:    net.IP(dstIP[:]),
		},
	)
	if err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// buildLoopbackIPv6Packet builds a BSD loopback (DLT_NULL) + IPv6 packet using gopacket.
// The 4-byte loopback header encodes AF_INET6 as used on FreeBSD/macOS (28) in little-endian.
func buildLoopbackIPv6Packet(srcIP, dstIP [16]byte) []byte {
	buf := gopacket.NewSerializeBuffer()
	err := gopacket.SerializeLayers(buf, serializeOpts,
		&layers.Loopback{Family: layers.ProtocolFamilyIPv6FreeBSD},
		&layers.IPv6{
			Version:    6,
			NextHeader: layers.IPProtocolTCP,
			HopLimit:   64,
			SrcIP:      net.IP(srcIP[:]),
			DstIP:      net.IP(dstIP[:]),
		},
	)
	if err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func TestDeterminePacketDirection_Loopback_IPv4_Outgoing(t *testing.T) {
	local := [4]byte{10, 0, 0, 1}
	remote := [4]byte{8, 8, 8, 8}
	data := buildLoopbackIPv4Packet(local, remote)

	ih := newTestInterfaceHandle("utun0", layers.LinkTypeNull, map[netip.Addr]struct{}{netip.AddrFrom4(local): {}})
	assert.Equal(t, uint8(PacketOutgoing), ih.determinePacketDirection(data),
		"loopback IPv4: src local, dst remote should be PacketOutgoing")
}

func TestDeterminePacketDirection_Loopback_IPv4_Host(t *testing.T) {
	local := [4]byte{10, 0, 0, 1}
	remote := [4]byte{8, 8, 8, 8}
	data := buildLoopbackIPv4Packet(remote, local)

	ih := newTestInterfaceHandle("utun0", layers.LinkTypeNull, map[netip.Addr]struct{}{netip.AddrFrom4(local): {}})
	assert.Equal(t, uint8(PacketHost), ih.determinePacketDirection(data),
		"loopback IPv4: src remote, dst local should be PacketHost")
}

func TestDeterminePacketDirection_Loopback_IPv6_Outgoing(t *testing.T) {
	var local, remote [16]byte
	local[15] = 1
	remote[15] = 2
	data := buildLoopbackIPv6Packet(local, remote)

	ih := newTestInterfaceHandle("utun0", layers.LinkTypeNull, map[netip.Addr]struct{}{netip.AddrFrom16(local): {}})
	assert.Equal(t, uint8(PacketOutgoing), ih.determinePacketDirection(data),
		"loopback IPv6: src local, dst remote should be PacketOutgoing")
}

func TestDeterminePacketDirection_Loopback_IPv6_Host(t *testing.T) {
	var local, remote [16]byte
	local[15] = 1
	remote[15] = 2
	data := buildLoopbackIPv6Packet(remote, local)

	ih := newTestInterfaceHandle("utun0", layers.LinkTypeNull, map[netip.Addr]struct{}{netip.AddrFrom16(local): {}})
	assert.Equal(t, uint8(PacketHost), ih.determinePacketDirection(data),
		"loopback IPv6: src remote, dst local should be PacketHost")
}

func TestDeterminePacketDirection_Loopback_ShortData(t *testing.T) {
	// Fewer than 4 bytes — cannot read AF header.
	ih := newTestInterfaceHandle("utun0", layers.LinkTypeNull, map[netip.Addr]struct{}{})
	assert.Equal(t, uint8(PacketHost), ih.determinePacketDirection([]byte{2, 0}),
		"loopback: fewer than 4 bytes should default to PacketHost")
}

func TestDeterminePacketDirection_Loopback_UnknownAF(t *testing.T) {
	// AF=99 is not AF_INET or AF_INET6.
	buf := make([]byte, 4+20)
	buf[0] = 99
	ih := newTestInterfaceHandle("utun0", layers.LinkTypeNull, map[netip.Addr]struct{}{})
	assert.Equal(t, uint8(PacketHost), ih.determinePacketDirection(buf),
		"loopback: unknown AF should default to PacketHost")
}

func TestDeterminePacketDirection_Loopback_IPv4_TruncatedIP(t *testing.T) {
	// AF_INET header present but IPv4 header is too short (< 20 bytes after the 4-byte prefix).
	buf := make([]byte, 4+10) // only 10 bytes of IP instead of 20
	buf[0] = 2                // AF_INET
	ih := newTestInterfaceHandle("utun0", layers.LinkTypeNull, map[netip.Addr]struct{}{})
	assert.Equal(t, uint8(PacketHost), ih.determinePacketDirection(buf),
		"loopback: truncated IPv4 header should default to PacketHost")
}

func TestLibpcapSource_BufferPool_LargeSnapLen(t *testing.T) {
	const largeSnapLen = 8192 // larger than defaultSnapLen (4096)

	// Build a LibpcapSource directly so we can exercise the pool methods
	// without opening any real pcap handles (which would require root).
	ps := &LibpcapSource{}
	ps.bufPool = ddsync.NewSlicePool[byte](largeSnapLen, largeSnapLen)

	buf := ps.getBuffer()
	require.Equal(t, largeSnapLen, cap(buf), "pool should vend buffers sized to snapLen")

	// Simulate receiving a packet larger than the old defaultSnapLen (4096).
	// Before the fix this line would have panicked with "slice bounds out of range".
	simulatedPacketLen := 7000
	require.LessOrEqual(t, simulatedPacketLen, cap(buf),
		"simulated packet must fit in the buffer")
	buf = buf[:simulatedPacketLen]
	copy(buf, make([]byte, simulatedPacketLen))

	ps.putBuffer(buf)

	// After putBuffer the pool must restore the buffer to full capacity.
	buf2 := ps.getBuffer()
	assert.Equal(t, largeSnapLen, cap(buf2),
		"putBuffer must restore capacity so the next caller does not panic")
	ps.putBuffer(buf2)
}

func TestLibpcapSource_BufferPool_DefaultSnapLen(t *testing.T) {
	// Sanity check: the default snapLen (4096) path still works correctly.
	ps := &LibpcapSource{}
	ps.bufPool = ddsync.NewSlicePool[byte](defaultSnapLen, defaultSnapLen)

	buf := ps.getBuffer()
	assert.Equal(t, defaultSnapLen, cap(buf))

	// Simulate a small packet.
	buf = buf[:100]
	ps.putBuffer(buf)

	buf2 := ps.getBuffer()
	assert.Equal(t, defaultSnapLen, cap(buf2))
	ps.putBuffer(buf2)
}

func TestCopyPacket(t *testing.T) {
	const snapLen = 142 // snapLen at which the crash was observed

	t.Run("fits", func(t *testing.T) {
		data := make([]byte, 100)
		out, truncated := copyPacket(make([]byte, snapLen), data)
		assert.False(t, truncated)
		assert.Len(t, out, 100)
	})

	t.Run("oversized capture is truncated instead of panicking", func(t *testing.T) {
		// Lengths observed in production panics: [:143] [:151] [:245] [:986] with capacity 142.
		for _, n := range []int{snapLen + 1, 151, 245, 986} {
			data := make([]byte, n)
			for i := range data {
				data[i] = byte(i)
			}
			out, truncated := copyPacket(make([]byte, snapLen), data)
			assert.True(t, truncated, "len %d", n)
			require.Len(t, out, snapLen, "len %d", n)
			assert.Equal(t, data[:snapLen], out, "len %d", n)
		}
	})
}

func TestLibpcapSourceCapturesInterfaceIndex(t *testing.T) {
	ps := &LibpcapSource{
		interfaces: map[string]*interfaceHandle{"en0": {ifaceName: "en0", ifaceIndex: 14}},
		exit:       make(chan struct{}),
	}

	assert.True(t, ps.CapturesInterfaceIndex(14))
	assert.False(t, ps.CapturesInterfaceIndex(1), "an interface without a capture handle is not covered")
	assert.False(t, ps.CapturesInterfaceIndex(0), "an unknown interface index is not covered")

	close(ps.exit)
	assert.False(t, ps.CapturesInterfaceIndex(14), "a closed source covers nothing")
}

// buildUDPPacket constructs an Ethernet + IPv4 + UDP packet to dstPort.
func buildUDPPacket(dstPort uint16) []byte {
	buf := gopacket.NewSerializeBuffer()
	err := gopacket.SerializeLayers(buf, serializeOpts,
		&layers.Ethernet{SrcMAC: zeroMAC, DstMAC: zeroMAC, EthernetType: layers.EthernetTypeIPv4},
		&layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: net.IP{192, 0, 2, 1}, DstIP: net.IP{198, 51, 100, 1}},
		&layers.UDP{SrcPort: 51000, DstPort: layers.UDPPort(dstPort)},
		gopacket.Payload("dns"),
	)
	if err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// openUDPCapture returns a handle reading a capture of UDP packets to ports.
// A capture file stands in for an interface, since opening one needs root.
func openUDPCapture(t *testing.T, ports ...uint16) *pcap.Handle {
	path := filepath.Join(t.TempDir(), "udp.pcap")
	f, err := os.Create(path)
	require.NoError(t, err)
	w := pcapgo.NewWriter(f)
	require.NoError(t, w.WriteFileHeader(defaultSnapLen, layers.LinkTypeEthernet))
	for _, port := range ports {
		data := buildUDPPacket(port)
		require.NoError(t, w.WritePacket(gopacket.CaptureInfo{CaptureLength: len(data), Length: len(data)}, data))
	}
	require.NoError(t, f.Close())
	handle, err := pcap.OpenOffline(path)
	require.NoError(t, err)
	t.Cleanup(handle.Close)
	return handle
}

func TestLibpcapSourceUpdatesBPFFilter(t *testing.T) {
	handle := openUDPCapture(t, 443, 5300)
	ps := &LibpcapSource{}
	ih := &interfaceHandle{handle: handle, ifaceName: "test"}
	for _, expr := range []string{"udp port 443", "udp port 5300", "not a filter"} {
		ps.SetBPFFilter(expr)
		ps.updateBPFFilter(ih)
	}

	// The last filter does not compile, so the one before it stays.
	var ports []uint16
	for {
		data, _, err := handle.ZeroCopyReadPacketData()
		if err != nil {
			break
		}
		udp := gopacket.NewPacket(data, layers.LayerTypeEthernet, gopacket.NoCopy).Layer(layers.LayerTypeUDP).(*layers.UDP)
		ports = append(ports, uint16(udp.DstPort))
	}
	assert.Equal(t, []uint16{5300}, ports)
}

func TestLibpcapSourceRetriesFailedBPFFilter(t *testing.T) {
	ps := &LibpcapSource{}
	ih := &interfaceHandle{handle: openUDPCapture(t), ifaceName: "test"}
	ps.SetBPFFilter("udp port 443")
	ps.updateBPFFilter(ih)
	installed := ih.bpfFilter

	ps.SetBPFFilter("not a filter")
	ps.updateBPFFilter(ih)
	assert.Same(t, installed, ih.bpfFilter, "a filter that fails to install is not taken as installed")
	assert.Equal(t, bpfFilterRetryMin, ih.bpfFilterRetryDelay)
	retry := ih.bpfFilterRetry
	ps.updateBPFFilter(ih)
	assert.Equal(t, retry, ih.bpfFilterRetry, "the filter is not retried before its backoff ends")

	ih.bpfFilterRetry = time.Time{}
	ps.updateBPFFilter(ih)
	assert.Same(t, installed, ih.bpfFilter)
	assert.Equal(t, 2*bpfFilterRetryMin, ih.bpfFilterRetryDelay, "a failed retry doubles the backoff")

	ps.SetBPFFilter("udp port 5300")
	ps.updateBPFFilter(ih)
	assert.Equal(t, "udp port 5300", *ih.bpfFilter, "a new filter is installed without waiting out the backoff")
	assert.Nil(t, ih.failedBPFFilter)
}

func TestLibpcapSourceIgnoresUnchangedBPFFilter(t *testing.T) {
	ps := &LibpcapSource{}
	ps.SetBPFFilter("port 53")
	installed := ps.bpfFilter.Load()

	ps.SetBPFFilter("port 53")
	assert.Same(t, installed, ps.bpfFilter.Load())

	ps.SetBPFFilter("port 53 or port 5353")
	assert.Equal(t, "port 53 or port 5353", *ps.bpfFilter.Load())
}

func TestDarwinPacketInfoLengths(t *testing.T) {
	info := &DarwinPacketInfo{
		originalLen: 1500,
		capturedLen: 256,
	}

	assert.Equal(t, 1500, info.OriginalLength())
	assert.Equal(t, 256, info.CapturedLength())
}
