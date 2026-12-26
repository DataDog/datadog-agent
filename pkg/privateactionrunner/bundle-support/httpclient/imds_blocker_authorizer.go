// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package httpclient

import (
	"fmt"
	"net"
	"net/netip"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/httpclient"
)

// Cloud metadata and credential endpoints outside the link-local ranges.
var blockedIPs = []netip.Addr{
	netip.MustParseAddr("100.100.100.200"), // Alibaba Cloud
	netip.MustParseAddr("fd00:ec2::254"),   // AWS EC2
	netip.MustParseAddr("fd00:ec2::23"),    // AWS EKS Pod Identity
	netip.MustParseAddr("fd20:ce::254"),    // GCP
}

type parAuthorizer struct{}

func newIMDSBlockerAuthorizer() httpclient.Authorizer {
	return &parAuthorizer{}
}

func (p parAuthorizer) IsNetworkAddressAuthorized(network, address string) (bool, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false, fmt.Errorf("failed to split host and port: %w", err)
	}
	parsedIP, err := netip.ParseAddr(host)
	if err != nil {
		return false, fmt.Errorf("failed to parse ip address: %s", address)
	}
	// Normalize IPv4-mapped IPv6 addresses and ignore IPv6 interface zones so
	// alternate representations cannot bypass the block list.
	parsedIP = parsedIP.WithZone("").Unmap()
	// Covers 169.254.0.0/16 (including EC2, ECS and EKS) and fe80::/10.
	if parsedIP.IsLinkLocalUnicast() {
		return false, fmt.Errorf("ip address %s is blocked", address)
	}
	for _, ip := range blockedIPs {
		if ip == parsedIP {
			return false, fmt.Errorf("ip address %s is blocked", address)
		}
	}
	return true, nil
}
