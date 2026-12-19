// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package fleet

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/backend"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/daemon"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/install"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/suite"
)

type upgradeSuite struct {
	suite.FleetSuite
}

func newUpgradeSuite() e2e.Suite[environments.Host] {
	return &upgradeSuite{}
}

func TestFleetUpgrade(t *testing.T) {
	suite.Run(t, newUpgradeSuite, suite.Platforms())
}

func (s *upgradeSuite) TestUpgrade() {
	install.Agent(s.T(), s.Env(), install.WithRemoteUpdates(), install.WithStablePackages())
	defer install.Uninstall(s.T(), s.Env())

	targetVersion := backend.LoadCatalog(s.T()).Latest(backend.BranchTesting, "datadog-agent")
	originalVersion, err := s.Agent.Version()
	s.Require().NoError(err)

	err = s.StartAgentExperiment(targetVersion)
	s.Require().NoError(err)
	version, err := s.Agent.Version()
	s.Require().NoError(err)
	s.Require().NotEqual(originalVersion, version)
	err = s.Daemon.PromoteExperiment("datadog-agent")
	s.Require().NoError(err)

	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		packageVersion, err := s.Agent.PackageVersion()
		require.NoError(c, err)
		require.Equal(c, targetVersion, packageVersion)
	}, 300*time.Second, 30*time.Second)
}

func (s *upgradeSuite) TestUpgradeFailureTimeout() {
	install.Agent(s.T(), s.Env(), install.WithRemoteUpdates(), install.WithStablePackages())
	defer install.Uninstall(s.T(), s.Env())
	experimentTimeout := 60 * time.Second
	s.Agent.MustSetExperimentTimeout(experimentTimeout)
	defer s.Agent.MustUnsetExperimentTimeout()

	targetVersion := backend.LoadCatalog(s.T()).Latest(backend.BranchTesting, "datadog-agent")
	originalVersion, err := s.Agent.Version()
	s.Require().NoError(err)
	err = s.StartAgentExperiment(targetVersion)
	s.Require().NoError(err)
	version, err := s.Agent.Version()
	s.Require().NoError(err)
	s.Require().NotEqual(originalVersion, version)

	revertBudget := 5 * time.Minute
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		version, err := s.Agent.Version()
		require.NoError(c, err)
		require.Equal(c, originalVersion, version)
	}, experimentTimeout+revertBudget, 15*time.Second)
}

func (s *upgradeSuite) TestUpgradeFailureHealth() {
	install.Agent(s.T(), s.Env(), install.WithRemoteUpdates(), install.WithStablePackages())
	defer install.Uninstall(s.T(), s.Env())

	targetVersion := backend.LoadCatalog(s.T()).Latest(backend.BranchTesting, "datadog-agent")
	originalVersion, err := s.Agent.Version()
	s.Require().NoError(err)
	err = s.StartAgentExperiment(targetVersion)
	s.Require().NoError(err)
	version, err := s.Agent.Version()
	s.Require().NoError(err)
	s.Require().NotEqual(originalVersion, version)

	err = s.Daemon.StopExperiment("datadog-agent", daemon.WithRestartWait())
	s.Require().NoError(err)
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		version, err := s.Agent.Version()
		require.NoError(c, err)
		require.Equal(c, originalVersion, version)
	}, 300*time.Second, 30*time.Second)
}

func (s *upgradeSuite) TestIntegrationPreservationDebToOCI() {
	install.Agent(s.T(), s.Env(), install.WithRemoteUpdates())
	defer install.Uninstall(s.T(), s.Env())
	snapshotIntegrationState(s.T(), s.Env(), "DebToOCI: after MustInstall (pipeline DEB stable)")

	err := s.Agent.InstallIntegration(thirdPartyIntegration)
	s.Require().NoError(err)
	snapshotIntegrationState(s.T(), s.Env(), "DebToOCI: after InstallIntegration")

	installedIntegrations, err := s.Agent.InstalledIntegrations()
	s.Require().NoError(err)
	s.Require().Equal("1.0.2", installedIntegrations["ping"], "integration should be installed before experiment")

	testingVersion := backend.LoadCatalog(s.T()).Latest(backend.BranchTesting, "datadog-agent")
	targetVersion := backend.LoadCatalog(s.T()).Latest(backend.BranchStable, "datadog-agent")
	if targetVersion == testingVersion {
		targetVersion = backend.LoadCatalog(s.T()).LatestMinus(backend.BranchStable, "datadog-agent", 1)
	}
	err = s.StartAgentExperiment(targetVersion)
	s.Require().NoError(err)
	snapshotIntegrationState(s.T(), s.Env(), "DebToOCI: after StartExperiment to released OCI stable")

	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		intgs, err := s.Agent.InstalledIntegrations()
		require.NoError(c, err)
		assert.Equal(c, "1.0.2", intgs["ping"], "integration should be preserved in experiment")
		_, showErr := s.Agent.IntegrationShow("datadog-ping")
		assert.NoError(c, showErr, "integration show should succeed after restoration in experiment")
	}, 60*time.Second, 5*time.Second)

	err = s.Daemon.PromoteExperiment("datadog-agent")
	s.Require().NoError(err)
	snapshotIntegrationState(s.T(), s.Env(), "DebToOCI: after PromoteExperiment")

	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		intgs, err := s.Agent.InstalledIntegrations()
		require.NoError(c, err)
		assert.Equal(c, "1.0.2", intgs["ping"], "integration should be preserved after promotion")
		_, showErr := s.Agent.IntegrationShow("datadog-ping")
		assert.NoError(c, showErr, "integration show should succeed after promotion")
	}, 60*time.Second, 5*time.Second)
}

// TestIntegrationPreservationOCIToOCI tests that integrations are preserved during an OCI→OCI upgrade.
// It first installs a stable DEB, then promotes to the pipeline's OCI version to reach an OCI-stable
// state, then experiments from that OCI version to another OCI version and verifies the integration
// is preserved throughout.
func (s *upgradeSuite) TestIntegrationPreservationOCIToOCI() {
	install.Agent(s.T(), s.Env(), install.WithRemoteUpdates(), install.WithStablePackages())
	defer install.Uninstall(s.T(), s.Env())
	snapshotIntegrationState(s.T(), s.Env(), "OCIToOCI: after MustInstall (released OCI stable)")

	testingVersion := backend.LoadCatalog(s.T()).Latest(backend.BranchTesting, "datadog-agent")
	err := s.StartAgentExperiment(testingVersion)
	s.Require().NoError(err)
	err = s.Daemon.PromoteExperiment("datadog-agent")
	s.Require().NoError(err)
	snapshotIntegrationState(s.T(), s.Env(), "OCIToOCI: after preparatory promote to pipeline testing")

	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		packageVersion, err := s.Agent.PackageVersion()
		require.NoError(c, err)
		require.Equal(c, testingVersion, packageVersion)
	}, 300*time.Second, 30*time.Second)

	err = s.Agent.InstallIntegration(thirdPartyIntegration)
	s.Require().NoError(err)
	snapshotIntegrationState(s.T(), s.Env(), "OCIToOCI: after InstallIntegration on pipeline stable")

	installedIntegrations, err := s.Agent.InstalledIntegrations()
	s.Require().NoError(err)
	s.Require().Equal("1.0.2", installedIntegrations["ping"], "integration should be installed before OCI experiment")

	targetVersion := backend.LoadCatalog(s.T()).Latest(backend.BranchStable, "datadog-agent")
	if targetVersion == testingVersion {
		targetVersion = backend.LoadCatalog(s.T()).LatestMinus(backend.BranchStable, "datadog-agent", 1)
	}
	err = s.StartAgentExperiment(targetVersion)
	s.Require().NoError(err)
	snapshotIntegrationState(s.T(), s.Env(), "OCIToOCI: after StartExperiment to released stable")

	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		intgs, err := s.Agent.InstalledIntegrations()
		require.NoError(c, err)
		assert.Equal(c, "1.0.2", intgs["ping"], "integration should be preserved in OCI experiment")
		_, showErr := s.Agent.IntegrationShow("datadog-ping")
		assert.NoError(c, showErr, "integration show should succeed after restoration in OCI experiment")
	}, 60*time.Second, 5*time.Second)

	err = s.Daemon.PromoteExperiment("datadog-agent")
	s.Require().NoError(err)
	snapshotIntegrationState(s.T(), s.Env(), "OCIToOCI: after PromoteExperiment")

	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		intgs, err := s.Agent.InstalledIntegrations()
		require.NoError(c, err)
		assert.Equal(c, "1.0.2", intgs["ping"], "integration should be preserved after OCI promotion")
		_, showErr := s.Agent.IntegrationShow("datadog-ping")
		assert.NoError(c, showErr, "integration show should succeed after OCI promotion")
	}, 60*time.Second, 5*time.Second)
}

// TestODBCConfigPreservedOnUpgrade verifies that customer-modified ODBC config files
// (odbc.ini and odbcinst.ini) in the agent's embedded/etc/ directory survive a
// Fleet Automation upgrade. This covers the SQL Server DBM use case where customers
// register ODBC drivers by editing those files after the agent is installed.
func (s *upgradeSuite) TestODBCConfigPreservedOnUpgrade() {
	if s.Env().RemoteHost.OSFamily != e2eos.LinuxFamily {
		s.T().Skip("ODBC config preservation is only relevant on Linux")
	}
	// TODO: This test uses a DEB→OCI upgrade (testing pipeline DEB as stable, testing
	// pipeline OCI as experiment) because the ODBC save/restore code is new and not yet
	// in a released stable binary. Once this fix ships as a stable release, rewrite this
	// test to use WithStablePackages() + BranchTesting experiment, like other upgrade tests.
	install.Agent(s.T(), s.Env(), install.WithRemoteUpdates())
	defer install.Uninstall(s.T(), s.Env())
	_, err := s.Env().RemoteHost.Execute(`sudo sh -c 'printf "[ODBC]\nTrace=no\n" > /opt/datadog-agent/embedded/etc/odbc.ini'`)
	s.Require().NoError(err)
	_, err = s.Env().RemoteHost.Execute(`sudo sh -c 'printf "[ODBC Driver 18 for SQL Server]\nDescription=Microsoft ODBC Driver 18 for SQL Server\nDriver=/opt/microsoft/msodbcsql18/lib64/libmsodbcsql-18.6.so.1.1\nUsageCount=1\n\n[FreeTDS]\nDriver=/opt/datadog-agent/embedded/lib/libtdsodbc.so\n" > /opt/datadog-agent/embedded/etc/odbcinst.ini'`)
	s.Require().NoError(err)

	targetVersion := backend.LoadCatalog(s.T()).Latest(backend.BranchTesting, "datadog-agent")
	err = s.StartAgentExperiment(targetVersion)
	s.Require().NoError(err)
	err = s.Daemon.PromoteExperiment("datadog-agent")
	s.Require().NoError(err)

	// After DEB→OCI promote, the agent runs from /opt/datadog-packages/datadog-agent/stable/
	odbcIni, err := s.Env().RemoteHost.Execute("sudo cat /opt/datadog-packages/datadog-agent/stable/embedded/etc/odbc.ini")
	s.Require().NoError(err)
	s.Require().Contains(odbcIni, "[ODBC]")
	odbcInst, err := s.Env().RemoteHost.Execute("sudo cat /opt/datadog-packages/datadog-agent/stable/embedded/etc/odbcinst.ini")
	s.Require().NoError(err)
	s.Require().Contains(odbcInst, "[ODBC Driver 18 for SQL Server]")
	s.Require().Contains(odbcInst, "Driver=/opt/microsoft/msodbcsql18/lib64/libmsodbcsql-18.6.so.1.1")
	stableDir, err := s.Env().RemoteHost.Execute("readlink -f /opt/datadog-packages/datadog-agent/stable")
	s.Require().NoError(err)
	s.Require().Contains(odbcInst, "Driver="+strings.TrimSpace(stableDir)+"/embedded/lib/libtdsodbc.so")
	s.Require().NotContains(odbcInst, "/datadog-agent/stable/")
}

func (s *upgradeSuite) TestLogsRegistryPreservedOnUpgrade() {
	if s.Env().RemoteHost.OSFamily != e2eos.LinuxFamily {
		s.T().Skip("Logs registry preservation is only relevant on Linux")
	}
	// Both packages must contain the save/restore hooks until they reach a stable release.
	install.Agent(s.T(), s.Env(), install.WithRemoteUpdates())
	defer install.Uninstall(s.T(), s.Env())

	// Log collection stays disabled so the auditor cannot rewrite this preservation fixture.
	const registry = `{"Version":2,"Registry":{"file:/var/log/registry-preservation-test.log":{"LastUpdated":"2026-10-22T10:00:00Z","Offset":"12345","TailingMode":"beginning","IngestionTimestamp":1792663200000000000}}}`
	_, err := s.Env().RemoteHost.Execute(`printf '%s' '` + registry + `' | sudo tee /opt/datadog-agent/run/registry.json > /dev/null`)
	s.Require().NoError(err)

	targetVersion := backend.LoadCatalog(s.T()).Latest(backend.BranchTesting, "datadog-agent")
	err = s.StartAgentExperiment(targetVersion)
	s.Require().NoError(err)

	experimentRegistry, err := s.Env().RemoteHost.Execute("sudo cat /opt/datadog-packages/datadog-agent/experiment/run/registry.json")
	s.Require().NoError(err)
	s.Require().JSONEq(registry, experimentRegistry)
	experimentRegistryPerms, err := s.Host.GetFilePermissions("/opt/datadog-packages/datadog-agent/experiment/run/registry.json")
	s.Require().NoError(err)
	s.Require().Equal("dd-agent", experimentRegistryPerms.Owner)
	s.Require().Equal("dd-agent", experimentRegistryPerms.Group)
	s.Require().Equal("644", experimentRegistryPerms.Mode)

	err = s.Daemon.PromoteExperiment("datadog-agent")
	s.Require().NoError(err)

	stableRegistry, err := s.Env().RemoteHost.Execute("sudo cat /opt/datadog-packages/datadog-agent/stable/run/registry.json")
	s.Require().NoError(err)
	s.Require().JSONEq(registry, stableRegistry)
}
