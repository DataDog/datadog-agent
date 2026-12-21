// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package tc

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/vishvananda/netlink"
)

func TestIsL3EncapType(t *testing.T) {
	for encapType, expected := range map[string]bool{
		"none":        true,
		"ipip":        true,
		"tunnel6":     true,
		"sit":         true,
		"ppp":         true,
		"unknown519":  true,
		"ether":       false,
		"loopback":    false,
		"gre":         false,
		"unknown823":  false,
		"ieee802.11":  false,
		"infiniband":  false,
		"":            false,
		"unknown1234": false,
	} {
		assert.Equal(t, expected, isL3EncapType(encapType), encapType)
	}
}

func TestIsActiveDevice(t *testing.T) {
	ether := netlink.NewLinkAttrs()
	ether.EncapType = "ether"
	ether.HardwareAddr = net.HardwareAddr{0x02, 0x42, 0xac, 0x11, 0x00, 0x02}
	assert.True(t, IsActiveDevice(&ether), "ethernet device")

	loopback := netlink.NewLinkAttrs()
	loopback.EncapType = "loopback"
	assert.False(t, IsActiveDevice(&loopback), "loopback device")
	loopback.HardwareAddr = net.HardwareAddr{0, 0, 0, 0, 0, 0}
	assert.False(t, IsActiveDevice(&loopback), "loopback device with a zeroed hardware address")

	for name, encapType := range map[string]string{
		"tunl0":    "ipip",
		"sit0":     "sit",
		"ip6tnl0":  "tunnel6",
		"ip_vti0":  "ipip",
		"ip6_vti0": "tunnel6",
	} {
		fallbackTunnel := netlink.NewLinkAttrs()
		fallbackTunnel.Name = name
		fallbackTunnel.EncapType = encapType
		assert.False(t, IsActiveDevice(&fallbackTunnel), "fallback tunnel device %s", name)
	}

	for name, encapType := range map[string]string{
		"wg0":     "none",
		"tun0":    "none",
		"ppp0":    "ppp",
		"rmnet0":  "unknown519",
		"ipip1":   "ipip",
		"sit1":    "sit",
		"ip6tnl1": "tunnel6",
	} {
		device := netlink.NewLinkAttrs()
		device.Name = name
		device.EncapType = encapType
		assert.True(t, IsActiveDevice(&device), "device %s", name)
	}

	gre := netlink.NewLinkAttrs()
	gre.Name = "gre0"
	gre.EncapType = "gre"
	assert.False(t, IsActiveDevice(&gre), "fallback gre device")

	assert.False(t, IsActiveDevice(nil), "nil attributes")
}
