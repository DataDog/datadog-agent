// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package installer

// Package ddottests implements E2E tests for the DDOT agent extension on Windows.

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v7"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	winawshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host/windows"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/packages"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/installer/windows/consts"
	windowsagent "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common/agent"
)

type testDDOTExtensionSubcommand struct {
	BaseSuite
}

// TestDDOTExtensionViaSubcommand verifies that the DDOT extension can be installed
// using the 'datadog-agent otel install' subcommand, and that remove removes it.
func TestDDOTExtensionViaSubcommand(t *testing.T) {
	e2e.Run(t, &testDDOTExtensionSubcommand{},
		e2e.WithProvisioner(
			winawshost.ProvisionerNoAgentNoFakeIntake(),
		))
}

func (s *testDDOTExtensionSubcommand) AfterTest(suiteName, testName string) {
	s.BaseSuite.AfterTest(suiteName, testName)
	s.Installer().Purge()
}

func (s *testDDOTExtensionSubcommand) TestInstallDDOTSubcommand() {
	// Install the base agent without DDOT via the install script.
	output, err := s.InstallScript().Run()
	s.Require().NoErrorf(err, "failed to install the Datadog Agent: %s", output)
	s.Require().NoError(s.WaitForInstallerService("Running"))
	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogInstallerService().
		HasARunningDatadogAgentService()

	// Install the ddot extension via the new 'datadog-agent otel install' subcommand.
	// Use the registry install path (same as the MSI install path) to locate agent.exe reliably.
	installPath, err := windowsagent.GetInstallPathFromRegistry(s.Env().RemoteHost)
	s.Require().NoError(err)
	agentExe := installPath + `\bin\agent.exe`
	agentPackageURL := packages.PipelinePackage(packages.AgentImage, s.Env().Environment.PipelineID()).URL()
	cmd := fmt.Sprintf(`& "%s" otel install --url %s`, agentExe, agentPackageURL)
	output, err = s.Env().RemoteHost.Execute(cmd)
	s.Require().NoErrorf(err, "failed to install ddot extension via subcommand: %s", output)

	// Assert: DDOT extension files exist under the agent package.
	ddotExtDir := filepath.Join(consts.GetStableDirFor(consts.AgentPackage), "ext", "ddot")
	s.Require().Host(s.Env().RemoteHost).DirExists(ddotExtDir, "ddot extension directory should exist")
	s.Require().Host(s.Env().RemoteHost).FileExists(
		filepath.Join(ddotExtDir, "embedded", "bin", "otel-agent.exe"),
		"otel-agent.exe should be present in the ddot extension",
	)
	// Extension DDOT runs under dd-procmgr-service (OCI processes.d); legacy SCM datadog-otel-agent must stay stopped.
	s.Require().NoError(s.WaitForServicesWithBackoff("Running", []string{"dd-procmgr-service"}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second))))
	s.Require().NoError(s.WaitForServicesWithBackoff("Stopped", []string{"datadog-otel-agent"}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second))))
	s.assertManagedByProcmgr(ddotProcmgrProcess)

	// Remove the ddot extension and verify the service stops and files are cleaned up.
	cmd = fmt.Sprintf(`& "%s" otel remove`, agentExe)
	output, err = s.Env().RemoteHost.Execute(cmd)
	s.Require().NoErrorf(err, "failed to remove ddot extension via subcommand: %s", output)
	s.Require().Host(s.Env().RemoteHost).NoDirExists(ddotExtDir, "ddot extension should be removed after remove command")
	s.Require().Host(s.Env().RemoteHost).HasNoService("datadog-otel-agent")
}

type testDDOTExtensionProcmgrDisabledEnv struct {
	BaseSuite
}

// TestDDOTExtensionViaSubcommandProcessManagerDisabled verifies that when
// DD_PROCESS_MANAGER_ENABLED=false is set for the extension install hooks, the fleet installer
// does not write processes.d/datadog-agent-ddot.yaml and DDOT runs via the legacy datadog-otel-agent SCM service.
func TestDDOTExtensionViaSubcommandProcessManagerDisabled(t *testing.T) {
	e2e.Run(t, &testDDOTExtensionProcmgrDisabledEnv{},
		e2e.WithProvisioner(
			winawshost.ProvisionerNoAgentNoFakeIntake(),
		))
}

func (s *testDDOTExtensionProcmgrDisabledEnv) AfterTest(suiteName, testName string) {
	s.BaseSuite.AfterTest(suiteName, testName)
	s.Installer().Purge()
}

func (s *testDDOTExtensionProcmgrDisabledEnv) TestInstallSkipsFleetProcmgrConfigAndUsesLegacySCM() {
	output, err := s.InstallScript().Run()
	s.Require().NoErrorf(err, "failed to install the Datadog Agent: %s", output)
	s.Require().NoError(s.WaitForInstallerService("Running"))
	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogInstallerService().
		HasARunningDatadogAgentService()

	installPath, err := windowsagent.GetInstallPathFromRegistry(s.Env().RemoteHost)
	s.Require().NoError(err)
	agentExe := installPath + `\bin\agent.exe`
	agentPackageURL := packages.PipelinePackage(packages.AgentImage, s.Env().Environment.PipelineID()).URL()
	// Hooks read DD_PROCESS_MANAGER_ENABLED from the installer process environment (pkg/fleet/installer/env).
	// Use cmd.exe + set: the e2e host wraps commands in PowerShell, and "$env:DD_..." inside a nested
	// powershell -Command "..." is expanded by the *outer* shell, so the variable never reached agent.exe.
	cmd := fmt.Sprintf(
		`cmd /c "set DD_PROCESS_MANAGER_ENABLED=false&& ""%s"" otel install --url %s"`,
		agentExe,
		agentPackageURL,
	)
	output, err = s.Env().RemoteHost.Execute(cmd)
	s.Require().NoErrorf(err, "failed to install ddot extension with DD_PROCESS_MANAGER_ENABLED=false: %s", output)

	ddotExtDir := filepath.Join(consts.GetStableDirFor(consts.AgentPackage), "ext", "ddot")
	s.Require().Host(s.Env().RemoteHost).DirExists(ddotExtDir, "ddot extension directory should exist")
	s.Require().Host(s.Env().RemoteHost).FileExists(
		filepath.Join(ddotExtDir, "embedded", "bin", "otel-agent.exe"),
		"otel-agent.exe should be present in the ddot extension",
	)

	s.assertNoProcmgrConfig(ddotProcmgrProcess)
	s.Require().NoError(s.WaitForServicesWithBackoff("Running", []string{"datadog-otel-agent"}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second))))

	cmd = fmt.Sprintf(`powershell -NoProfile -Command "& '%s' otel remove"`, strings.ReplaceAll(agentExe, `'`, `''`))
	output, err = s.Env().RemoteHost.Execute(cmd)
	s.Require().NoErrorf(err, "failed to remove ddot extension: %s", output)
	s.Require().Host(s.Env().RemoteHost).NoDirExists(ddotExtDir, "ddot extension should be removed after remove command")
	s.Require().Host(s.Env().RemoteHost).HasNoService("datadog-otel-agent")
}

type testDDOTExtensionInstallScript struct {
	BaseSuite
}

// TestDDOTExtensionViaInstallScript verifies that the DDOT extension is installed
// when DD_OTELCOLLECTOR_ENABLED=true is passed to the install script, and that
// purge removes it.
func TestDDOTExtensionViaInstallScript(t *testing.T) {
	e2e.Run(t, &testDDOTExtensionInstallScript{},
		e2e.WithProvisioner(
			winawshost.ProvisionerNoAgentNoFakeIntake(),
		))
}

func (s *testDDOTExtensionInstallScript) AfterTest(suiteName, testName string) {
	s.BaseSuite.AfterTest(suiteName, testName)
	s.Installer().Purge()
}

func (s *testDDOTExtensionInstallScript) TestInstallAndPurgeDDOTExtension() {
	// Act: install the Agent via the install script with DDOT enabled
	output, err := s.InstallScript().Run(
		WithExtraEnvVars(map[string]string{
			"DD_OTELCOLLECTOR_ENABLED": "true",
		}),
	)
	if s.NoError(err) {
		fmt.Printf("%s\n", output)
	}
	s.Require().NoErrorf(err, "failed to install the Datadog Agent: %s", output)
	s.Require().NoError(s.WaitForInstallerService("Running"))
	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogInstallerService().
		HasARunningDatadogAgentService()

	// Assert: DDOT extension files exist under the agent package
	ddotExtDir := filepath.Join(consts.GetStableDirFor(consts.AgentPackage), "ext", "ddot")
	s.Require().Host(s.Env().RemoteHost).DirExists(ddotExtDir, "ddot extension directory should exist")
	s.Require().Host(s.Env().RemoteHost).FileExists(
		filepath.Join(ddotExtDir, "embedded", "bin", "otel-agent.exe"),
		"otel-agent.exe should be present in the ddot extension",
	)
	// Extension DDOT runs under dd-procmgr-service (OCI processes.d); legacy SCM datadog-otel-agent must stay stopped.
	s.Require().NoError(s.WaitForServicesWithBackoff("Running", []string{"dd-procmgr-service"}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second))))
	s.Require().NoError(s.WaitForServicesWithBackoff("Stopped", []string{"datadog-otel-agent"}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second))))
	s.assertManagedByProcmgr(ddotProcmgrProcess)

	// Act: purge all packages
	_, err = s.Installer().Purge()
	s.Require().NoError(err)

	// Assert: extension directory and service are gone
	s.Require().Host(s.Env().RemoteHost).NoDirExists(ddotExtDir, "ddot extension should be removed after purge")
	s.Require().Host(s.Env().RemoteHost).HasNoService("datadog-otel-agent")
}

type testDDOTExtensionRemoveWhileRunning struct {
	BaseSuite
}

// TestDDOTExtensionRemoveWhileRunning verifies that removing the DDOT extension while DDOT is
// supervised by dd-procmgrd stops only DDOT: the procmgr daemon and the Agent service keep running,
// and the DDOT processes.d config is removed.
func TestDDOTExtensionRemoveWhileRunning(t *testing.T) {
	e2e.Run(t, &testDDOTExtensionRemoveWhileRunning{},
		e2e.WithProvisioner(
			winawshost.ProvisionerNoAgentNoFakeIntake(),
		))
}

func (s *testDDOTExtensionRemoveWhileRunning) AfterTest(suiteName, testName string) {
	s.BaseSuite.AfterTest(suiteName, testName)
	s.Installer().Purge()
}

func (s *testDDOTExtensionRemoveWhileRunning) TestRemoveStopsDDOTAndKeepsProcmgrRunning() {
	output, err := s.InstallScript().Run()
	s.Require().NoErrorf(err, "failed to install the Datadog Agent: %s", output)
	s.Require().NoError(s.WaitForInstallerService("Running"))
	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogInstallerService().
		HasARunningDatadogAgentService()

	installPath, err := windowsagent.GetInstallPathFromRegistry(s.Env().RemoteHost)
	s.Require().NoError(err)
	agentExe := installPath + `\bin\agent.exe`
	agentPackageURL := packages.PipelinePackage(packages.AgentImage, s.Env().Environment.PipelineID()).URL()
	cmd := fmt.Sprintf(`& "%s" otel install --url %s`, agentExe, agentPackageURL)
	output, err = s.Env().RemoteHost.Execute(cmd)
	s.Require().NoErrorf(err, "failed to install ddot extension via subcommand: %s", output)

	// Precondition: DDOT is supervised by dd-procmgrd and dd-procmgr-service is up.
	s.Require().NoError(s.WaitForServicesWithBackoff("Running", []string{"dd-procmgr-service"}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second))))
	s.assertManagedByProcmgr(ddotProcmgrProcess)

	// Act: remove the extension while DDOT is running.
	cmd = fmt.Sprintf(`& "%s" otel remove`, agentExe)
	output, err = s.Env().RemoteHost.Execute(cmd)
	s.Require().NoErrorf(err, "failed to remove ddot extension while running: %s", output)

	// Assert: DDOT is no longer declared to dd-procmgrd, and the daemon and Agent service keep running.
	s.assertNoProcmgrConfig(ddotProcmgrProcess)
	s.Require().NoError(s.WaitForServicesWithBackoff("Running", []string{"dd-procmgr-service", "datadogagent"}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second))))
	s.Require().Host(s.Env().RemoteHost).HasNoService("datadog-otel-agent")
}
