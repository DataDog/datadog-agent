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

	manager "github.com/DataDog/ebpf-manager"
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

// ethernetOnIngressKinds lists the kinds of the devices without link layer header whose incoming packets still start
// with an Ethernet header. These are the route-based IPsec devices: once a packet is decrypted, the kernel puts the
// link layer header of the device that received the encrypted packet back in front of the decrypted one, before
// handing it to the IPsec device. Their outgoing packets start with the IP header.
var ethernetOnIngressKinds = map[string]bool{
	"xfrm": true, // ARPHRD_NONE
	"vti":  true, // ARPHRD_TUNNEL
	"vti6": true, // ARPHRD_TUNNEL6
}

// linkLayout tells, for each direction, whether the packets of a device start directly with the IP header
type linkLayout struct {
	l3Ingress bool
	l3Egress  bool
}

// isL3 returns true if the packets of the provided direction start directly with the IP header
func (l linkLayout) isL3(direction manager.TrafficType) bool {
	if direction == manager.Ingress {
		return l.l3Ingress
	}
	return l.l3Egress
}

// newLinkLayout returns the layout of the packets of the provided device
func newLinkLayout(link netlink.Link) linkLayout {
	attrs := link.Attrs()
	if attrs == nil || !isL3EncapType(attrs.EncapType) {
		return linkLayout{}
	}
	return linkLayout{
		l3Ingress: !ethernetOnIngressKinds[link.Type()],
		l3Egress:  true,
	}
}

// ErrLinkType is returned when the link type of a device can't be resolved
var ErrLinkType = errors.New("couldn't resolve the link type")

// resolveLinkLayout returns the layout of the packets of the provided device. A netlink.LinkNotFoundError is returned if
// the device doesn't exist anymore, and an error wrapping ErrLinkType if its link type can't be resolved.
func resolveLinkLayout(device model.NetDevice, netnsHandle *os.File) (linkLayout, error) {
	// the netlink socket cached by the eBPF manager isn't used since it can't be safely retrieved from a manager that
	// isn't initialized. This only runs once per new device, before the TC resolver is locked.
	handle, err := netlink.NewHandleAt(netns.NsHandle(netnsHandle.Fd()))
	if err != nil {
		return linkLayout{}, fmt.Errorf("%w of %+v: couldn't open a netlink socket: %w", ErrLinkType, device, err)
	}
	defer handle.Close()

	link, err := handle.LinkByIndex(int(device.IfIndex))
	if err != nil {
		if errors.As(err, &netlink.LinkNotFoundError{}) {
			return linkLayout{}, err
		}
		return linkLayout{}, fmt.Errorf("%w of %+v: %w", ErrLinkType, device, err)
	}

	if link.Attrs() == nil {
		return linkLayout{}, fmt.Errorf("%w of %+v: no link attributes", ErrLinkType, device)
	}
	return newLinkLayout(link), nil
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
