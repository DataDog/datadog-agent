// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package installer

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/db"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/fixtures"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
	"github.com/DataDog/datadog-agent/pkg/version"
)

func TestSetupInstallerMSI(t *testing.T) {
	if os.Getenv("CI") == "" && os.Getenv("CI_JOB_ID") == "" {
		if err := winio.RunWithPrivileges([]string{"SeTakeOwnershipPrivilege"}, func() error { return nil }); err != nil {
			t.Skip("test requires SeTakeOwnershipPrivilege")
		}
	}
	for _, tt := range []struct {
		name     string
		fipsMode bool
	}{
		{name: "datadog-agent-7.85.0-1-x86_64.msi"},
		{name: "datadog-fips-agent-7.85.0-1-x86_64.msi", fipsMode: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			paths.SetupTestPaths(t)
			oldVersion := version.AgentPackageVersion
			version.AgentPackageVersion = "7.85.0-1"
			t.Cleanup(func() { version.AgentPackageVersion = oldVersion })

			server := fixtures.NewServer(t)
			installer := newTestPackageManager(t, server, paths.PackagesPath)
			installer.env.FIPSMode = tt.fipsMode
			t.Cleanup(func() { assert.NoError(t, installer.Close()) })
			source := filepath.Join(t.TempDir(), "download.msi")
			require.NoError(t, os.WriteFile(source, []byte("MSI payload"), 0600))

			require.NoError(t, installer.SetupInstaller(t.Context(), source))
			cached := filepath.Join(paths.PackagesPath, "datadog-agent", "stable", tt.name)
			payload, err := os.ReadFile(cached)
			require.NoError(t, err)
			assert.Equal(t, "MSI payload", string(payload))
		})
	}
}

// setupInstallerForVersion runs SetupInstaller as the MSI for the given package version would.
func setupInstallerForVersion(t *testing.T, i *testPackageManager, packageVersion, agentVersion, payload string) {
	t.Helper()
	version.AgentPackageVersion = packageVersion
	version.AgentVersion = agentVersion
	source := filepath.Join(t.TempDir(), "download.msi")
	require.NoError(t, os.WriteFile(source, []byte(payload), 0600))
	require.NoError(t, i.SetupInstaller(t.Context(), source))
}

func newSetupInstallerRollbackTest(t *testing.T) *testPackageManager {
	t.Helper()
	if os.Getenv("CI") == "" && os.Getenv("CI_JOB_ID") == "" {
		if err := winio.RunWithPrivileges([]string{"SeTakeOwnershipPrivilege"}, func() error { return nil }); err != nil {
			t.Skip("test requires SeTakeOwnershipPrivilege")
		}
	}
	paths.SetupTestPaths(t)
	oldPackageVersion, oldAgentVersion := version.AgentPackageVersion, version.AgentVersion
	t.Cleanup(func() {
		version.AgentPackageVersion = oldPackageVersion
		version.AgentVersion = oldAgentVersion
	})
	server := fixtures.NewServer(t)
	i := newTestPackageManager(t, server, paths.PackagesPath)
	t.Cleanup(func() { assert.NoError(t, i.Close()) })
	return i
}

// The MSI rollback action reruns setup-installer with the restored MSI after a newer
// MSI's setup-installer replaced the Agent package. It must restore the prior version's
// package directory, package record, and stable link, even though the newer setup
// deleted that directory.
func TestSetupInstallerRestoresPriorMsiAfterNewerSetup(t *testing.T) {
	i := newSetupInstallerRollbackTest(t)
	setupInstallerForVersion(t, i, "7.85.0-1", "7.85.0", "prior MSI")
	setupInstallerForVersion(t, i, "7.86.0-1", "7.86.0", "new MSI")
	assert.NoDirExists(t, filepath.Join(paths.PackagesPath, packageDatadogAgent, "7.85.0-1"))

	setupInstallerForVersion(t, i, "7.85.0-1", "7.85.0", "prior MSI")

	state, err := i.State(t.Context(), packageDatadogAgent)
	require.NoError(t, err)
	assert.Equal(t, "7.85.0-1", state.Stable)
	assert.Empty(t, state.Experiment)
	pkg, err := i.db.GetPackage(packageDatadogAgent)
	require.NoError(t, err)
	assert.Equal(t, "7.85.0-1", pkg.Version)
	assert.Equal(t, "7.85.0", pkg.InstallerVersion)
	payload, err := os.ReadFile(filepath.Join(paths.PackagesPath, packageDatadogAgent, "stable", "datadog-agent-7.85.0-1-x86_64.msi"))
	require.NoError(t, err)
	assert.Equal(t, "prior MSI", string(payload))
	assert.NoDirExists(t, filepath.Join(paths.PackagesPath, packageDatadogAgent, "7.86.0-1"))
}

// Two MSI builds can embed the same package version (the upgrade-test MSI does). Setup
// and rollback must each leave the cached MSI of the build that remains installed.
func TestSetupInstallerSameVersionReplacesCachedMsi(t *testing.T) {
	i := newSetupInstallerRollbackTest(t)
	setupInstallerForVersion(t, i, "7.86.0-1", "7.86.0", "current build")
	setupInstallerForVersion(t, i, "7.86.0-1", "7.86.0", "upgrade-test build")
	cached := filepath.Join(paths.PackagesPath, packageDatadogAgent, "stable", "datadog-agent-7.86.0-1-x86_64.msi")
	payload, err := os.ReadFile(cached)
	require.NoError(t, err)
	assert.Equal(t, "upgrade-test build", string(payload))

	setupInstallerForVersion(t, i, "7.86.0-1", "7.86.0", "current build")
	payload, err = os.ReadFile(cached)
	require.NoError(t, err)
	assert.Equal(t, "current build", string(payload))
}

// During a Fleet operation the repository holds an Agent experiment, and Fleet restores
// the stable Agent itself when it sees that experiment. The MSI rollback must not
// replace the package then, or it would erase the experiment and stable packages.
func TestSetupInstallerRollbackSkipsDuringAgentExperiment(t *testing.T) {
	i := newSetupInstallerRollbackTest(t)
	setupInstallerForVersion(t, i, "7.85.0-1", "7.85.0", "stable MSI")
	experimentSource := filepath.Join(t.TempDir(), "experiment")
	require.NoError(t, os.MkdirAll(experimentSource, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(experimentSource, "datadog-agent-7.86.0-1-x86_64.msi"), []byte("experiment MSI"), 0600))
	require.NoError(t, i.packages.Get(packageDatadogAgent).SetExperiment(t.Context(), "7.86.0-1", experimentSource))

	version.AgentPackageVersion = "7.85.0-1"
	restored := filepath.Join(t.TempDir(), "restored.msi")
	require.NoError(t, os.WriteFile(restored, []byte("restored MSI"), 0600))
	require.NoError(t, SetupInstallerRollback(t.Context(), i, restored))

	state, err := i.State(t.Context(), packageDatadogAgent)
	require.NoError(t, err)
	assert.Equal(t, "7.85.0-1", state.Stable)
	assert.Equal(t, "7.86.0-1", state.Experiment)
	payload, err := os.ReadFile(filepath.Join(paths.PackagesPath, packageDatadogAgent, "stable", "datadog-agent-7.85.0-1-x86_64.msi"))
	require.NoError(t, err)
	assert.Equal(t, "stable MSI", string(payload))
}

func TestPackagesDBInUse(t *testing.T) {
	paths.SetupTestPaths(t)
	require.NoError(t, os.MkdirAll(paths.PackagesPath, 0755))

	// A missing database doesn't indicate that Fleet owns package state (full
	// uninstall purge removes it before the MSI rollback action runs).
	inUse, err := PackagesDBInUse(t.Context(), 50*time.Millisecond)
	require.NoError(t, err)
	assert.False(t, inUse)

	packagesDB, err := db.New(t.Context(), filepath.Join(paths.PackagesPath, "packages.db"))
	require.NoError(t, err)
	inUse, err = PackagesDBInUse(t.Context(), 50*time.Millisecond)
	require.NoError(t, err)
	assert.True(t, inUse)
	require.NoError(t, packagesDB.Close())

	inUse, err = PackagesDBInUse(t.Context(), 50*time.Millisecond)
	require.NoError(t, err)
	assert.False(t, inUse)
}

func TestSetupInstallerRollbackRestoresWithoutExperiment(t *testing.T) {
	i := newSetupInstallerRollbackTest(t)
	setupInstallerForVersion(t, i, "7.85.0-1", "7.85.0", "prior MSI")
	setupInstallerForVersion(t, i, "7.86.0-1", "7.86.0", "new MSI")

	version.AgentPackageVersion = "7.85.0-1"
	version.AgentVersion = "7.85.0"
	restored := filepath.Join(t.TempDir(), "restored.msi")
	require.NoError(t, os.WriteFile(restored, []byte("prior MSI"), 0600))
	require.NoError(t, SetupInstallerRollback(t.Context(), i, restored))

	state, err := i.State(t.Context(), packageDatadogAgent)
	require.NoError(t, err)
	assert.Equal(t, "7.85.0-1", state.Stable)
	assert.Empty(t, state.Experiment)
}
