// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package privateactionrunner

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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

// parExecutorPipe is the executor's named pipe in the Windows process definition.
const parExecutorPipe = `\\.\pipe\dd-par-executor`

// Access masks the executor grants on its pipe (see
// pkg/privateactionrunner/executor/transport_windows.go).
const (
	pipeFullAccess   = 0x1f01ff // FILE_ALL_ACCESS, Local System and Administrators
	pipeServerAccess = 0x12019f // FILE_GENERIC_READ | FILE_GENERIC_WRITE, the pipe creator
	pipeClientAccess = 0x12008b // FILE_GENERIC_READ | FILE_WRITE_DATA, the Agent account
)

// Win32 errors returned by the probe.
const (
	errorAccessDenied = 5 // ERROR_ACCESS_DENIED
	errorFileNotFound = 2 // ERROR_FILE_NOT_FOUND: the executor idled out mid-probe
)

//go:embed fixtures/windows-pipe-probe.ps1
var pipeProbeScript []byte

//go:embed fixtures/windows-sandbox-probe.ps1
var sandboxProbeScript []byte

// pipeProbe is the JSON printed by fixtures/windows-pipe-probe.ps1.
type pipeProbe struct {
	SDDL      string `json:"sddl"`
	Owner     string `json:"owner"`
	Protected bool   `json:"protected"`
	ACEs      []struct {
		SID  string `json:"sid"`
		Mask int64  `json:"mask"`
		Type string `json:"type"`
	} `json:"aces"`
	ProbeError   int    `json:"probeError"`
	AgentSID     string `json:"agentSid"`
	AgentIsAdmin bool   `json:"agentIsAdmin"`
	ExecutorSID  string `json:"executorSid"`
}

// parMonolithProcess is the always-installed monolithic runner definition. It must
// stand down while split mode is active.
const parMonolithProcess = "datadog-agent-action"

// inactiveProcessStates lists every non-alive state for a valid process
// definition in dd-procmgrd (InvalidConfig is excluded so bad configs fail setup).
var inactiveProcessStates = []string{"Created", "Skipped", "Stopped", "Exited", "Failed", "Crashed"}

type windowsPARSplitLifecycleSuite struct {
	e2e.BaseSuite[environments.Host]

	installRoot string
	signingKey  testSigningKey

	sandboxAvailable bool
	sandboxProbePath string
}

func TestWindowsPARSplitLifecycleSuite(t *testing.T) {
	t.Parallel()
	urn, privateKey := GenerateTestRunnerIdentity(t)
	config := fmt.Sprintf(`private_action_runner:
  enabled: true
  split_enabled: true
  self_enroll: false
  urn: %s
  private_key: %s
  idle_timeout_seconds: 5
  actions_allowlist:
    - %s
`, urn, privateKey, runCommandAction)

	suite := &windowsPARSplitLifecycleSuite{signingKey: generateTestSigningKey(t, "windows-runner-key")}
	e2e.Run(t, suite, e2e.WithProvisioner(
		awshost.Provisioner(
			awshost.WithRunOptions(
				scenec2.WithEC2InstanceOptions(scenec2.WithOS(e2eos.WindowsServerDefault), scenec2.WithInternetAccess()),
				scenec2.WithFakeIntakeOptions(awsfakeintake.WithLoadBalancer()),
				scenec2.WithAgentOptions(agentparams.WithAgentConfig(config)),
			),
		),
	))
}

func (s *windowsPARSplitLifecycleSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()

	installRoot, err := windowsagent.GetInstallPathFromRegistry(s.Env().RemoteHost)
	s.Require().NoError(err)
	s.installRoot = installRoot

	exists, err := s.Env().RemoteHost.FileExists(s.parControlBinary())
	s.Require().NoError(err)
	s.Require().True(exists, "par-control.exe should be installed at %s", s.parControlBinary())

	_, err = s.Env().RemoteHost.Execute(`[Environment]::SetEnvironmentVariable('DD_INTERNAL_PAR_USE_DD_URL_FOR_OPMS', 'true', 'Machine')`)
	s.Require().NoError(err)
	s.stopProcess(parControlProcess, 2*time.Minute)
	s.stopProcess(parExecutorProcess, 2*time.Minute)

	tmp, err := s.Env().RemoteHost.GetTmpFolder()
	s.Require().NoError(err)
	s.sandboxProbePath = s.Env().RemoteHost.JoinPath(tmp, "par-sandbox-probe.ps1")
	_, err = s.Env().RemoteHost.WriteFile(s.sandboxProbePath, sandboxProbeScript)
	s.Require().NoError(err)
	s.T().Cleanup(func() { _ = s.Env().RemoteHost.Remove(s.sandboxProbePath) })
	output, err := s.Env().RemoteHost.Execute(fmt.Sprintf(
		`& powershell.exe -NoProfile -ExecutionPolicy Bypass -File '%s'`, s.sandboxProbePath))
	s.Require().NoError(err)
	var probe struct {
		Available bool `json:"available"`
	}
	s.Require().NoError(json.Unmarshal([]byte(strings.TrimSpace(output)), &probe), output)
	s.sandboxAvailable = probe.Available
	if !s.sandboxAvailable {
		// Keep the suite alive so it verifies fail-closed behavior on older hosts.
		return
	}
	s.startControl()
	s.waitForProcessState(parControlProcess, "Running", 2*time.Minute)
}

// TestExecutorStartsForSignedWork proves the MSI's named-pipe mTLS path and
// generic Remote Config key delivery work with a real signed task.
func (s *windowsPARSplitLifecycleSuite) TestExecutorStartsForSignedWork() {
	s.requireSandbox()
	client := s.Env().FakeIntake.Client()
	s.Require().NoError(client.FlushPAR())
	s.clearSigningKeys()
	s.T().Cleanup(s.clearSigningKeys)
	s.Require().NoError(client.RCAddConfig("", runnerKeysRCProduct, s.signingKey.id, s.signingKey.id, s.signingKey.config))

	s.waitForProcessState(parControlProcess, "Running", 2*time.Minute)
	// Go starts for configuration, then must idle out before signed work arrives.
	s.waitForProcessState(parExecutorProcess, "Exited", 3*time.Minute)

	setPARTaskSigningKey(s.T(), client, s.signingKey)
	taskID := uuid.New().String()
	s.Require().NoError(client.EnqueuePARTask(taskID, runCommandAction, map[string]interface{}{
		"command":         "echo windows-par-split-e2e",
		"allowedCommands": []string{"rshell:echo"},
	}))
	s.waitForProcessState(parExecutorProcess, "Running", 2*time.Minute)
	for range 5 {
		s.Require().NoError(client.RCAddConfig("", runnerKeysRCProduct, s.signingKey.id, s.signingKey.id, s.signingKey.config))
		time.Sleep(2 * time.Second)
	}
	result, err := client.GetPARTaskResult(taskID, 3*time.Minute)
	s.Require().NoError(err)
	s.Require().True(result.Success, "Windows split PAR action failed: %+v", result)
	s.Require().Contains(result.Outputs["stdout"], "windows-par-split-e2e")
	s.waitForProcessState(parExecutorProcess, "Exited", 2*time.Minute)
}

// TestExecutorPipeAdmitsOnlyIntendedAccounts checks the live executor pipe:
// its DACL is exactly the one the executor asks for, and an unrelated local
// user is denied even with par-control's narrowed client access. Together with
// TestExecutorStartsForSignedWork, which connects through par-control as the
// non-admin Agent account, this covers both sides of the pipe's access control.
func (s *windowsPARSplitLifecycleSuite) TestExecutorPipeAdmitsOnlyIntendedAccounts() {
	s.requireSandbox()
	host := s.Env().RemoteHost
	tmp, err := host.GetTmpFolder()
	s.Require().NoError(err)
	scriptPath := host.JoinPath(tmp, "par-pipe-probe.ps1")
	_, err = host.WriteFile(scriptPath, pipeProbeScript)
	s.Require().NoError(err)
	s.T().Cleanup(func() { _ = host.Remove(scriptPath) })

	// An ordinary local user: member of Users only, so it may log on locally.
	const probeUser = "parpipeprobe"
	probePassword := "Pp1!" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	_, err = host.Execute(fmt.Sprintf(
		`New-LocalUser -Name '%s' -Password (ConvertTo-SecureString '%s' -AsPlainText -Force) -AccountNeverExpires -PasswordNeverExpires | Out-Null; `+
			`Add-LocalGroupMember -SID 'S-1-5-32-545' -Member '%s'`,
		probeUser, probePassword, probeUser))
	s.Require().NoError(err)
	s.T().Cleanup(func() { _, _ = host.Execute(fmt.Sprintf(`Remove-LocalUser -Name '%s'`, probeUser)) })

	var probe pipeProbe
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		output, err := host.Execute(fmt.Sprintf(
			`& powershell.exe -NoProfile -ExecutionPolicy Bypass -File '%s' -ProcmgrCLI '%s' -ExecutorProcess '%s' -PipePath '%s' -ProbeUser '%s' -ProbePassword '%s' -ClientAccess %d`,
			scriptPath, s.procmgrCLI(), parExecutorProcess, parExecutorPipe, probeUser, probePassword, pipeClientAccess))
		if !assert.NoError(c, err) {
			return
		}
		lines := strings.Split(strings.TrimSpace(output), "\n")
		probe = pipeProbe{}
		if !assert.NoError(c, json.Unmarshal([]byte(strings.TrimSpace(lines[len(lines)-1])), &probe), output) {
			return
		}
		// The executor can idle out between the pipe probes or before its
		// account is read. Retry incomplete probes before checking permissions.
		assert.NotEqual(c, errorFileNotFound, probe.ProbeError, "the executor pipe disappeared mid-probe")
		assert.NotEmpty(c, probe.ExecutorSID, "the executor account was not captured before it exited")
	}, 3*time.Minute, 5*time.Second, "could not probe the executor pipe")

	s.T().Logf("executor pipe security descriptor: %s", probe.SDDL)
	s.Require().NotEmpty(probe.AgentSID)
	s.Require().Equal("S-1-5-18", probe.ExecutorSID, "the executor must run as LocalSystem")
	s.Require().False(probe.AgentIsAdmin,
		"the Agent account is an administrator, so this run cannot show the non-admin path works")

	// LocalSystem creates the pipe using its token's default owner.
	s.Contains([]string{"S-1-5-18", "S-1-5-32-544"}, probe.Owner,
		"the executor pipe should be owned by LocalSystem or Administrators")
	s.True(probe.Protected, "the pipe DACL must not inherit entries")
	grants := map[string]int64{}
	for _, ace := range probe.ACEs {
		s.Equal("AccessAllowed", ace.Type, "unexpected ACE for %s", ace.SID)
		grants[ace.SID] = ace.Mask
	}
	s.Equal(map[string]int64{
		"S-1-5-18":     pipeFullAccess,
		"S-1-5-32-544": pipeFullAccess,
		"S-1-3-4":      pipeServerAccess,
		probe.AgentSID: pipeClientAccess,
	}, grants)
	s.Equal(errorAccessDenied, probe.ProbeError, "an unrelated local user must be denied the executor pipe")
}

// TestMonolithStandsDown proves the monolithic runner exits cleanly instead of
// polling alongside the control plane. Its definition is auto_start, so a clean
// exit (not a crash) is the only correct outcome.
func (s *windowsPARSplitLifecycleSuite) TestMonolithStandsDown() {
	s.waitForProcessState(parMonolithProcess, "Exited", 2*time.Minute)
}

// TestControlStopsWithoutReenteringSupervisor proves par-control handles the
// CTRL_BREAK that dd-procmgrd sends for a graceful stop, instead of ignoring it
// and being force-killed once the 180s stop_timeout expires. The executor owns
// its idle shutdown independently of the control plane.
func (s *windowsPARSplitLifecycleSuite) TestControlStopsWithoutReenteringSupervisor() {
	s.requireSandbox()
	s.waitForProcessState(parControlProcess, "Running", 2*time.Minute)

	defer func() {
		s.startControl()
		s.waitForProcessState(parControlProcess, "Running", 2*time.Minute)
	}()

	started := time.Now()
	s.Require().NoError(s.runProcmgr("stop", parControlProcess))
	s.Require().Less(time.Since(started), 15*time.Second, "par-control stop should not hit its 180s timeout")

	s.waitForProcessState(parControlProcess, "Stopped", 10*time.Second)
	s.waitForProcessStates(parExecutorProcess, []string{"Created", "Skipped", "Stopped", "Exited"}, 3*time.Minute)
}

func (s *windowsPARSplitLifecycleSuite) requireSandbox() {
	s.T().Helper()
	if !s.sandboxAvailable {
		s.T().Skip("host does not export Experimental_CreateProcessInSandbox; fail-closed behavior is tested separately")
	}
}

func (s *windowsPARSplitLifecycleSuite) TestExecutorRefusesUnsupportedSandboxAPI() {
	if s.sandboxAvailable {
		s.T().Skip("host exports the sandbox API")
	}
	err := s.runProcmgr("start", parExecutorProcess)
	s.Require().Error(err, "the supervisor must refuse to start without a sandbox API")
	s.Contains(err.Error(), "Windows sandbox unavailable", "the start error should explain the missing API")
	s.waitForProcessState(parExecutorProcess, "Failed", time.Minute)
	output, err := s.Env().RemoteHost.Execute(fmt.Sprintf(`& "%s" describe --json %s`, s.procmgrCLI(), parExecutorProcess))
	s.Require().NoError(err)
	var process struct {
		PID int `json:"pid"`
	}
	s.Require().NoError(json.Unmarshal([]byte(strings.TrimSpace(output)), &process), output)
	s.Zero(process.PID, "an unavailable sandbox must never launch an ordinary executor")
}

func (s *windowsPARSplitLifecycleSuite) TestExecutorHasWin32kLockdown() {
	s.requireSandbox()
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		output, err := s.Env().RemoteHost.Execute(fmt.Sprintf(
			`& powershell.exe -NoProfile -ExecutionPolicy Bypass -File '%s' -ProcmgrCLI '%s' -ExecutorProcess '%s'`,
			s.sandboxProbePath, s.procmgrCLI(), parExecutorProcess))
		if err != nil {
			c.Errorf("query executor mitigation: %v", err)
			return
		}
		var probe struct {
			Win32kDisabled bool `json:"win32kDisabled"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(output)), &probe); err != nil {
			c.Errorf("decode executor mitigation: %v", err)
			return
		}
		assert.True(c, probe.Win32kDisabled, "installed executor must have Win32k lockdown")
	}, 2*time.Minute, 5*time.Second)
}

func (s *windowsPARSplitLifecycleSuite) clearSigningKeys() {
	client := s.Env().FakeIntake.Client()
	configs, err := client.RCListConfigs()
	s.Require().NoError(err)
	for _, config := range configs {
		if config.Product == runnerKeysRCProduct {
			key := fmt.Sprintf("%s/%s/%s/%s", config.OrgID, config.Product, config.ConfigID, config.ConfigName)
			s.Require().NoError(client.RCDeleteConfig(key))
		}
	}
}

func (s *windowsPARSplitLifecycleSuite) parControlBinary() string {
	return filepath.Join(s.installRoot, "bin", "agent", "par-control.exe")
}

func (s *windowsPARSplitLifecycleSuite) procmgrCLI() string {
	return filepath.Join(s.installRoot, "bin", "agent", "dd-procmgr.exe")
}

// runProcmgr shells out to the CLI, which reaches dd-procmgrd over the default
// named pipe.
func (s *windowsPARSplitLifecycleSuite) runProcmgr(command, name string) error {
	_, err := s.Env().RemoteHost.Execute(fmt.Sprintf(`& "%s" %s %s`, s.procmgrCLI(), command, name))
	return err
}

// stopProcess brings a procmgr-managed process to an inactive state, tolerating
// processes that are already inactive (for example auto_start: false) and
// retrying transient supervisor errors or start races until describe confirms
// the process is inactive.
func (s *windowsPARSplitLifecycleSuite) stopProcess(name string, timeout time.Duration) {
	s.T().Helper()
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		if err := s.runProcmgr("stop", name); err != nil && !strings.Contains(err.Error(), "is not running") {
			assert.NoError(c, err, "stop %s", name)
			return
		}
		state, err := s.describeProcessState(name)
		if !assert.NoError(c, err, "describe %s", name) {
			return
		}
		assert.Contains(c, inactiveProcessStates, state, "%s should be inactive", name)
	}, timeout, 2*time.Second, "%s should enter an inactive state: %v", name, inactiveProcessStates)
}

func (s *windowsPARSplitLifecycleSuite) startControl() {
	s.T().Helper()
	err := s.runProcmgr("start", parControlProcess)
	if err != nil {
		// The startup gate or an on-failure restart may win the race with this explicit start.
		s.Require().ErrorContains(err, "already running")
	}
}

func (s *windowsPARSplitLifecycleSuite) describeProcessState(name string) (string, error) {
	output, err := s.Env().RemoteHost.Execute(fmt.Sprintf(`& "%s" describe --json %s`, s.procmgrCLI(), name))
	if err != nil {
		return "", err
	}
	var process struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(output)), &process); err != nil {
		return "", fmt.Errorf("parse dd-procmgr describe output for %s: %w", name, err)
	}
	return process.State, nil
}

func (s *windowsPARSplitLifecycleSuite) waitForProcessState(name, state string, timeout time.Duration) {
	s.T().Helper()
	s.waitForProcessStates(name, []string{state}, timeout)
}

func (s *windowsPARSplitLifecycleSuite) waitForProcessStates(name string, states []string, timeout time.Duration) {
	s.T().Helper()
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		state, err := s.describeProcessState(name)
		if !assert.NoError(c, err, "describe %s", name) {
			return
		}
		assert.Contains(c, states, state, "%s should be in one of these states: %v", name, states)
	}, timeout, 2*time.Second, "%s should enter one of these states: %v", name, states)
}
