// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package windowsstartup contains e2e tests that check the Agent Data Plane (ADP) starts and stays up on each
// supported Windows release, server and client.
//
// ADP runs TLS through the platform crypto provider, which on Windows is CNG. CNG's feature set differs between
// Windows releases, so a build that is healthy on the default Windows Server image can still crash on another one.
// Each supported release gets its own subtest, on its own host, so a failure names the release.
package windowsstartup

import (
	"testing"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
)

// adpWindowsStartupSuite checks that ADP, enabled in datadog.yaml, reaches Running under dd-procmgr and then stays
// Running as one process with no restarts, on a Windows Server host in AWS.
type adpWindowsStartupSuite struct {
	e2e.BaseSuite[environments.Host]

	checks *startupHost
}

// windowsPlatforms is every supported Windows Server release. It matches the Windows platforms of the fleet suite.
//
// Windows Server 2016's CNG has no native HKDF. A CNG rustls provider that requires it makes ADP crash on its first
// TLS 1.3 IPC connection to the Core Agent, on 2016 only. The other releases have native HKDF, so when only 2016
// fails, the cause is the OS release and not the test or the build.
var windowsPlatforms = []e2eos.Descriptor{
	e2eos.WindowsServer2016,
	e2eos.WindowsServer2019,
	e2eos.WindowsServer2022,
	e2eos.WindowsServer2025,
}

// TestADPStartupWindowsServerSuite runs the check once per Windows Server release, each on its own host and as its
// own subtest, so a failure names the release.
func TestADPStartupWindowsServerSuite(t *testing.T) {
	for _, platform := range windowsPlatforms {
		t.Run(platform.Version, func(t *testing.T) {
			t.Parallel()
			e2e.Run(t, &adpWindowsStartupSuite{},
				e2e.WithProvisioner(
					awshost.ProvisionerNoFakeIntake(
						awshost.WithRunOptions(
							ec2.WithEC2InstanceOptions(ec2.WithOS(platform)),
							ec2.WithAgentOptions(agentparams.WithAgentConfig(adpConfig)),
						),
					),
				),
				e2e.WithStackName(stackNameFor(t)),
			)
		})
	}
}

func (s *adpWindowsStartupSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	defer s.CleanupOnSetupFailure()

	s.checks = newStartupHost(s.T(), s.Env().RemoteHost)
}

// TestADPStaysUp requires ADP to reach Running and then to hold one PID, with an unchanged restart count, for
// holdFor.
func (s *adpWindowsStartupSuite) TestADPStaysUp() {
	s.checks.requireADPStaysUp(s.T())
}
