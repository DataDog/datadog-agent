// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package privateactionrunner

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	scenec2 "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	awsfakeintake "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	windowsagent "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common/agent"
)

// windowsPARPhoneHomeSuite checks the Windows wiring of the startup gate: the core Agent
// reaches dd-procmgrd over its named pipe and owns the initial launch of par-control.
// The fake intake is not a loopback endpoint, so the gate stays closed here; opening it
// needs a real RC org and is covered by the manual test plan.
type windowsPARPhoneHomeSuite struct {
	e2e.BaseSuite[environments.Host]

	installRoot string
}

func TestWindowsPARPhoneHomeSuite(t *testing.T) {
	t.Parallel()
	urn, privateKey := GenerateTestRunnerIdentity(t)
	config := fmt.Sprintf(`process_manager:
  enabled: true
remote_configuration:
  enabled: true
private_action_runner:
  enabled: true
  split_enabled: true
  self_enroll: false
  urn: %s
  private_key: %s
  actions_allowlist:
    - %s
`, urn, privateKey, runCommandAction)

	e2e.Run(t, &windowsPARPhoneHomeSuite{}, e2e.WithProvisioner(
		awshost.Provisioner(
			awshost.WithRunOptions(
				scenec2.WithEC2InstanceOptions(scenec2.WithOS(e2eos.WindowsServerDefault)),
				scenec2.WithFakeIntakeOptions(awsfakeintake.WithLoadBalancer()),
				scenec2.WithAgentOptions(agentparams.WithAgentConfig(config)),
			),
		),
	))
}

func (s *windowsPARPhoneHomeSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	defer s.CleanupOnSetupFailure()

	installRoot, err := windowsagent.GetInstallPathFromRegistry(s.Env().RemoteHost)
	s.Require().NoError(err)
	s.installRoot = installRoot
}

func (s *windowsPARPhoneHomeSuite) procmgr(args string) string {
	out, err := s.Env().RemoteHost.Execute(fmt.Sprintf(`& "%s" %s`, filepath.Join(s.installRoot, "bin", "agent", "dd-procmgr.exe"), args))
	s.Require().NoError(err)
	return strings.ReplaceAll(out, " ", "")
}

// TestParControlIsNotAutoStarted proves procmgrd registers par-control without launching it.
func (s *windowsPARPhoneHomeSuite) TestParControlIsNotAutoStarted() {
	s.Require().Never(func() bool {
		return strings.Contains(s.procmgr("describe "+parControlProcess), "State:Running")
	}, 90*time.Second, 5*time.Second, "par-control must wait for the startup gate")
}

// TestStatusReportsStartupGate proves the gate runs on Windows and reaches the Agent status.
func (s *windowsPARPhoneHomeSuite) TestStatusReportsStartupGate() {
	agentExe := filepath.Join(s.installRoot, "bin", "agent.exe")
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		out, err := s.Env().RemoteHost.Execute(fmt.Sprintf(`& "%s" status`, agentExe))
		assert.NoError(c, err)
		assert.Contains(c, out, "Startup gate:")
		assert.NotContains(c, out, "Startup gate: blocked (unsupported_configuration)")
	}, 3*time.Minute, 10*time.Second)
}
