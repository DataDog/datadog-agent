// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package tc

import (
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

// l3EncapTypes lists the link types (as reported by netlink.LinkAttrs.EncapType) of the devices that don't have a
// link layer header: the packets seen by a TC classifier attached to them start directly with the IP header.
//
// GRE devices are deliberately left out: in NBMA mode (no remote address) they build a link layer header made of the
// outer IP and GRE headers, so their packets don't start with the inner IP header.
var l3EncapTypes = map[string]bool{
	"none":       true, // ARPHRD_NONE: wireguard, tun (IFF_TUN), ...
	"ipip":       true, // ARPHRD_TUNNEL: ipip
	"tunnel6":    true, // ARPHRD_TUNNEL6: ip6tnl
	"sit":        true, // ARPHRD_SIT: sit
	"ppp":        true, // ARPHRD_PPP: the PPP header is stripped before the packet reaches the network stack
	"unknown519": true, // ARPHRD_RAWIP: rmnet, qmi_wwan, ...
}

// isL3EncapType returns true if the provided link type doesn't have a link layer header
func isL3EncapType(encapType string) bool {
	return l3EncapTypes[encapType]
}

// ErrLinkType is returned when the link type of a device can't be resolved
var ErrLinkType = errors.New("couldn't resolve the link type")

// isL3Device returns true if the provided device doesn't have a link layer header. A netlink.LinkNotFoundError is
// returned if the device doesn't exist anymore, and an error wrapping ErrLinkType if its link type can't be resolved.
func isL3Device(device model.NetDevice, netnsHandle *os.File) (bool, error) {
	// the netlink socket cached by the eBPF manager isn't used since it can't be safely retrieved from a manager that
	// isn't initialized. This only runs once per new device, before the TC resolver is locked.
	handle, err := netlink.NewHandleAt(netns.NsHandle(netnsHandle.Fd()))
	if err != nil {
		return false, fmt.Errorf("%w of %+v: couldn't open a netlink socket: %w", ErrLinkType, device, err)
	}
	defer handle.Close()

	link, err := handle.LinkByIndex(int(device.IfIndex))
	if err != nil {
		if errors.As(err, &netlink.LinkNotFoundError{}) {
			return false, err
		}
		return false, fmt.Errorf("%w of %+v: %w", ErrLinkType, device, err)
	}

	attrs := link.Attrs()
	if attrs == nil {
		return false, fmt.Errorf("%w of %+v: no link attributes", ErrLinkType, device)
	}
	return isL3EncapType(attrs.EncapType), nil
}

// fallbackTunnelDevices lists the L3 tunnel devices that the kernel creates in each network namespace when the
// matching module is loaded
var fallbackTunnelDevices = map[string]bool{
	"tunl0":    true,
	"sit0":     true,
	"ip6tnl0":  true,
	"ip_vti0":  true,
	"ip6_vti0": true,
}

// IsActiveDevice returns true if the provided device should keep its network namespace alive. Devices with a zeroed or
// empty hardware address, like the loopback, are ignored, as well as the fallback tunnel devices created in each
// network namespace (tunl0, sit0, ip6tnl0, ...). Devices without link layer header (WireGuard, tun, PPP, ...) have no
// hardware address but are created explicitly, so they are taken into account.
func IsActiveDevice(attrs *netlink.LinkAttrs) bool {
	if attrs == nil {
		return false
	}
	if slices.ContainsFunc(attrs.HardwareAddr, func(b byte) bool { return b != 0 }) {
		return true
	}
	return isL3EncapType(attrs.EncapType) && !fallbackTunnelDevices[attrs.Name]
}
