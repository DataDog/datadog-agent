// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package fleet

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/mod/semver"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/agent"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/backend"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/suite"
	windowscommon "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common"
)

const (
	// Keep in sync with the upgrade-history CI minor-offset matrix.
	upgradeHistoryMinorCount     = 4
	upgradeHistoryMinorOffsetEnv = "E2E_FLEET_UPGRADE_MINOR_OFFSET"
)

type upgradeHistorySuite struct {
	suite.FleetSuite
	sourceVersion string
	targetVersion string
	gov           bool
}

// TestFleetUpgradeHistory upgrades every released patch/package revision in the
// historical window, with a fresh VM for each source/platform pair.
func TestFleetUpgradeHistory(t *testing.T) {
	gov := os.Getenv("E2E_FLEET_GOV")
	require.Contains(t, []string{"", "false", "true"}, gov, "E2E_FLEET_GOV must be true or false")
	platforms := suite.Platforms()
	if len(platforms) == 0 {
		t.Skip("no Fleet platforms selected")
	}
	first, last := 1, upgradeHistoryMinorCount
	if value := os.Getenv(upgradeHistoryMinorOffsetEnv); value != "" {
		offset, err := strconv.Atoi(value)
		require.NoError(t, err, "%s must be an integer from 1 to %d", upgradeHistoryMinorOffsetEnv, upgradeHistoryMinorCount)
		require.GreaterOrEqual(t, offset, 1)
		require.LessOrEqual(t, offset, upgradeHistoryMinorCount)
		first, last = offset, offset
	}

	catalog := backend.LoadUpgradeHistoryCatalog(t)
	target := catalog.Latest(backend.BranchTesting, "datadog-agent")
	for offset := first; offset <= last; offset++ {
		t.Run(fmt.Sprintf("N-%d", offset), func(t *testing.T) {
			versions, err := catalog.PreviousMinorVersions(backend.BranchStable, "datadog-agent", target, offset)
			if errors.Is(err, backend.ErrNoReleasedVersions) {
				// main can advance to N before N-1 has its first stable release.
				// Keep the empty minor visible; never substitute an older minor.
				t.Skip(err.Error())
			}
			require.NoError(t, err)
			if gov == "true" && !supportsGovUpgrade(versions[0]) {
				t.Skip("Gov Fleet Agent upgrades require 7.85.0 or later")
			}
			t.Logf("Historical upgrade sources: %v; pipeline target: %s", versions, target)
			for _, source := range versions {
				t.Run(source, func(t *testing.T) {
					t.Parallel()
					suite.Run(t, func() e2e.Suite[environments.Host] {
						return &upgradeHistorySuite{sourceVersion: source, targetVersion: target, gov: gov == "true"}
					}, platforms, awshost.WithRunOptions(ec2.WithoutFakeIntake()))
				})
			}
		})
	}
}

func (s *upgradeHistorySuite) TestUpgrade() {
	s.T().Logf("Upgrading %s directly to %s", s.sourceVersion, s.targetVersion)
	options := []agent.InstallOption{agent.WithRemoteUpdates(), agent.WithStablePackageVersion(s.sourceVersion)}
	if s.gov {
		options = append(options, agent.WithGov())
		if s.Env().RemoteHost.OSFamily == e2eos.WindowsFamily {
			require.NoError(s.T(), windowscommon.EnableFIPSMode(s.Env().RemoteHost))
		}
	}
	s.Agent.MustInstall(options...)
	defer s.Agent.MustUninstall()

	assertPackageVersion := func(expected string) {
		s.T().Helper()
		require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
			status, err := s.Agent.Status()
			require.NoError(c, err)
			require.Equal(c, strings.TrimPrefix(expected, "v"), status.AgentMetadata.PackageVersion)
			s.assertGovConfiguration(c, status)
		}, 5*time.Minute, 10*time.Second)
	}
	sourceVersion := strings.TrimPrefix(s.sourceVersion, "v")
	sourceAgentVersion, _, _ := strings.Cut(sourceVersion, "-")
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		installedVersion, err := s.Agent.NativePackageVersion()
		require.NoError(c, err)
		require.Equal(c, sourceVersion, installedVersion, "historical package revision must be installed before upgrading")
		status, err := s.Agent.Status()
		require.NoError(c, err)
		require.Equal(c, sourceAgentVersion, status.AgentMetadata.AgentVersion, "the historical Agent must be running before upgrading")
		s.assertGovConfiguration(c, status)
	}, 5*time.Minute, 10*time.Second)
	s.Require().NoError(s.Backend.StartExperiment("datadog-agent", s.targetVersion))
	assertPackageVersion(s.targetVersion)
	s.Require().NoError(s.Backend.PromoteExperiment("datadog-agent"))
	assertPackageVersion(s.targetVersion)
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		state, err := s.Backend.RemoteConfigStatusPackage("datadog-agent")
		require.NoError(c, err)
		require.Equal(c, s.targetVersion, state.StableVersion)
		require.Empty(c, state.ExperimentVersion, "the candidate must be promoted, not left in an experiment")
	}, 5*time.Minute, 10*time.Second)
}

func (s *upgradeHistorySuite) assertGovConfiguration(c *assert.CollectT, status agent.Status) {
	if !s.gov {
		return
	}
	require.Equal(c, "enabled", status.FipsStatus, "the Agent must stay in active FIPS mode")
	require.True(c, status.AgentMetadata.FeatureRemoteConfigurationEnabled)
	config, err := s.Agent.Configuration()
	require.NoError(c, err)
	require.Equal(c, "ddog-gov.com", config["site"], "the Agent must retain the Gov site")
}

// Gov's lifecycle minimum is defined in dd-source's shared/libs/updater/eligibility.go.
func supportsGovUpgrade(version string) bool {
	version, _, _ = strings.Cut(strings.TrimPrefix(version, "v"), "-")
	return semver.Compare("v"+version, "v7.85.0") >= 0
}

func TestGovUpgradeHistoryMinimum(t *testing.T) {
	for _, tc := range []struct {
		version string
		want    bool
	}{
		{version: "7.84.5-1"},
		{version: "7.85.0-1", want: true},
		{version: "v7.85.0-1", want: true},
		{version: "7.86.1-1", want: true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			require.Equal(t, tc.want, supportsGovUpgrade(tc.version))
		})
	}
}
