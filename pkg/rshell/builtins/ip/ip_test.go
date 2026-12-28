// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package ip

import (
	"bytes"
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins"
	"github.com/DataDog/datadog-agent/pkg/rshell/builtins/internal/procnetroute"
)

func TestFormatNetlinkRoute(t *testing.T) {
	tests := []struct {
		name        string
		route       procnetroute.NetlinkRoute
		fallbackDst string
		want        string
	}{
		{
			name: "issue514_scope_host_veth",
			route: procnetroute.NetlinkRoute{
				Type:     procnetroute.RTNUnicast,
				Dst:      "10.244.0.2",
				DstLen:   32,
				Iface:    "veth132edf1f",
				Protocol: procnetroute.RTProtBoot,
				Scope:    procnetroute.RTScopeHost,
			},
			want: "10.244.0.2 dev veth132edf1f scope host",
		},
		{
			name: "issue514_proto_kernel_scope_link_src",
			route: procnetroute.NetlinkRoute{
				Type:     procnetroute.RTNUnicast,
				Dst:      "172.18.0.0",
				DstLen:   16,
				Iface:    "eth0",
				Protocol: procnetroute.RTProtKernel,
				Scope:    procnetroute.RTScopeLink,
				PrefSrc:  "172.18.0.2",
			},
			want: "172.18.0.0/16 dev eth0 proto kernel scope link src 172.18.0.2",
		},
		{
			name: "issue514_route_get_src_uid_cache",
			route: procnetroute.NetlinkRoute{
				Type:     procnetroute.RTNUnicast,
				Dst:      "1.1.1.1",
				DstLen:   32,
				Gateway:  "172.18.0.1",
				Iface:    "eth0",
				PrefSrc:  "172.18.0.2",
				Flags:    procnetroute.RTMFCloned,
				UID:      0,
				HasUID:   true,
				HasCache: true,
			},
			want: "1.1.1.1 via 172.18.0.1 dev eth0 src 172.18.0.2 uid 0\n    cache",
		},
		{
			name: "default_route_boot_omitted",
			route: procnetroute.NetlinkRoute{
				Type:     procnetroute.RTNUnicast,
				DstLen:   0,
				Gateway:  "172.18.0.1",
				Iface:    "eth0",
				Protocol: procnetroute.RTProtBoot,
				Scope:    procnetroute.RTScopeUniverse,
			},
			want: "default via 172.18.0.1 dev eth0",
		},
		{
			name: "default_route_dhcp_metric",
			route: procnetroute.NetlinkRoute{
				Type:      procnetroute.RTNUnicast,
				DstLen:    0,
				Gateway:   "192.168.1.1",
				Iface:     "eth0",
				Protocol:  procnetroute.RTProtDHCP,
				Scope:     procnetroute.RTScopeUniverse,
				PrefSrc:   "192.168.1.42",
				Metric:    100,
				HasMetric: true,
			},
			want: "default via 192.168.1.1 dev eth0 proto dhcp src 192.168.1.42 metric 100",
		},
		{
			name: "route_get_local_cache_flag",
			route: procnetroute.NetlinkRoute{
				Type:     procnetroute.RTNLocal,
				Dst:      "127.0.0.1",
				DstLen:   32,
				Iface:    "lo",
				PrefSrc:  "127.0.0.1",
				Flags:    procnetroute.RTMFCloned | procnetroute.RTCFLocal,
				UID:      1000,
				HasUID:   true,
				HasCache: true,
			},
			want: "local 127.0.0.1 dev lo src 127.0.0.1 uid 1000\n    cache <local>",
		},
		{
			name: "route_get_broadcast_cache_flags",
			route: procnetroute.NetlinkRoute{
				Type:     procnetroute.RTNBroadcast,
				Dst:      "172.18.255.255",
				DstLen:   32,
				Iface:    "eth0",
				PrefSrc:  "172.18.0.2",
				Flags:    procnetroute.RTMFCloned | procnetroute.RTCFLocal | procnetroute.RTCFBroadcast,
				UID:      0,
				HasUID:   true,
				HasCache: true,
			},
			want: "broadcast 172.18.255.255 dev eth0 src 172.18.0.2 uid 0\n    cache <local,brd>",
		},
		{
			name: "route_get_multicast_cache_flags",
			route: procnetroute.NetlinkRoute{
				Type:     procnetroute.RTNMulticast,
				Dst:      "224.0.0.1",
				DstLen:   32,
				Iface:    "eth0",
				PrefSrc:  "172.18.0.2",
				Flags:    procnetroute.RTMFCloned | procnetroute.RTCFLocal | procnetroute.RTCFMulticast,
				UID:      0,
				HasUID:   true,
				HasCache: true,
			},
			want: "multicast 224.0.0.1 dev eth0 src 172.18.0.2 uid 0\n    cache <local,mc>",
		},
		{
			name: "route_show_flags_onlink_linkdown",
			route: procnetroute.NetlinkRoute{
				Type:     procnetroute.RTNUnicast,
				Dst:      "172.17.128.0",
				DstLen:   24,
				Iface:    "docker0",
				Protocol: procnetroute.RTProtKernel,
				Scope:    procnetroute.RTScopeLink,
				PrefSrc:  "172.17.128.1",
				Flags:    procnetroute.RTNHFLinkdown,
			},
			want: "172.17.128.0/24 dev docker0 proto kernel scope link src 172.17.128.1 linkdown",
		},
		{
			name: "unreachable_blackhole_prohibit",
			route: procnetroute.NetlinkRoute{
				Type:     procnetroute.RTNUnreachable,
				Dst:      "10.0.0.0",
				DstLen:   8,
				Protocol: procnetroute.RTProtStatic,
				Scope:    procnetroute.RTScopeUniverse,
			},
			want: "unreachable 10.0.0.0/8 proto static",
		},
		{
			name: "fallback_dst_when_empty",
			route: procnetroute.NetlinkRoute{
				Type:     procnetroute.RTNUnicast,
				DstLen:   32,
				Gateway:  "172.18.0.1",
				Iface:    "eth0",
				Flags:    procnetroute.RTMFCloned,
				HasCache: true,
			},
			fallbackDst: "1.1.1.1",
			want:        "1.1.1.1 via 172.18.0.1 dev eth0\n    cache",
		},
		{
			name: "zero_dest_nonzero_prefix",
			route: procnetroute.NetlinkRoute{
				Type:     procnetroute.RTNUnicast,
				DstLen:   8,
				Iface:    "eth0",
				Protocol: procnetroute.RTProtBoot,
				Scope:    procnetroute.RTScopeUniverse,
			},
			want: "0.0.0.0/8 dev eth0",
		},
		{
			name: "numeric_proto_and_scope",
			route: procnetroute.NetlinkRoute{
				Type:     procnetroute.RTNUnicast,
				Dst:      "10.0.0.0",
				DstLen:   24,
				Iface:    "eth0",
				Protocol: 77,
				Scope:    123,
			},
			want: "10.0.0.0/24 dev eth0 proto 77 scope 123",
		},
		{
			name: "ecmp_multipath_route",
			route: procnetroute.NetlinkRoute{
				Type:      procnetroute.RTNUnicast,
				Dst:       "10.0.0.0",
				DstLen:    24,
				Protocol:  procnetroute.RTProtStatic,
				Scope:     procnetroute.RTScopeUniverse,
				Metric:    100,
				HasMetric: true,
				NextHops: []procnetroute.NetlinkNextHop{
					{Gateway: "192.168.1.1", Iface: "eth0", Weight: 1},
					{Gateway: "192.168.2.1", Iface: "eth1", Weight: 2, Flags: procnetroute.RTNHFOnlink | procnetroute.RTNHFLinkdown},
				},
			},
			want: "10.0.0.0/24 proto static metric 100\n\tnexthop via 192.168.1.1 dev eth0 weight 1\n\tnexthop via 192.168.2.1 dev eth1 weight 2 onlink linkdown",
		},
		{
			name: "ecmp_multipath_default_direct",
			route: procnetroute.NetlinkRoute{
				Type:     procnetroute.RTNUnicast,
				DstLen:   0,
				Protocol: procnetroute.RTProtBoot,
				Scope:    procnetroute.RTScopeUniverse,
				NextHops: []procnetroute.NetlinkNextHop{
					{Iface: "eth0", Weight: 1},
					{Iface: "eth1", Weight: 1},
				},
			},
			want: "default\n\tnexthop dev eth0 weight 1\n\tnexthop dev eth1 weight 1",
		},
		{
			name: "nexthop_id_compat_mode_0",
			route: procnetroute.NetlinkRoute{
				Type:      procnetroute.RTNUnicast,
				DstLen:    0,
				Protocol:  procnetroute.RTProtStatic,
				Scope:     procnetroute.RTScopeUniverse,
				Metric:    100,
				HasMetric: true,
				NHID:      10,
				HasNHID:   true,
			},
			want: "default nhid 10 proto static metric 100",
		},
		{
			name: "nexthop_id_compat_mode_1",
			route: procnetroute.NetlinkRoute{
				Type:     procnetroute.RTNUnicast,
				Dst:      "10.20.0.0",
				DstLen:   24,
				Gateway:  "192.168.1.1",
				Iface:    "eth0",
				Protocol: procnetroute.RTProtStatic,
				Scope:    procnetroute.RTScopeUniverse,
				NHID:     7,
				HasNHID:  true,
			},
			want: "10.20.0.0/24 nhid 7 via 192.168.1.1 dev eth0 proto static",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, formatNetlinkRoute(&tc.route, tc.fallbackDst))
		})
	}
}

func TestFormatCacheFlags(t *testing.T) {
	// Verify iproute2 print_cache_flags exact names, ordering, lower-16 masking,
	// and hex fallback for unrecognized upper-16 bits.
	allKnown := procnetroute.RTMFCloned |
		procnetroute.RTCFLocal |
		procnetroute.RTCFReject |
		procnetroute.RTCFMulticast |
		procnetroute.RTCFBroadcast |
		procnetroute.RTCFDNAT |
		procnetroute.RTCFSNAT |
		procnetroute.RTCFMasq |
		procnetroute.RTCFDirectDst |
		procnetroute.RTCFDirectSrc |
		procnetroute.RTCFRedirected |
		procnetroute.RTCFDoRedirect |
		procnetroute.RTCFFast |
		procnetroute.RTCFNotify |
		procnetroute.RTCFTProxy

	assert.Equal(t,
		"local,reject,mc,brd,dst-nat,src-nat,masq,dst-direct,src-direct,redirected,redirect,fastroute,notify,proxy",
		formatCacheFlags(allKnown),
	)
	assert.Equal(t, "local,src-direct,redirected,notify", formatCacheFlags(
		procnetroute.RTMFCloned|procnetroute.RTCFNotify|procnetroute.RTCFRedirected|procnetroute.RTCFDirectSrc|procnetroute.RTCFLocal,
	))
	assert.Equal(t, "local,100000", formatCacheFlags(procnetroute.RTMFCloned|procnetroute.RTCFLocal|0x00100000))
	assert.Equal(t, "", formatCacheFlags(procnetroute.RTMFCloned))
}

func TestRouteLookupErrorMessage(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		want   string
		wantOK bool
	}{
		{"unreachable", procnetroute.ErrRouteUnreachable, "network unreachable", true},
		{"host_unreachable", procnetroute.ErrRouteHostUnreachable, "no route to host", true},
		{"prohibited", procnetroute.ErrRouteProhibited, "permission denied", true},
		{"invalid", procnetroute.ErrRouteInvalid, "invalid argument", true},
		{"other", errors.New("socket failure"), "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			msg, ok := routeLookupErrorMessage(tc.err)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.want, msg)
		})
	}
}

func TestIfaceDisplayNameAndLinkPeerFormatting(t *testing.T) {
	iface := net.Interface{
		Index:        2,
		MTU:          1500,
		Name:         "eth0",
		HardwareAddr: net.HardwareAddr{0x02, 0x42, 0xac, 0x12, 0x00, 0x02},
		Flags:        net.FlagUp | net.FlagBroadcast | net.FlagMulticast | net.FlagRunning,
	}
	peers := map[int]string{
		2: "@if5",
		6: "@if2",
	}

	displayName := ifaceDisplayName(iface, peers)
	assert.Equal(t, "eth0@if5", displayName)
	assert.Equal(t, "lo", ifaceDisplayName(net.Interface{Index: 1, Name: "lo"}, peers))

	var briefBuf bytes.Buffer
	printLinkEntry(&builtins.CallContext{Stdout: &briefBuf}, displayOpts{brief: true}, iface, displayName)
	assert.Equal(t, "eth0@if5         UP             02:42:ac:12:00:02 <BROADCAST,MULTICAST,UP,LOWER_UP>\n", briefBuf.String())

	var normalBuf bytes.Buffer
	printLinkEntry(&builtins.CallContext{Stdout: &normalBuf}, displayOpts{}, iface, displayName)
	assert.Contains(t, normalBuf.String(), "2: eth0@if5: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 state UP")

	var onelineBuf bytes.Buffer
	printLinkEntry(&builtins.CallContext{Stdout: &onelineBuf}, displayOpts{oneline: true}, iface, displayName)
	assert.Contains(t, onelineBuf.String(), "2: eth0@if5: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 state UP")
}
