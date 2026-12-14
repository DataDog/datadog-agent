// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package testutils holds test utility functions
package testutils

import (
	"fmt"
	"net"

	"github.com/vishvananda/netlink"
)

const (
	// CSMDummyInterface is the Dummy interface name used by the IMDS tests
	CSMDummyInterface = "dummy_csm"
	// CSMPodIdentityDummyInterface is the Dummy interface name used by the EKS Pod Identity tests
	CSMPodIdentityDummyInterface = "dummy_csm_pi"
)

// CreateDummyInterface creates a dummy interface and attaches it to the provided IP
func CreateDummyInterface(name string, cidr string) (*netlink.Dummy, error) {
	dummy := &netlink.Dummy{
		LinkAttrs: netlink.LinkAttrs{
			Name: name,
		},
	}

	// delete existing dummy interface
	_ = netlink.LinkDel(dummy)

	// Add the dummy interface
	if err := netlink.LinkAdd(dummy); err != nil {
		return nil, fmt.Errorf("failed to create dummy interface %s: %v", name, err)
	}

	_, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return nil, fmt.Errorf("failed to parse CIDR %s: %v", cidr, err)
	}

	// attach the IMDS IP to the dummy interface
	addr := &netlink.Addr{IPNet: ipNet}
	if err := netlink.AddrAdd(dummy, addr); err != nil {
		return nil, fmt.Errorf("failed to attach IMDS IP to %s: %v", name, err)
	}

	// set dummy interface up
	if err := netlink.LinkSetUp(dummy); err != nil {
		return nil, fmt.Errorf("failed to set %s up: %v", name, err)
	}

	return dummy, nil
}

// RemoveDummyInterface removes the provided dummy interface
func RemoveDummyInterface(link *netlink.Dummy) error {
	if err := netlink.LinkDel(link); err != nil {
		return fmt.Errorf("failed to delete %s: %v", link.Name, err)
	}
	return nil
}

// CreateTunInterface creates a tun interface (a device without link layer header) and attaches it to the provided
// CIDR. The interface is removed when RemoveTunInterface closes its file descriptors.
func CreateTunInterface(name string, cidr string) (*netlink.Tuntap, error) {
	tun := &netlink.Tuntap{
		LinkAttrs: netlink.LinkAttrs{
			Name: name,
		},
		Mode:       netlink.TUNTAP_MODE_TUN,
		Flags:      netlink.TUNTAP_NO_PI,
		NonPersist: true,
		Queues:     1,
	}

	if err := netlink.LinkAdd(tun); err != nil {
		return nil, fmt.Errorf("failed to create tun interface %s: %v", name, err)
	}

	if err := setupInterface(tun, cidr); err != nil {
		_ = RemoveTunInterface(tun)
		return nil, err
	}

	return tun, nil
}

// RemoveTunInterface removes the provided tun interface
func RemoveTunInterface(tun *netlink.Tuntap) error {
	var closeErr error
	for _, fd := range tun.Fds {
		if err := fd.Close(); err != nil && closeErr == nil {
			closeErr = fmt.Errorf("failed to close %s: %v", tun.Name, err)
		}
	}
	// the interface is not persistent: it is deleted by the kernel when its last file descriptor is closed
	return closeErr
}

// CreateWireguardInterface creates a WireGuard interface and attaches it to the provided CIDR
func CreateWireguardInterface(name string, cidr string) (*netlink.Wireguard, error) {
	wg := &netlink.Wireguard{
		LinkAttrs: netlink.LinkAttrs{
			Name: name,
		},
	}

	// delete existing interface
	_ = netlink.LinkDel(wg)

	if err := netlink.LinkAdd(wg); err != nil {
		return nil, fmt.Errorf("failed to create wireguard interface %s: %v", name, err)
	}

	if err := setupInterface(wg, cidr); err != nil {
		_ = netlink.LinkDel(wg)
		return nil, err
	}

	return wg, nil
}

// RemoveInterface removes the provided interface
func RemoveInterface(link netlink.Link) error {
	if err := netlink.LinkDel(link); err != nil {
		return fmt.Errorf("failed to delete %s: %v", link.Attrs().Name, err)
	}
	return nil
}

func setupInterface(link netlink.Link, cidr string) error {
	ip, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return fmt.Errorf("failed to parse CIDR %s: %v", cidr, err)
	}
	ipNet.IP = ip

	if err := netlink.AddrAdd(link, &netlink.Addr{IPNet: ipNet}); err != nil {
		return fmt.Errorf("failed to attach %s to %s: %v", cidr, link.Attrs().Name, err)
	}

	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("failed to set %s up: %v", link.Attrs().Name, err)
	}

	return nil
}
