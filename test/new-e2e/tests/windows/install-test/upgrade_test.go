// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package installtest

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/daemon"
	windowsCommon "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common"
	windowsAgent "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common/agent"
	servicetest "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/install-test/service-test"

	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

// TestUpgrade tests upgrading the agent from the stable version to the current version
func TestUpgrade(t *testing.T) {
	s := &testUpgradeSuite{}
	previousAgentPackage, err := windowsAgent.GetLastStablePackageFromEnv()
	require.NoError(t, err, "should get last stable agent package from env")
	s.previousAgentPackge = previousAgentPackage
	Run(t, s)
}

type testUpgradeSuite struct {
	baseAgentMSISuite
	previousAgentPackge *windowsAgent.Package
	expectProcmgrAbsent bool
}

func (s *testUpgradeSuite) TestUpgrade() {
	vm := s.Env().RemoteHost

	// install previous version
	s.installAndTestPreviousAgentVersion(vm, s.previousAgentPackge)
	if s.expectProcmgrAbsent {
		s.requireProcmgrAbsent()
	}

	// simulate upgrading from a version that didn't have the runtime-security.d directory
	// to ensure upgrade places new config files.
	configRoot, err := windowsAgent.GetConfigRootFromRegistry(vm)
	s.Require().NoError(err)
	path := filepath.Join(configRoot, "runtime-security.d")
	if _, err = vm.Lstat(path); err == nil {
		err = vm.RemoveAll(path)
		s.Require().NoError(err)
	}

	// upgrade to the new version
	if !s.Run("upgrade to "+s.AgentPackage.AgentVersion(), func() {
		_, err := s.InstallAgent(vm,
			windowsAgent.WithPackage(s.AgentPackage),
			windowsAgent.WithInstallLogFile(filepath.Join(s.SessionOutputDir(), "upgrade.log")),
		)
		s.Require().NoError(err, "should upgrade to agent %s", s.AgentPackage.AgentVersion())
	}) {
		s.Require().FailNow("stopping test after a required assertion or subtest failed")
	}

	// dd-procmgr-service runs as LocalSystem, so it stays enabled even when the upgrade
	// does not provide DDAGENTUSER_PASSWORD. Local accounts already behaved this way
	// because the installer generates a password for the default ddagentuser.
	s.Run("process manager stays enabled for a local account", func() {
		config, err := windowsCommon.GetServiceConfig(vm, "dd-procmgr-service")
		s.Require().NoError(err)
		s.Assert().Equal(windowsCommon.SERVICE_DEMAND_START, config.StartType,
			"dd-procmgr-service must stay enabled for local accounts")
	})

	// run tests
	t := s.newTester(vm)
	if !t.TestInstallExpectations(s.T()) {
		s.Require().FailNow("stopping test after a required assertion or subtest failed")
	}

	s.uninstallAgentAndRunUninstallTests(t)
}

func TestUpgradeWithSecretAPIKey(t *testing.T) {
	Run(t, &testUpgradeWithSecretAPIKeySuite{})
}

type testUpgradeWithSecretAPIKeySuite struct {
	baseAgentMSISuite
}

func (s *testUpgradeWithSecretAPIKeySuite) TestUpgradePreservesSecretAPIKey() {
	vm := s.Env().RemoteHost
	s.installAndTestLastStable(vm)

	configRoot, err := windowsAgent.GetConfigRootFromRegistry(vm)
	s.Require().NoError(err)
	config, err := s.readAgentConfig(vm)
	s.Require().NoError(err)
	// No secret backend is needed: this tests the MSI preserving the reference on disk.
	const apiKeyReference = "ENC[msi-upgrade-test;api_key]"
	config["api_key"] = apiKeyReference
	s.Require().NoError(s.writeYamlConfig(vm, filepath.Join(configRoot, "datadog.yaml"), config))

	versionBefore, err := windowsAgent.GetDatadogProductVersion(vm)
	s.Require().NoError(err)
	// Deliberately omit APIKEY so the MSI imports it from the existing YAML.
	_, err = s.InstallAgent(vm,
		windowsAgent.WithPackage(s.AgentPackage),
		windowsAgent.WithInstallLogFile(filepath.Join(s.SessionOutputDir(), "upgrade.log")),
	)
	s.Require().NoError(err, "should upgrade without an API key override")

	versionAfter, err := windowsAgent.GetDatadogProductVersion(vm)
	s.Require().NoError(err)
	s.Require().NotEqual(versionBefore, versionAfter, "should perform a real upgrade")
	config, err = s.readAgentConfig(vm)
	s.Require().NoError(err)
	s.Require().Equal(apiKeyReference, config["api_key"], "upgrade must preserve the complete secret reference")
	windowsCommon.AssertServiceState(s.T(), vm, "datadogagent", "Running")

	s.uninstallAgentAndRunUninstallTests(s.newTester(vm))
}

// Windows MSI first included procmgr in 7.80.0 (PR #49719, commit 48038ecbf7b).
// Pin a preceding 7.x release so this scenario does not change with last stable.
func packageBeforeProcmgr(t *testing.T) *windowsAgent.Package {
	t.Helper()
	pkg := &windowsAgent.Package{Version: "7.79.0-1", Arch: "x86_64"}
	var err error
	pkg.URL, err = windowsAgent.GetStableMSIURL(pkg.Version, pkg.Arch, "")
	require.NoError(t, err, "should resolve the MSI from before procmgr was packaged")
	return pkg
}

func TestUpgradeFromBeforeProcmgr(t *testing.T) {
	s := &testUpgradeFromBeforeProcmgrSuite{}
	s.previousAgentPackge = packageBeforeProcmgr(t)
	s.expectProcmgrAbsent = true
	Run(t, s)
}

type testUpgradeFromBeforeProcmgrSuite struct {
	testUpgradeSuite
}

func TestUpgradeRollbackFromBeforeProcmgr(t *testing.T) {
	s := &testUpgradeRollbackFromBeforeProcmgrSuite{}
	s.previousAgentPackage = packageBeforeProcmgr(t)
	s.expectProcmgrAbsent = true
	Run(t, s)
}

type testUpgradeRollbackFromBeforeProcmgrSuite struct {
	testUpgradeRollbackSuite
}

func (s *baseAgentMSISuite) requireProcmgrAbsent() {
	s.T().Helper()
	exists, err := windowsCommon.RegistryKeyExists(s.Env().RemoteHost,
		`HKLM:\SYSTEM\CurrentControlSet\Services\dd-procmgr-service`)
	s.Require().NoError(err)
	s.Require().False(exists, "procmgr must not be installed in the pre-procmgr version")
}

// TestUpgradeFromLatest tests upgrading the agent from the current version to the upgrade-test version
func TestUpgradeFromLatest(t *testing.T) {
	s := &testUpgradeFromLatestSuite{}
	upgradeAgentPackge, err := windowsAgent.GetUpgradeTestPackageFromEnv()
	require.NoError(t, err, "should get last stable agent package from env")
	s.upgradeAgentPackge = upgradeAgentPackge
	Run(t, s)
}

type testUpgradeFromLatestSuite struct {
	baseAgentMSISuite
	upgradeAgentPackge *windowsAgent.Package
}

func (s *testUpgradeFromLatestSuite) TestUpgradeFromLatest() {
	vm := s.Env().RemoteHost

	// install current version
	if !s.Run("install "+s.AgentPackage.AgentVersion(), func() {
		_, err := s.InstallAgent(vm,
			windowsAgent.WithPackage(s.AgentPackage),
			windowsAgent.WithInstallLogFile(filepath.Join(s.SessionOutputDir(), "install.log")),
			windowsAgent.WithValidAPIKey(),
		)
		s.Require().NoError(err, "Agent should be %s", s.AgentPackage.AgentVersion())
	}) {
		s.Require().FailNow("stopping test after a required assertion or subtest failed")
	}

	productVersionPre, err := windowsAgent.GetDatadogProductVersion(vm)
	s.Require().NoError(err, "should get product version")

	// upgrade to test agent
	if !s.Run("upgrade to "+s.upgradeAgentPackge.AgentVersion(), func() {
		_, err := s.InstallAgent(vm,
			windowsAgent.WithPackage(s.upgradeAgentPackge),
			windowsAgent.WithInstallLogFile(filepath.Join(s.SessionOutputDir(), "upgrade.log")),
			windowsAgent.WithValidAPIKey(),
		)
		s.Require().NoError(err, "should upgrade to agent %s", s.upgradeAgentPackge.AgentVersion())
	}) {
		s.Require().FailNow("stopping test after a required assertion or subtest failed")
	}

	// run tests
	testerOptions := []TesterOption{
		WithAgentPackage(s.upgradeAgentPackge),
	}
	t, err := NewTester(s, vm, testerOptions...)
	s.Require().NoError(err, "should create tester")
	if !t.TestInstallExpectations(s.T()) {
		s.Require().FailNow("stopping test after a required assertion or subtest failed")
	}

	// Get Display Version
	productVersionPost, err := windowsAgent.GetDatadogProductVersion(vm)
	s.Require().NoError(err, "should get product version")

	// check that version is different post upgrade
	assert.NotEqual(s.T(), productVersionPre, productVersionPost, "product version should be different after upgrade")

	s.uninstallAgentAndRunUninstallTests(t)

}

func TestUpgradeRollback(t *testing.T) {
	s := &testUpgradeRollbackSuite{}
	Run(t, s)
}

type testUpgradeRollbackSuite struct {
	baseAgentMSISuite
	previousAgentPackage *windowsAgent.Package
	expectProcmgrAbsent  bool
}

// TC-INS-002
func (s *testUpgradeRollbackSuite) TestUpgradeRollback() {
	vm := s.Env().RemoteHost

	// install previous version
	previousAgentPackage := s.previousAgentPackage
	if previousAgentPackage == nil {
		previousAgentPackage = s.installAndTestLastStable(vm)
	} else {
		s.installAndTestPreviousAgentVersion(vm, previousAgentPackage)
	}
	if s.expectProcmgrAbsent {
		s.requireProcmgrAbsent()
	}
	originalStartup := s.captureProtectedServiceStartup()

	// upgrade to the new version, but intentionally fail
	if !s.Run(fmt.Sprintf("upgrade to %s with rollback", s.AgentPackage.AgentVersion()), func() {
		_, err := s.InstallAgent(vm,
			windowsAgent.WithPackage(s.AgentPackage),
			windowsAgent.WithWixFailWhenDeferred(),
			windowsAgent.WithInstallLogFile(filepath.Join(s.SessionOutputDir(), "upgrade.log")),
		)
		s.Require().Error(err, "should fail to install agent %s", s.AgentPackage.AgentVersion())
	}) {
		s.Require().FailNow("stopping test after a required assertion or subtest failed")
	}

	// Check before the manual start below: it must not hide a service left disabled.
	s.assertProtectedServiceStartup(originalStartup)
	if s.expectProcmgrAbsent {
		s.requireProcmgrAbsent()
	}

	// TODO: we shouldn't have to start the agent manually after rollback
	//       but the kitchen tests did too.
	err := windowsCommon.StartService(vm, "DatadogAgent")
	s.Require().NoError(err, "agent service should start after rollback")

	// the previous version should be functional
	RequireAgentVersionRunningWithNoErrors(s.T(), s.NewTestClientForHost(vm), previousAgentPackage.AgentVersion())

	// Ensure services are still installed
	// NOTE: will need to update this if we add or remove services
	_, err = windowsCommon.GetServiceConfigMap(vm, servicetest.ExpectedInstalledServices())
	s.Assert().NoError(err, "services should still be installed")

	s.uninstallAgent()
}

// TestInstallerPackageRollback verifies that the MSI rollback custom action restores the
// Agent installer package after a failed upgrade or uninstall, while a successful upgrade
// keeps the new MSI cached.
//
// TODO(WINA-2382): Once scheduled E2E runs use a recent nightly as the previous version,
// merge these assertions into TestUpgradeRollback and remove this dedicated test. Until
// then, TestUpgradeRollback starts from a last-stable MSI that lacks this PR's rollback action.
func TestInstallerPackageRollback(t *testing.T) {
	upgradeAgentPackage, err := windowsAgent.GetUpgradeTestPackageFromEnv()
	require.NoError(t, err, "should get upgrade-test package")
	Run(t, &testInstallerPackageRollbackSuite{upgradeAgentPackage: upgradeAgentPackage})
}

type testInstallerPackageRollbackSuite struct {
	baseAgentMSISuite
	upgradeAgentPackage *windowsAgent.Package
}

func (s *testInstallerPackageRollbackSuite) TestInstallerPackageRollback() {
	vm := s.Env().RemoteHost

	// Install the current build first so the MSI being removed by the failed upgrade
	// contains this branch's rollback action.
	_, err := s.InstallAgent(vm,
		windowsAgent.WithPackage(s.AgentPackage),
		windowsAgent.WithInstallLogFile(filepath.Join(s.SessionOutputDir(), "install.log")),
		windowsAgent.WithValidAPIKey(),
	)
	s.Require().NoError(err, "should install current agent %s", s.AgentPackage.AgentVersion())

	installPath, err := windowsAgent.GetInstallPathFromRegistry(vm)
	s.Require().NoError(err, "should get install path")
	configRoot, err := windowsAgent.GetConfigRootFromRegistry(vm)
	s.Require().NoError(err, "should get config root")
	beforeFailedUpgrade, err := getInstallerStatusSnapshot(vm, installPath, configRoot)
	s.Require().NoError(err, "should capture installer state before failed upgrade")
	s.Require().Equal(beforeFailedUpgrade.StableTarget, beforeFailedUpgrade.PackageVersion)
	s.Require().Equal("stable", beforeFailedUpgrade.ExperimentTarget, "experiment link should target the stable link")
	s.Require().Empty(beforeFailedUpgrade.ExperimentVersion, "no Agent experiment should be active")
	assertInstallerVersionDirectory(s.T(), vm, configRoot, beforeFailedUpgrade.StableTarget, true)

	productVersionBeforeUpgrade, err := windowsAgent.GetDatadogProductVersion(vm)
	s.Require().NoError(err, "should read product version before failed upgrade")
	if _, err = s.InstallAgent(vm,
		windowsAgent.WithPackage(s.upgradeAgentPackage),
		windowsAgent.WithWixFailWhenDeferred(),
		windowsAgent.WithInstallLogFile(filepath.Join(s.SessionOutputDir(), "upgrade-rollback.log")),
	); err == nil {
		s.Require().Fail("upgrade should fail and roll back")
	}

	upgradeRollbackLog, err := readMSILog(filepath.Join(s.SessionOutputDir(), "upgrade-rollback.log"))
	s.Require().NoError(err, "should read failed-upgrade MSI log")
	s.Assert().Regexp(`Calling custom action AgentCustomActions!Datadog\.AgentCustomActions\.CustomActions\.SetupInstaller(\r?\n|$)`, upgradeRollbackLog, "new MSI installer setup should run before rollback")
	s.Assert().Contains(upgradeRollbackLog, "Calling custom action AgentCustomActions!Datadog.AgentCustomActions.CustomActions.SetupInstallerRollback", "rollback action should run for the removed MSI")

	productVersionAfterUpgrade, err := windowsAgent.GetDatadogProductVersion(vm)
	s.Require().NoError(err, "should read product version after failed upgrade rollback")
	s.Assert().Equal(productVersionBeforeUpgrade, productVersionAfterUpgrade, "failed upgrade should restore the prior MSI")
	afterFailedUpgrade, err := getInstallerStatusSnapshot(vm, installPath, configRoot)
	s.Require().NoError(err, "should read installer state after failed upgrade rollback")
	s.Assert().Equal(beforeFailedUpgrade, afterFailedUpgrade, "failed upgrade should restore the previous Agent package")
	assertInstallerVersionDirectory(s.T(), vm, configRoot, beforeFailedUpgrade.StableTarget, true)

	// MSI rollback does not restart Agent services; verify the restored files are usable.
	s.Require().NoError(windowsCommon.StartService(vm, "DatadogAgent"), "Agent service should start after rollback")
	RequireAgentVersionRunningWithNoErrors(s.T(), s.NewTestClientForHost(vm), s.AgentPackage.AgentVersion())

	// A successful upgrade should leave the upgrade-test MSI in the stable package.
	_, err = s.InstallAgent(vm,
		windowsAgent.WithPackage(s.upgradeAgentPackage),
		windowsAgent.WithInstallLogFile(filepath.Join(s.SessionOutputDir(), "upgrade-success.log")),
		windowsAgent.WithValidAPIKey(),
	)
	s.Require().NoError(err, "should upgrade to upgrade-test agent %s", s.upgradeAgentPackage.AgentVersion())
	successfulUpgradeLog, err := readMSILog(filepath.Join(s.SessionOutputDir(), "upgrade-success.log"))
	s.Require().NoError(err, "should read successful-upgrade MSI log")
	s.Assert().NotContains(successfulUpgradeLog, "Calling custom action AgentCustomActions!Datadog.AgentCustomActions.CustomActions.SetupInstallerRollback", "rollback action must not run during a successful upgrade")
	afterSuccessfulUpgrade, err := getInstallerStatusSnapshot(vm, installPath, configRoot)
	s.Require().NoError(err, "should read installer state after successful upgrade")
	s.Assert().Equal(afterSuccessfulUpgrade.StableTarget, afterSuccessfulUpgrade.PackageVersion, "stable target should match the registered package version")
	s.Assert().Equal("stable", afterSuccessfulUpgrade.ExperimentTarget, "experiment link should target the stable link")
	s.Assert().Empty(afterSuccessfulUpgrade.ExperimentVersion, "no Agent experiment should be active")
	s.Assert().NotEqual(beforeFailedUpgrade.StableMSIHash, afterSuccessfulUpgrade.StableMSIHash, "successful upgrade should cache the upgrade-test MSI")
	assertInstallerVersionDirectory(s.T(), vm, configRoot, afterSuccessfulUpgrade.StableTarget, true)

	// A failed full uninstall runs purge before rollback. Verify the purge action
	// actually ran so this checks restoration after the repository was removed.
	productVersionBeforeUninstall, err := windowsAgent.GetDatadogProductVersion(vm)
	s.Require().NoError(err, "should read product version before uninstall rollback")
	productCode, err := windowsAgent.GetDatadogAgentProductCode(vm)
	s.Require().NoError(err, "should get product code before uninstall rollback")
	uninstallLog := filepath.Join(s.SessionOutputDir(), "uninstall-rollback.log")
	err = s.runAuditedMSIOperation("uninstall", func() error {
		return windowsCommon.UninstallMSI(vm, productCode, "WIXFAILWHENDEFERRED=1", uninstallLog)
	})
	s.Require().Error(err, "uninstall should fail and roll back")
	uninstallLogContents, err := readMSILog(uninstallLog)
	s.Require().NoError(err, "should read uninstall log")
	s.Assert().Contains(uninstallLogContents, "Running datadog-installer purge", "purge should run before uninstall rollback")

	productVersionAfterUninstall, err := windowsAgent.GetDatadogProductVersion(vm)
	s.Require().NoError(err, "Agent MSI should remain registered after uninstall rollback")
	s.Assert().Equal(productVersionBeforeUninstall, productVersionAfterUninstall, "failed uninstall should restore the removed MSI")
	afterFailedUninstall, err := getInstallerStatusSnapshot(vm, installPath, configRoot)
	s.Require().NoError(err, "should read installer state after failed uninstall rollback")
	s.Assert().Equal(afterSuccessfulUpgrade, afterFailedUninstall, "failed uninstall should restore the Agent package")
	assertInstallerVersionDirectory(s.T(), vm, configRoot, afterSuccessfulUpgrade.StableTarget, true)

	s.uninstallAgent()
}

// installerStatusSnapshot is the Agent package state visible from installer status and
// the package repository. A cached MSI hash distinguishes builds with the same package version.
type installerStatusSnapshot struct {
	StableTarget           string
	ExperimentTarget       string
	PackageVersion         string
	ExperimentVersion      string
	InstallerBinaryVersion string
	StableMSIHash          string
}

func getInstallerStatusSnapshot(host *components.RemoteHost, installPath, configRoot string) (installerStatusSnapshot, error) {
	installerPath := filepath.Join(installPath, "bin", "datadog-installer.exe")
	statusOutput, err := host.Execute(fmt.Sprintf("& '%s' status --json", installerPath))
	if err != nil {
		return installerStatusSnapshot{}, err
	}
	var status daemon.InstallerStatus
	if err := json.Unmarshal([]byte(statusOutput), &status); err != nil {
		return installerStatusSnapshot{}, fmt.Errorf("could not parse installer status JSON: %w; output: %s", err, statusOutput)
	}
	packageStatus, ok := status.Packages.States["datadog-agent"]
	if !ok {
		return installerStatusSnapshot{}, fmt.Errorf("installer status has no datadog-agent package: %s", statusOutput)
	}
	snapshot := installerStatusSnapshot{
		PackageVersion:         packageStatus.Stable,
		ExperimentVersion:      packageStatus.Experiment,
		InstallerBinaryVersion: status.Version,
	}

	stablePath := filepath.Join(configRoot, "Installer", "packages", "datadog-agent", "stable")
	target, err := host.Execute(fmt.Sprintf("(Get-Item -Force -LiteralPath '%s').Target", stablePath))
	if err != nil {
		return installerStatusSnapshot{}, err
	}
	snapshot.StableTarget = windowsPathBase(target)
	experimentPath := filepath.Join(configRoot, "Installer", "packages", "datadog-agent", "experiment")
	experimentTarget, err := host.Execute(fmt.Sprintf("(Get-Item -Force -LiteralPath '%s').Target", experimentPath))
	if err != nil {
		return snapshot, err
	}
	snapshot.ExperimentTarget = windowsPathBase(experimentTarget)
	if snapshot.StableTarget == "" || snapshot.StableTarget == "." || snapshot.StableTarget == string(filepath.Separator) {
		return installerStatusSnapshot{}, fmt.Errorf("could not read stable installer target from %s", stablePath)
	}
	if snapshot.ExperimentTarget == "" || snapshot.ExperimentTarget == "." || snapshot.ExperimentTarget == string(filepath.Separator) {
		return installerStatusSnapshot{}, fmt.Errorf("could not read experiment installer target from %s", experimentPath)
	}
	hash, err := host.Execute(fmt.Sprintf("(Get-ChildItem -LiteralPath '%s' -Filter *.msi | Select-Object -First 1 | Get-FileHash -Algorithm SHA256).Hash", stablePath))
	if err != nil {
		return installerStatusSnapshot{}, err
	}
	snapshot.StableMSIHash = strings.TrimSpace(hash)
	if snapshot.StableMSIHash == "" {
		return installerStatusSnapshot{}, fmt.Errorf("could not find the cached MSI in %s", stablePath)
	}
	return snapshot, nil
}

func windowsPathBase(value string) string {
	value = strings.TrimRight(strings.TrimSpace(value), `\/`)
	if separator := strings.LastIndexAny(value, `\/`); separator >= 0 {
		return value[separator+1:]
	}
	return value
}

func assertInstallerVersionDirectory(t *testing.T, host *components.RemoteHost, configRoot, version string, exists bool) {
	t.Helper()
	versionPath := filepath.Join(configRoot, "Installer", "packages", "datadog-agent", version)
	output, err := host.Execute(fmt.Sprintf("Test-Path -LiteralPath '%s'", versionPath))
	require.NoError(t, err, "should check installer version directory %s", versionPath)
	assert.Equal(t, strings.ToLower(strconv.FormatBool(exists)), strings.ToLower(strings.TrimSpace(output)), "unexpected existence of installer version directory %s", versionPath)
}

// TestUpgradeRollbackWithoutCWS tests that when upgrading the agent from X.51 to CURRENT_AGENT_VERSION
// rolls back, that the ddprocmon service is not installed.
func TestUpgradeRollbackWithoutCWS(t *testing.T) {
	s := &testUpgradeRollbackWithoutCWSSuite{}
	Run(t, s)
}

type testUpgradeRollbackWithoutCWSSuite struct {
	baseAgentMSISuite
	previousAgentPackage *windowsAgent.Package
}

func (s *testUpgradeRollbackWithoutCWSSuite) SetupSuite() {
	if setupSuite, ok := any(&s.baseAgentMSISuite).(suite.SetupAllSuite); ok {
		setupSuite.SetupSuite()
	}

	// CWS was GA in X.52, so start by installing X.51
	// match X to the major version from CURRENT_AGENT_VERSION
	var err error
	majorVersion, _, _ := strings.Cut(s.AgentPackage.Version, ".")
	s.previousAgentPackage = &windowsAgent.Package{
		Version: majorVersion + ".51.0-1",
		Arch:    "x86_64",
	}
	s.previousAgentPackage.URL, err = windowsAgent.GetStableMSIURL(s.previousAgentPackage.Version, s.previousAgentPackage.Arch, "")
	s.Require().NoError(err, "should get stable agent package URL")
}

func (s *testUpgradeRollbackWithoutCWSSuite) TestUpgradeRollbackWithoutCWS() {
	vm := s.Env().RemoteHost

	// install previous version
	s.installAndTestPreviousAgentVersion(vm, s.previousAgentPackage)
	originalStartup := s.captureProtectedServiceStartup()

	// upgrade to the new version, but intentionally fail
	if !s.Run(fmt.Sprintf("upgrade to %s with rollback", s.AgentPackage.AgentVersion()), func() {
		_, err := s.InstallAgent(vm,
			windowsAgent.WithPackage(s.AgentPackage),
			windowsAgent.WithWixFailWhenDeferred(),
			windowsAgent.WithInstallLogFile(filepath.Join(s.SessionOutputDir(), "upgrade.log")),
		)
		s.Require().Error(err, "should fail to install agent %s", s.AgentPackage.AgentVersion())
	}) {
		s.Require().FailNow("stopping test after a required assertion or subtest failed")
	}

	s.assertProtectedServiceStartup(originalStartup)

	// TODO: we shouldn't have to start the agent manually after rollback
	//       but the kitchen tests did too.
	err := windowsCommon.StartService(vm, "DatadogAgent")
	s.Require().NoError(err, "agent service should start after rollback")

	// the previous version should be functional
	RequireAgentVersionRunningWithNoErrors(s.T(), s.NewTestClientForHost(vm), s.previousAgentPackage.AgentVersion())

	// Ensure CWS services are not installed, but other services are
	cwsServices := []string{
		"ddprocmon",
		"datadog-security-agent",
	}
	// NOTE: will need to update this if we add or remove services
	expectedServices := servicetest.ExpectedInstalledServices()
	expectedServices = slices.DeleteFunc(expectedServices, func(s string) bool {
		return slices.Contains(cwsServices, s)
	})
	_, err = windowsCommon.GetServiceConfigMap(vm, expectedServices)
	s.Assert().NoError(err, "services should still be installed")
	for _, service := range cwsServices {
		_, err = windowsCommon.GetServiceConfig(vm, service)
		s.Assert().Error(err, "service %s should not be installed", service)
	}

	s.uninstallAgent()
}

func TestUpgradeChangeUser(t *testing.T) {
	s := &testUpgradeChangeUserSuite{}
	Run(t, s)
}

type testUpgradeChangeUserSuite struct {
	baseAgentMSISuite
}

func (s *testUpgradeChangeUserSuite) TestUpgradeChangeUser() {
	host := s.Env().RemoteHost

	oldUserName := windowsAgent.DefaultAgentUserName
	newUserName := "newagentuser"
	s.Require().NotEqual(oldUserName, newUserName, "new user name should be different from the default")

	// install previous version with defaults
	s.installAndTestLastStable(host)

	// upgrade to the new version
	if !s.Run("upgrade to "+s.AgentPackage.AgentVersion(), func() {
		_, err := s.InstallAgent(host,
			windowsAgent.WithPackage(s.AgentPackage),
			windowsAgent.WithInstallLogFile(filepath.Join(s.SessionOutputDir(), "upgrade.log")),
			windowsAgent.WithAgentUser(newUserName),
		)
		s.Require().NoError(err, "should upgrade to agent %s", s.AgentPackage.AgentVersion())
	}) {
		s.Require().FailNow("stopping test after a required assertion or subtest failed")
	}

	// run tests, checking for new user
	t := s.newTester(host,
		WithExpectedAgentUserName(newUserName),
	)
	if !t.TestInstallExpectations(s.T()) {
		s.Require().FailNow("stopping test after a required assertion or subtest failed")
	}

	// old user shouldn't be deleted, so Identity should still exist
	oldUserIdentity, err := windowsCommon.GetIdentityForUser(host, oldUserName)
	s.Require().NoError(err)

	s.Run("removes file and registry permissions for old user", func() {
		installPath, err := windowsAgent.GetInstallPathFromRegistry(host)
		s.Require().NoError(err)
		configRoot, err := windowsAgent.GetConfigRootFromRegistry(host)
		s.Require().NoError(err)
		paths := []string{
			configRoot,
			filepath.Join(installPath, "embedded3"),
			windowsAgent.RegistryKeyPath,
		}

		// oldUserIdentity should not have permissions on the paths
		for _, path := range paths {
			out, err := windowsCommon.GetSecurityInfoForPath(host, path)
			s.Require().NoError(err)
			s.Assert().Empty(windowsCommon.FilterRulesForIdentity(out.Access, oldUserIdentity),
				"%s should not have permissions on %s", oldUserIdentity, path)
		}
	})
	s.Run("removes service permissions for old user", func() {
		// services should not have permissions for the old user
		serviceConfigs, err := windowsCommon.GetServiceConfigMap(host, servicetest.ExpectedInstalledServices())
		s.Require().NoError(err)
		for _, serviceName := range servicetest.ExpectedInstalledServices() {
			conf := serviceConfigs[serviceName]
			if windowsCommon.IsKernelModeServiceType(conf.ServiceType) {
				// we don't modify kernel mode services
				continue
			}
			out, err := windowsCommon.GetServiceSecurityInfo(host, serviceName)
			s.Require().NoError(err)
			s.Assert().Empty(windowsCommon.FilterRulesForIdentity(out.Access, oldUserIdentity),
				"%s should not have permissions on %s", oldUserIdentity, serviceName)
		}
	})

	s.uninstallAgentAndRunUninstallTests(t)
}

// TestUpgradeStoredUserNotServiceUser tests that an upgrade without DDAGENTUSER_NAME stops, and changes
// neither account, when the account recorded in the registry is not the account the Agent service runs as.
func TestUpgradeStoredUserNotServiceUser(t *testing.T) {
	s := &testUpgradeStoredUserNotServiceUserSuite{}
	Run(t, s)
}

type testUpgradeStoredUserNotServiceUserSuite struct {
	baseAgentMSISuite
}

func (s *testUpgradeStoredUserNotServiceUserSuite) TestUpgradeStoredUserNotServiceUser() {
	host := s.Env().RemoteHost
	otherUserName := "otheragentuser"

	previousAgentPackage := s.installAndTestLastStable(host)

	_, err := host.Execute(fmt.Sprintf(`New-LocalUser -Name '%s' -Password (ConvertTo-SecureString 'Dd1!%s' -AsPlainText -Force)`, otherUserName, rand.Text()))
	s.Require().NoError(err, "should create %s", otherUserName)
	s.T().Cleanup(func() {
		_ = windowsCommon.RemoveLocalUser(host, otherUserName)
	})
	passwordLastSet := func() string {
		out, err := host.Execute(fmt.Sprintf(`(Get-LocalUser -Name '%s').PasswordLastSet.ToFileTimeUtc()`, otherUserName))
		s.Require().NoError(err)
		return strings.TrimSpace(out)
	}
	otherPasswordLastSet := passwordLastSet()
	serviceBefore, err := windowsCommon.GetServiceConfig(host, "datadogagent")
	s.Require().NoError(err)

	err = windowsCommon.SetTypedRegistryValue(host, windowsAgent.RegistryKeyPath, "installedUser", otherUserName, "String")
	s.Require().NoError(err)

	logFile := filepath.Join(s.SessionOutputDir(), "upgrade.log")
	_, err = s.InstallAgent(host,
		windowsAgent.WithPackage(s.AgentPackage),
		windowsAgent.WithInstallLogFile(logFile),
	)
	s.Require().Error(err, "upgrade without DDAGENTUSER_NAME should fail")

	s.Run("reports the accounts to choose from", func() {
		contents, err := os.ReadFile(logFile)
		s.Require().NoError(err)
		contents, err = windowsCommon.ConvertUTF16ToUTF8(contents)
		s.Require().NoError(err)
		// Not assert.Contains, it prints the whole log on failure
		s.Assert().True(strings.Contains(string(contents), "recorded by the previous installation is not the account the Datadog Agent service runs as"),
			"the log should report the account mismatch")
	})

	s.Run("changes neither account", func() {
		serviceAfter, err := windowsCommon.GetServiceConfig(host, "datadogagent")
		s.Require().NoError(err)
		s.Assert().Equal(serviceBefore.UserSID, serviceAfter.UserSID, "service account should not change")
		s.Assert().Equal(otherPasswordLastSet, passwordLastSet(), "%s password should not be reset", otherUserName)
	})

	RequireAgentVersionRunningWithNoErrors(s.T(), s.NewTestClientForHost(host), previousAgentPackage.AgentVersion())

	err = windowsCommon.SetTypedRegistryValue(host, windowsAgent.RegistryKeyPath, "installedUser", windowsAgent.DefaultAgentUserName, "String")
	s.Require().NoError(err)
	s.uninstallAgent()
}

// TestUpgradeFromV5 tests upgrading from Agent 5 to CURRENT_AGENT_VERSION
func TestUpgradeFromV5(t *testing.T) {
	var err error
	s := &testUpgradeFromV5Suite{}
	// last stable agent 5
	s.agent5Package = &windowsAgent.Package{
		Version: "5.32.8-1",
	}
	s.agent5Package.URL, err = windowsAgent.GetStableMSIURL(s.agent5Package.Version, "x86_64", "")
	require.NoError(t, err)
	Run(t, s)
}

type testUpgradeFromV5Suite struct {
	baseAgentMSISuite
	agent5Package *windowsAgent.Package
}

func (s *testUpgradeFromV5Suite) TestUpgrade5() {
	host := s.Env().RemoteHost

	// agent 5
	s.installAgent5()

	// upgrade to the new version
	if !s.Run("upgrade to "+s.AgentPackage.AgentVersion(), func() {
		_, err := s.InstallAgent(host,
			windowsAgent.WithPackage(s.AgentPackage),
			windowsAgent.WithInstallLogFile(filepath.Join(s.SessionOutputDir(), "upgrade.log")),
		)
		s.Require().NoError(err, "should upgrade to agent %s", s.AgentPackage.AgentVersion())
	}) {
		s.Require().FailNow("stopping test after a required assertion or subtest failed")
	}

	// migrate config and verify agent is running
	s.migrateAgent5Config()
	err := windowsCommon.RestartService(host, "DatadogAgent")
	s.Require().NoError(err, "should restart agent service")
	RequireAgentVersionRunningWithNoErrors(s.T(), s.NewTestClientForHost(host), s.AgentPackage.AgentVersion())

	// TODO: The import command creates datadog.yaml so it has Owner:Administrator Group:None,
	//       and the permissions tests expect Owner:SYSTEM Group:System
	s.cleanupOnSuccessInDevMode()
}

func (s *testUpgradeFromV5Suite) installAgent5() {
	host := s.Env().RemoteHost
	agentPackage := s.agent5Package

	logFile := filepath.Join(s.SessionOutputDir(), "install-agent5.log")
	_, err := s.InstallAgent(host,
		windowsAgent.WithPackage(agentPackage),
		windowsAgent.WithValidAPIKey(),
		windowsAgent.WithInstallLogFile(logFile),
	)
	s.Require().NoError(err, "should install agent 5")

	// get agent info
	// in loop because the agent may not be ready immediately after install/start
	installPath := windowsAgent.DefaultInstallPath
	s.Assert().EventuallyWithT(func(t *assert.CollectT) {
		cmd := fmt.Sprintf(`& "%s\embedded\python.exe" "%s\agent\agent.py" info`, installPath, installPath)
		out, err := host.Execute(cmd)
		require.NoError(t, err, "should get agent info")
		s.T().Logf("Agent 5 info:\n%s", out)
		assert.Contains(t, out, agentPackage.AgentVersion(), "info should have agent 5 version")
	}, 5*time.Minute, 5*time.Second, "should get agent 5 info")

	confPath := `C:\ProgramData\Datadog\datadog.conf`
	exists, err := host.FileExists(confPath)
	s.Require().NoError(err, "should check if datadog.conf exists")
	s.Assert().True(exists, "datadog.conf should exist")

	if s.T().Failed() {
		s.Require().FailNow("stopping test after a required assertion or subtest failed")
	}
}

func (s *testUpgradeFromV5Suite) migrateAgent5Config() {
	host := s.Env().RemoteHost

	installPath := windowsAgent.DefaultInstallPath
	configRoot := windowsAgent.DefaultConfigRoot
	cmd := fmt.Sprintf(`& "%s\bin\agent.exe" import "%s" "%s" --force`, installPath, configRoot, configRoot)
	out, err := host.Execute(cmd)
	s.Require().NoError(err, "should migrate agent 5 config")
	s.T().Logf("Migrate agent 5 config:\n%s", out)
	s.Require().Contains(out, "Success: imported the contents of", "migrate agent 5 config should succeed")
}

// TestUpgradeFromV6 tests upgrading from Agent 6 to CURRENT_AGENT_VERSION
func TestUpgradeFromV6(t *testing.T) {
	var err error
	s := &testUpgradeSuite{}
	s.previousAgentPackge = &windowsAgent.Package{
		Version: "6.53.0-1",
		Arch:    "x86_64",
	}
	s.previousAgentPackge.URL, err = windowsAgent.GetStableMSIURL(s.previousAgentPackge.Version, s.previousAgentPackge.Arch, "")
	require.NoError(t, err)
	Run(t, s)
}

// User-mode services protected during removal. Driver start modes are managed separately.
var protectedServiceNames = []string{
	"datadogagent", "dd-procmgr-service", "Datadog Installer",
	"datadog-trace-agent", "datadog-process-agent", "datadog-system-probe",
	"datadog-security-agent", "datadog-agent-action",
}

// protectedServiceStartup records only startup configuration, not running state.
// Rollback does not promise to restart services.
type protectedServiceStartup struct {
	startType        int
	delayedAutoStart string
}

func (s *baseAgentMSISuite) captureProtectedServiceStartup() map[string]protectedServiceStartup {
	vm := s.Env().RemoteHost
	settings := make(map[string]protectedServiceStartup)
	for _, name := range protectedServiceNames {
		registryPath := `HKLM:\SYSTEM\CurrentControlSet\Services\` + name
		exists, err := windowsCommon.RegistryKeyExists(vm, registryPath)
		s.Require().NoError(err)
		if !exists {
			continue // Older Agent packages do not contain every service.
		}
		config, err := windowsCommon.GetServiceConfig(vm, name)
		s.Require().NoError(err)
		setting := protectedServiceStartup{startType: config.StartType}
		if name == "datadogagent" {
			setting.delayedAutoStart, err = windowsCommon.GetRegistryValue(vm, registryPath, "DelayedAutoStart")
			s.Require().NoError(err)
		}
		settings[name] = setting
	}
	return settings
}

func (s *baseAgentMSISuite) assertProtectedServiceStartup(expected map[string]protectedServiceStartup) {
	actual := s.captureProtectedServiceStartup()
	// Equality also checks that a service introduced by the failed upgrade was removed.
	s.Assert().Equal(expected, actual, "rollback must restore original service startup settings before manual start")
}
