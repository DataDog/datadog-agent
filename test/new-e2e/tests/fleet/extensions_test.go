// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package fleet

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/agent"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/backend"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/daemon"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/install"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/packages"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/procmgr"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/suite"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/fixtures"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
)

const (
	stagingAgentVersion    = "7.78.0~beta~fleet~ext"   // apt/rpm install script version
	stagingAgentOCIVersion = "7.78.0-beta-fleet-ext-1" // OCI registry tag

	ddotProcessName          = "datadog-agent-ddot"
	ddotServiceID            = "ddot"
	ddotSystemdUnit          = "datadog-agent-ddot.service"
	ddotSystemdUnitExp       = "datadog-agent-ddot-exp.service"
	legacyDDOTWindowsService = "datadog-otel-agent"
)

type extensionsSuite struct {
	suite.FleetSuite
	fixtureServer *fixtures.Server
	packageURL    string // Remote package URL with extension fixture
}

func newExtensionsSuite() e2e.Suite[environments.Host] {
	return &extensionsSuite{}
}

func TestFleetExtensions(t *testing.T) {
	suite.Run(t, newExtensionsSuite, suite.Platforms())
}

func (s *extensionsSuite) SetupSuite() {
	s.FleetSuite.SetupSuite()
	s.fixtureServer = fixtures.NewServer(s.T())

	// Copy fixture to remote VM once for all tests
	localLayoutPath := s.fixtureServer.PackageLayoutURL(fixtures.FixtureSimpleV1WithExtension)
	localLayoutPath = strings.TrimPrefix(localLayoutPath, "file://")

	remoteLayoutPath := "/tmp/oci-layout-simple-v1-with-extension"
	err := s.Env().RemoteHost.CopyFolder(localLayoutPath, remoteLayoutPath)
	s.Require().NoError(err, "Failed to copy fixture to VM")

	s.packageURL = "file://" + remoteLayoutPath
}

// TestExtensionInstallAndRemove tests installing and removing an extension
func (s *extensionsSuite) TestExtensionInstallAndRemove() {
	// Install agent with datadog-installer
	install.Agent(s.T(), s.Env())
	defer install.Uninstall(s.T(), s.Env())

	// Install package with extension directly from file:// URL (without using catalog)
	output, err := s.Installer.Install(s.packageURL)
	s.Require().NoError(err, "Failed to install package: %s", output)
	defer func() {
		// Cleanup: remove package
		_, _ = s.Installer.Remove("simple")
	}()

	// Install extension
	output, err = s.Installer.InstallExtension(s.packageURL, "simple-extension")
	s.Require().NoError(err, "Failed to install extension: %s", output)

	// Verify extension was installed
	extensionPath := s.getExtensionPath("simple", "v1", "simple-extension")
	exists, err := s.Host.DirExists(extensionPath)
	s.Require().NoError(err, "Failed to check if extension exists")
	s.Require().True(exists, "Extension should be installed at %s", extensionPath)

	// Verify extension script file exists
	scriptPath := filepath.Join(extensionPath, "extension.sh")
	exists, err = s.Env().RemoteHost.FileExists(scriptPath)
	s.Require().NoError(err, "Failed to check if extension script exists")
	s.Require().True(exists, "Extension script should exist at %s", scriptPath)

	// Remove extension
	output, err = s.Installer.RemoveExtension("simple", "simple-extension")
	s.Require().NoError(err, "Failed to remove extension: %s", output)

	// Verify extension was removed
	exists, err = s.Host.DirExists(extensionPath)
	s.Require().NoError(err, "Failed to check if extension exists")
	s.Require().False(exists, "Extension should be removed from %s", extensionPath)
}

// TestExtensionSaveAndRestore tests saving and restoring extensions
func (s *extensionsSuite) TestExtensionSaveAndRestore() {
	// Install agent with datadog-installer
	install.Agent(s.T(), s.Env())
	defer install.Uninstall(s.T(), s.Env())

	// Install package with extension directly from file:// URL (without using catalog)
	output, err := s.Installer.Install(s.packageURL)
	s.Require().NoError(err, "Failed to install package: %s", output)
	defer func() {
		// Cleanup: remove package
		_, _ = s.Installer.Remove("simple")
	}()

	// Install extension
	output, err = s.Installer.InstallExtension(s.packageURL, "simple-extension")
	s.Require().NoError(err, "Failed to install extension: %s", output)

	// Verify extension was installed
	extensionPath := s.getExtensionPath("simple", "v1", "simple-extension")
	exists, err := s.Host.DirExists(extensionPath)
	s.Require().NoError(err, "Failed to check if extension exists")
	s.Require().True(exists, "Extension should be installed at %s", extensionPath)

	// Create save directory in temp folder
	tmpFolder, err := s.Env().RemoteHost.GetTmpFolder()
	s.Require().NoError(err, "Failed to get temp folder")
	saveDir := s.Env().RemoteHost.JoinPath(tmpFolder, "extensions-save-test")
	err = s.Env().RemoteHost.MkdirAll(saveDir)
	s.Require().NoError(err, "Failed to create save directory")

	// Save extensions to temp directory
	output, err = s.Installer.SaveExtensions("simple", saveDir)
	s.Require().NoError(err, "Failed to save extensions: %s", output)
	defer func() {
		// Cleanup: remove save directory
		_ = s.Env().RemoteHost.RemoveAll(saveDir)
	}()

	// Verify save directory was created
	saveExists, err := s.Host.DirExists(saveDir)
	s.Require().NoError(err, "Failed to check if save directory exists")
	s.Require().True(saveExists, "Save directory should be created at %s", saveDir)

	// Remove extension
	output, err = s.Installer.RemoveExtension("simple", "simple-extension")
	s.Require().NoError(err, "Failed to remove extension: %s", output)

	// Verify extension was removed
	exists, err = s.Host.DirExists(extensionPath)
	s.Require().NoError(err, "Failed to check if extension exists after removal")
	s.Require().False(exists, "Extension should be removed from %s", extensionPath)

	// Restore extensions from save directory
	output, err = s.Installer.RestoreExtensions(s.packageURL, saveDir)
	s.Require().NoError(err, "Failed to restore extensions: %s", output)

	// Verify extension was restored
	exists, err = s.Host.DirExists(extensionPath)
	s.Require().NoError(err, "Failed to check if extension exists after restore")
	s.Require().True(exists, "Extension should be restored at %s", extensionPath)
}

// TestExtensionSurvivesExperiment verifies that extensions installed on the datadog-agent package
// survive an upgrade via the experiment (start/promote) flow. The staging package predates
// dd-procmgr (DDOT runs via datadog-agent-ddot.service there), while the pipeline build the
// experiment moves to ships it, so this also verifies DDOT transitions to a dd-procmgrd-supervised
// process on Linux.
func (s *extensionsSuite) TestExtensionSurvivesExperiment() {
	install.Agent(s.T(), s.Env(), install.WithStagingPackages(stagingAgentVersion))
	defer install.Uninstall(s.T(), s.Env())

	s.Installer.MustInstallExtension(s.getStagingAgentPackageURL(), "ddot")
	defer func() {
		_, _ = s.Installer.RemoveExtension("datadog-agent", "ddot")
	}()
	verifyDDOTRunning(s.T(), s.Agent)
	initialDDOTVersion := s.getDDOTAgentVersion()
	s.setInstallerRegistryConfig()

	targetVersion := backend.LoadCatalog(s.T()).Latest(backend.BranchTesting, "datadog-agent")
	err := s.StartAgentExperiment(targetVersion)
	s.Require().NoError(err)
	verifyDDOTRunning(s.T(), s.Agent)
	s.assertDDOTManagedByProcmgrOnLinux(procmgr.LinuxExperimentInstallDir)
	s.Require().NotEqual(initialDDOTVersion, s.getDDOTAgentVersion(), "DDOT should be running on experiment version after start experiment")

	err = s.Daemon.PromoteExperiment("datadog-agent")
	s.Require().NoError(err)
	verifyDDOTRunning(s.T(), s.Agent)
	s.assertDDOTManagedByProcmgrOnLinux(procmgr.LinuxStableInstallDir)
	s.Require().NotEqual(initialDDOTVersion, s.getDDOTAgentVersion(), "DDOT should remain on promoted version after promote experiment")
}

// assertDDOTManagedByProcmgrOnLinux verifies DDOT stays under dd-procmgrd (not
// datadog-agent-ddot.service) once the pipeline build, which ships dd-procmgr, is running.
// installDir is the OCI install tree (stable or experiment) that currently holds the dd-procmgr CLI.
// Windows is intentionally not covered here: pipeline-build procmgr wiring for DDOT on Windows is
// exercised separately (e.g. TestDDOTAutoInstalledWithEnvVar), not as part of this experiment flow.
func (s *extensionsSuite) assertDDOTManagedByProcmgrOnLinux(installDir string) {
	if s.Env().RemoteHost.OSFamily != e2eos.LinuxFamily {
		return
	}
	s.Host.AssertSystemdUnitNotActive(s.T(), ddotSystemdUnit, ddotSystemdUnitExp)
	procmgr.AssertProcessRunningIn(s.T(), s.Env().RemoteHost, installDir, ddotProcessName)
	procmgr.AssertTelemetry(s.T(), s.Env().RemoteHost, ddotServiceID, ddotProcessName)
}

// TestExtensionRestoredAfterExperimentRollback verifies that extensions are
// restored to their stable state when an experiment is stopped (rolled back).
func (s *extensionsSuite) TestExtensionRestoredAfterExperimentRollback() {
	install.Agent(s.T(), s.Env(), install.WithStagingPackages(stagingAgentVersion))
	defer install.Uninstall(s.T(), s.Env())

	s.Installer.MustInstallExtension(s.getStagingAgentPackageURL(), "ddot")
	defer func() {
		_, _ = s.Installer.RemoveExtension("datadog-agent", "ddot")
	}()

	verifyDDOTRunning(s.T(), s.Agent)
	initialDDOTVersion := s.getDDOTAgentVersion()
	// Use the pipeline registry so restoreAgentExtensions can find the experiment OCI during StartExperiment.
	s.setInstallerRegistryConfig()

	targetVersion := backend.LoadCatalog(s.T()).Latest(backend.BranchTesting, "datadog-agent")
	err := s.StartAgentExperiment(targetVersion)
	s.Require().NoError(err)
	verifyDDOTRunning(s.T(), s.Agent)
	s.Require().NotEqual(initialDDOTVersion, s.getDDOTAgentVersion(), "DDOT should be running on experiment version after start experiment")

	// Switch to the staging registry so restoreAgentExtensions can find the stable OCI
	// (7.78.0-beta-fleet-ext-1) during StopExperiment. The pipeline registry does not host
	// the stable staging package.
	s.setInstallerRegistryConfig("install.datad0g.com")

	err = s.Daemon.StopExperiment("datadog-agent", daemon.WithRestartWait())
	s.Require().NoError(err)
	verifyDDOTRunning(s.T(), s.Agent)
	s.Require().Equal(initialDDOTVersion, s.getDDOTAgentVersion(), "DDOT should be restored to initial version after rollback")
}

// TestDDOTAutoInstalledWithEnvVar verifies that when DD_OTELCOLLECTOR_ENABLED=true is set
// during a fresh agent install, the DDOT extension is automatically installed and running
// by the postinstall hook — without any explicit extension install call.
func (s *extensionsSuite) TestDDOTAutoInstalledWithEnvVar() {
	install.Agent(s.T(), s.Env(), install.WithOTelCollectorEnabled())
	defer install.Uninstall(s.T(), s.Env())

	switch s.Env().RemoteHost.OSFamily {
	case e2eos.WindowsFamily:
		s.Host.AssertWindowsServiceNotRunning(s.T(), legacyDDOTWindowsService)
	case e2eos.LinuxFamily:
		s.Host.AssertSystemdUnitNotActive(s.T(), ddotSystemdUnit, ddotSystemdUnitExp)
	default:
		s.T().Skipf("DDOT procmgr post-install checks are not defined for OS family %v", s.Env().RemoteHost.OSFamily)
	}
	procmgr.AssertProcessRunning(s.T(), s.Env().RemoteHost, ddotProcessName)

	verifyDDOTRunning(s.T(), s.Agent)
}

// TestDDOTExtension tests installing DDOT as an extension on all platforms
func (s *extensionsSuite) TestDDOTExtension() {
	// Install base agent
	install.Agent(s.T(), s.Env())
	defer install.Uninstall(s.T(), s.Env())

	s.Installer.MustInstallExtension(getAgentPackageURL(s.T(), ""), "ddot")
	defer func() {
		_, _ = s.Installer.RemoveExtension("datadog-agent", "ddot")
	}()

	// Verify DDOT is running via status
	verifyDDOTRunning(s.T(), s.Agent)

	// Remove extension
	s.Installer.MustRemoveExtension("datadog-agent", "ddot")

	// Verify removal cleaned up both the legacy SCM service (Windows) and the procmgr process.
	s.verifyDDOTServiceRemoved()
}

// Helper methods

// setInstallerRegistryConfig sets the installer registry URL in datadog.yaml.
// If a URL is provided it uses that registry; otherwise it defaults to the pipeline registry.
// If an installer registry URL is already present in the config it is replaced.
func (s *extensionsSuite) setInstallerRegistryConfig(registryURL ...string) {
	url := "installtesting.datad0g.com"
	if len(registryURL) > 0 && registryURL[0] != "" {
		url = registryURL[0]
	}
	switch s.Env().RemoteHost.OSFamily {
	case e2eos.LinuxFamily:
		// Replace an existing installer registry URL or append the block if absent.
		_, err := s.Env().RemoteHost.Execute(
			`if grep -qE '^\s+url:\s+install(testing)?\.' /etc/datadog-agent/datadog.yaml; then ` +
				`sudo sed -i 's|^\(\s*url:\s*\)install\(testing\)\?\..*|\1` + url + `|' /etc/datadog-agent/datadog.yaml; ` +
				`else sudo sh -c 'printf "\ninstaller:\n  registry:\n    url: ` + url + `\n" >> /etc/datadog-agent/datadog.yaml'; ` +
				`fi`)
		s.Require().NoError(err)
	case e2eos.WindowsFamily:
		// Replace an existing installer registry URL or append the block if absent.
		_, err := s.Env().RemoteHost.Execute(
			`$f = 'C:\ProgramData\Datadog\datadog.yaml'; $c = Get-Content $f -Raw; ` +
				`if ($c -match '(?m)^\s+url:\s+install(testing)?\.\S*') { ` +
				`$c = $c -replace '(?m)^(\s+url:\s+)install(testing)?\.\S*', '${1}` + url + `'; ` +
				`} else { ` +
				"$c += \"`ninstaller:`n  registry:`n    url: " + url + "\"; " +
				`} Set-Content $f -Value $c -NoNewline`)
		s.Require().NoError(err)
	}
}

// getExtensionPath returns the path to an extension directory.
// It uses the same logic as pkg/fleet/installer/packages/extensions/extensions.go:getExtensionsPath
func (s *extensionsSuite) getExtensionPath(pkg, version, extensionName string) string {
	var basePath string
	switch s.Env().RemoteHost.OSFamily {
	case e2eos.LinuxFamily:
		basePath = filepath.Join(paths.PackagesPath, pkg, version)
	case e2eos.WindowsFamily:
		// On Windows: C:\ProgramData\Datadog\Installer\packages\<pkg>\<version>
		basePath = filepath.Join(`C:\ProgramData\Datadog\Installer\packages`, pkg, version)
	default:
		s.Require().FailNow("unsupported OS family", "%v", s.Env().RemoteHost.OSFamily)
		return ""
	}
	return filepath.Join(basePath, "ext", extensionName)
}

// getStagingAgentPackageURL returns the OCI URL for the staging agent package
func (s *extensionsSuite) getStagingAgentPackageURL() string {
	return "oci://install.datad0g.com/agent-package:" + stagingAgentOCIVersion
}

// getAgentPackageURL returns the pipeline agent package OCI URL for E2E tests.
func getAgentPackageURL(t *testing.T, version string) string {
	if version == "" {
		// Use pipeline-specific URL for E2E tests
		version = packages.PipelineID()
		if version == "" {
			require.FailNow(t, "E2E_PIPELINE_ID environment variable not set")
		}
	}
	return "oci://installtesting.datad0g.com/agent-package:pipeline-" + version
}

// getDDOTAgentVersion returns the DDOT AgentVersion from the agent status.
// Must be called after verifyDDOTRunning to ensure the version field is populated.
func (s *extensionsSuite) getDDOTAgentVersion() string {
	status, err := s.Agent.Status()
	s.Require().NoError(err, "failed to get agent status")
	return status.OtelAgent.AgentVersion
}

// verifyDDOTRunning verifies DDOT is running via agent status
func verifyDDOTRunning(t *testing.T, a *agent.Agent) {
	isDDOTRunning := assert.Eventually(t, func() bool {
		status, err := a.Status()
		if err != nil {
			return false
		}

		// Check that DDOT is not in error state
		if status.OtelAgent.Error != "" {
			t.Logf("DDOT error: %s", status.OtelAgent.Error)
			return false
		}

		// Verify required fields are present
		if status.OtelAgent.AgentVersion == "" || status.OtelAgent.CollectorVersion == "" {
			t.Logf("Missing DDOT version info")
			return false
		}

		return true
	}, 2*time.Minute, 1*time.Second, "DDOT should be running and reporting status")
	if !isDDOTRunning {
		require.FailNow(t, "DDOT is not running")
	}

	// Log version info for debugging
	status, _ := a.Status()
	t.Logf("DDOT AgentVersion: %s, CollectorVersion: %s",
		status.OtelAgent.AgentVersion, status.OtelAgent.CollectorVersion)
}

// verifyDDOTServiceRemoved verifies DDOT was fully removed: the legacy SCM service is gone on
// Windows, and the dd-procmgrd-supervised process is no longer running. DDOT defaults to procmgr
// management on fresh installs, so checking only the legacy service would pass trivially without
// proving removal actually stopped the supervised process.
func (s *extensionsSuite) verifyDDOTServiceRemoved() {
	if s.Env().RemoteHost.OSFamily == e2eos.WindowsFamily {
		isDDOTRemoved := assert.Eventually(s.T(), func() bool {
			output, err := s.Env().RemoteHost.Execute(`$svc = Get-Service -Name "` + legacyDDOTWindowsService + `" -ErrorAction SilentlyContinue; if ($null -eq $svc) { Write-Output "NotFound" } else { Write-Output $svc.Status }`)
			return err == nil && strings.Contains(output, "NotFound")
		}, 30*time.Second, 1*time.Second, "DDOT service should be removed")
		if !isDDOTRemoved {
			s.Require().FailNow("DDOT service should be removed")
		}
	}
	procmgr.AssertProcessNotRunning(s.T(), s.Env().RemoteHost, ddotProcessName)
}
