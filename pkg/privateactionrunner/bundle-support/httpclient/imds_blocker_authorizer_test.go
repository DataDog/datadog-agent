// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package httpclient

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIMDSBlockerAuthorizerBlockedAddresses(t *testing.T) {
	authorizer := newIMDSBlockerAuthorizer()
	for _, host := range []string{
		"169.254.169.254", // AWS EC2, Azure, GCP and other metadata services
		"169.254.170.2",   // AWS ECS task credentials
		"169.254.170.23",  // AWS EKS Pod Identity
		"100.100.100.200", // Alibaba Cloud metadata
		"fd00:ec2::254",   // AWS EC2 IPv6 metadata
		"fd00:ec2::23",    // AWS EKS Pod Identity IPv6 credentials
		"fd20:ce::254",    // GCP IPv6 metadata
		"169.254.0.0",
		"169.254.255.255",
		"fe80::",
		"febf:ffff:ffff:ffff:ffff:ffff:ffff:ffff",
		"fe80::1%eth0",
		"fd20:ce::254%eth0",
		"FD00:0EC2:0000:0000:0000:0000:0000:0254",
		"::ffff:169.254.169.254",
		"::ffff:169.254.170.2",
		"::ffff:169.254.170.23",
		"::ffff:100.100.100.200",
		"::ffff:a9fe:a9fe",
	} {
		t.Run(host, func(t *testing.T) {
			for _, port := range []string{"80", "443", "8080"} {
				address := net.JoinHostPort(host, port)
				allowed, err := authorizer.IsNetworkAddressAuthorized("tcp", address)
				assert.False(t, allowed, address)
				assert.ErrorContains(t, err, "ip address "+address+" is blocked")
			}
		})
	}
}

func TestIMDSBlockerAuthorizerAllowedAddresses(t *testing.T) {
	authorizer := newIMDSBlockerAuthorizer()
	for _, host := range []string{
		"127.0.0.1", "::1",
		"10.0.0.1", "172.16.0.1", "192.168.1.1",
		"192.0.2.1", "2001:db8::1", "fd00::1",
		"169.253.255.255", "169.255.0.0",
		"fe7f:ffff:ffff:ffff:ffff:ffff:ffff:ffff", "fec0::",
		"100.100.100.199", "100.100.100.201",
		"fd00:ec2::253", "fd00:ec2::24", "fd20:ce::253",
		"::ffff:192.0.2.1",
	} {
		t.Run(host, func(t *testing.T) {
			allowed, err := authorizer.IsNetworkAddressAuthorized("tcp", net.JoinHostPort(host, "80"))
			assert.True(t, allowed)
			assert.NoError(t, err)
		})
	}
}

func TestIMDSBlockerAuthorizerInvalidAddresses(t *testing.T) {
	authorizer := newIMDSBlockerAuthorizer()
	for _, address := range []string{"", "169.254.169.254", "[fd00:ec2::254]", "metadata.google.internal:80", "not-an-ip:80", ":80"} {
		t.Run(address, func(t *testing.T) {
			allowed, err := authorizer.IsNetworkAddressAuthorized("tcp", address)
			assert.False(t, allowed)
			assert.Error(t, err)
		})
	}
}
