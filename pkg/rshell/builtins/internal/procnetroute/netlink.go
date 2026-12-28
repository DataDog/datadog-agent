// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package procnetroute

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// ErrNetlinkNotSupported is returned on non-Linux platforms where Linux
// rtnetlink is unavailable.
var ErrNetlinkNotSupported = errors.New("procnetroute: rtnetlink is not supported on this platform")

// ErrRouteUnreachable is returned by GetNetlinkRoute when the kernel reports
// ENETUNREACH or returns no matching route for the requested destination.
var ErrRouteUnreachable = errors.New("procnetroute: network unreachable")

// ErrRouteHostUnreachable is returned by GetNetlinkRoute when the kernel
// reports EHOSTUNREACH (e.g. an RTN_UNREACHABLE route matched).
var ErrRouteHostUnreachable = errors.New("procnetroute: no route to host")

// ErrRouteProhibited is returned by GetNetlinkRoute when the kernel reports
// EACCES (e.g. an RTN_PROHIBIT policy route matched).
var ErrRouteProhibited = errors.New("procnetroute: permission denied")

// ErrRouteInvalid is returned by GetNetlinkRoute when the kernel reports
// EINVAL (e.g. an RTN_BLACKHOLE route matched).
var ErrRouteInvalid = errors.New("procnetroute: invalid argument")

// ErrNetlinkDumpInterrupted is returned when the kernel sets NLM_F_DUMP_INTR
// on a multipart netlink reply, indicating the table changed during enumeration.
var ErrNetlinkDumpInterrupted = errors.New("procnetroute: netlink dump interrupted")

// Linux rtnetlink message, address-family, table, and attribute constants
// (from linux/netlink.h, linux/rtnetlink.h, linux/if_link.h, linux/in_route.h).
const (
	afUnspec = 0
	afInet   = 2

	nlmsgError = 2
	nlmsgDone  = 3

	nlmFRequest  = 0x0001
	nlmFMulti    = 0x0002
	nlmFDumpIntr = 0x0010
	nlmFRoot     = 0x0100
	nlmFMatch    = 0x0200
	nlmFDump     = nlmFRoot | nlmFMatch

	rtmNewLink  = 16
	rtmGetLink  = 18
	rtmNewRoute = 24
	rtmGetRoute = 26

	iflaIfname      = 3
	iflaLink        = 5
	iflaLinkNetNSID = 37

	rtaDst       = 1
	rtaOIF       = 4
	rtaGateway   = 5
	rtaPriority  = 6
	rtaPrefSrc   = 7
	rtaMultipath = 9
	rtaTable     = 15
	rtaUID       = 25
	rtaNHID      = 30

	rtTableMain = 254

	nlmsgHdrLen  = 16
	ifInfoLen    = 16
	rtMsgLen     = 12
	rtAttrLen    = 4
	rtNexthopLen = 8
)

// Route type constants (RTN_* from linux/rtnetlink.h).
const (
	RTNUnicast     uint8 = 1
	RTNLocal       uint8 = 2
	RTNBroadcast   uint8 = 3
	RTNAnycast     uint8 = 4
	RTNMulticast   uint8 = 5
	RTNBlackhole   uint8 = 6
	RTNUnreachable uint8 = 7
	RTNProhibit    uint8 = 8
	RTNThrow       uint8 = 9
	RTNNAT         uint8 = 10
	RTNXResolve    uint8 = 11
)

// Route protocol constants (RTPROT_* from linux/rtnetlink.h).
const (
	RTProtUnspec     uint8 = 0
	RTProtRedirect   uint8 = 1
	RTProtKernel     uint8 = 2
	RTProtBoot       uint8 = 3
	RTProtStatic     uint8 = 4
	RTProtGated      uint8 = 8
	RTProtRA         uint8 = 9
	RTProtMRT        uint8 = 10
	RTProtZebra      uint8 = 11
	RTProtBird       uint8 = 12
	RTProtDNRouteD   uint8 = 13
	RTProtXORP       uint8 = 14
	RTProtNTK        uint8 = 15
	RTProtDHCP       uint8 = 16
	RTProtMRouteD    uint8 = 17
	RTProtKeepalived uint8 = 18
	RTProtBabel      uint8 = 42
	RTProtOpenR      uint8 = 99
	RTProtBGP        uint8 = 186
	RTProtISIS       uint8 = 187
	RTProtOSPF       uint8 = 188
	RTProtRIP        uint8 = 189
	RTProtEIGRP      uint8 = 192
)

// Route scope constants (RT_SCOPE_* from linux/rtnetlink.h).
const (
	RTScopeUniverse uint8 = 0
	RTScopeSite     uint8 = 200
	RTScopeLink     uint8 = 253
	RTScopeHost     uint8 = 254
	RTScopeNowhere  uint8 = 255
)

// Route and cache flag constants (RTNH_F_*, RTM_F_*, RTCF_* from linux/rtnetlink.h and linux/in_route.h).
const (
	RTNHFDead      uint32 = 0x01
	RTNHFPervasive uint32 = 0x02
	RTNHFOnlink    uint32 = 0x04
	RTNHFOffload   uint32 = 0x08
	RTNHFLinkdown  uint32 = 0x10

	RTMFCloned uint32 = 0x0200

	RTCFNotify     uint32 = 0x00010000
	RTCFDirectDst  uint32 = 0x00020000
	RTCFRedirected uint32 = 0x00040000
	RTCFTProxy     uint32 = 0x00080000
	RTCFFast       uint32 = 0x00200000
	RTCFMasq       uint32 = 0x00400000
	RTCFSNAT       uint32 = 0x00800000
	RTCFDoRedirect uint32 = 0x01000000
	RTCFDirectSrc  uint32 = 0x04000000
	RTCFDNAT       uint32 = 0x08000000
	RTCFBroadcast  uint32 = 0x10000000
	RTCFMulticast  uint32 = 0x20000000
	RTCFReject     uint32 = 0x40000000
	RTCFLocal      uint32 = 0x80000000
)

// NetlinkNextHop holds one ECMP next hop parsed from an RTA_MULTIPATH
// attribute (struct rtnexthop and its nested attributes).
type NetlinkNextHop struct {
	Gateway string
	Iface   string
	Weight  int
	Flags   uint32
}

// NetlinkRoute holds an IPv4 route entry parsed from an RTM_NEWROUTE message.
type NetlinkRoute struct {
	Type      uint8
	Dst       string
	DstLen    uint8
	Gateway   string
	Iface     string
	Protocol  uint8
	Scope     uint8
	PrefSrc   string
	Metric    uint32
	HasMetric bool
	Flags     uint32
	UID       uint32
	HasUID    bool
	NHID      uint32
	HasNHID   bool
	HasCache  bool
	NextHops  []NetlinkNextHop
}

// ReadLinkPeers queries Linux rtnetlink (RTM_GETLINK) and returns a map from
// interface index to the iproute2 peer suffix (e.g. "@if5", "@eth0", "@NONE")
// for interfaces that carry IFLA_LINK. Returns ErrNetlinkNotSupported on
// non-Linux platforms.
func ReadLinkPeers(ctx context.Context) (map[int]string, error) {
	_, peers, err := readLinkInfos(ctx)
	return peers, err
}

// ReadNetlinkRoutes queries Linux rtnetlink (RTM_GETROUTE dump) for IPv4 routes
// in the main routing table (RT_TABLE_MAIN). Returns ErrNetlinkNotSupported on
// non-Linux platforms.
func ReadNetlinkRoutes(ctx context.Context) ([]NetlinkRoute, error) {
	return readNetlinkRoutes(ctx)
}

// GetNetlinkRoute queries Linux rtnetlink (RTM_GETROUTE single lookup) for the
// route selected by the kernel to reach dst. Returns ErrRouteUnreachable when
// the kernel reports no route, or ErrNetlinkNotSupported on non-Linux platforms.
func GetNetlinkRoute(ctx context.Context, dst [4]byte) (*NetlinkRoute, error) {
	return getNetlinkRoute(ctx, dst)
}

type linkInfo struct {
	index          int
	name           string
	linkIndex      int
	hasLink        bool
	hasLinkNetNSID bool
}

// ParseLinkPeers parses RTM_NEWLINK payloads into interface name and peer
// suffix maps keyed by interface index.
func ParseLinkPeers(msgs [][]byte) (map[int]string, map[int]string) {
	links := make(map[int]linkInfo, len(msgs))
	ifNames := make(map[int]string, len(msgs))

	for _, payload := range msgs {
		if len(payload) < ifInfoLen {
			continue
		}
		idx := int(int32(binary.NativeEndian.Uint32(payload[4:8])))
		if idx <= 0 {
			continue
		}

		info := linkInfo{index: idx}
		walkRTAttrs(payload[ifInfoLen:], func(attrType uint16, val []byte) {
			switch attrType {
			case iflaIfname:
				info.name = cString(val)
			case iflaLink:
				if len(val) == 4 {
					info.linkIndex = int(binary.NativeEndian.Uint32(val))
					info.hasLink = true
				}
			case iflaLinkNetNSID:
				if len(val) == 4 {
					info.hasLinkNetNSID = true
				}
			}
		})
		links[idx] = info
		if info.name != "" {
			ifNames[idx] = info.name
		}
	}

	peers := make(map[int]string)
	for idx, info := range links {
		if !info.hasLink {
			continue
		}
		switch {
		case info.linkIndex == 0:
			peers[idx] = "@NONE"
		case info.hasLinkNetNSID:
			peers[idx] = fmt.Sprintf("@if%d", info.linkIndex)
		case info.linkIndex != info.index:
			if peerName := ifNames[info.linkIndex]; peerName != "" {
				peers[idx] = "@" + peerName
			} else {
				peers[idx] = fmt.Sprintf("@if%d", info.linkIndex)
			}
		}
	}

	return ifNames, peers
}

// ParseNetlinkRoutes parses RTM_NEWROUTE dump payloads, returning IPv4 routes
// in RT_TABLE_MAIN.
func ParseNetlinkRoutes(msgs [][]byte, ifNames map[int]string) []NetlinkRoute {
	routes := make([]NetlinkRoute, 0, len(msgs))
	for _, payload := range msgs {
		if r, ok := ParseNetlinkRoute(payload, ifNames, true); ok {
			routes = append(routes, r)
		}
	}
	return routes
}

// ParseNetlinkRoute parses a single RTM_NEWROUTE payload.
// When mainTableOnly is true, non-main tables and cloned routes are skipped.
func ParseNetlinkRoute(payload []byte, ifNames map[int]string, mainTableOnly bool) (NetlinkRoute, bool) {
	if len(payload) < rtMsgLen {
		return NetlinkRoute{}, false
	}

	family := payload[0]
	if family != afInet {
		return NetlinkRoute{}, false
	}
	dstLen := payload[1]
	if dstLen > 32 {
		return NetlinkRoute{}, false
	}

	table := uint32(payload[4])
	flags := binary.NativeEndian.Uint32(payload[8:12])
	r := NetlinkRoute{
		Type:     payload[7],
		DstLen:   dstLen,
		Protocol: payload[5],
		Scope:    payload[6],
		Flags:    flags,
		HasCache: flags&RTMFCloned != 0,
	}

	var (
		oif          int
		hasOIF       bool
		multipathVal []byte
		hasMultipath bool
	)

	walkRTAttrs(payload[rtMsgLen:], func(attrType uint16, val []byte) {
		switch attrType {
		case rtaDst:
			if len(val) == 4 {
				r.Dst = formatIPv4Bytes(val)
			}
		case rtaOIF:
			if len(val) == 4 {
				oif = int(binary.NativeEndian.Uint32(val))
				hasOIF = true
			}
		case rtaGateway:
			if len(val) == 4 {
				r.Gateway = formatIPv4Bytes(val)
			}
		case rtaPriority:
			if len(val) == 4 {
				r.Metric = binary.NativeEndian.Uint32(val)
				r.HasMetric = true
			}
		case rtaPrefSrc:
			if len(val) == 4 {
				r.PrefSrc = formatIPv4Bytes(val)
			}
		case rtaMultipath:
			multipathVal = val
			hasMultipath = true
		case rtaTable:
			if len(val) == 4 {
				table = binary.NativeEndian.Uint32(val)
			}
		case rtaUID:
			if len(val) == 4 {
				r.UID = binary.NativeEndian.Uint32(val)
				r.HasUID = true
			}
		case rtaNHID:
			if len(val) == 4 {
				r.NHID = binary.NativeEndian.Uint32(val)
				r.HasNHID = true
			}
		}
	})

	if mainTableOnly {
		if table != rtTableMain || flags&RTMFCloned != 0 {
			return NetlinkRoute{}, false
		}
	}

	if hasOIF {
		r.Iface = resolveIfaceName(oif, ifNames)
	}

	if hasMultipath {
		r.NextHops = parseMultipathNexthops(multipathVal, ifNames)
		if len(r.NextHops) == 0 {
			return NetlinkRoute{}, false
		}
	}

	return r, true
}

func resolveIfaceName(oif int, ifNames map[int]string) string {
	if name := ifNames[oif]; name != "" {
		return name
	}
	return fmt.Sprintf("if%d", oif)
}

func parseMultipathNexthops(buf []byte, ifNames map[int]string) []NetlinkNextHop {
	var hops []NetlinkNextHop
	for off := 0; off+rtNexthopLen <= len(buf); {
		rtnhLen := int(binary.NativeEndian.Uint16(buf[off : off+2]))
		rtnhFlags := buf[off+2]
		rtnhHops := buf[off+3]
		rtnhIfIndex := int(int32(binary.NativeEndian.Uint32(buf[off+4 : off+8])))
		if rtnhLen < rtNexthopLen || rtnhLen > len(buf)-off {
			break
		}

		nh := NetlinkNextHop{
			Weight: int(rtnhHops) + 1,
			Flags:  uint32(rtnhFlags),
		}
		if rtnhIfIndex > 0 {
			nh.Iface = resolveIfaceName(rtnhIfIndex, ifNames)
		}
		if rtnhLen > rtNexthopLen {
			walkRTAttrs(buf[off+rtNexthopLen:off+rtnhLen], func(attrType uint16, val []byte) {
				if attrType == rtaGateway && len(val) == 4 {
					nh.Gateway = formatIPv4Bytes(val)
				}
			})
		}
		hops = append(hops, nh)

		aligned := (rtnhLen + 3) &^ 3
		if aligned <= 0 || aligned > len(buf)-off {
			break
		}
		off += aligned
	}
	return hops
}

func walkRTAttrs(buf []byte, fn func(attrType uint16, val []byte)) {
	for off := 0; off+rtAttrLen <= len(buf); {
		rtaLen := int(binary.NativeEndian.Uint16(buf[off : off+2]))
		rtaType := binary.NativeEndian.Uint16(buf[off+2 : off+4])
		if rtaLen < rtAttrLen || rtaLen > len(buf)-off {
			break
		}
		fn(rtaType, buf[off+rtAttrLen:off+rtaLen])
		aligned := (rtaLen + 3) &^ 3
		if aligned <= 0 || aligned > len(buf)-off {
			break
		}
		off += aligned
	}
}

func cString(b []byte) string {
	s := string(b)
	if idx := strings.IndexByte(s, 0); idx >= 0 {
		return s[:idx]
	}
	return s
}

func formatIPv4Bytes(b []byte) string {
	return fmt.Sprintf("%d.%d.%d.%d", b[0], b[1], b[2], b[3])
}
