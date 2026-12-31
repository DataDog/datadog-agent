// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package procnetroute

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func appendRTAttr(buf []byte, attrType uint16, val []byte) []byte {
	rtaLen := rtAttrLen + len(val)
	aligned := (rtaLen + 3) &^ 3
	attr := make([]byte, aligned)
	binary.NativeEndian.PutUint16(attr[0:2], uint16(rtaLen))
	binary.NativeEndian.PutUint16(attr[2:4], attrType)
	copy(attr[4:], val)
	return append(buf, attr...)
}

func appendU32Attr(buf []byte, attrType uint16, v uint32) []byte {
	var b [4]byte
	binary.NativeEndian.PutUint32(b[:], v)
	return appendRTAttr(buf, attrType, b[:])
}

func buildLinkMsg(ifindex int32, name string, linkIdx *uint32, netnsID *int32) []byte {
	msg := make([]byte, ifInfoLen)
	binary.NativeEndian.PutUint32(msg[4:8], uint32(ifindex))
	if name != "" {
		msg = appendRTAttr(msg, iflaIfname, append([]byte(name), 0))
	}
	if linkIdx != nil {
		msg = appendU32Attr(msg, iflaLink, *linkIdx)
	}
	if netnsID != nil {
		msg = appendU32Attr(msg, iflaLinkNetNSID, uint32(*netnsID))
	}
	return msg
}

func buildRouteMsg(family, dstLen, table, proto, scope, rtype uint8, flags uint32, attrs ...func([]byte) []byte) []byte {
	msg := make([]byte, rtMsgLen)
	msg[0] = family
	msg[1] = dstLen
	msg[4] = table
	msg[5] = proto
	msg[6] = scope
	msg[7] = rtype
	binary.NativeEndian.PutUint32(msg[8:12], flags)
	for _, fn := range attrs {
		msg = fn(msg)
	}
	return msg
}

func u32Ptr(v uint32) *uint32 { return &v }
func i32Ptr(v int32) *int32   { return &v }

func appendRTNexthop(buf []byte, flags, hops uint8, ifindex int32, attrs ...func([]byte) []byte) []byte {
	nh := make([]byte, rtNexthopLen)
	nh[2] = flags
	nh[3] = hops
	binary.NativeEndian.PutUint32(nh[4:8], uint32(ifindex))
	for _, fn := range attrs {
		nh = fn(nh)
	}
	binary.NativeEndian.PutUint16(nh[0:2], uint16(len(nh)))
	aligned := (len(nh) + 3) &^ 3
	if aligned > len(nh) {
		nh = append(nh, make([]byte, aligned-len(nh))...)
	}
	return append(buf, nh...)
}

func TestParseLinkPeers(t *testing.T) {
	msgs := [][]byte{
		buildLinkMsg(1, "lo", u32Ptr(1), nil),                 // self-link -> no suffix
		buildLinkMsg(2, "eth0", u32Ptr(5), i32Ptr(0)),         // cross-netns peer -> @if5
		buildLinkMsg(4, "docker0", nil, nil),                  // no IFLA_LINK -> no suffix
		buildLinkMsg(6, "veth132edf1f", u32Ptr(2), i32Ptr(1)), // cross-netns peer idx 2 -> @if2 (NOT @eth0)
		buildLinkMsg(8, "eth0.100", u32Ptr(2), nil),           // same-netns VLAN -> @eth0
		buildLinkMsg(9, "vethorphan", u32Ptr(99), nil),        // same-netns unknown peer -> @if99
		buildLinkMsg(10, "gre0", u32Ptr(0), nil),              // unbound tunnel -> @NONE
		{0x00, 0x01},                                          // truncated -> skipped
		buildLinkMsg(0, "invalid", u32Ptr(5), nil),            // zero ifindex -> skipped
	}

	ifNames, peers := ParseLinkPeers(msgs)

	assert.Equal(t, "lo", ifNames[1])
	assert.Equal(t, "eth0", ifNames[2])
	assert.Equal(t, "docker0", ifNames[4])
	assert.Equal(t, "veth132edf1f", ifNames[6])
	assert.Equal(t, "eth0.100", ifNames[8])

	assert.Empty(t, peers[1])
	assert.Equal(t, "@if5", peers[2])
	assert.Empty(t, peers[4])
	assert.Equal(t, "@if2", peers[6])
	assert.Equal(t, "@eth0", peers[8])
	assert.Equal(t, "@if99", peers[9])
	assert.Equal(t, "@NONE", peers[10])
}

func TestParseNetlinkRoutes(t *testing.T) {
	ifNames := map[int]string{
		1: "lo",
		2: "eth0",
		6: "veth132edf1f",
	}

	msgs := [][]byte{
		// Default route in RT_TABLE_MAIN
		buildRouteMsg(afInet, 0, rtTableMain, RTProtBoot, RTScopeUniverse, RTNUnicast, 0,
			func(b []byte) []byte { return appendRTAttr(b, rtaGateway, []byte{172, 18, 0, 1}) },
			func(b []byte) []byte { return appendU32Attr(b, rtaOIF, 2) },
			func(b []byte) []byte { return appendU32Attr(b, rtaTable, rtTableMain) },
		),
		// Direct host-scoped veth route: 10.244.0.2 dev veth132edf1f scope host
		buildRouteMsg(afInet, 32, rtTableMain, RTProtBoot, RTScopeHost, RTNUnicast, 0,
			func(b []byte) []byte { return appendRTAttr(b, rtaDst, []byte{10, 244, 0, 2}) },
			func(b []byte) []byte { return appendU32Attr(b, rtaOIF, 6) },
		),
		// Kernel subnet route: 172.18.0.0/16 dev eth0 proto kernel scope link src 172.18.0.2
		buildRouteMsg(afInet, 16, rtTableMain, RTProtKernel, RTScopeLink, RTNUnicast, RTNHFLinkdown,
			func(b []byte) []byte { return appendRTAttr(b, rtaDst, []byte{172, 18, 0, 0}) },
			func(b []byte) []byte { return appendU32Attr(b, rtaOIF, 2) },
			func(b []byte) []byte { return appendRTAttr(b, rtaPrefSrc, []byte{172, 18, 0, 2}) },
			func(b []byte) []byte { return appendU32Attr(b, rtaPriority, 100) },
		),
		// Local table route (table 255) -> must be filtered out
		buildRouteMsg(afInet, 32, 255, RTProtKernel, RTScopeHost, RTNLocal, 0,
			func(b []byte) []byte { return appendRTAttr(b, rtaDst, []byte{127, 0, 0, 1}) },
			func(b []byte) []byte { return appendU32Attr(b, rtaOIF, 1) },
			func(b []byte) []byte { return appendU32Attr(b, rtaTable, 255) },
		),
		// Cloned route -> must be filtered out in dump
		buildRouteMsg(afInet, 32, rtTableMain, RTProtUnspec, RTScopeUniverse, RTNUnicast, RTMFCloned,
			func(b []byte) []byte { return appendRTAttr(b, rtaDst, []byte{1, 1, 1, 1}) },
			func(b []byte) []byte { return appendU32Attr(b, rtaOIF, 2) },
		),
		// IPv6 route -> must be filtered out
		buildRouteMsg(10, 64, rtTableMain, RTProtKernel, RTScopeLink, RTNUnicast, 0),
		// Invalid dstLen > 32 -> must be filtered out
		buildRouteMsg(afInet, 33, rtTableMain, RTProtKernel, RTScopeLink, RTNUnicast, 0),
		// Unknown OIF -> degrades to "if42"
		buildRouteMsg(afInet, 24, rtTableMain, RTProtStatic, RTScopeLink, RTNUnicast, 0,
			func(b []byte) []byte { return appendRTAttr(b, rtaDst, []byte{10, 99, 0, 0}) },
			func(b []byte) []byte { return appendU32Attr(b, rtaOIF, 42) },
		),
	}

	routes := ParseNetlinkRoutes(msgs, ifNames)
	require.Len(t, routes, 4)

	assert.Equal(t, NetlinkRoute{
		Type:     RTNUnicast,
		DstLen:   0,
		Gateway:  "172.18.0.1",
		Iface:    "eth0",
		Protocol: RTProtBoot,
		Scope:    RTScopeUniverse,
	}, routes[0])

	assert.Equal(t, NetlinkRoute{
		Type:     RTNUnicast,
		Dst:      "10.244.0.2",
		DstLen:   32,
		Iface:    "veth132edf1f",
		Protocol: RTProtBoot,
		Scope:    RTScopeHost,
	}, routes[1])

	assert.Equal(t, NetlinkRoute{
		Type:      RTNUnicast,
		Dst:       "172.18.0.0",
		DstLen:    16,
		Iface:     "eth0",
		Protocol:  RTProtKernel,
		Scope:     RTScopeLink,
		PrefSrc:   "172.18.0.2",
		Metric:    100,
		HasMetric: true,
		Flags:     RTNHFLinkdown,
	}, routes[2])

	assert.Equal(t, "if42", routes[3].Iface)
}

func TestParseNetlinkRouteSingleLookup(t *testing.T) {
	ifNames := map[int]string{1: "lo", 2: "eth0"}

	// ip route get 1.1.1.1
	msg := buildRouteMsg(afInet, 32, rtTableMain, RTProtUnspec, RTScopeUniverse, RTNUnicast, RTMFCloned,
		func(b []byte) []byte { return appendRTAttr(b, rtaDst, []byte{1, 1, 1, 1}) },
		func(b []byte) []byte { return appendRTAttr(b, rtaGateway, []byte{172, 18, 0, 1}) },
		func(b []byte) []byte { return appendU32Attr(b, rtaOIF, 2) },
		func(b []byte) []byte { return appendRTAttr(b, rtaPrefSrc, []byte{172, 18, 0, 2}) },
		func(b []byte) []byte { return appendU32Attr(b, rtaUID, 0) },
	)

	r, ok := ParseNetlinkRoute(msg, ifNames, false)
	require.True(t, ok)
	assert.Equal(t, NetlinkRoute{
		Type:     RTNUnicast,
		Dst:      "1.1.1.1",
		DstLen:   32,
		Gateway:  "172.18.0.1",
		Iface:    "eth0",
		Protocol: RTProtUnspec,
		Scope:    RTScopeUniverse,
		PrefSrc:  "172.18.0.2",
		Flags:    RTMFCloned,
		UID:      0,
		HasUID:   true,
		HasCache: true,
	}, r)

	// ip route get 127.0.0.1 (table 255, RTNLocal, RTCFLocal)
	localMsg := buildRouteMsg(afInet, 32, 255, RTProtUnspec, RTScopeUniverse, RTNLocal, RTMFCloned|RTCFLocal,
		func(b []byte) []byte { return appendRTAttr(b, rtaDst, []byte{127, 0, 0, 1}) },
		func(b []byte) []byte { return appendU32Attr(b, rtaOIF, 1) },
		func(b []byte) []byte { return appendRTAttr(b, rtaPrefSrc, []byte{127, 0, 0, 1}) },
		func(b []byte) []byte { return appendU32Attr(b, rtaUID, 1000) },
	)

	lr, ok := ParseNetlinkRoute(localMsg, ifNames, false)
	require.True(t, ok)
	assert.Equal(t, RTNLocal, lr.Type)
	assert.Equal(t, "lo", lr.Iface)
	assert.Equal(t, "127.0.0.1", lr.PrefSrc)
	assert.True(t, lr.HasUID)
	assert.Equal(t, uint32(1000), lr.UID)
	assert.True(t, lr.HasCache)
	assert.NotZero(t, lr.Flags&RTCFLocal)
}

func TestParseNetlinkRouteMultipath(t *testing.T) {
	ifNames := map[int]string{2: "eth0", 3: "eth1"}

	var mp []byte
	mp = appendRTNexthop(mp, 0, 0, 2,
		func(b []byte) []byte { return appendRTAttr(b, rtaGateway, []byte{192, 168, 1, 1}) },
	)
	mp = appendRTNexthop(mp, uint8(RTNHFLinkdown|RTNHFOnlink), 2, 3,
		func(b []byte) []byte { return appendRTAttr(b, rtaGateway, []byte{192, 168, 2, 1}) },
	)
	mp = appendRTNexthop(mp, 0, 0, 99) // direct nexthop without gateway, unknown ifindex

	msg := buildRouteMsg(afInet, 24, rtTableMain, RTProtStatic, RTScopeUniverse, RTNUnicast, 0,
		func(b []byte) []byte { return appendRTAttr(b, rtaDst, []byte{10, 0, 0, 0}) },
		func(b []byte) []byte { return appendU32Attr(b, rtaPriority, 100) },
		func(b []byte) []byte { return appendRTAttr(b, rtaMultipath, mp) },
	)

	r, ok := ParseNetlinkRoute(msg, ifNames, true)
	require.True(t, ok)
	assert.Equal(t, NetlinkRoute{
		Type:      RTNUnicast,
		Dst:       "10.0.0.0",
		DstLen:    24,
		Protocol:  RTProtStatic,
		Scope:     RTScopeUniverse,
		Metric:    100,
		HasMetric: true,
		NextHops: []NetlinkNextHop{
			{Gateway: "192.168.1.1", Iface: "eth0", Weight: 1},
			{Gateway: "192.168.2.1", Iface: "eth1", Weight: 3, Flags: RTNHFLinkdown | RTNHFOnlink},
			{Iface: "if99", Weight: 1},
		},
	}, r)

	// Empty or truncated RTA_MULTIPATH attribute is rejected rather than emitting
	// a destination with no next hops.
	malformed := buildRouteMsg(afInet, 24, rtTableMain, RTProtStatic, RTScopeUniverse, RTNUnicast, 0,
		func(b []byte) []byte { return appendRTAttr(b, rtaDst, []byte{10, 0, 1, 0}) },
		func(b []byte) []byte { return appendRTAttr(b, rtaMultipath, []byte{0x04, 0x00}) },
	)
	_, ok = ParseNetlinkRoute(malformed, ifNames, true)
	assert.False(t, ok)
}

func TestParseNetlinkRouteNHID(t *testing.T) {
	ifNames := map[int]string{2: "eth0"}

	// nexthop_compat_mode=0: kernel emits RTA_NH_ID without RTA_OIF or RTA_GATEWAY.
	compatOff := buildRouteMsg(afInet, 0, rtTableMain, RTProtStatic, RTScopeUniverse, RTNUnicast, 0,
		func(b []byte) []byte { return appendU32Attr(b, rtaNHID, 42) },
		func(b []byte) []byte { return appendU32Attr(b, rtaPriority, 100) },
	)
	r, ok := ParseNetlinkRoute(compatOff, ifNames, true)
	require.True(t, ok)
	assert.Equal(t, NetlinkRoute{
		Type:      RTNUnicast,
		DstLen:    0,
		Protocol:  RTProtStatic,
		Scope:     RTScopeUniverse,
		Metric:    100,
		HasMetric: true,
		NHID:      42,
		HasNHID:   true,
	}, r)

	// nexthop_compat_mode=1: kernel emits RTA_NH_ID alongside RTA_GATEWAY and RTA_OIF.
	compatOn := buildRouteMsg(afInet, 24, rtTableMain, RTProtStatic, RTScopeUniverse, RTNUnicast, 0,
		func(b []byte) []byte { return appendRTAttr(b, rtaDst, []byte{10, 20, 0, 0}) },
		func(b []byte) []byte { return appendU32Attr(b, rtaNHID, 7) },
		func(b []byte) []byte { return appendRTAttr(b, rtaGateway, []byte{192, 168, 1, 1}) },
		func(b []byte) []byte { return appendU32Attr(b, rtaOIF, 2) },
	)
	r2, ok := ParseNetlinkRoute(compatOn, ifNames, true)
	require.True(t, ok)
	assert.True(t, r2.HasNHID)
	assert.Equal(t, uint32(7), r2.NHID)
	assert.Equal(t, "192.168.1.1", r2.Gateway)
	assert.Equal(t, "eth0", r2.Iface)
}
