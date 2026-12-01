// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package installer

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	scenec2 "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/new-e2e/tests/installer/host"
)

type packageName string

const (
	datadogAgent     packageName = "datadog-agent"
	datadogApmInject packageName = "datadog-apm-inject"
)

const (
	apmInjectVersion = "0.1.2"
)

type upgradeScenarioSuite struct {
	*packageBaseSuite
}

type packageEntry struct {
	Package string `json:"package"`
	Version string `json:"version"`
	URL     string `json:"url"`
}

type catalog struct {
	Packages []packageEntry `json:"packages"`
}

type packageStatus struct {
	States       map[string]stableExperimentStatus `json:"states"`
	ConfigStates map[string]stableExperimentStatus `json:"config_states"`
}

type stableExperimentStatus struct {
	Stable     string `json:"Stable"`
	Experiment string `json:"Experiment"`
}

type installerStatus struct {
	Version  string        `json:"version"`
	Packages packageStatus `json:"packages"`
}

// For older installer versions
type packageStatusLegacy struct {
	Version stableExperimentStatus `json:"Version"`
	Config  stableExperimentStatus `json:"Config"`

	LegacyVersionStable     string `json:"Stable"`
	LegacyVersionExperiment string `json:"Experiment"`
}

// For older installer versions
type installerStatusLegacy struct {
	Version  string                         `json:"version"`
	Packages map[string]packageStatusLegacy `json:"packages"`
}

const (
	unknownAgentImageVersion = "7.52.1-1"
	installerUnitXP          = "datadog-agent-installer-exp.service"
)

func testUpgradeScenario(os e2eos.Descriptor, arch e2eos.Architecture, method InstallMethodOption) packageSuite {
	baseSuite := newPackageSuite("upgrade_scenario", os, arch, method, awshost.WithRunOptions(scenec2.WithoutFakeIntake()))
	return &upgradeScenarioSuite{
		packageBaseSuite: &baseSuite,
	}
}

func (s *upgradeScenarioSuite) testCatalog() catalog {
	return catalog{
		Packages: []packageEntry{
			{
				Package: string(datadogAgent),
				Version: s.pipelineAgentVersion,
				URL:     "oci://installtesting.datad0g.com/agent-package:pipeline-" + os.Getenv("E2E_PIPELINE_ID"),
			},
			{
				Package: string(datadogApmInject),
				Version: apmInjectVersion,
				URL:     "oci://dd-agent.s3.amazonaws.com/apm-inject-package:latest",
			},
		},
	}
}

func (s *upgradeScenarioSuite) TestUpgradeSuccessful() {
	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	defer s.Purge()
	s.host.AssertPackageInstalledByInstaller("datadog-agent")
	s.host.WaitForUnitActive(s.T(),
		"datadog-agent.service",
		"datadog-agent-trace.service",
		"datadog-agent-installer.service",
	)
	s.assertInstallerUnitRecords(false, "true")
	s.Require().True(s.host.ProcmgrEnabled(), "process manager should be enabled on a default install")
	s.host.WaitForUnitActive(s.T(), procmgrUnit)
	s.host.WaitForFileExists(true, "/opt/datadog-packages/run/installer.sock")

	s.setCatalog(s.testCatalog())
	s.executeAgentGoldenPath()
}

func (s *upgradeScenarioSuite) TestRemoteUpgradeAPMInjectAndPythonSDK() {
	if s.installMethod != InstallMethodInstallScript || s.os != withArch(e2eos.Ubuntu2404, e2eos.AMD64Arch) {
		s.T().Skip("the injector and SDK upgrade is covered on Ubuntu 24.04 amd64 with the install script")
	}

	const (
		pythonSDK        = "datadog-apm-library-python"
		injectorUnit     = "datadog-apm-inject.service"
		injectorUnitFile = "/etc/systemd/system/" + injectorUnit
		pythonProbe      = `python3 -c 'import os, ddtrace; print(os.environ["DD_INJECTION_ENABLED"], ddtrace.__version__)'`
	)
	oldInjectorTag := previousApmInjectVersion()
	newInjectorTag := pinnedApmInjectVersion()
	oldInjectorVersion := strings.TrimSuffix(oldInjectorTag, "-1")
	newInjectorVersion := strings.TrimSuffix(newInjectorTag, "-1")
	oldPythonVersion := previousApmLibraryPythonVersion()
	newPythonVersion := pinnedApmLibraryPythonVersion()

	defer s.Purge()
	s.RunInstallScript(
		"DD_REMOTE_UPDATES=true",
		"DD_APM_INSTRUMENTATION_ENABLED=host",
		"DD_APM_INSTRUMENTATION_LIBRARIES=python:"+oldPythonVersion,
		envForceVersion(string(datadogApmInject), oldInjectorTag),
	)
	s.host.WaitForUnitActive(s.T(), installerUnit, injectorUnit)

	remote := s.Env().RemoteHost
	// Recreate the host state left by a pre-systemd installer while keeping
	// the pipeline daemon running to receive the upgrade.
	remote.MustExecute("sudo systemctl disable --now " + injectorUnit)
	remote.MustExecute("sudo rm " + injectorUnitFile)
	remote.MustExecute("sudo systemctl daemon-reload")
	remote.MustExecute(fmt.Sprintf("echo '%s' | sudo tee -a /etc/ld.so.preload", launcherPreloadPath))
	require.Equal(s.T(), "tracer "+oldPythonVersion, strings.TrimSpace(remote.MustExecute(pythonProbe)),
		"legacy host injection must work before starting the upgrade")
	s.host.WaitForFileExists(true, "/opt/datadog-packages/run/installer.sock")

	s.setCatalog(catalog{Packages: []packageEntry{
		{
			Package: string(datadogApmInject),
			Version: newInjectorVersion,
			URL:     "oci://install.datadoghq.com/apm-inject-package:" + newInjectorTag,
		},
		{
			Package: pythonSDK,
			Version: newPythonVersion,
			URL:     "oci://install.datadoghq.com/apm-library-python-package:" + newPythonVersion + "-1",
		},
	}})

	// Use the daemon operations invoked by Fleet Automation, which stages and
	// promotes the injector before the SDK.
	for _, upgrade := range []struct {
		pkg        string
		oldVersion string
		newVersion string
	}{
		{string(datadogApmInject), oldInjectorVersion, newInjectorVersion},
		{pythonSDK, oldPythonVersion, newPythonVersion},
	} {
		require.NotEqual(s.T(), upgrade.oldVersion, upgrade.newVersion, "%s fixture must change versions", upgrade.pkg)
		require.Equal(s.T(), stableExperimentStatus{Stable: upgrade.oldVersion}, s.getInstallerStatus().Packages.States[upgrade.pkg])
		remote.MustExecute(fmt.Sprintf("sudo datadog-installer daemon start-experiment %s %s", upgrade.pkg, upgrade.newVersion))
		require.Equal(s.T(), stableExperimentStatus{Stable: upgrade.oldVersion, Experiment: upgrade.newVersion},
			s.getInstallerStatus().Packages.States[upgrade.pkg])
		remote.MustExecute("sudo datadog-installer daemon promote-experiment " + upgrade.pkg)
		require.Equal(s.T(), stableExperimentStatus{Stable: upgrade.newVersion}, s.getInstallerStatus().Packages.States[upgrade.pkg])
	}

	// The baseline promotes both packages without replaying injector setup.
	remote.MustExecute("test ! -e " + injectorUnitFile)
	remote.MustExecute("test ! -L /run/datadog-apm-inject")
	preload, err := s.host.ReadFile("/etc/ld.so.preload")
	require.NoError(s.T(), err)
	require.Contains(s.T(), strings.Fields(string(preload)), launcherPreloadPath)
	require.NotContains(s.T(), strings.Fields(string(preload)), injectTmpfsLauncherFor(s.arch))

	// A new process must pick up the promoted SDK through host injection.
	require.Equal(s.T(), "tracer "+newPythonVersion, strings.TrimSpace(remote.MustExecute(pythonProbe)))
}

func (s *upgradeScenarioSuite) TestUpgradeSuccessfulFromDebRPM() {
	s.RunInstallScript()
	defer s.Purge()
	s.host.AssertPackageInstalledByPackageManager("datadog-agent")
	currentVersion := s.getInstallerStatus().Packages.States["datadog-agent"].Stable
	// Assert stable symlink exists properly
	state := s.host.State()
	state.AssertSymlinkExists("/opt/datadog-packages/datadog-agent/stable", "/opt/datadog-packages/run/datadog-agent/"+currentVersion, "root", "root")
	state.AssertSymlinkExists("/opt/datadog-packages/run/datadog-agent/"+currentVersion, "/opt/datadog-agent", "root", "root")

	// Set remote_updates to true in datadog.yaml
	s.Env().RemoteHost.MustExecute(`printf "\nremote_updates: true\n" | sudo tee -a /etc/datadog-agent/datadog.yaml`)
	s.Env().RemoteHost.MustExecute(`sudo systemctl restart datadog-agent`)

	s.host.WaitForUnitActive(s.T(),
		"datadog-agent.service",
		"datadog-agent-trace.service",
		"datadog-agent-installer.service",
	)
	s.host.WaitForFileExists(true, "/opt/datadog-packages/run/installer.sock")

	s.setCatalog(s.testCatalog())

	timestamp := s.host.LastJournaldTimestamp()
	s.startExperiment(datadogAgent, s.pipelineAgentVersion)
	s.assertSuccessfulAgentStartExperiment(timestamp, s.pipelineAgentVersion)

	// Assert stable symlink still exists properly
	state = s.host.State()
	state.AssertSymlinkExists("/opt/datadog-packages/datadog-agent/stable", "/opt/datadog-packages/run/datadog-agent/"+currentVersion, "root", "root")
	state.AssertSymlinkExists("/opt/datadog-packages/run/datadog-agent/"+currentVersion, "/opt/datadog-agent", "root", "root")

	timestamp = s.host.LastJournaldTimestamp()
	s.promoteExperiment(datadogAgent)
	s.assertSuccessfulAgentPromoteExperiment(timestamp, s.pipelineAgentVersion)
	state = s.host.State()
	state.AssertPathDoesNotExist("/opt/datadog-agent")
}

func (s *upgradeScenarioSuite) TestFipsUpgradeFromDebRPM() {
	if s.installMethod != InstallMethodInstallScript || s.os.Flavor != e2eos.Ubuntu {
		s.T().Skip("Exercise FIPS promotion on the Ubuntu amd64 and arm64 install-script hosts")
	}

	s.RunInstallScript("DD_AGENT_FLAVOR=datadog-fips-agent", "DD_OTELCOLLECTOR_ENABLED=true")
	defer s.Purge()
	s.host.AssertPackageInstalledByPackageManager("datadog-fips-agent")
	// The legacy install script does not forward the pipeline version to the DDOT download.
	s.Env().RemoteHost.MustExecute("sudo datadog-installer extension install oci://installtesting.datad0g.com/agent-package:pipeline-" + os.Getenv("E2E_PIPELINE_ID") + " ddot")
	s.Env().RemoteHost.MustExecute(`printf '\nremote_updates: true\nremote_configuration:\n  enabled: true\ninstaller:\n  registry:\n    url: installtesting.datad0g.com\n' | sudo tee -a /etc/datadog-agent/datadog.yaml`)
	s.Env().RemoteHost.MustExecute("sudo systemctl restart datadog-agent")
	s.host.WaitForUnitActive(s.T(), agentUnit, installerUnit)
	s.setCatalog(s.testCatalog())

	timestamp := s.host.LastJournaldTimestamp()
	_, err := s.startExperiment(datadogAgent, s.pipelineAgentVersion)
	require.NoError(s.T(), err)
	s.assertSuccessfulAgentStartExperiment(timestamp, s.pipelineAgentVersion)

	timestamp = s.host.LastJournaldTimestamp()
	_, err = s.promoteExperiment(datadogAgent)
	require.NoError(s.T(), err)
	s.assertSuccessfulAgentPromoteExperiment(timestamp, s.pipelineAgentVersion)
	state := s.host.State()
	state.AssertPathDoesNotExist("/opt/datadog-agent")

	s.Env().RemoteHost.MustExecute("sudo -u dd-agent /opt/datadog-packages/datadog-agent/stable/ext/ddot/embedded/bin/otel-agent version")
	if s.host.ProcmgrEnabled() {
		s.host.WaitForProcessesRunning(s.T(), ddotProcess)
	} else {
		s.host.WaitForUnitActive(s.T(), ddotUnit)
	}

	// Match the daemon's user IDs; running as root would hide this library-loading failure.
	s.EventuallyWithT(func(c *assert.CollectT) {
		output := s.Env().RemoteHost.MustExecuteOn(c,
			"sudo setpriv --ruid 0 --euid dd-agent --rgid 0 --egid dd-agent --clear-groups "+
				"/opt/datadog-packages/datadog-agent/stable/embedded/bin/installer get-states")
		var states packageStatus
		require.NoError(c, json.Unmarshal([]byte(output), &states))
		assert.Equal(c, s.pipelineAgentVersion, states.States["datadog-agent"].Stable)
		assert.Empty(c, states.States["datadog-agent"].Experiment)
	}, time.Minute, time.Second)

	// A second attempt must reach the same-version check, not crash while loading FIPS libraries.
	s.setCatalog(s.testCatalog())
	_, err = s.startExperiment(datadogAgent, s.pipelineAgentVersion)
	require.Error(s.T(), err)
	bootstrapLog := s.Env().RemoteHost.MustExecute("cat /tmp/start_experiment.log")
	require.Contains(s.T(), bootstrapLog, "cannot set new experiment to the same version as")
	s.host.WaitForUnitActive(s.T(), agentUnit, installerUnit)
	status := s.Env().RemoteHost.MustExecute("sudo datadog-agent status")
	require.Contains(s.T(), status, "FIPS Mode: enabled")
}

func (s *upgradeScenarioSuite) TestBackendFailure() {
	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	defer s.Purge()
	s.host.AssertPackageInstalledByInstaller("datadog-agent")
	s.host.WaitForUnitActive(s.T(),
		"datadog-agent.service",
		"datadog-agent-trace.service",
		"datadog-agent-installer.service",
	)
	s.host.WaitForFileExists(true, "/opt/datadog-packages/run/installer.sock")

	s.setCatalog(s.testCatalog())

	timestamp := s.host.LastJournaldTimestamp()
	s.startExperiment(datadogAgent, s.pipelineAgentVersion)
	s.assertSuccessfulAgentStartExperiment(timestamp, s.pipelineAgentVersion)

	// Receive a failure from the backend, stops the experiment
	timestamp = s.host.LastJournaldTimestamp()
	s.stopExperiment(datadogAgent)
	s.assertSuccessfulAgentStopExperiment(timestamp)
}

func (s *upgradeScenarioSuite) TestExperimentFailure() {
	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	defer s.Purge()
	s.host.AssertPackageInstalledByInstaller("datadog-agent")
	s.host.WaitForUnitActive(s.T(),
		"datadog-agent.service",
		"datadog-agent-trace.service",
		"datadog-agent-installer.service",
	)
	s.host.WaitForFileExists(true, "/opt/datadog-packages/run/installer.sock")

	s.setCatalog(s.testCatalog())

	// Also tests if the version is not available in the catalog
	_, err := s.startExperiment(datadogAgent, unknownAgentImageVersion)
	require.Error(s.T(), err)

	// Receive a failure from the experiment, stops the experiment
	beforeStatus := s.getInstallerStatus()
	s.stopExperiment(datadogAgent)
	afterStatus := s.getInstallerStatus()

	require.Equal(s.T(), beforeStatus.Packages.States["datadog-agent"], afterStatus.Packages.States["datadog-agent"])
}

func (s *upgradeScenarioSuite) TestExperimentCurrentVersion() {
	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	defer s.Purge()
	s.host.AssertPackageInstalledByInstaller("datadog-agent")
	s.host.WaitForUnitActive(s.T(),
		"datadog-agent.service",
		"datadog-agent-trace.service",
		"datadog-agent-installer.service",
	)
	s.host.WaitForFileExists(true, "/opt/datadog-packages/run/installer.sock")

	// Temporary catalog to wait for the installer to be ready
	s.setCatalog(s.testCatalog())

	currentVersion := s.getInstallerStatus().Packages.States["datadog-agent"].Stable
	newCatalog := catalog{
		Packages: []packageEntry{
			{
				Package: "datadog-agent",
				Version: currentVersion,
				URL:     "oci://dd-agent.s3.amazonaws.com/agent-package:" + currentVersion,
			},
		},
	}

	s.setCatalog(newCatalog)
	_, err := s.startExperiment(datadogAgent, currentVersion)
	require.Error(s.T(), err)
}

func (s *upgradeScenarioSuite) TestStopWithoutExperiment() {
	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	defer s.Purge()
	s.host.AssertPackageInstalledByInstaller("datadog-agent")
	s.host.WaitForUnitActive(s.T(),
		"datadog-agent.service",
		"datadog-agent-trace.service",
		"datadog-agent-installer.service",
	)
	s.host.WaitForFileExists(true, "/opt/datadog-packages/run/installer.sock")

	s.setCatalog(s.testCatalog())
	beforeStatus := s.getInstallerStatus()
	s.stopExperiment(datadogAgent)

	afterStatus := s.getInstallerStatus()
	require.Equal(s.T(), beforeStatus.Packages.States["datadog-agent"], afterStatus.Packages.States["datadog-agent"])
}

func (s *upgradeScenarioSuite) TestPromoteWithoutExperiment() {
	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	defer s.Purge()
	s.host.AssertPackageInstalledByInstaller("datadog-agent")
	s.host.WaitForUnitActive(s.T(),
		"datadog-agent.service",
		"datadog-agent-trace.service",
		"datadog-agent-installer.service",
	)
	s.host.WaitForFileExists(true, "/opt/datadog-packages/run/installer.sock")

	s.setCatalog(s.testCatalog())

	beforeStatus := s.getInstallerStatus()
	_, err := s.promoteExperiment(datadogAgent)
	require.Error(s.T(), err)

	afterStatus := s.getInstallerStatus()
	require.Equal(s.T(), beforeStatus.Packages.States["datadog-agent"], afterStatus.Packages.States["datadog-agent"])
	require.Equal(s.T(), beforeStatus.Version, afterStatus.Version)

	// Try a golden path to make sure nothing is broken
	s.executeAgentGoldenPath()
}

func (s *upgradeScenarioSuite) TestUpgradeSuccessfulWithUmask() {
	oldmask := s.host.SetUmask("0027")
	defer s.host.SetUmask(oldmask)

	s.TestUpgradeSuccessful()
}

func (s *upgradeScenarioSuite) TestUpgradeWithProxy() {
	if s.Env().RemoteHost.OSFlavor == e2eos.Fedora || s.Env().RemoteHost.OSFlavor == e2eos.RedHat {
		s.T().Skip("Fedora & RedHat can't start the Squid proxy")
	}

	s.RunInstallScript("DD_REMOTE_UPDATES=true") // No proxy during install, to avoid setting up the APT proxy
	defer s.Purge()
	s.host.AssertPackageInstalledByInstaller("datadog-agent")

	// Set proxy config
	s.Env().RemoteHost.MustExecute(`printf "proxy:\n  http: http://localhost:3128\n  https: http://localhost:3128" | sudo tee -a /etc/datadog-agent/datadog.yaml`)
	defer func() {
		s.Env().RemoteHost.MustExecute(`sudo sed -i '/proxy:/,/https:/d' /etc/datadog-agent/datadog.yaml`)
	}()
	s.Env().RemoteHost.MustExecute(`sudo systemctl restart datadog-agent.service`)

	// Set catalog
	s.host.WaitForUnitActive(s.T(),
		"datadog-agent.service",
		"datadog-agent-installer.service",
	)
	s.host.WaitForFileExists(true, "/opt/datadog-packages/run/installer.sock")
	s.setCatalog(s.testCatalog())

	// Set host proxy setup
	defer s.host.RemoveProxy()
	s.host.SetupProxy()

	s.executeAgentGoldenPath()
}

func (s *upgradeScenarioSuite) TestRemoteInstallUninstall() {
	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	defer s.Purge()
	s.host.AssertPackageInstalledByInstaller("datadog-agent")
	s.host.WaitForUnitActive(s.T(),
		"datadog-agent.service",
		"datadog-agent-trace.service",
		"datadog-agent-installer.service",
	)
	s.host.WaitForFileExists(true, "/opt/datadog-packages/run/installer.sock")

	s.setCatalog(s.testCatalog())
	s.mustInstallPackage(datadogApmInject, apmInjectVersion)
	s.host.AssertPackageInstalledByInstaller("datadog-apm-inject")

	s.mustRemovePackage(datadogApmInject)
	state := s.host.State()
	state.AssertPathDoesNotExist("/opt/datadog-packages/datadog-apm-inject")

}

func (s *upgradeScenarioSuite) TestUpgradeAndUninstall() {
	// 1. Install with remote updates enabled
	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	s.host.AssertPackageInstalledByInstaller("datadog-agent")
	s.host.WaitForUnitActive(s.T(),
		"datadog-agent.service",
		"datadog-agent-trace.service",
		"datadog-agent-installer.service",
	)
	s.host.WaitForFileExists(true, "/opt/datadog-packages/run/installer.sock")

	// 2. Perform remote upgrade (experiment + promote)
	s.setCatalog(s.testCatalog())
	s.executeAgentGoldenPath()

	// 3. Uninstall/purge the agent and installer
	pkgManager := s.host.GetPkgManager()
	if pkgManager == "apt" {
		// Use purge for Debian-based systems
		s.Env().RemoteHost.MustExecute("sudo apt-get purge -y --purge datadog-agent")
	} else if pkgManager == "yum" {
		// Use remove for RedHat-based systems
		s.Env().RemoteHost.MustExecute("sudo yum remove -y datadog-agent")
	} else if pkgManager == "zypper" {
		// Use remove for SUSE-based systems
		s.Env().RemoteHost.MustExecute("sudo zypper remove -y datadog-agent")
	}

	// 4. Verify no leftover files exist
	state := s.host.State()
	state.AssertPathDoesNotExist("/opt/datadog-agent")

	// Check that /opt/datadog-packages is either fully removed or only contains packages.db
	packagesDbPath := "/opt/datadog-packages/packages.db"
	datadogPackagesPath := "/opt/datadog-packages"

	// Get the contents of /opt/datadog-packages if it exists
	output, err := s.Env().RemoteHost.Execute("sudo ls -la " + datadogPackagesPath + " 2>/dev/null || echo 'DIR_DOES_NOT_EXIST'")
	if err == nil && !strings.Contains(output, "DIR_DOES_NOT_EXIST") {
		// Directory exists, check its contents
		files, err := s.Env().RemoteHost.Execute("sudo find " + datadogPackagesPath + " -mindepth 1 -not -path " + packagesDbPath)
		require.NoError(s.T(), err, "Failed to list files in /opt/datadog-packages")

		// Only packages.db should remain (if anything)
		filesOutput := strings.TrimSpace(files)
		if filesOutput != "" {
			s.T().Errorf("Unexpected leftover files in /opt/datadog-packages:\n%s", filesOutput)
		}
	}
	// If directory doesn't exist at all, that's fine too
}

func (s *upgradeScenarioSuite) installPackage(pkg packageName, version string) (string, error) {
	s.host.WaitForFileExists(true, "/opt/datadog-packages/run/installer.sock")
	cmd := fmt.Sprintf("sudo datadog-installer daemon install %s %s > /tmp/install_package.log 2>&1", pkg, version)
	s.T().Logf("Running install command: %s", cmd)
	return s.Env().RemoteHost.Execute(cmd)
}

func (s *upgradeScenarioSuite) mustInstallPackage(pkg packageName, version string) string {
	output, err := s.installPackage(pkg, version)
	require.NoError(s.T(), err, "Failed to install package: %s\ndatadog-agent-installer journalctl:\n%s\ndatadog-agent-installer-exp journalctl:\n%s",
		s.Env().RemoteHost.MustExecute("cat /tmp/install_package.log"),
		s.Env().RemoteHost.MustExecute("sudo journalctl -xeu datadog-agent-installer.service --no-pager"),
		s.Env().RemoteHost.MustExecute("sudo journalctl -xeu datadog-agent-installer-exp.service --no-pager"),
	)
	return output
}

func (s *upgradeScenarioSuite) removePackage(pkg packageName) (string, error) {
	s.host.WaitForFileExists(true, "/opt/datadog-packages/run/installer.sock")
	cmd := fmt.Sprintf("sudo datadog-installer daemon remove %s > /tmp/install_package.log 2>&1", pkg)

	s.T().Logf("Running remove command: %s", cmd)
	return s.Env().RemoteHost.Execute(cmd)
}

func (s *upgradeScenarioSuite) mustRemovePackage(pkg packageName) string {
	output, err := s.removePackage(pkg)
	require.NoError(s.T(), err, "Failed to remove package: %s\ndatadog-agent-installer journalctl:\n%s\ndatadog-agent-installer-exp journalctl:\n%s",
		s.Env().RemoteHost.MustExecute("cat /tmp/install_package.log"),
		s.Env().RemoteHost.MustExecute("sudo journalctl -xeu datadog-agent-installer --no-pager"),
		s.Env().RemoteHost.MustExecute("sudo journalctl -xeu datadog-agent-installer-exp --no-pager"),
	)
	return output
}

func (s *upgradeScenarioSuite) startExperiment(pkg packageName, version string) (string, error) {
	s.host.WaitForFileExists(true, "/opt/datadog-packages/run/installer.sock")
	cmd := fmt.Sprintf("sudo datadog-installer daemon start-experiment %s %s > /tmp/start_experiment.log 2>&1", pkg, version)
	s.T().Logf("Running start command: %s", cmd)
	return s.Env().RemoteHost.Execute(cmd)
}

func (s *upgradeScenarioSuite) promoteExperiment(pkg packageName) (string, error) {
	s.host.WaitForFileExists(true, "/opt/datadog-packages/run/installer.sock")
	cmd := fmt.Sprintf("sudo datadog-installer daemon promote-experiment %s > /tmp/promote_experiment.log 2>&1", pkg)
	s.T().Logf("Running promote command: %s", cmd)
	return s.Env().RemoteHost.Execute(cmd)
}

func (s *upgradeScenarioSuite) stopExperiment(pkg packageName) (string, error) {
	s.host.WaitForFileExists(true, "/opt/datadog-packages/run/installer.sock")
	cmd := fmt.Sprintf("sudo datadog-installer daemon stop-experiment %s > /tmp/stop_experiment.log 2>&1", pkg)
	s.T().Logf("Running stop command: %s", cmd)
	return s.Env().RemoteHost.Execute(cmd)
}

func (s *upgradeScenarioSuite) setCatalog(newCatalog catalog) {
	serializedCatalog, err := json.Marshal(newCatalog)
	s.Require().NoError(err)
	s.T().Logf("Running: daemon set-catalog '%s'", string(serializedCatalog))

	assert.Eventually(s.T(), func() bool {
		_, err := s.Env().RemoteHost.Execute(fmt.Sprintf(
			"sudo datadog-installer daemon set-catalog '%s'", serializedCatalog),
		)

		return err == nil
	}, time.Second*30, time.Second*1)
}

func (s *upgradeScenarioSuite) assertSuccessfulAgentStartExperiment(timestamp host.JournaldTimestamp, version string) {
	s.host.WaitForUnitActive(s.T(), agentUnitXP)
	s.host.WaitForFileExists(false, "/opt/datadog-packages/datadog-agent/experiment/run/agent.pid")

	// Assert experiment is running
	s.host.AssertSystemdEvents(timestamp, host.SystemdEvents().
		Unordered(host.SystemdEvents().
			Stopped(agentUnit).
			Stopped(traceUnit),
		).
		Unordered(host.SystemdEvents().
			Started(agentUnitXP).
			Started(traceUnitXP),
		),
	)

	installerStatus := s.getInstallerStatus()
	require.Equal(s.T(), version, installerStatus.Packages.States["datadog-agent"].Experiment)
}

func (s *upgradeScenarioSuite) assertSuccessfulAgentPromoteExperiment(timestamp host.JournaldTimestamp, version string) {
	s.host.WaitForUnitActive(s.T(), agentUnit)

	// Assert experiment is promoted
	s.host.AssertSystemdEvents(timestamp, host.SystemdEvents().
		Unordered(host.SystemdEvents().
			Stopped(agentUnitXP).
			Stopped(traceUnitXP),
		).
		Unordered(host.SystemdEvents().
			Started(agentUnit).
			Started(traceUnit),
		),
	)

	installerStatus := s.getInstallerStatus()
	require.Equal(s.T(), version, installerStatus.Packages.States["datadog-agent"].Stable)
	require.Equal(s.T(), "", installerStatus.Packages.States["datadog-agent"].Experiment)
}

func (s *upgradeScenarioSuite) assertSuccessfulAgentStopExperiment(timestamp host.JournaldTimestamp) {
	// Assert experiment is stopped
	s.host.AssertSystemdEvents(timestamp, host.SystemdEvents().
		Unordered(host.SystemdEvents().
			Stopped(agentUnitXP).
			Stopped(traceUnitXP),
		).
		Started(agentUnit).
		Unordered(host.SystemdEvents().
			Started(traceUnit),
		),
	)

	installerStatus := s.getInstallerStatus()
	require.Equal(s.T(), "", installerStatus.Packages.States["datadog-agent"].Experiment)
}

// getInstallerStatusLegacy retrieves the status of older installers
func (s *upgradeScenarioSuite) getInstallerStatusLegacy() installerStatus {
	socketPath := "/opt/datadog-packages/run/installer.sock"

	var response string
	assert.Eventually(s.T(), func() bool {
		var err error
		requestHeader := " -H 'Content-Type: application/json' -H 'Accept: application/json' "
		response, err = s.Env().RemoteHost.Execute(fmt.Sprintf(
			"sudo curl -s --unix-socket %s %s http://daemon/status",
			socketPath,
			requestHeader,
		))
		return err == nil
	}, time.Second*30, time.Second*1, "Failed to get installer status: %s\n\n%s",
		s.Env().RemoteHost.MustExecute("sudo journalctl -xeu datadog-agent-installer"),
		s.Env().RemoteHost.MustExecute("sudo journalctl -xeu datadog-agent-installer-exp"),
	)

	var statusLegacy installerStatusLegacy
	err := json.Unmarshal([]byte(response), &statusLegacy)
	s.Require().NoError(err)
	// Legacy status handling
	for k, pkg := range statusLegacy.Packages {
		if pkg.LegacyVersionStable != "" || pkg.LegacyVersionExperiment != "" {
			pkg.Version.Stable = pkg.LegacyVersionStable
			pkg.Version.Experiment = pkg.LegacyVersionExperiment
			statusLegacy.Packages[k] = pkg
		}
	}

	// Convert to the new format
	status := installerStatus{
		Version: statusLegacy.Version,
		Packages: packageStatus{
			States: make(map[string]stableExperimentStatus),
		},
	}

	for k, pkg := range statusLegacy.Packages {
		status.Packages.States[k] = stableExperimentStatus{
			Stable:     pkg.Version.Stable,
			Experiment: pkg.Version.Experiment,
		}
	}

	return status
}

// getInstallerStatus retrieves the status of the installer as a JSON string
func (s *upgradeScenarioSuite) getInstallerStatus() (status installerStatus) {
	var err error

	defer func() {
		// Handle legacy installers
		if err != nil {
			status = s.getInstallerStatusLegacy()
		}
	}()

	var response string
	response, err = s.Env().RemoteHost.Execute("sudo datadog-installer status --json")
	if err != nil {
		s.T().Logf("Failed to get installer status, trying legacy format (err is %v)", err)
		return
	}
	err = json.Unmarshal([]byte(response), &status)
	if err != nil {
		s.T().Logf("Failed to unmarshal installer status, trying legacy format (err is %v)", err)
		return
	}
	return status
}

func (s *upgradeScenarioSuite) executeAgentGoldenPath() {
	timestamp := s.host.LastJournaldTimestamp()
	s.startExperiment(datadogAgent, s.pipelineAgentVersion)
	s.assertSuccessfulAgentStartExperiment(timestamp, s.pipelineAgentVersion)

	timestamp = s.host.LastJournaldTimestamp()
	s.promoteExperiment(datadogAgent)
	s.assertSuccessfulAgentPromoteExperiment(timestamp, s.pipelineAgentVersion)
}

func (s *upgradeScenarioSuite) TestUpgradeKeepsProcessManagerOptOut() {
	if s.installMethod != InstallMethodInstallScript {
		s.T().Skip("The Ansible install method may not forward DD_PROCESS_MANAGER_ENABLED")
	}

	defer s.Purge()
	s.runInstallScriptAsRootWithOptOut()
	s.host.WaitForUnitActive(s.T(),
		"datadog-agent.service",
		"datadog-agent-trace.service",
		"datadog-agent-installer.service",
	)
	s.host.WaitForFileExists(true, "/opt/datadog-packages/run/installer.sock")
	s.assertProcessManagerOptOut(false)

	s.setCatalog(s.testCatalog())
	timestamp := s.host.LastJournaldTimestamp()
	_, err := s.startExperiment(datadogAgent, s.pipelineAgentVersion)
	require.NoError(s.T(), err)
	s.assertSuccessfulAgentStartExperiment(timestamp, s.pipelineAgentVersion)
	s.host.WaitForUnitActive(s.T(), installerUnitXP)
	s.assertProcessManagerOptOut(true)

	timestamp = s.host.LastJournaldTimestamp()
	_, err = s.promoteExperiment(datadogAgent)
	require.NoError(s.T(), err)
	s.assertSuccessfulAgentPromoteExperiment(timestamp, s.pipelineAgentVersion)
	s.host.WaitForUnitActive(s.T(), installerUnit)
	s.assertProcessManagerOptOut(false)
}

// Run as root so DD_PROCESS_MANAGER_ENABLED reaches the package postinst.
func (s *upgradeScenarioSuite) runInstallScriptAsRootWithOptOut() {
	// bugfix for https://major.io/p/systemd-in-fedora-22-failed-to-restart-service-access-denied/
	if s.os.Flavor == e2eos.CentOS && s.os.Version == e2eos.CentOS7.Version {
		s.Env().RemoteHost.MustExecute("sudo systemctl daemon-reexec")
	}
	// The install script writes this file unprivileged on apt hosts and never removes it.
	// fs.protected_regular then stops any other user, root included, from reopening it in /tmp.
	// Remove it before the root run, and again afterwards so the root-owned copy (and the
	// root-owned install log in the test user's home) do not break later non-root runs.
	const installScriptLeftovers = `sudo rm -f /tmp/policy-do-not-start-service-rc.d "$HOME/ddagent-install.log"`
	s.Env().RemoteHost.MustExecute(installScriptLeftovers)
	defer func() { _, _ = s.Env().RemoteHost.Execute(installScriptLeftovers) }()
	_, err := s.Env().RemoteHost.Execute(
		`sudo -E env DD_REMOTE_UPDATES=true DD_PROCESS_MANAGER_ENABLED=false bash -c "$(curl -L https://dd-agent.s3.amazonaws.com/scripts/install_script_agent7.sh)"`,
		client.WithEnvVariables(InstallScriptEnv(s.arch)),
	)
	require.NoErrorf(s.T(), err, "installer not properly installed. logs: \n%s", s.installerDiagnostics())
}

func (s *upgradeScenarioSuite) assertProcessManagerOptOut(exp bool) {
	s.assertInstallerUnitRecords(exp, "false")
	unit := procmgrUnit
	if exp {
		unit = procmgrUnitXP
	}
	// "|| true" keeps the state: Execute returns empty output on a non-zero exit.
	state := strings.TrimSpace(s.Env().RemoteHost.MustExecute("systemctl is-active " + unit + " || true"))
	if state != "inactive" && state != "unknown" {
		s.T().Fatalf("%s has unexpected state %q while the process manager is opted out\n%s", unit, state, s.installerDiagnostics())
	}
}

func (s *upgradeScenarioSuite) assertInstallerUnitRecords(exp bool, value string) {
	unit := installerUnit
	if exp {
		unit = installerUnitXP
	}
	environment := s.Env().RemoteHost.MustExecute("sudo systemctl show -p Environment " + unit)
	want := "DD_PROCESS_MANAGER_ENABLED=" + value
	if !strings.Contains(environment, want) {
		s.T().Fatalf("%s does not record %s\n%s", unit, want, s.installerDiagnostics())
	}
}

func (s *upgradeScenarioSuite) installerDiagnostics() string {
	return fmt.Sprintf("/tmp/datadog-installer-stdout.log:\n%s\n/tmp/datadog-installer-stderr.log:\n%s\njournalctl -u datadog-agent-installer:\n%s\njournalctl -u datadog-agent-installer-exp:\n%s",
		s.Env().RemoteHost.MustExecute("cat /tmp/datadog-installer-stdout.log || true"),
		s.Env().RemoteHost.MustExecute("cat /tmp/datadog-installer-stderr.log || true"),
		s.Env().RemoteHost.MustExecute("sudo journalctl -u datadog-agent-installer --no-pager || true"),
		s.Env().RemoteHost.MustExecute("sudo journalctl -u datadog-agent-installer-exp --no-pager || true"),
	)
}
