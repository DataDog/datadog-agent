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
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	windowscommon "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common"
	windowsagent "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common/agent"
)

// phoneHomeRelayPort is the loopback port that relays to the fake intake. The startup
// gate only opens in test mode (DD_INTERNAL_PAR_USE_DD_URL_FOR_OPMS) when both the RC
// and the PAR URL are loopback, and the fake intake is not.
const phoneHomeRelayPort = 18080

// windowsPARPhoneHomeHappyPathSuite opens the startup gate for real: Remote Config, API key
// discovery (/api/v2/validate) and the dd-procmgrd registrations all succeed against the fake
// intake, so the core Agent starts par-control.
type windowsPARPhoneHomeHappyPathSuite struct {
	e2e.BaseSuite[environments.Host]

	installRoot string
}

func TestWindowsPARPhoneHomeHappyPathSuite(t *testing.T) {
	t.Parallel()
	urn, privateKey := GenerateTestRunnerIdentity(t)
	// The fake intake endpoints are overridden after provisioning, with environment variables.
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

	// No load balancer: it routes on the Host header, which the relay cannot preserve.
	e2e.Run(t, &windowsPARPhoneHomeHappyPathSuite{}, e2e.WithProvisioner(
		awshost.Provisioner(
			awshost.WithRunOptions(
				scenec2.WithEC2InstanceOptions(scenec2.WithOS(e2eos.WindowsServerDefault)),
				scenec2.WithAgentOptions(agentparams.WithAgentConfig(config)),
			),
		),
	))
}

func (s *windowsPARPhoneHomeHappyPathSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	defer s.CleanupOnSetupFailure()

	installRoot, err := windowsagent.GetInstallPathFromRegistry(s.Env().RemoteHost)
	s.Require().NoError(err)
	s.installRoot = installRoot
}

func (s *windowsPARPhoneHomeHappyPathSuite) execute(command string) string {
	s.T().Helper()
	out, err := s.Env().RemoteHost.Execute(command)
	s.Require().NoError(err, out)
	return out
}

// parControlState returns the dd-procmgr state of par-control. A failure to inspect it is
// returned as an error, so that callers can tell "not running" apart from "could not look".
func (s *windowsPARPhoneHomeHappyPathSuite) parControlState() (string, error) {
	// No Require here: polling callbacks must not call FailNow.
	out, err := s.Env().RemoteHost.Execute(fmt.Sprintf(`& "%s" describe %s`, filepath.Join(s.installRoot, "bin", "agent", "dd-procmgr.exe"), parControlProcess))
	if err != nil {
		return "", fmt.Errorf("dd-procmgr describe failed: %w: %s", err, out)
	}
	state, ok := parseProcmgrState(out)
	if !ok {
		return "", fmt.Errorf("no State line in dd-procmgr output: %q", out)
	}
	return state, nil
}

// parseProcmgrState extracts the value of the "State:" line of `dd-procmgr describe`.
func parseProcmgrState(out string) (string, bool) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if value, found := strings.CutPrefix(line, "State:"); found {
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}

// restoreHostState undoes everything the test changes on the VM, so that a retry on the same
// host starts with the gate closed: the relay, the Machine environment variables and the
// Agent's own configuration (restarted without the overrides).
func (s *windowsPARPhoneHomeHappyPathSuite) restoreHostState() {
	host := s.Env().RemoteHost
	var envNames []string
	for name := range phoneHomeEnv("") {
		envNames = append(envNames, fmt.Sprintf("'%s'", name))
	}
	// Best effort: cleanup must run all steps even if one of them fails.
	_, _ = host.Execute(fmt.Sprintf(`foreach ($n in @(%s)) { [Environment]::SetEnvironmentVariable($n, $null, 'Machine') }`, strings.Join(envNames, ",")))
	_, _ = host.Execute(fmt.Sprintf(`netsh interface portproxy delete v4tov4 listenaddress=127.0.0.1 listenport=%d`, phoneHomeRelayPort))
	_ = windowscommon.RestartService(host, "datadogagent")
}

// phoneHomeEnv returns the Machine environment variables that point the gate at the relay.
func phoneHomeEnv(relayURL string) map[string]string {
	return map[string]string{
		"DD_INTERNAL_PAR_USE_DD_URL_FOR_OPMS": "true",
		"DD_REMOTE_CONFIGURATION_RC_DD_URL":   relayURL,
		// The relay is plain HTTP, and the Agent refuses a non-TLS RC URL otherwise.
		"DD_REMOTE_CONFIGURATION_NO_TLS": "true",
		"DD_DD_URL":                      relayURL,
	}
}

// TestGateStartsParControl proves the Agent starts par-control once the gate opens,
// and not before.
func (s *windowsPARPhoneHomeHappyPathSuite) TestGateStartsParControl() {
	// The provisioned Agent points at the fake intake, which is not loopback, so the
	// gate stays closed.
	// Every observation must succeed: a failing dd-procmgr call must not look like "not running".
	// Never stops at the first observation that is Running or cannot be made.
	var observeErr error
	observations := 0
	s.Require().Never(func() bool {
		state, err := s.parControlState()
		if err != nil {
			observeErr = err
			return true
		}
		observations++
		return state == "Running"
	}, 30*time.Second, 5*time.Second, "par-control must wait for the startup gate")
	s.Require().NoError(observeErr)
	s.Require().NotZero(observations, "the closed-gate check never observed par-control")

	// Register the cleanup before the first change, so that a failure half way still restores the host.
	s.T().Cleanup(s.restoreHostState)

	// Relay a loopback port to the fake intake (IP Helper runs the port proxy).
	relayURL := fmt.Sprintf("http://127.0.0.1:%d", phoneHomeRelayPort)
	fakeintake := s.Env().FakeIntake
	s.execute(`Set-Service -Name iphlpsvc -StartupType Automatic; Start-Service -Name iphlpsvc`)
	s.execute(fmt.Sprintf(`netsh interface portproxy add v4tov4 listenaddress=127.0.0.1 listenport=%d connectaddress=%s connectport=%d`,
		phoneHomeRelayPort, fakeintake.Host, fakeintake.Port))
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		out, err := s.Env().RemoteHost.Execute(fmt.Sprintf(`(Invoke-WebRequest -UseBasicParsing -Uri '%s/api/v2/validate').Content`, relayURL))
		assert.NoError(c, err, out)
		assert.Contains(c, out, "private_action_runner_enroll")
	}, time.Minute, 5*time.Second, "the loopback relay should reach the fake intake")

	// Point RC and the PAR API at the relay, enable test mode, and restart the Agent
	// so the gate reads them.
	for name, value := range phoneHomeEnv(relayURL) {
		s.execute(fmt.Sprintf(`[Environment]::SetEnvironmentVariable('%s', '%s', 'Machine')`, name, value))
	}
	s.Require().NoError(windowscommon.RestartService(s.Env().RemoteHost, "datadogagent"))

	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		state, err := s.parControlState()
		if assert.NoError(c, err) {
			assert.Equal(c, "Running", state, "par-control should be started by the startup gate")
		}
	}, 5*time.Minute, 10*time.Second)

	agentExe := filepath.Join(s.installRoot, "bin", "agent.exe")
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		out, err := s.Env().RemoteHost.Execute(fmt.Sprintf(`& "%s" status`, agentExe))
		assert.NoError(c, err)
		assert.Contains(c, out, "Startup gate: handed_off (supervisor_start_acknowledged)")
	}, 3*time.Minute, 10*time.Second)
}
