// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package procmgr

import (
	_ "embed"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	windowsagent "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common/agent"
)

//go:embed fixtures/secret-backend.ps1
var processSecretBackendScript string

const (
	processProcessName           = "datadog-agent-process"
	processLegacySCMServiceName  = "datadog-process-agent"
	processProcmgrConfigFileName = "datadog-agent-process.yaml"

	legacySCMLogLevel = "warn"

	staleFleetPoliciesMarker = "procmgr-e2e-stale-fleet-dir"

	// Config that enables configstream, so we don't need to depend on default state
	processProcmgrAgentConfig = `remote_agent:
  configstream:
    consumer:
      enabled: true
`
)

type processProcmgrWindowsSuite struct {
	e2e.BaseSuite[environments.Host]

	cli     string
	cfgPath string
	// installedCfgBase64 is the base64 of the processes.d YAML as installed, the baseline every
	// test starts from.
	installedCfgBase64 string
	// autoSpawnPID is the process-agent PID dd-procmgr reported after a default install, before
	// any test could start it. The cutover test requires this same PID still be Running.
	autoSpawnPID string
}

func TestProcessAgentManagedByProcmgrWindows(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &processProcmgrWindowsSuite{}, e2e.WithProvisioner(
		awshost.ProvisionerNoFakeIntake(
			awshost.WithRunOptions(
				ec2.WithEC2InstanceOptions(ec2.WithOS(e2eos.WindowsServerDefault)),
				ec2.WithAgentOptions(agentparams.WithAgentConfig(processProcmgrAgentConfig)),
			),
		),
	))
}

func (s *processProcmgrWindowsSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	defer s.CleanupOnSetupFailure()

	host := s.Env().RemoteHost
	installRoot, err := windowsagent.GetInstallPathFromRegistry(host)
	s.Require().NoError(err)
	s.cli = agentBin(installRoot, "dd-procmgr.exe")
	s.cfgPath = processesDConfig(installRoot, processProcmgrConfigFileName)

	out, err := host.Execute(psReadFileBase64(s.cfgPath))
	s.Require().NoError(err)
	s.installedCfgBase64 = strings.TrimSpace(out)

	// A host reused from an earlier run may still carry that run's mutation, and restoring
	// it before every test would then keep the host broken.
	decoded, err := base64.StdEncoding.DecodeString(s.installedCfgBase64)
	s.Require().NoError(err)
	s.Require().Contains(string(decoded), "stdout: inherit",
		"%s does not look like the installed template, so it cannot serve as the baseline", s.cfgPath)

	// This is the first half of the cutover proof, and it has to run before BeforeTest or
	// any test calls start, since either would bring up a process-agent whose automatic
	// spawn failed. The PID is kept so the cutover test can require the same process.
	s.autoSpawnPID = waitProcmgrRunning(s.T(), host, s.cli, processProcessName, 2*time.Minute)
}

// BeforeTest puts the host back to the installed baseline, so no test depends on whether an
// earlier test's cleanup succeeded. Tests run in name order on the same VM, so a failed
// cleanup would otherwise fail every test after it for reasons unrelated to what it checks.
//
// The cutover test is skipped: resetProcessAgent may stop or start process-agent, which would
// replace the auto-spawned PID SetupSuite recorded.
func (s *processProcmgrWindowsSuite) BeforeTest(suiteName, testName string) {
	s.BaseSuite.BeforeTest(suiteName, testName)
	if testName == "TestProcessAgentCutoverSupervisedByProcmgrAndLegacySCMStopped" {
		return
	}
	s.resetProcessAgent()
}

// resetProcessAgent clears the legacy SCM Environment value, restores the processes.d YAML,
// and waits for process-agent to be Running.
//
// It starts process-agent only from Failed or Stopped, which are the states tests leave it
// in. From any other state dd-procmgr is still acting on its own, so it waits.
func (s *processProcmgrWindowsSuite) resetProcessAgent() {
	host := s.Env().RemoteHost

	out, err := host.Execute(psClearServiceEnvironment(processLegacySCMServiceName))
	s.Require().NoError(err)
	if strings.TrimSpace(out) == "Removed" {
		// The value is read only at spawn, so a process started while it was set keeps it
		// until it is spawned again.
		if _, err := host.Execute(procmgrCmd(s.cli, "stop "+processProcessName)); err != nil {
			s.T().Logf("stop after clearing the %s Environment value reported: %v", processLegacySCMServiceName, err)
		}
	}

	// Every step is repeated on each attempt: dd-procmgr may still be starting on the first
	// test, and writing identical bytes and reloading an unchanged config are no-ops.
	s.Require().EventuallyWithT(func(ct *assert.CollectT) {
		if _, err := host.Execute(psWriteFileBase64(s.cfgPath, s.installedCfgBase64)); !assert.NoError(ct, err) {
			return
		}
		if _, err := host.Execute(procmgrCmd(s.cli, "reload")); !assert.NoError(ct, err) {
			return
		}
		out, err := host.Execute(procmgrCmd(s.cli, "describe "+processProcessName))
		if !assert.NoError(ct, err) {
			return
		}
		state := fieldValue(out, "State")
		if state == "Failed" || state == "Stopped" {
			_, err := host.Execute(procmgrCmd(s.cli, "start "+processProcessName))
			assert.NoError(ct, err)
		}
		assert.Equal(ct, "Running", state, "process-agent should be Running before each test: %s", out)
	}, 3*time.Minute, 5*time.Second)
}

// TestProcessAgentCutoverSupervisedByProcmgrAndLegacySCMStopped is the end-to-end proof of the
// Windows cutover: on a default install dd-procmgr brings process-agent up on its own, and
// the core Agent leaves the legacy SCM service alone. Both halves have to hold at once.
// Either one alone is a bug: only the first means two process-agents, only the second means
// none at all.
//
// SetupSuite records the auto-spawned PID before any test can start process-agent. This test
// requires that same PID still be Running (same process) while the legacy service stays down,
// both over one window rather than accepted on the first matching poll. The method name starts
// with Cutover so it runs first in lexical order, before tests that respawn process-agent.
func (s *processProcmgrWindowsSuite) TestProcessAgentCutoverSupervisedByProcmgrAndLegacySCMStopped() {
	host := s.Env().RemoteHost
	installRoot, err := windowsagent.GetInstallPathFromRegistry(host)
	require.NoError(s.T(), err)

	// Unlike PAR, process-agent ships with every install, so a missing binary is a failure
	// rather than a reason to skip.
	requireHostPath(s.T(), host, agentBin(installRoot, "process-agent.exe"),
		"process-agent.exe should be installed at %s")
	requireHostPath(s.T(), host, processesDConfig(installRoot, processProcmgrConfigFileName),
		"fleet process-agent processes.d config should exist at %s")

	requireSupervisedOnlyByProcmgr(s.T(), host, s.cli, processProcessName, s.autoSpawnPID,
		processLegacySCMServiceName, 2*time.Minute)
}

// TestProcessAgentInheritsFilteredLegacyScmEnvironment covers the environment hand-off that
// makes the cutover transparent: process-agent used to run as an SCM service and pick up the
// Environment block configured on it, so dd-procmgr merges that same block when it spawns the
// process. The denylist matters as much as the merge. process-agent reads its fleet policy
// directory from the registry only when fleet_policies_dir is not already configured, so a
// stale DD_FLEET_POLICIES_DIR inherited from the legacy service would silently win and point
// process-agent at the wrong policies.
func (s *processProcmgrWindowsSuite) TestProcessAgentInheritsFilteredLegacyScmEnvironment() {
	host := s.Env().RemoteHost
	configRoot, err := windowsagent.GetConfigRootFromRegistry(host)
	require.NoError(s.T(), err)

	cli := s.cli

	// BeforeTest repairs the host for the next test regardless. Failing here still points at
	// the test that left it broken.
	//
	// t is captured rather than read inside the closure: a cleanup runs after testify has
	// restored the suite's T to the parent, so s.T() there reports against the parent test
	// and leaves every subtest green next to a red suite.
	t := s.T()
	t.Cleanup(func() {
		if _, err := host.Execute(psClearServiceEnvironment(processLegacySCMServiceName)); err != nil {
			t.Errorf("failed to clear the %s Environment value: %v", processLegacySCMServiceName, err)
		}
		restoreProcmgrRunning(t, host, cli, processProcessName, 2*time.Minute)
	})

	// Both logs are shared by every test, so only lines added by this respawn count.
	matchingLines := func(path, pattern, contains string) ([]string, error) {
		out, err := host.Execute(psSelectStringLines(path, pattern))
		if err != nil {
			return nil, err
		}
		var lines []string
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, contains) {
				lines = append(lines, strings.TrimSpace(line))
			}
		}
		return lines, nil
	}

	// The merge log line is written after filtering, so it lists exactly the keys handed to
	// the child.
	procmgrLogPath := joinWindowsPath(configRoot, "logs", "dd-procmgr.log")
	mergeLines := func() ([]string, error) {
		return matchingLines(procmgrLogPath, "legacy SCM environment variable", "["+processProcessName+"] applying ")
	}
	mergeLinesBefore, err := mergeLines()
	require.NoError(s.T(), err)

	// With config streaming, which this suite enables, process-agent drops its own env-var config layer
	// so the core Agent's values win, and names every setting a DD_* var tried to set in a
	// one-time warning. That warning is the only view of the child's environment the
	// process gives, so it is what shows which merged keys reached it.
	processLogPath := joinWindowsPath(configRoot, "logs", "process-agent.log")
	ignoredEnvLines := func() ([]string, error) {
		return matchingLines(processLogPath, "which config streaming ignores", "configstreamconsumer[process-agent]")
	}
	ignoredEnvLinesBefore, err := ignoredEnvLines()
	require.NoError(s.T(), err)

	_, err = host.Execute(psSetServiceEnvironment(processLegacySCMServiceName, []string{
		"DD_LOG_LEVEL=" + legacySCMLogLevel,
		`DD_FLEET_POLICIES_DIR=C:\` + staleFleetPoliciesMarker,
	}))
	require.NoError(s.T(), err)

	// The merge happens in the spawn path, so the process has to be started again for the
	// new Environment block to be read.
	respawnProcmgrRunning(t, host, cli, processProcessName, 2*time.Minute)

	// Checked before process-agent's side so a failure says which half broke: dd-procmgr
	// never merging the block, or the merged block not reaching the child.
	var merged string
	require.EventuallyWithT(s.T(), func(ct *assert.CollectT) {
		lines, err := mergeLines()
		if !assert.NoError(ct, err) {
			return
		}
		if assert.Greater(ct, len(lines), len(mergeLinesBefore),
			"dd-procmgr should log merging the %s Environment block when respawning %s",
			processLegacySCMServiceName, processProcessName) {
			merged = lines[len(lines)-1]
		}
	}, 30*time.Second, 3*time.Second)
	require.Contains(s.T(), merged, "DD_LOG_LEVEL")
	require.NotContains(s.T(), merged, "DD_FLEET_POLICIES_DIR",
		"the denylisted key must never be merged into the child environment")

	// The warning is written once the first streamed snapshot lands, which can take a while
	// after the spawn.
	var ignored string
	require.EventuallyWithT(s.T(), func(ct *assert.CollectT) {
		lines, err := ignoredEnvLines()
		if !assert.NoError(ct, err) {
			return
		}
		if assert.Greater(ct, len(lines), len(ignoredEnvLinesBefore),
			"the respawned process-agent should report the DD_* vars it was spawned with") {
			ignored = lines[len(lines)-1]
		}
	}, 2*time.Minute, 5*time.Second)
	require.Contains(s.T(), ignored, "log_level (DD_LOG_LEVEL)",
		"DD_LOG_LEVEL merged from %s should reach process-agent's environment", processLegacySCMServiceName)
	require.NotContains(s.T(), ignored, "DD_FLEET_POLICIES_DIR",
		"the denylisted DD_FLEET_POLICIES_DIR must not reach process-agent's environment")
}

// TestProcessAgentPrivilegedSpawnRejectsYamlMutation proves the on-disk processes.d YAML is
// actually validated against the embedded privileged catalog before dd-procmgr spawns
// process-agent as LocalSystem. Without that check, anyone who can write the YAML the
// installer owns could change what runs with those privileges.
//
// The catalog's three rejection reasons (command args, env, stdio) are unit-tested in
// pkg/procmgr/rust/src/platform/windows/spawn/privileged.rs. What only an installed Agent can
// show is that the file on disk reaches the validator at all, so one violation is enough here.
func (s *processProcmgrWindowsSuite) TestProcessAgentPrivilegedSpawnRejectsYamlMutation() {
	host := s.Env().RemoteHost
	configRoot, err := windowsagent.GetConfigRootFromRegistry(host)
	require.NoError(s.T(), err)

	// reload respawns a changed process only if it was running, so the validator is reached
	// only from a running process-agent. BeforeTest leaves it Running.
	cli := s.cli
	cfgPath := s.cfgPath

	// A rejected privileged spawn leaves the process not running, so restoring the file is
	// not enough on its own: reload restarts only processes that were running when their
	// config changed, and auto-starts only ones still in Created or Skipped. Neither covers
	// a process that failed to spawn, so the restore has to start it explicitly.
	//
	// Only the file write is required to succeed. start reports an error when the process
	// is already running, which is the usual case for the deferred pass, and a dd-procmgr
	// RPC can fail at the transport level while the daemon acts on it anyway. Both are
	// logged rather than returned: what proves the restore worked is the process reaching
	// Running, which both the inline pass and the cleanup check.
	t := s.T()
	restore := func() error {
		if _, err := host.Execute(psWriteFileBase64(cfgPath, s.installedCfgBase64)); err != nil {
			return err
		}
		if _, err := host.Execute(procmgrCmd(cli, "reload")); err != nil {
			t.Logf("reload after restoring %s reported: %v", cfgPath, err)
		}
		if _, err := host.Execute(procmgrCmd(cli, "start "+processProcessName)); err != nil {
			t.Logf("start after restoring %s reported: %v", cfgPath, err)
		}
		return nil
	}
	// t is captured rather than read inside the closure, since s.T() in a cleanup is
	// already the parent suite's T.
	t.Cleanup(func() {
		if err := restore(); err != nil {
			t.Errorf("failed to restore %s: %v", cfgPath, err)
			return
		}
		assertProcmgrRunning(t, host, cli, processProcessName, 2*time.Minute)
	})

	// The log outlives the test, so a run reusing this host already has the rejection line.
	// Only a line written after this point proves this mutation reached the validator.
	logPath := joinWindowsPath(configRoot, "logs", "dd-procmgr.log")
	rejection := "[" + processProcessName + "] refusing privileged spawn: stdout/stderr must be inherit or null"
	countRejections := func() int {
		out, err := host.Execute(psSelectStringLines(logPath, "refusing privileged spawn"))
		require.NoError(s.T(), err)
		return strings.Count(out, rejection)
	}
	rejectionsBefore := countRejections()

	// The catalog allows only inherit or null for stdio, so redirecting stdout to a file is
	// the smallest edit that violates it.
	_, err = host.Execute(psReplaceInFile(cfgPath, "stdout: inherit", "stdout: C:/Windows/Temp/dd-procmgr-priv-stdout.log"))
	require.NoError(s.T(), err)
	// Reported rather than required: what has to hold is that the reload reached the
	// validator, which the Failed state and the rejection line below prove.
	if _, err := host.Execute(procmgrCmd(cli, "reload")); err != nil {
		t.Logf("reload after mutating %s reported: %v", cfgPath, err)
	}

	// reload first stops the running process, so anything short of Failed may just be that
	// stop in progress rather than a refused spawn.
	require.EventuallyWithT(s.T(), func(ct *assert.CollectT) {
		out, err := host.Execute(procmgrCmd(cli, "describe "+processProcessName))
		if !assert.NoError(ct, err) {
			return
		}
		assert.Equal(ct, "Failed", fieldValue(out, "State"),
			"dd-procmgr must refuse the privileged spawn when the YAML violates the catalog")
	}, 2*time.Minute, 5*time.Second)

	// Failed alone could be any spawn error. The catalog's own reason ties it to validation.
	require.Greater(s.T(), countRejections(), rejectionsBefore,
		"dd-procmgr.log should gain a %q line for this mutation", rejection)

	require.NoError(s.T(), restore())
	_ = waitProcmgrRunning(s.T(), host, cli, processProcessName, 2*time.Minute)
}

// Exercise the shipped config-stream default rather than this suite's explicit
// opt-in. The child must read ENC[] locally and launch the backend as the Agent
// user even though procmgr starts process-agent as SYSTEM.
func (s *processProcmgrWindowsSuite) TestProcessAgentResolvesSecretsWithDefaultConfigstream() {
	t := s.T()
	host := s.Env().RemoteHost
	configRoot, err := windowsagent.GetConfigRootFromRegistry(host)
	require.NoError(t, err)
	configPath := joinWindowsPath(configRoot, "datadog.yaml")
	backendDir := joinWindowsPath(configRoot, "procmgr-secret-e2e")
	backendPath := joinWindowsPath(backendDir, "secret-backend.exe")

	original, err := host.Execute(psReadFileBase64(configPath))
	require.NoError(t, err)
	original = strings.TrimSpace(original)
	configBytes, err := base64.StdEncoding.DecodeString(original)
	require.NoError(t, err)
	var config map[string]interface{}
	require.NoError(t, yaml.Unmarshal(configBytes, &config))
	// The stream setting is read directly from YAML before normal config loading.
	// Remove the suite's override entirely so a changed default is also exercised.
	if remote, ok := config["remote_agent"].(map[string]interface{}); ok {
		delete(remote, "configstream")
	}
	config["api_key"] = "ENC[procmgr_api_key]"
	config["secret_backend_command"] = backendPath
	configBytes, err = yaml.Marshal(config)
	require.NoError(t, err)

	t.Cleanup(func() {
		if _, err := host.Execute(psWriteFileBase64(configPath, original)); err != nil {
			t.Errorf("restore datadog.yaml: %v", err)
			return
		}
		restoreProcmgrRunning(t, host, s.cli, processProcessName, 2*time.Minute)
		if _, err := host.Execute("& {\n" + processSecretBackendScript + "\n} -Directory " + psSingleQuote(backendDir) + " -Cleanup"); err != nil {
			t.Errorf("remove secret backend fixture: %v", err)
		}
	})
	serviceSID, err := host.Execute("& {\n" + processSecretBackendScript + "\n} -Directory " + psSingleQuote(backendDir))
	require.NoError(t, err)
	serviceSID = strings.TrimSpace(serviceSID)
	_, err = host.Execute(psWriteFileBase64(configPath, base64.StdEncoding.EncodeToString(configBytes)))
	require.NoError(t, err)
	respawnProcmgrRunning(t, host, s.cli, processProcessName, 2*time.Minute)
	pid := waitProcmgrRunning(t, host, s.cli, processProcessName, 2*time.Minute)
	owner, err := windowsProcessOwnerByPID(host, pid)
	require.NoError(t, err)
	require.Equal(t, "NT AUTHORITY/SYSTEM", owner)

	// Tie the successful backend invocation to this exact process-agent PID. A
	// streamed snapshot or a core-Agent invocation cannot satisfy this assertion.
	s.EventuallyWithT(func(c *assert.CollectT) {
		calls, err := host.ReadFile(joinWindowsPath(backendDir, "calls.log"))
		require.NoError(c, err)
		require.Contains(c, string(calls), "user="+serviceSID+" parent="+pid+":process-agent.exe")
	}, 30*time.Second, 2*time.Second)
	requireSupervisedOnlyByProcmgr(t, host, s.cli, processProcessName, pid, processLegacySCMServiceName, 2*time.Minute)
}

func procmgrCmd(cli, args string) string {
	return fmt.Sprintf(`& "%s" %s`, cli, args)
}

// procmgrRespawn stops and starts a process so the spawn path runs again. `reload` only
// respawns processes whose config changed, which is not the case when only the SCM
// Environment block moved.
func procmgrRespawn(cli, process string) string {
	return fmt.Sprintf(`& "%s" stop %s; & "%s" start %s`, cli, process, cli, process)
}

// psSingleQuote renders s as a PowerShell single-quoted literal. Unlike
// escapePSSingleQuotedLiteral it does not double percent signs, because the result is used
// directly rather than passed through fmt.Sprintf.
func psSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, `'`, `''`) + "'"
}

func psServiceRegistryPath(service string) string {
	return psSingleQuote(`HKLM:\SYSTEM\CurrentControlSet\Services\` + service)
}

// psSetServiceEnvironment writes the REG_MULTI_SZ Environment value that the SCM merges into
// a service's environment, which is the same value dd-procmgr reads in
// pkg/procmgr/rust/src/platform/windows/child_env.rs. Entries are KEY=VALUE.
func psSetServiceEnvironment(service string, entries []string) string {
	quoted := make([]string, 0, len(entries))
	for _, entry := range entries {
		quoted = append(quoted, psSingleQuote(entry))
	}
	return `$ErrorActionPreference='Stop'; Set-ItemProperty -LiteralPath ` + psServiceRegistryPath(service) +
		` -Name Environment -Type MultiString -Value @(` + strings.Join(quoted, ",") + `)`
}

// psClearServiceEnvironment prints Removed when there was a value to remove, and nothing
// otherwise.
func psClearServiceEnvironment(service string) string {
	key := psServiceRegistryPath(service)
	return `$ErrorActionPreference='Stop'; if ($null -ne (Get-ItemProperty -LiteralPath ` + key +
		` -Name Environment -ErrorAction SilentlyContinue)) { Remove-ItemProperty -LiteralPath ` + key +
		` -Name Environment; 'Removed' }`
}

// psSelectStringLines returns the matching lines joined by newlines, or an empty string when
// nothing matches, so callers can assert on content rather than on the exit code.
func psSelectStringLines(path, pattern string) string {
	return `$ErrorActionPreference='Stop'; (Select-String -LiteralPath ` + psSingleQuote(path) +
		` -Pattern ` + psSingleQuote(pattern) + ` | ForEach-Object { $_.Line }) -join [Environment]::NewLine`
}

func psReadFileBase64(path string) string {
	return `$ErrorActionPreference='Stop'; [Convert]::ToBase64String([IO.File]::ReadAllBytes(` + psSingleQuote(path) + `))`
}

func psWriteFileBase64(path, contents string) string {
	return `$ErrorActionPreference='Stop'; [IO.File]::WriteAllBytes(` + psSingleQuote(path) +
		`, [Convert]::FromBase64String(` + psSingleQuote(contents) + `))`
}

// psReplaceInFile fails rather than silently succeeding when old is absent, so a template
// change that renames the line breaks the test instead of making it vacuous.
func psReplaceInFile(path, old, replacement string) string {
	return `$ErrorActionPreference='Stop'; $p=` + psSingleQuote(path) +
		`; $c=[IO.File]::ReadAllText($p); $o=$c; $c=$c.Replace(` + psSingleQuote(old) + `,` + psSingleQuote(replacement) + `); ` +
		`if ($o -eq $c) { throw 'no replacement made: ' + ` + psSingleQuote(old) + ` }; ` +
		`$enc=New-Object System.Text.UTF8Encoding $false; [IO.File]::WriteAllText($p,$c,$enc)`
}
