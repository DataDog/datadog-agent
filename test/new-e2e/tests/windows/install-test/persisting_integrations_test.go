// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package installtest

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	windowsCommon "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common"
	windowsAgent "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common/agent"
	servicetest "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/install-test/service-test"

	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	thirdPartyIntegration = "datadog-ping==1.0.2"
	pipPackage            = "grpcio==1.80.0"
)

// installerStatusSnapshot is the Agent package state visible from installer status and
// the package repository. The upgrade-test MSI can embed the same package version as
// the current MSI, so the cached MSI hash is what tells the two builds apart.
type installerStatusSnapshot struct {
	StableTarget           string
	PackageVersion         string
	InstallerBinaryVersion string
	StableMSIHash          string
}

func getInstallerStatusSnapshot(host *components.RemoteHost, installPath, configRoot string) (installerStatusSnapshot, error) {
	installerPath := filepath.Join(installPath, "bin", "datadog-installer.exe")
	status, err := host.Execute(fmt.Sprintf("& '%s' status", installerPath))
	if err != nil {
		return installerStatusSnapshot{}, err
	}

	snapshot := installerStatusSnapshot{}
	for _, line := range strings.Split(status, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Datadog Agent installer v") {
			snapshot.InstallerBinaryVersion = strings.TrimPrefix(line, "Datadog Agent installer v")
			continue
		}
		fields := strings.Fields(line)
		for i, field := range fields {
			if field == "datadog-agent" && i+1 < len(fields) {
				snapshot.PackageVersion = strings.TrimPrefix(fields[i+1], "v")
				break
			}
		}
	}
	if snapshot.PackageVersion == "" || snapshot.InstallerBinaryVersion == "" {
		return installerStatusSnapshot{}, fmt.Errorf("could not parse datadog-agent state from installer status: %s", status)
	}

	stablePath := filepath.Join(configRoot, "Installer", "packages", "datadog-agent", "stable")
	target, err := host.Execute(fmt.Sprintf("(Get-Item -Force -LiteralPath '%s').Target", stablePath))
	if err != nil {
		return installerStatusSnapshot{}, err
	}
	snapshot.StableTarget = filepath.Base(strings.TrimSpace(target))
	if snapshot.StableTarget == "." || snapshot.StableTarget == string(filepath.Separator) {
		return installerStatusSnapshot{}, fmt.Errorf("could not read stable installer target from %s", stablePath)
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

func assertInstallerVersionDirectory(t *testing.T, host *components.RemoteHost, configRoot, version string, exists bool) {
	t.Helper()
	versionPath := filepath.Join(configRoot, "Installer", "packages", "datadog-agent", version)
	output, err := host.Execute(fmt.Sprintf("Test-Path -LiteralPath '%s'", versionPath))
	require.NoError(t, err, "should check installer version directory %s", versionPath)
	assert.Equal(t, strings.ToLower(strconv.FormatBool(exists)), strings.ToLower(strings.TrimSpace(output)), "unexpected existence of installer version directory %s", versionPath)
}

// TestPersistingIntegrations tests upgrading the agent from the current version to the upgrade-test version
func TestPersistingIntegrations(t *testing.T) {
	s := &testPersistingIntegrationsSuite{}
	upgradeAgentPackge, err := windowsAgent.GetUpgradeTestPackageFromEnv()
	require.NoError(t, err, "should get upgrade test package")
	s.upgradeAgentPackge = upgradeAgentPackge
	Run(t, s)
}

type testPersistingIntegrationsSuite struct {
	baseAgentMSISuite
	upgradeAgentPackge *windowsAgent.Package
}

func (s *testPersistingIntegrationsSuite) TestPersistingIntegrations() {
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

	// install third party integration
	err = s.installThirdPartyIntegration(vm, thirdPartyIntegration)
	s.Require().NoError(err, "should install third party integration")

	// install pip package
	err = s.installPipPackage(vm, pipPackage)
	s.Require().NoError(err, "should install pip package")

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

	// check that the third party integration is still installed
	s.checkIntegrationInstall(vm, thirdPartyIntegration, filepath.Join(s.SessionOutputDir(), "upgrade.log"))

	// check that the pip package is still installed
	s.checkPipPackageInstalled(vm, pipPackage)

	s.uninstallAgentAndRunUninstallTests(t)

}

// TestDisablePersistingIntegrations tests upgrading the agent from the current version to the upgrade-test version
// with the integrations persistence flag disabled
// verify that the third party integration and pip package are not installed
func TestDisablePersistingIntegrations(t *testing.T) {
	s := &testDisablePersistingIntegrationsSuite{}
	upgradeAgentPackge, err := windowsAgent.GetUpgradeTestPackageFromEnv()
	require.NoError(t, err, "should get upgrade test package")
	s.upgradeAgentPackge = upgradeAgentPackge
	Run(t, s)
}

type testDisablePersistingIntegrationsSuite struct {
	baseAgentMSISuite
	upgradeAgentPackge *windowsAgent.Package
}

func (s *testDisablePersistingIntegrationsSuite) TestDisablePersistingIntegrations() {
	vm := s.Env().RemoteHost

	// install current version
	if !s.Run("install "+s.AgentPackage.AgentVersion(), func() {
		_, err := s.InstallAgent(vm,
			windowsAgent.WithPackage(s.AgentPackage),
			windowsAgent.WithInstallLogFile(filepath.Join(s.SessionOutputDir(), "install.log")),
			windowsAgent.WithValidAPIKey(),
			windowsAgent.WithIntegrationsPersistence("0"),
		)
		s.Require().NoError(err, "Agent should be %s", s.AgentPackage.AgentVersion())
	}) {
		s.Require().FailNow("stopping test after a required assertion or subtest failed")
	}

	productVersionPre, err := windowsAgent.GetDatadogProductVersion(vm)
	s.Require().NoError(err, "should get product version")

	// install third party integration
	err = s.installThirdPartyIntegration(vm, thirdPartyIntegration)
	s.Require().NoError(err, "should install third party integration")

	// install pip package
	err = s.installPipPackage(vm, pipPackage)
	s.Require().NoError(err, "should install pip package")

	// upgrade to test agent
	// with the integrations persistence flag disabled
	if !s.Run("upgrade to "+s.upgradeAgentPackge.AgentVersion(), func() {
		_, err := s.InstallAgent(vm,
			windowsAgent.WithPackage(s.upgradeAgentPackge),
			windowsAgent.WithInstallLogFile(filepath.Join(s.SessionOutputDir(), "upgrade.log")),
			windowsAgent.WithValidAPIKey(),
			windowsAgent.WithIntegrationsPersistence("0"),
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

	// check that the third party integration is not installed
	s.checkIntegrationNotInstalled(vm, thirdPartyIntegration)

	// check that the pip package is not installed
	s.checkPipPackageNotInstalled(vm, pipPackage)

	s.uninstallAgentAndRunUninstallTests(t)

}

// TestIntegrationInstallFailure tests upgrading the agent from the current version to the upgrade-test version
func TestIntegrationInstallFailure(t *testing.T) {
	s := &testIntegrationInstallFailure{}
	Run(t, s)
}

type testIntegrationInstallFailure struct {
	baseAgentMSISuite
}

func (s *testIntegrationInstallFailure) TestIntegrationInstallFailure() {
	vm := s.Env().RemoteHost

	// install previous version
	previousAgentPackage := s.installAndTestLastStable(vm)

	// upgrade to the new version, but intentionally fail with our persistence flag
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

// TestIntegrationFolderPermissions tests upgrading the agent from the current version to the upgrade-test version
// this tests the agent will not install if the folder permissions are incorrect
func TestIntegrationFolderPermissions(t *testing.T) {
	s := &testIntegrationFolderPermissions{}
	upgradeAgentPackge, err := windowsAgent.GetUpgradeTestPackageFromEnv()
	require.NoError(t, err, "should get upgrade test package")
	s.upgradeAgentPackge = upgradeAgentPackge
	Run(t, s)
}

type testIntegrationFolderPermissions struct {
	baseAgentMSISuite
	upgradeAgentPackge *windowsAgent.Package
}

func (s *testIntegrationFolderPermissions) TestIntegrationFolderPermissions() {
	vm := s.Env().RemoteHost

	// install current version
	if !s.Run("install "+s.AgentPackage.AgentVersion(), func() {
		_, err := s.InstallAgent(vm,
			windowsAgent.WithPackage(s.AgentPackage),
			windowsAgent.WithInstallLogFile(filepath.Join(s.SessionOutputDir(), "install.log")),
			windowsAgent.WithValidAPIKey(),
			// disable integrations persistence
			windowsAgent.WithIntegrationsPersistence("0"),
		)
		s.Require().NoError(err, "Agent should be %s", s.AgentPackage.AgentVersion())
	}) {
		s.Require().FailNow("stopping test after a required assertion or subtest failed")
	}

	// create folder in protected location with the ddagentuser as the owner
	// run tests
	testerOptions := []TesterOption{
		WithAgentPackage(s.AgentPackage),
	}
	t, err := NewTester(s, vm, testerOptions...)
	s.Require().NoError(err, "should create tester")
	ddAgentUserIdentity, err := windowsCommon.GetIdentityForUser(t.host,
		windowsCommon.MakeDownLevelLogonName(t.expectedUserDomain, t.expectedUserName),
	)
	s.Require().NoError(err, "should get ddagentuser identity")

	// create folder owned to ddAgentUserIdenity
	folderPath := "C:\\ProgramData\\Datadog\\protected"
	err = vm.MkdirAll(folderPath)
	s.Require().NoError(err, "should create folder")

	// write file to folder
	filePath := filepath.Join(folderPath, ".diff_python_installed_packages.txt")
	_, err = vm.WriteFile(filePath, []byte(""))
	s.Require().NoError(err, "should write file to folder")

	// run powershell command to own file to ddAgentUserIdentity
	cmd := fmt.Sprintf(`$acl = Get-Acl "%s"; $acl.SetOwner([System.Security.Principal.NTAccount]::new("%s")); Set-Acl "%s" $acl`, filePath, ddAgentUserIdentity.GetName(), filePath)
	_, err = vm.Execute(cmd)
	s.Require().NoError(err, "should set owner to ddAgentUserIdentity")

	logFilePath := filepath.Join(s.SessionOutputDir(), "upgrade.log")

	// upgrade to the new version
	// now we are ignoring the results of the custom action, which means that the install will pass
	// but the integrations will not be installed as the folder permissions are incorrect
	if !s.Run(fmt.Sprintf("Install %s with failure", s.upgradeAgentPackge.AgentVersion()), func() {
		_, err := s.InstallAgent(vm,
			windowsAgent.WithPackage(s.upgradeAgentPackge),
			windowsAgent.WithInstallLogFile(logFilePath),
			windowsAgent.WithIntegrationsPersistence("1"),
		)
		s.Require().NoError(err, "should install agent %s", s.upgradeAgentPackge.AgentVersion())
	}) {
		s.Require().FailNow("stopping test after a required assertion or subtest failed")
	}

	// the previous version should be functional
	RequireAgentVersionRunningWithNoErrors(s.T(), s.NewTestClientForHost(vm), s.upgradeAgentPackge.AgentVersion())

	// check that there is an error in the logs
	// Ensure that the log file contains the expected error message
	logData, err := os.ReadFile(logFilePath)
	s.Require().NoError(err)
	// convert from utf-16 to utf-8
	logData, err = windowsCommon.ConvertUTF16ToUTF8(logData)
	s.Require().NoError(err)
	// We don't use assert.Contains because it will print the very large logData on error
	s.Assert().True(strings.Contains(string(logData), ".diff_python_installed_packages.txt is not owned by SYSTEM or Administrators, it may have come from an untrusted source, aborting installation."))

	// Ensure services are still installed
	// NOTE: will need to update this if we add or remove services
	_, err = windowsCommon.GetServiceConfigMap(vm, servicetest.ExpectedInstalledServices())
	s.Assert().NoError(err, "services should still be installed")

	s.uninstallAgent()

}

// TestIntegrationRollback tests upgrading the agent from the current version to the upgrade-test version
func TestIntegrationRollback(t *testing.T) {
	s := &testIntegrationRollback{}
	upgradeAgentPackge, err := windowsAgent.GetUpgradeTestPackageFromEnv()
	require.NoError(t, err, "should get upgrade test package")
	s.upgradeAgentPackge = upgradeAgentPackge
	Run(t, s)
}

type testIntegrationRollback struct {
	baseAgentMSISuite
	upgradeAgentPackge *windowsAgent.Package
}

func (s *testIntegrationRollback) TestIntegrationRollback() {
	vm := s.Env().RemoteHost

	// Start from the previous stable release, then install this build so the MSI
	// being removed by the failing upgrade contains its own direct-restore action.
	previousAgentPackage := s.installAndTestLastStable(vm, windowsAgent.WithIntegrationsPersistence("1"))
	s.Require().NotEqual(previousAgentPackage.Version, s.AgentPackage.Version, "stable and current package versions must differ")
	if !s.Run("upgrade to "+s.AgentPackage.AgentVersion(), func() {
		_, err := s.InstallAgent(vm,
			windowsAgent.WithPackage(s.AgentPackage),
			windowsAgent.WithInstallLogFile(filepath.Join(s.SessionOutputDir(), "current-upgrade.log")),
			windowsAgent.WithValidAPIKey(),
			windowsAgent.WithIntegrationsPersistence("1"),
		)
		s.Require().NoError(err, "should upgrade to current agent %s", s.AgentPackage.AgentVersion())
	}) {
		s.Require().FailNow("stopping test after a required assertion or subtest failed")
	}
	RequireAgentVersionRunningWithNoErrors(s.T(), s.NewTestClientForHost(vm), s.AgentPackage.AgentVersion())

	// install third party integration
	err := s.installThirdPartyIntegration(vm, thirdPartyIntegration)
	s.Require().NoError(err, "should install third party integration")

	installPath, err := windowsAgent.GetInstallPathFromRegistry(vm)
	s.Require().NoError(err, "should get install path")
	configRoot, err := windowsAgent.GetConfigRootFromRegistry(vm)
	s.Require().NoError(err, "should get config root")
	priorInstallerStatus, err := getInstallerStatusSnapshot(vm, installPath, configRoot)
	s.Require().NoError(err, "should capture previous installer status")
	s.Require().Equal(priorInstallerStatus.StableTarget, priorInstallerStatus.PackageVersion, "status package version should match the stable target")
	s.Require().Equal(s.AgentPackage.Version, priorInstallerStatus.StableTarget)
	assertInstallerVersionDirectory(s.T(), vm, configRoot, priorInstallerStatus.StableTarget, true)

	// add package to .post_python_installed_packages.txt to check for(this will be still there on rollback)
	folderPath := "C:\\ProgramData\\Datadog\\protected"
	filePath := filepath.Join(folderPath, ".post_python_installed_packages.txt")

	// Back up the file before appending the marker. Older stable packages may not create it.
	var fileContent []byte
	fileExists, err := vm.FileExists(filePath)
	s.Require().NoError(err, "should check whether the package list exists")
	if fileExists {
		fileContent, err = vm.ReadFile(filePath)
		s.Require().NoError(err, "should read file")
	} else {
		_, err = vm.WriteFile(filePath, fileContent)
		s.Require().NoError(err, "should create package list")
	}

	// append to file
	_, err = vm.AppendFile("windows", filePath, []byte("test==1.0.0\n"))
	s.Require().NoError(err, "should append file")

	// upgrade to the new version, but intentionally fail with our persistence flag
	if !s.Run(fmt.Sprintf("upgrade to %s with rollback", s.upgradeAgentPackge.AgentVersion()), func() {
		_, err := s.InstallAgent(vm,
			windowsAgent.WithPackage(s.upgradeAgentPackge),
			windowsAgent.WithWixFailWhenDeferred(),
			windowsAgent.WithInstallLogFile(filepath.Join(s.SessionOutputDir(), "upgrade.log")),
			windowsAgent.WithIntegrationsPersistence("1"),
		)
		s.Require().Error(err, "should fail to install agent %s", s.upgradeAgentPackge.AgentVersion())
	}) {
		s.Require().FailNow("stopping test after a required assertion or subtest failed")
	}

	// The Agent package should return to the previous MSI: the same stable target,
	// status, and cached MSI contents as before the failed upgrade.
	restoredInstallerStatus, err := getInstallerStatusSnapshot(vm, installPath, configRoot)
	s.Require().NoError(err, "should read restored installer status")
	s.Assert().Equal(priorInstallerStatus, restoredInstallerStatus, "failed upgrade should restore the previous Agent package")
	assertInstallerVersionDirectory(s.T(), vm, configRoot, priorInstallerStatus.StableTarget, true)

	// verify that test==1.0.0 is still in .post_python_installed_packages.txt
	out, err := vm.ReadFile(filePath)
	s.Require().NoError(err, "should read file")
	assert.Contains(s.T(), string(out), "test==1.0.0", "should contain test==1.0.0")

	// TODO: we shouldn't have to start the agent manually after rollback
	//       but the kitchen tests did too.
	err = windowsCommon.StartService(vm, "DatadogAgent")
	s.Require().NoError(err, "agent service should start after rollback")

	// the current build should be functional after rollback
	RequireAgentVersionRunningWithNoErrors(s.T(), s.NewTestClientForHost(vm), s.AgentPackage.AgentVersion())

	// Ensure services are still installed
	// NOTE: will need to update this if we add or remove services
	_, err = windowsCommon.GetServiceConfigMap(vm, servicetest.ExpectedInstalledServices())
	s.Assert().NoError(err, "services should still be installed")

	// remove the test==1.0.0 from .post_python_installed_packages.txt
	_, err = vm.WriteFile(filePath, fileContent)
	s.Require().NoError(err, "should write file")

	// check to see if datadog-ping==1.0.2 is still installed
	s.checkIntegrationInstall(vm, thirdPartyIntegration, filepath.Join(s.SessionOutputDir(), "upgrade.log"))

	// upgrade again without failure
	if !s.Run("upgrade to "+s.upgradeAgentPackge.AgentVersion(), func() {
		_, err := s.InstallAgent(vm,
			windowsAgent.WithPackage(s.upgradeAgentPackge),
			windowsAgent.WithInstallLogFile(filepath.Join(s.SessionOutputDir(), "upgrade.log")),
			windowsAgent.WithValidAPIKey(),
			windowsAgent.WithIntegrationsPersistence("1"),
		)
		s.Require().NoError(err, "should upgrade to agent %s", s.upgradeAgentPackge.AgentVersion())
	}) {
		s.Require().FailNow("stopping test after a required assertion or subtest failed")
	}

	s.checkIntegrationInstall(vm, thirdPartyIntegration, filepath.Join(s.SessionOutputDir(), "upgrade.log"))
	upgradedInstallerStatus, err := getInstallerStatusSnapshot(vm, installPath, configRoot)
	s.Require().NoError(err, "should read installer status after upgrade")
	s.Assert().Equal(upgradedInstallerStatus.StableTarget, upgradedInstallerStatus.PackageVersion, "status package version should match the stable target")
	s.Assert().NotEqual(priorInstallerStatus.StableMSIHash, upgradedInstallerStatus.StableMSIHash, "stable package should cache the upgrade MSI")
	assertInstallerVersionDirectory(s.T(), vm, configRoot, upgradedInstallerStatus.StableTarget, true)
	if priorInstallerStatus.StableTarget != upgradedInstallerStatus.StableTarget {
		// setup-installer replaces the Agent package, removing the prior version directory.
		assertInstallerVersionDirectory(s.T(), vm, configRoot, priorInstallerStatus.StableTarget, false)
	}
	RequireAgentVersionRunningWithNoErrors(s.T(), s.NewTestClientForHost(vm), s.upgradeAgentPackge.AgentVersion())

	// A failed uninstall rolls the MSI back too. Its rollback action reruns
	// setup-installer with the restored MSI, so the Agent package directory, record, and links are recreated.
	productVersionBeforeUninstall, err := windowsAgent.GetDatadogProductVersion(vm)
	s.Require().NoError(err, "should read product version before uninstall rollback test")
	productCode, err := windowsAgent.GetDatadogAgentProductCode(vm)
	s.Require().NoError(err, "should read product code before uninstall rollback test")
	uninstallLog := filepath.Join(s.SessionOutputDir(), "uninstall-rollback.log")
	err = windowsCommon.UninstallMSI(vm, productCode, "WIXFAILWHENDEFERRED=1", uninstallLog)
	s.Require().Error(err, "uninstall should fail after rollback data is prepared")

	productVersionAfterUninstall, err := windowsAgent.GetDatadogProductVersion(vm)
	s.Require().NoError(err, "Agent MSI should remain registered after uninstall rollback")
	s.Assert().Equal(productVersionBeforeUninstall, productVersionAfterUninstall, "failed uninstall should restore the removed MSI")
	uninstallRollbackStatus, err := getInstallerStatusSnapshot(vm, installPath, configRoot)
	s.Require().NoError(err, "should read installer status after uninstall rollback")
	s.Assert().Equal(upgradedInstallerStatus, uninstallRollbackStatus, "failed uninstall should restore the Agent package")
	assertInstallerVersionDirectory(s.T(), vm, configRoot, upgradedInstallerStatus.StableTarget, true)

	s.uninstallAgent()

}

// TestPersistingIntegrationsDuringUninstall tests upgrading the agent from the current version to the upgrade-test version
// verify that the third party integration and pip package are installed after uninstall and reinstall
// this is the workload used by fleet to upgrade the agent
func TestPersistingIntegrationsDuringUninstall(t *testing.T) {
	s := &testPersistingIntegrationsDuringUninstall{}
	upgradeAgentPackge, err := windowsAgent.GetUpgradeTestPackageFromEnv()
	require.NoError(t, err, "should get upgrade test package")
	s.upgradeAgentPackge = upgradeAgentPackge
	Run(t, s)
}

type testPersistingIntegrationsDuringUninstall struct {
	baseAgentMSISuite
	upgradeAgentPackge *windowsAgent.Package
}

func (s *testPersistingIntegrationsDuringUninstall) TestPersistingIntegrationsDuringUninstall() {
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

	// install third party integration
	err = s.installThirdPartyIntegration(vm, thirdPartyIntegration)
	s.Require().NoError(err, "should install third party integration")

	// install pip package
	err = s.installPipPackage(vm, pipPackage)
	s.Require().NoError(err, "should install pip package")

	// uninstall agent
	s.Require().True(
		s.uninstallAgent(),
	)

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

	// check that the third party integration is still installed
	s.checkIntegrationInstall(vm, thirdPartyIntegration, filepath.Join(s.SessionOutputDir(), "upgrade.log"))

	// check that the pip package is still installed
	s.checkPipPackageInstalled(vm, pipPackage)

	s.uninstallAgentAndRunUninstallTests(t)
}

// install third party integration
//
// The agent integration install command can fail transiently when the
// integrations-core release pipeline is mid-rotation: the TUF metadata.staged
// snapshot returns 403 for a few minutes at a time. Wheels can be unavailable
// for several minutes; their release pipeline runs at least once a day at
// 5AM CET and can also run during working hours. Retry to absorb that window.
func (s *baseAgentMSISuite) installThirdPartyIntegration(vm *components.RemoteHost, integration string) error {
	installPath, err := windowsAgent.GetInstallPathFromRegistry(s.Env().RemoteHost)
	s.Require().NoError(err, "should get install path from registry")

	cmd := fmt.Sprintf(`& "%s\bin\agent.exe" integration install -t %s`, installPath, integration)
	_, err = backoff.Retry(s.T().Context(), func() (any, error) {
		_, execErr := vm.Execute(cmd)
		return nil, execErr
	}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second)), backoff.WithMaxTries(30))

	if err != nil {
		s.T().Logf("Error installing integration %s:\n%s", integration, err)
	}

	return err
}

// install pip package
//
// pip resolves wheels from the same integrations-core CDN that the agent
// integration installer uses, so the same transient 403 window applies.
// Retry to absorb it.
func (s *baseAgentMSISuite) installPipPackage(vm *components.RemoteHost, packageToInstall string) error {
	installPath, err := windowsAgent.GetInstallPathFromRegistry(s.Env().RemoteHost)
	s.Require().NoError(err, "should get install path from registry")

	cmd := fmt.Sprintf(`& "%s\embedded3\python.exe" -m pip install %s`, installPath, packageToInstall)
	_, err = backoff.Retry(s.T().Context(), func() (any, error) {
		_, execErr := vm.Execute(cmd)
		return nil, execErr
	}, backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second)), backoff.WithMaxTries(30))

	if err != nil {
		s.T().Logf("Error installing pip package %s:\n%s", packageToInstall, err)
	}

	return err
}

// check pip package is installed
func (s *baseAgentMSISuite) checkPipPackageInstalled(vm *components.RemoteHost, packageToCheck string) {
	installPath, err := windowsAgent.GetInstallPathFromRegistry(vm)
	s.Require().NoError(err, "should get install path from registry")

	// pip show only accepts package names, not version specifiers like ==1.2.3
	pkgName, _, _ := strings.Cut(packageToCheck, "==")
	cmd := fmt.Sprintf(`& "%s\embedded3\python.exe" -m pip show %s`, installPath, pkgName)
	out, err := vm.Execute(cmd)
	s.Require().NoError(err, "should show pip package")

	// check to make sure it is installed
	packageCheck := "Name: " + pkgName
	assert.True(s.T(), strings.Contains(out, packageCheck), "pip package should be installed")
}

// check pip package is not installed
func (s *baseAgentMSISuite) checkPipPackageNotInstalled(vm *components.RemoteHost, packageToCheck string) {
	installPath, err := windowsAgent.GetInstallPathFromRegistry(vm)
	s.Require().NoError(err, "should get install path from registry")

	// pip show only accepts package names, not version specifiers like ==1.2.3
	pkgName, _, _ := strings.Cut(packageToCheck, "==")
	cmd := fmt.Sprintf(`& "%s\embedded3\python.exe" -m pip show %s`, installPath, pkgName)
	_, err = vm.Execute(cmd)
	s.Require().ErrorContains(err, "not found", "should not find pip package")

}

func (s *baseAgentMSISuite) getInstalledIntegrations(vm *components.RemoteHost) (string, error) {
	// check that the third party integration is still installed
	installPath, err := windowsAgent.GetInstallPathFromRegistry(vm)
	if err != nil {
		return "", err
	}

	cmd := fmt.Sprintf(`& "%s\bin\agent.exe" integration freeze`, installPath)
	out, err := vm.Execute(cmd)
	if err != nil {
		return "", err
	}
	return out, nil
}

func (s *baseAgentMSISuite) checkIntegrationInstall(vm *components.RemoteHost, integration string, msiLogFile string) {
	out, err := s.getInstalledIntegrations(vm)
	s.Require().NoError(err, "should get installed integrations")

	// we use strings.Contains to limit output on failure
	if !assert.True(s.T(), strings.Contains(out, integration), "third party integration should be installed") {
		// Check the MSI log for known transient failure modes to aid investigation
		if content, readErr := readMSILog(msiLogFile); readErr == nil {
			for _, line := range strings.Split(content, "\n") {
				if strings.Contains(line, "DownloadHTTPError") {
					s.T().Logf("NOTE: %s: TUF DownloadHTTPError detected — the post-upgrade integration restore failed because the download service was temporarily unavailable. This is a transient infrastructure flake unrelated to the MSI code. For a permanent fix, contact agent-delivery/agent-integrations.\n  %s", filepath.Base(msiLogFile), strings.TrimSpace(line))
				}
			}
		}
	}
}

// readMSILog reads an MSI log file and returns its contents as a UTF-8 string.
// MSI log files are written in UTF-16LE with a BOM.
func readMSILog(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	decoded, _, err := transform.Bytes(unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewDecoder(), data)
	if err != nil {
		return "", err
	}
	return string(decoded), nil
}

func (s *baseAgentMSISuite) checkIntegrationNotInstalled(vm *components.RemoteHost, integration string) {
	out, err := s.getInstalledIntegrations(vm)
	s.Require().NoError(err, "should get installed integrations")

	// we use strings.Contains to limit output on failure
	assert.False(s.T(), strings.Contains(out, integration), "third party integration should not be installed")
}
