// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package installer

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v7"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	winawshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host/windows"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/installer/windows/consts"
	windowscommon "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common"
	windowsagent "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common/agent"
)

type testAgentConfigSuite struct {
	testAgentUpgradeSuite
}

// TestAgentConfig tests the usage of the Datadog installer to manage Agent configuration.
func TestAgentConfig(t *testing.T) {
	e2e.Run(t, &testAgentConfigSuite{},
		e2e.WithProvisioner(
			winawshost.ProvisionerNoAgentNoFakeIntake(),
		),
	)
}

// TestConfigUpgradeSuccessful tests that the Agent's config can be upgraded
// through the experiment (start/promote) workflow.
func (s *testAgentConfigSuite) TestConfigUpgradeSuccessful() {
	configRoot := windowsagent.DefaultConfigRoot
	configBackupRoot := windowsagent.DefaultConfigRoot + "-exp"

	// Arrange
	s.setAgentConfig()
	s.installCurrentAgentVersion()

	// assert that setup was successful
	s.AssertSuccessfulConfigPromoteExperiment("empty")
	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", true)

	// collect permissions snapshot before config experiment
	perms, err := windowscommon.GetSecurityInfoForPath(s.Env().RemoteHost, configRoot)
	s.Require().NoError(err, "should get security info for config root")
	configSDDLBeforeExperiment := perms.SDDL

	// Act
	config := ConfigExperiment{
		ID: "config-1",
		Files: []ConfigExperimentFile{
			{
				Path:     "/datadog.yaml",
				Contents: json.RawMessage(`{"log_to_console": false}`),
			},
		},
	}

	// Start config experiment
	s.mustStartConfigExperiment(config)

	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", false).
		HasDDAgentUserFileAccess()
	perms, err = windowscommon.GetSecurityInfoForPath(s.Env().RemoteHost, configBackupRoot)
	s.Require().NoError(err, "should get security info for config backup root")
	s.Require().Equal(configSDDLBeforeExperiment, perms.SDDL, "backup dir permissions should be the same as the config dir permissions")

	// Promote config experiment
	s.mustPromoteConfigExperiment(config)

	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", false).
		HasDDAgentUserFileAccess().
		NoDirExists(configBackupRoot) // backup dir should be deleted

	// assert that the config dir permissions have not changed
	perms, err = windowscommon.GetSecurityInfoForPath(s.Env().RemoteHost, configRoot)
	s.Require().NoError(err, "should get security info for config root")
	s.Require().Equal(configSDDLBeforeExperiment, perms.SDDL, "config dir permissions should not have changed")
}

// TestApplicationMonitoringGlobalRead verifies that application_monitoring.yaml written via a
// config experiment grants global (Everyone) read access, so non-admin identities such as an
// IIS App Pool identity can read fleet/stable config. See WINA-2854.
func (s *testAgentConfigSuite) TestApplicationMonitoringGlobalRead() {
	appMonitoringPath := windowsagent.DefaultConfigRoot + `\application_monitoring.yaml`

	// Arrange
	s.setAgentConfig()
	s.installCurrentAgentVersion()
	s.AssertSuccessfulConfigPromoteExperiment("empty")

	// Act
	config := ConfigExperiment{
		ID: "config-1",
		Files: []ConfigExperimentFile{
			{
				Path:     "/application_monitoring.yaml",
				Contents: json.RawMessage(`{"apm_configuration_default": {"DD_TRACE_DEBUG": "true"}}`),
			},
		},
	}

	// Assert the file is globally readable both while the experiment is running and after it is
	// promoted to stable.
	s.mustStartConfigExperiment(config)
	s.Require().Host(s.Env().RemoteHost).
		HasGlobalReadAccess(appMonitoringPath)

	s.mustPromoteConfigExperiment(config)
	s.Require().Host(s.Env().RemoteHost).
		HasGlobalReadAccess(appMonitoringPath)
}

// TestApplicationMonitoringGlobalReadAfterRollback verifies that application_monitoring.yaml
// keeps global (Everyone) read access after a config experiment rollback restores it from backup.
func (s *testAgentConfigSuite) TestApplicationMonitoringGlobalReadAfterRollback() {
	appMonitoringPath := windowsagent.DefaultConfigRoot + `\application_monitoring.yaml`

	// Arrange
	s.setAgentConfig()
	s.installCurrentAgentVersion()
	s.AssertSuccessfulConfigPromoteExperiment("empty")

	stableConfig := ConfigExperiment{
		ID: "application-monitoring-stable",
		Files: []ConfigExperimentFile{
			{
				Path:     "/application_monitoring.yaml",
				Contents: json.RawMessage(`{"apm_configuration_default": {"DD_TRACE_DEBUG": "true"}}`),
			},
		},
	}
	s.mustStartConfigExperiment(stableConfig)
	s.mustPromoteConfigExperiment(stableConfig)
	s.Require().Host(s.Env().RemoteHost).
		HasGlobalReadAccess(appMonitoringPath)

	// Act: delete the stable file as an experiment, then stop the experiment to restore it
	// through the Windows robocopy rollback path.
	deleteConfig := ConfigExperiment{
		ID: "delete-application-monitoring",
		Files: []ConfigExperimentFile{
			{
				Path:          "/application_monitoring.yaml",
				FileOperation: "delete",
			},
		},
	}
	s.mustStartConfigExperiment(deleteConfig)
	s.Require().Host(s.Env().RemoteHost).
		NoFileExists(appMonitoringPath)

	s.WaitForDaemonToStop(func() {
		_, err := s.Installer().StopConfigExperiment(consts.AgentPackage)
		s.Require().NoError(err, "daemon should respond to request")
	}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second)), backoff.WithMaxTries(10))
	s.AssertSuccessfulConfigStopExperiment()

	// Assert
	s.Require().Host(s.Env().RemoteHost).
		HasGlobalReadAccess(appMonitoringPath)
}

// TestConfigUpgradeFailure tests that the Agent's config can be rolled back
// through the experiment (start/promote) workflow.
func (s *testAgentConfigSuite) TestConfigUpgradeFailure() {
	configRoot := windowsagent.DefaultConfigRoot
	configBackupRoot := windowsagent.DefaultConfigRoot + "-exp"

	// Arrange
	s.setAgentConfig()
	s.installCurrentAgentVersion()

	// assert that setup was successful
	s.AssertSuccessfulConfigPromoteExperiment("empty")
	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_level", "debug")

	// collect permissions snapshot before config experiment
	perms, err := windowscommon.GetSecurityInfoForPath(s.Env().RemoteHost, configRoot)
	s.Require().NoError(err, "should get security info for config root")
	configSDDLBeforeExperiment := perms.SDDL

	// Act
	config := ConfigExperiment{
		ID: "config-1",
		Files: []ConfigExperimentFile{
			{
				Path: "/datadog.yaml",
				// TODO: This used to trigger an "unknown secret" error that would
				//       cause the Agent to fail to start. Now it's "unknown log level"
				//       and with other options the Agent starts just fine, so keep at
				//       using log_level for now.
				Contents: json.RawMessage(`{"log_level": "ENC[hi]"}`), // Invalid config
			},
		},
	}

	// Start config experiment, block until services stop
	s.WaitForDaemonToStop(func() {
		_, err := s.Installer().StartConfigExperiment(consts.AgentPackage, config)
		s.Require().NoError(err, "daemon should stop cleanly")
	}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second)), backoff.WithMaxTries(10))

	// Wait for watchdog to restart the services with the stable config
	s.WaitForServicesWithBackoff("Running", []string{consts.ServiceName, "datadogagent"},
		backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second)), backoff.WithMaxTries(10))
	s.AssertSuccessfulConfigStopExperiment()

	// Config should be reverted to the stable config
	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_level", "debug").
		HasDDAgentUserFileAccess().
		NoDirExists(configBackupRoot) // backup dir should be deleted

	// backend will send stop experiment now
	s.WaitForDaemonToStop(func() {
		_, err := s.Installer().StopConfigExperiment(consts.AgentPackage)
		s.Require().NoError(err, "daemon should stop cleanly")
	}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second)), backoff.WithMaxTries(10))
	s.AssertSuccessfulConfigStopExperiment()

	// assert that the config dir permissions have not changed
	perms, err = windowscommon.GetSecurityInfoForPath(s.Env().RemoteHost, configRoot)
	s.Require().NoError(err, "should get security info for config root")
	s.Require().Equal(configSDDLBeforeExperiment, perms.SDDL, "config dir permissions should not have changed")
}

// TestConfigUpgradeNewAgents tests that config experiments can enable security agent and system probe
// on new agent installations.
func (s *testAgentConfigSuite) TestConfigUpgradeNewAgents() {
	// Arrange
	s.setAgentConfig()
	s.installCurrentAgentVersion()

	// assert that setup was successful
	s.AssertSuccessfulConfigPromoteExperiment("empty")

	// Assert that the non-default services are not running
	err := s.WaitForServicesWithBackoff("Stopped", []string{
		"datadog-system-probe",
		"datadog-security-agent",
		"ddnpm",
		"ddprocmon",
	}, backoff.WithBackOff(&backoff.StopBackOff{}))
	s.Require().NoError(err, "non-default services should not be running")

	// Act
	// Set config values that will cause the Agent to start the non-default services
	config := ConfigExperiment{
		ID: "config-1",
		Files: []ConfigExperimentFile{
			{
				Path:     "/datadog.yaml",
				Contents: json.RawMessage(`{"process_config": {"process_collection": {"enabled": true}}}`),
			},
			{
				Path:     "/security-agent.yaml",
				Contents: json.RawMessage(`{"runtime_security_config": {"enabled": true}}`),
			},
			{
				Path:     "/system-probe.yaml",
				Contents: json.RawMessage(`{"runtime_security_config": {"enabled": true}, "network_config": {"enabled": true}}`),
			},
		},
	}

	// Start config experiment (restarts the services)
	s.mustStartConfigExperiment(config)

	// Wait for all services to be running
	// 30*10 -> 300 seconds (5 minutes)
	// process-agent, system-probe, and security-agent run under dd-procmgr-service, so their
	// legacy SCM services stay stopped. The drivers still come up, since system-probe loads them.
	expectedServices := []string{
		"datadogagent",
		"dd-procmgr-service",
		"ddnpm",
		"ddprocmon",
	}
	retryOpts := []backoff.RetryOption{backoff.WithBackOff(backoff.NewConstantBackOff(30 * time.Second)), backoff.WithMaxTries(10)}
	assertAgentServicesReady := func() {
		s.Require().NoError(s.WaitForServicesWithBackoff("Running", expectedServices, retryOpts...), "Failed waiting for services to start")
		s.Require().NoError(s.WaitForServicesWithBackoff("Stopped", []string{
			"datadog-process-agent",
			"datadog-system-probe",
			"datadog-security-agent",
		}, retryOpts...))
		s.assertManagedByProcmgr(processAgentProcmgrProcess)
		s.assertManagedByProcmgr(sysprobeProcmgrProcess)
		s.assertManagedByProcmgr(securityProcmgrProcess)
	}
	assertAgentServicesReady()

	// Promote config experiment (restarts the services)
	s.mustPromoteConfigExperiment(config)
	assertAgentServicesReady()
}

// TestRevertsConfigExperimentWhenServiceDies tests that the watchdog will revert
// to stable config when the service dies.
func (s *testAgentConfigSuite) TestRevertsConfigExperimentWhenServiceDies() {
	// Arrange
	s.setAgentConfig()
	s.installCurrentAgentVersion()

	// Act
	config := ConfigExperiment{
		ID: "config-1",
		Files: []ConfigExperimentFile{
			{
				Path:     "/datadog.yaml",
				Contents: json.RawMessage(`{"log_to_console": false}`),
			},
		},
	}

	// Start config experiment (restarts the services)
	s.mustStartConfigExperiment(config)

	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", false)

	// Stop the Installer service to trigger watchdog rollback
	s.Require().NoError(windowscommon.StopService(s.Env().RemoteHost, consts.ServiceName))

	// Assert
	s.AssertSuccessfulConfigStopExperiment()

	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", true).
		HasDDAgentUserFileAccess()

	// backend will send stop experiment now
	s.WaitForDaemonToStop(func() {
		_, err := s.Installer().StopConfigExperiment(consts.AgentPackage)
		s.Require().NoError(err, "daemon should respond to request")
	}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second)), backoff.WithMaxTries(10))
	s.AssertSuccessfulConfigStopExperiment()
}

// TestRevertsConfigExperimentWhenTimeout tests that the watchdog will revert
// to stable config when the timeout expires.
func (s *testAgentConfigSuite) TestRevertsConfigExperimentWhenTimeout() {
	// Arrange
	s.setAgentConfig()
	s.installCurrentAgentVersion()
	// lower timeout to 2 minutes
	s.setWatchdogTimeout(2)

	// Act
	config := ConfigExperiment{
		ID: "config-1",
		Files: []ConfigExperimentFile{
			{
				Path:     "/datadog.yaml",
				Contents: json.RawMessage(`{"log_to_console": false}`),
			},
		},
	}

	// Start config experiment
	s.mustStartConfigExperiment(config)

	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", false)

	// wait for the timeout
	s.WaitForDaemonToStop(func() {}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second)), backoff.WithMaxTries(10))

	// Assert
	s.AssertSuccessfulConfigStopExperiment()

	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", true).
		HasDDAgentUserFileAccess()

	// backend will send stop experiment now
	s.WaitForDaemonToStop(func() {
		_, err := s.Installer().StopConfigExperiment(consts.AgentPackage)
		s.Require().NoError(err, "daemon should respond to request")
	}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second)), backoff.WithMaxTries(10))
	s.AssertSuccessfulConfigStopExperiment()
}

// TestStalePromotedBackupIsNotRestored is a regression test for AGENT-17031: a backup left
// behind by a promotion whose cleanup failed has no deployment ID and must never be restored.
func (s *testAgentConfigSuite) TestStalePromotedBackupIsNotRestored() {
	configRoot := windowsagent.DefaultConfigRoot
	configBackupRoot := configRoot + "-exp"
	checkConfigDir := configRoot + `\conf.d\e2e_rollback.d`

	// Arrange
	s.setAgentConfig()
	s.installCurrentAgentVersion()
	s.AssertSuccessfulConfigPromoteExperiment("empty")
	s.T().Cleanup(func() { _ = s.Env().RemoteHost.RemoveAll(checkConfigDir) })

	config := ConfigExperiment{
		ID: "config-1",
		Files: []ConfigExperimentFile{
			{
				Path:     "/datadog.yaml",
				Contents: json.RawMessage(`{"log_to_console": false}`),
			},
			{
				Path:     "/conf.d/e2e_rollback.d/conf.yaml",
				Contents: json.RawMessage(`{"instances": [{}]}`),
			},
		},
	}
	s.mustStartConfigExperiment(config)
	s.mustPromoteConfigExperiment(config)

	// Simulate a partially deleted backup: no deployment ID, no check config, older datadog.yaml.
	s.Require().NoError(s.Env().RemoteHost.MkdirAll(configBackupRoot))
	_, err := s.Env().RemoteHost.WriteFile(configBackupRoot+`\datadog.yaml`, []byte("log_to_console: true\n"))
	s.Require().NoError(err, "should write the stale backup")

	// Act
	s.mustStopConfigExperiment()

	// Assert
	s.Require().Host(s.Env().RemoteHost).HasDatadogInstaller().Status().
		HasConfigState(consts.AgentPackage).
		WithStableConfigEqual(config.ID)
	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", false).
		HasDDAgentUserFileAccess().
		FileExists(checkConfigDir+`\conf.yaml`, "promoted check config should be kept").
		NoDirExists(configBackupRoot, "stale backup should be deleted")
}

// TestRollbackRemovesOnlyExperimentConfig tests that a rollback removes the config files the
// experiment added and keeps files the experiment did not manage.
func (s *testAgentConfigSuite) TestRollbackRemovesOnlyExperimentConfig() {
	configRoot := windowsagent.DefaultConfigRoot
	userCheckDir := configRoot + `\conf.d\e2e_user.d`
	experimentCheckDir := configRoot + `\conf.d\e2e_rollback.d`
	unmanagedDir := configRoot + `\conf.d\e2e_notes.d`

	// Arrange
	s.setAgentConfig()
	s.installCurrentAgentVersion()
	s.AssertSuccessfulConfigPromoteExperiment("empty")
	s.T().Cleanup(func() {
		for _, dir := range []string{userCheckDir, experimentCheckDir, unmanagedDir} {
			_ = s.Env().RemoteHost.RemoveAll(dir)
		}
	})

	s.Require().NoError(s.Env().RemoteHost.MkdirAll(userCheckDir))
	_, err := s.Env().RemoteHost.WriteFile(userCheckDir+`\conf.yaml`, []byte("instances:\n  - {}\n"))
	s.Require().NoError(err, "should write the user check config")

	config := ConfigExperiment{
		ID: "config-1",
		Files: []ConfigExperimentFile{
			{
				Path:     "/datadog.yaml",
				Contents: json.RawMessage(`{"log_to_console": false}`),
			},
			{
				Path:     "/conf.d/e2e_rollback.d/conf.yaml",
				Contents: json.RawMessage(`{"instances": [{}]}`),
			},
		},
	}
	s.mustStartConfigExperiment(config)
	s.Require().Host(s.Env().RemoteHost).
		FileExists(experimentCheckDir + `\conf.yaml`)

	// A file the experiment does not manage, created while it runs, is absent from the backup.
	s.Require().NoError(s.Env().RemoteHost.MkdirAll(unmanagedDir))
	_, err = s.Env().RemoteHost.WriteFile(unmanagedDir+`\notes.txt`, []byte("not a config file\n"))
	s.Require().NoError(err, "should write the unmanaged file")

	// Act
	s.mustStopConfigExperiment()

	// Assert
	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", true).
		HasDDAgentUserFileAccess().
		NoDirExists(experimentCheckDir, "check config added by the experiment should be removed").
		FileExists(userCheckDir+`\conf.yaml`, "pre-existing check config should be kept").
		FileExists(unmanagedDir+`\notes.txt`, "unmanaged file should be kept").
		NoDirExists(configRoot+"-exp", "backup should be deleted")
}

// TestFailedConfigWriteRollsBack tests that a config experiment that fails while applying its
// operations restores stable immediately instead of leaving an experiment in progress.
func (s *testAgentConfigSuite) TestFailedConfigWriteRollsBack() {
	configRoot := windowsagent.DefaultConfigRoot
	failedCheckDir := configRoot + `\conf.d\e2e_failed.d`

	// Arrange
	s.setAgentConfig()
	s.installCurrentAgentVersion()
	s.AssertSuccessfulConfigPromoteExperiment("empty")
	s.T().Cleanup(func() { _ = s.Env().RemoteHost.RemoveAll(failedCheckDir) })

	// Act: the first operation applies, then the JSON patch fails on the file it just created.
	failedConfig := ConfigExperiment{
		ID: "failed-config",
		Files: []ConfigExperimentFile{
			{
				Path:     "/datadog.yaml",
				Contents: json.RawMessage(`{"log_to_console": false}`),
			},
			{
				Path:          "/conf.d/e2e_failed.d/conf.yaml",
				FileOperation: "patch",
				Contents:      json.RawMessage(`[{"op": "remove", "path": "/missing"}]`),
			},
		},
	}
	_, err := s.Installer().StartConfigExperiment(consts.AgentPackage, failedConfig)
	s.Require().Error(err, "config experiment with a failing operation should not start")

	// Assert
	s.AssertSuccessfulConfigPromoteExperiment("empty")
	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", true).
		NoDirExists(failedCheckDir, "check config created by the failed operation should be removed").
		NoDirExists(configRoot+"-exp", "backup should be deleted")
	content, err := s.Env().RemoteHost.ReadFile(configRoot + `\datadog.yaml`)
	s.Require().NoError(err, "should read stable datadog.yaml")
	s.Require().NotContains(string(content), "log_to_console", "stable datadog.yaml should be restored")

	// A new experiment can start, so the failed one is not left in progress.
	config := ConfigExperiment{
		ID: "config-1",
		Files: []ConfigExperimentFile{
			{
				Path:     "/datadog.yaml",
				Contents: json.RawMessage(`{"log_to_console": false}`),
			},
		},
	}
	s.mustStartConfigExperiment(config)
	s.mustPromoteConfigExperiment(config)
}

// TestManagedConfigActiveAfterUpgrade tests that the Agent's config is preserved after a package update.
//
// Partial regression test for WINA-1556, making sure that installation does not
// modify the managed config or its permissions, preventing the Agent from accessing it.
func (s *testAgentConfigSuite) TestManagedConfigActiveAfterUpgrade() {
	s.T().Skip("Skipping test during migration to new config experiment")
	// Arrange - Start with previous version and custom config
	s.setAgentConfig()
	s.installPreviousAgentVersion()

	s.AssertSuccessfulConfigPromoteExperiment("empty")
	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig().
		WithValueEqual("log_to_console", true)

	// Set up a custom configuration
	config := ConfigExperiment{
		ID: "pre-upgrade-config",
		Files: []ConfigExperimentFile{
			{
				Path:     "/datadog.yaml",
				Contents: json.RawMessage(`{"log_to_console": false}`),
			},
		},
	}

	// Start and promote the config experiment to make it the stable config
	s.mustStartConfigExperiment(config)
	s.mustPromoteConfigExperiment(config)

	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig().
		WithValueEqual("log_to_console", false)

	// Act - Perform a package upgrade to current version
	s.MustStartExperimentCurrentVersion()
	s.AssertSuccessfulAgentStartExperiment(s.CurrentAgentVersion().PackageVersion())
	_, err := s.Installer().PromoteExperiment(consts.AgentPackage)
	s.Require().NoError(err, "daemon should respond to request")
	s.AssertSuccessfulAgentPromoteExperiment(s.CurrentAgentVersion().PackageVersion())

	// Assert - Verify that the configuration is preserved after the upgrade
	// The promoted config should still be active after upgrade
	s.AssertSuccessfulConfigPromoteExperiment(config.ID)

	// Verify the runtime config values are still preserved after upgrade
	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", false)
}

// TestConfigAltDir tests that the Agent's config can be updated
// when using an alternate config and install path.
func (s *testAgentConfigSuite) TestConfigAltDir() {
	// Arrange
	altConfigRoot := `C:\ddconfig`
	altInstallPath := `C:\ddinstall`
	s.Installer().SetBinaryPath(altInstallPath + `\bin\` + consts.BinaryName)
	s.setAgentConfigWithAltDir(altConfigRoot)
	s.installCurrentAgentVersion(
		WithMSIArg("PROJECTLOCATION="+altInstallPath),
		WithMSIArg("APPLICATIONDATADIRECTORY="+altConfigRoot),
	)

	// Assert that setup was successful
	s.AssertSuccessfulConfigPromoteExperiment("empty")
	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", true)

	// Act
	config := ConfigExperiment{
		ID: "config-1",
		Files: []ConfigExperimentFile{
			{
				Path:     "/datadog.yaml",
				Contents: json.RawMessage(`{"log_to_console": false}`),
			},
		},
	}

	// Start config experiment
	s.mustStartConfigExperiment(config)

	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", false)

	// Promote config experiment
	s.mustPromoteConfigExperiment(config)

	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", false).
		NoDirExists(windowsagent.DefaultConfigRoot).
		NoDirExists(windowsagent.DefaultInstallPath).
		DirExists(altConfigRoot).
		DirExists(altInstallPath).
		HasDDAgentUserFileAccess().
		HasRegistryKey(consts.RegistryKeyPath).
		WithValueEqual("ConfigRoot", altConfigRoot+`\`).
		WithValueEqual("InstallPath", altInstallPath+`\`)
}

func (s *testAgentConfigSuite) TestConfigCustomUser() {
	// Arrange
	agentUser := "customuser"
	s.Require().NotEqual(windowsagent.DefaultAgentUserName, agentUser, "the custom user should be different from the default user")
	s.installCurrentAgentVersion(
		WithOption(WithAgentUser(agentUser)),
	)
	// sanity check that the agent is running as the custom user
	identity, err := windowscommon.GetIdentityForUser(s.Env().RemoteHost, agentUser)
	s.Require().NoError(err)
	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().
		HasRegistryKey(consts.RegistryKeyPath).
		WithValueEqual("installedUser", agentUser).
		HasAService("datadogagent").
		WithIdentity(identity)

	// Assert that setup was successful
	s.AssertSuccessfulConfigPromoteExperiment("empty")
	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", true)

	// Act
	config := ConfigExperiment{
		ID: "config-1",
		Files: []ConfigExperimentFile{
			{
				Path:     "/datadog.yaml",
				Contents: json.RawMessage(`{"log_to_console": false}`),
			},
		},
	}

	// Start config experiment
	s.mustStartConfigExperiment(config)

	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", false)

	// Promote config experiment
	s.mustPromoteConfigExperiment(config)

	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", false).
		HasDDAgentUserFileAccess(agentUser).
		HasRegistryKey(consts.RegistryKeyPath).
		WithValueEqual("installedUser", agentUser).
		HasAService("datadogagent").
		WithIdentity(identity)
}

func (s *testAgentConfigSuite) TestConfigCustomUserAndAltDir() {
	// Arrange
	altConfigRoot := `C:\ddconfig`
	altInstallPath := `C:\ddinstall`
	agentUser := "customuser"
	s.Installer().SetBinaryPath(altInstallPath + `\bin\` + consts.BinaryName)
	s.setAgentConfigWithAltDir(altConfigRoot)
	s.Require().NotEqual(windowsagent.DefaultAgentUserName, agentUser, "the custom user should be different from the default user")
	s.installCurrentAgentVersion(
		WithOption(WithAgentUser(agentUser)),
		WithMSIArg("PROJECTLOCATION="+altInstallPath),
		WithMSIArg("APPLICATIONDATADIRECTORY="+altConfigRoot),
	)

	// Assert that setup was successful
	s.AssertSuccessfulConfigPromoteExperiment("empty")
	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", true)

	// Act
	config := ConfigExperiment{
		ID: "config-1",
		Files: []ConfigExperimentFile{
			{
				Path:     "/datadog.yaml",
				Contents: json.RawMessage(`{"log_to_console": false}`),
			},
		},
	}

	// Start config experiment
	s.mustStartConfigExperiment(config)

	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", false)

	// Promote config experiment
	s.mustPromoteConfigExperiment(config)

	s.Require().Host(s.Env().RemoteHost).
		HasARunningDatadogAgentService().RuntimeConfig("--all").
		WithValueEqual("log_to_console", false).
		HasDDAgentUserFileAccess(agentUser).
		HasRegistryKey(consts.RegistryKeyPath).
		WithValueEqual("installedUser", agentUser).
		WithValueEqual("ConfigRoot", altConfigRoot+`\`).
		WithValueEqual("InstallPath", altInstallPath+`\`)
}

func (s *testAgentConfigSuite) mustStartConfigExperiment(config ConfigExperiment) {
	s.WaitForDaemonToStop(func() {
		_, err := s.Installer().StartConfigExperiment(consts.AgentPackage, config)
		s.Require().NoError(err, "daemon should stop cleanly")
	}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second)), backoff.WithMaxTries(10))

	s.AssertSuccessfulConfigStartExperiment(config.ID)
}

func (s *testAgentConfigSuite) mustPromoteConfigExperiment(config ConfigExperiment) {
	s.WaitForDaemonToStop(func() {
		_, err := s.Installer().PromoteConfigExperiment(consts.AgentPackage)
		s.Require().NoError(err, "daemon should stop cleanly")
	}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second)), backoff.WithMaxTries(10))

	s.AssertSuccessfulConfigPromoteExperiment(config.ID)
}

func (s *testAgentConfigSuite) mustStopConfigExperiment() {
	s.WaitForDaemonToStop(func() {
		_, err := s.Installer().StopConfigExperiment(consts.AgentPackage)
		s.Require().NoError(err, "daemon should respond to request")
	}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second)), backoff.WithMaxTries(10))

	s.AssertSuccessfulConfigStopExperiment()
}
