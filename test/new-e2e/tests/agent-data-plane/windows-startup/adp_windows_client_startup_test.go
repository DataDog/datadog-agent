// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package windowsstartup

import (
	"testing"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/azure/compute"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	azurehost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/azure/host/windows"
)

// adpWindowsClientStartupSuite runs the same check as adpWindowsStartupSuite on a Windows client host. Windows client
// images are only available on Azure, so the host comes from the Azure Windows provisioner.
type adpWindowsClientStartupSuite struct {
	e2e.BaseSuite[environments.WindowsHost]

	checks *startupHost
}

// windowsClientPlatforms is every supported Windows client release.
var windowsClientPlatforms = []e2eos.Descriptor{
	e2eos.WindowsClient10,
	e2eos.WindowsClient11,
}

// TestADPStartupWindowsClientSuite runs the check once per Windows client release, each on its own host and as its
// own subtest, so a failure names the release.
func TestADPStartupWindowsClientSuite(t *testing.T) {
	for _, platform := range windowsClientPlatforms {
		t.Run(platform.Version, func(t *testing.T) {
			t.Parallel()
			e2e.Run(t, &adpWindowsClientStartupSuite{},
				e2e.WithProvisioner(
					azurehost.ProvisionerNoFakeIntake(
						azurehost.WithInstanceOptions(compute.WithOS(platform)),
						azurehost.WithAgentOptions(agentparams.WithAgentConfig(adpConfig)),
						// Windows client images turn on Defender Tamper Protection, so the provisioner's default
						// step that disables Defender fails. Customer hosts run with Defender on, so leave it on.
						azurehost.WithoutDefender(),
					),
				),
				e2e.WithStackName(stackNameFor(t)),
			)
		})
	}
}

func (s *adpWindowsClientStartupSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	defer s.CleanupOnSetupFailure()

	s.checks = newStartupHost(s.T(), s.Env().RemoteHost)
}

// TestADPStaysUp requires ADP to reach Running and then to hold one PID, with an unchanged restart count, for
// holdFor.
func (s *adpWindowsClientStartupSuite) TestADPStaysUp() {
	s.checks.requireADPStaysUp(s.T())
}
