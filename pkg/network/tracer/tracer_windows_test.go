// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows && npm

package tracer

import (
	"net"
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/driver"
	"github.com/DataDog/datadog-agent/pkg/network/testutil"
)

func platformInit() {
	_ = driver.Init()
}

func httpSupported() bool {
	return false
}

// requireTCPSocketVisible is a no-op on Windows; see the Linux version.
func requireTCPSocketVisible(*testing.T, net.Addr, net.Addr) {}

// waitForTCPSocketTeardown is a no-op on Windows; see the Linux version.
func waitForTCPSocketTeardown(*testing.T, net.Addr, net.Addr) {}

func testConfig() *config.Config {
	cfg := config.New()
	return cfg
}

func TestTracerSuite(t *testing.T) {
	suite.Run(t, new(TracerSuite))
}

// nolint:unused   // this function currently unused but will be.
func setupDropTrafficRule(tb testing.TB) (ns string) {
	//
	// note.  This does not seem to function as advertised; localhost traffic is not being
	// blocked.  More testing is necessary.
	tb.Cleanup(func() {
		cmds := []string{
			"powershell -c \"Remove-NetFirewallRule -DisplayName 'Datadog Test Rule'\"",
		}
		testutil.RunCommands(tb, cmds, false)
	})
	cmds := []string{
		"powershell -c \"New-NetFirewallRule -DisplayName 'Datadog Test Rule' -Direction Outbound -Action Block -Profile Any -RemotePort 10000 -Protocol TCP\"",
	}
	testutil.RunCommands(tb, cmds, false)
	return
}

func checkSkipFailureConnectionsTests(_ *testing.T) {
}
