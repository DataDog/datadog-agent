// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package mesh

import (
	"encoding/binary"
	"net/netip"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStructLayoutMatchesC(t *testing.T) {
	// Must match pkg/network/ebpf/c/conn_tuple.h (48 bytes) and mesh/types.h (88 bytes).
	assert.Equal(t, uintptr(48), unsafe.Sizeof(RawConnTuple{}))
	assert.Equal(t, uintptr(88), unsafe.Sizeof(EventHeader{}))
	assert.Equal(t, 88, EventHeaderSize)

	var h EventHeader
	assert.Equal(t, uintptr(0), unsafe.Offsetof(h.TsNs))
	assert.Equal(t, uintptr(8), unsafe.Offsetof(h.Tuple))
	assert.Equal(t, uintptr(56), unsafe.Offsetof(h.HandlePtr))
	assert.Equal(t, uintptr(64), unsafe.Offsetof(h.Pid))
	assert.Equal(t, uintptr(68), unsafe.Offsetof(h.Tid))
	assert.Equal(t, uintptr(72), unsafe.Offsetof(h.Len))
	assert.Equal(t, uintptr(76), unsafe.Offsetof(h.EventType))
	assert.Equal(t, uintptr(77), unsafe.Offsetof(h.ProxyType))
	assert.Equal(t, uintptr(78), unsafe.Offsetof(h.Dir))
	assert.Equal(t, uintptr(79), unsafe.Offsetof(h.Flags))
	assert.Equal(t, uintptr(80), unsafe.Offsetof(h.AD))
}

func TestRawConnTupleToConnKey(t *testing.T) {
	// IPv4: 100.64.69.245:40624 -> 100.64.132.19:15008
	srcIP := netip.MustParseAddr("100.64.69.245").As4()
	dstIP := netip.MustParseAddr("100.64.132.19").As4()
	raw := RawConnTuple{
		SaddrL:   uint64(binary.LittleEndian.Uint32(srcIP[:])),
		DaddrL:   uint64(binary.LittleEndian.Uint32(dstIP[:])),
		Sport:    40624,
		Dport:    15008,
		Netns:    4026532672,
		Pid:      9729,
		Metadata: connTypeTCP,
	}

	ck := raw.ToConnKey()
	assert.False(t, ck.IsV6)
	assert.True(t, raw.IsTCP())
	assert.Equal(t, netip.MustParseAddr("100.64.69.245"), ck.SrcAddr)
	assert.Equal(t, netip.MustParseAddr("100.64.132.19"), ck.DstAddr)
	assert.Equal(t, uint16(40624), ck.Sport)
	assert.Equal(t, uint16(15008), ck.Dport)
	assert.Equal(t, uint32(4026532672), ck.Netns)

	// IPv6
	v6Src := netip.MustParseAddr("2001:db8::1").As16()
	v6Dst := netip.MustParseAddr("2001:db8::2").As16()
	rawV6 := RawConnTuple{
		SaddrH:   binary.LittleEndian.Uint64(v6Src[0:8]),
		SaddrL:   binary.LittleEndian.Uint64(v6Src[8:16]),
		DaddrH:   binary.LittleEndian.Uint64(v6Dst[0:8]),
		DaddrL:   binary.LittleEndian.Uint64(v6Dst[8:16]),
		Sport:    12345,
		Dport:    15008,
		Metadata: connTypeTCP | connV6,
	}
	ckV6 := rawV6.ToConnKey()
	assert.True(t, ckV6.IsV6)
	assert.Equal(t, netip.MustParseAddr("2001:db8::1"), ckV6.SrcAddr)
	assert.Equal(t, netip.MustParseAddr("2001:db8::2"), ckV6.DstAddr)
}

func TestDecodeEvent(t *testing.T) {
	payload := []byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")
	hdr := EventHeader{
		TsNs:      123456789,
		HandlePtr: 0xdeadbeef,
		Pid:       9921,
		Tid:       9922,
		Len:       uint32(len(payload)),
		EventType: EventTypeData,
		ProxyType: ProxyTypeEnvoy,
		Dir:       DirectionRX,
		Flags:     FlagTupleBound,
	}

	raw := make([]byte, EventHeaderSize+256)
	copy(raw[:EventHeaderSize], (*[EventHeaderSize]byte)(unsafe.Pointer(&hdr))[:])
	copy(raw[EventHeaderSize:], payload)

	ev, err := DecodeEvent(raw)
	require.NoError(t, err)
	assert.Equal(t, EventTypeData, ev.Header.EventType)
	assert.Equal(t, ProxyTypeEnvoy, ev.Header.ProxyType)
	assert.Equal(t, uint64(0xdeadbeef), ev.Header.HandlePtr)
	assert.Equal(t, payload, ev.Payload)

	// Too short header
	_, err = DecodeEvent(raw[:10])
	require.Error(t, err)

	// Length exceeds record buffer
	hdr.Len = 500
	copy(raw[:EventHeaderSize], (*[EventHeaderSize]byte)(unsafe.Pointer(&hdr))[:])
	_, err = DecodeEvent(raw)
	require.Error(t, err)
}
