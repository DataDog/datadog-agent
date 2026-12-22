// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package packages

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	installerFile "github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/file"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrivilegedRshellPolicyDirectoryPermissions(t *testing.T) {
	assert.Equal(t, "/etc/datadog-agent-rshell", privilegedRshellPolicyDir)
	assert.Contains(t, agentDirectories, installerFile.Directory{
		Path:  privilegedRshellPolicyDir,
		Mode:  0755,
		Owner: "root",
		Group: "root",
	})
	assert.NotEqual(t, "/etc/datadog-agent", filepath.Dir(privilegedRshellPolicyDir),
		"the policy directory must not be below the dd-agent-owned config directory")
}

func TestPrivilegedRshellPackagePermissionsProtectParentDirectories(t *testing.T) {
	assert.Equal(t, installerFile.Permissions{
		{Path: "embedded", Owner: "root", Group: "root", Mode: 0755},
		{Path: "embedded/bin", Owner: "root", Group: "root", Mode: 0755},
		{Path: privilegedRshellBinaryRelPath, Owner: "root", Group: "root", Mode: 0755},
	}, privilegedRshellPackagePermissions)
	for _, permission := range privilegedRshellPackagePermissions {
		assert.NotEqual(t, ".", permission.Path, "the package root must keep dd-agent ownership")
	}
}

func TestRootExecutedBinariesAreRootOwned(t *testing.T) {
	// system-probe runs as root and executes clang-bpf for runtime compilation,
	// so it must not be left writable by dd-agent like the rest of the package.
	assert.Contains(t, agentPackagePermissions, installerFile.Permission{
		Path:  "embedded/bin/clang-bpf",
		Owner: "root",
		Group: "root",
	})
}

func TestEnsurePrivilegedRshellPermissionsRejectsSymlink(t *testing.T) {
	packagePath := t.TempDir()
	binaryPath := filepath.Join(packagePath, privilegedRshellBinaryRelPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(binaryPath), 0755))
	require.NoError(t, os.Symlink("/bin/true", binaryPath))

	err := ensurePrivilegedRshellPermissions(HookContext{Context: context.Background(), PackagePath: packagePath})
	require.ErrorContains(t, err, "privileged rshell helper is not a regular file")
}

func TestPrivilegedRshellSupported(t *testing.T) {
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skip("privileged rshell is supported only on amd64 and arm64")
	}

	packagePath := t.TempDir()
	binaryPath := filepath.Join(packagePath, privilegedRshellBinaryRelPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(binaryPath), 0755))
	require.NoError(t, os.WriteFile(binaryPath, []byte("rshell"), 0755))

	originalGetLandlockABIVersion := getLandlockABIVersion
	t.Cleanup(func() { getLandlockABIVersion = originalGetLandlockABIVersion })

	getLandlockABIVersion = func() (int, error) { return privilegedRshellMinLandlockABI, nil }
	assert.True(t, privilegedRshellSupported(packagePath))

	getLandlockABIVersion = func() (int, error) { return privilegedRshellMinLandlockABI - 1, nil }
	assert.False(t, privilegedRshellSupported(packagePath))

	getLandlockABIVersion = func() (int, error) { return 0, errors.New("landlock unavailable") }
	assert.False(t, privilegedRshellSupported(packagePath))

	require.NoError(t, os.Remove(binaryPath))
	getLandlockABIVersion = func() (int, error) { return privilegedRshellMinLandlockABI, nil }
	assert.False(t, privilegedRshellSupported(packagePath))
}

func TestPrivilegedRshellEnabled(t *testing.T) {
	configDir := t.TempDir()
	originalConfigDir := privilegedRshellConfigDir
	privilegedRshellConfigDir = func(HookContext) string { return configDir }
	t.Cleanup(func() { privilegedRshellConfigDir = originalConfigDir })

	originalEnv, envWasSet := os.LookupEnv(privilegedRshellEnabledEnv)
	require.NoError(t, os.Unsetenv(privilegedRshellEnabledEnv))
	t.Cleanup(func() {
		if envWasSet {
			require.NoError(t, os.Setenv(privilegedRshellEnabledEnv, originalEnv))
		} else {
			require.NoError(t, os.Unsetenv(privilegedRshellEnabledEnv))
		}
	})

	ctx := HookContext{Context: context.Background()}
	assert.False(t, privilegedRshellEnabled(ctx), "the helper must be disabled when config is absent")

	require.NoError(t, os.WriteFile(filepath.Join(configDir, "datadog.yaml"), []byte(`
private_action_runner:
  restricted_shell:
    privileged:
      enabled: true
`), 0640))
	assert.True(t, privilegedRshellEnabled(ctx))

	managedDir := filepath.Join(configDir, "managed", agentPackage, "stable")
	require.NoError(t, os.MkdirAll(managedDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(managedDir, "datadog.yaml"), []byte(`
private_action_runner:
  restricted_shell:
    privileged:
      enabled: false
`), 0640))
	assert.False(t, privilegedRshellEnabled(ctx), "managed config must override the base config")

	require.NoError(t, os.Setenv(privilegedRshellEnabledEnv, "true"))
	assert.True(t, privilegedRshellEnabled(ctx), "the environment must override file config")
}

func TestInstallableUnitsFiltersPrivilegedRshell(t *testing.T) {
	units := []string{
		"datadog-agent.service",
		"datadog-agent-rshell-privileged.service",
		privilegedRshellSocketStable,
		"datadog-agent-action.service",
	}

	ctx := HookContext{Context: context.Background(), PackagePath: t.TempDir()}
	assert.Equal(t, []string{"datadog-agent.service", "datadog-agent-action.service"}, installableUnits(ctx, units))
	assert.Len(t, units, 4, "filtering must not mutate the lifecycle cleanup list")
}

func TestExperimentStartUnits(t *testing.T) {
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skip("privileged rshell is supported only on amd64 and arm64")
	}

	packagePath := t.TempDir()
	binaryPath := filepath.Join(packagePath, privilegedRshellBinaryRelPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(binaryPath), 0755))
	require.NoError(t, os.WriteFile(binaryPath, []byte("rshell"), 0755))

	originalGetLandlockABIVersion := getLandlockABIVersion
	t.Cleanup(func() { getLandlockABIVersion = originalGetLandlockABIVersion })

	getLandlockABIVersion = func() (int, error) { return privilegedRshellMinLandlockABI, nil }
	t.Setenv(privilegedRshellEnabledEnv, "true")
	ctx := HookContext{Context: context.Background(), PackagePath: packagePath}
	assert.Equal(t,
		[]string{"datadog-agent-exp.service", privilegedRshellSocketExp},
		experimentStartUnits(ctx, "datadog-agent-exp.service"),
	)

	t.Setenv(privilegedRshellEnabledEnv, "false")
	assert.Equal(t,
		[]string{"datadog-agent-exp.service"},
		experimentStartUnits(ctx, "datadog-agent-exp.service"),
	)

	t.Setenv(privilegedRshellEnabledEnv, "true")
	getLandlockABIVersion = func() (int, error) { return 0, errors.New("landlock unavailable") }
	assert.Equal(t,
		[]string{"datadog-agent-exp.service"},
		experimentStartUnits(ctx, "datadog-agent-exp.service"),
	)
}

func TestStopProcmgrOnOptOut(t *testing.T) {
	originalInitSystem := currentInitSystem
	originalStop := stopProcmgrService
	t.Cleanup(func() {
		currentInitSystem = originalInitSystem
		stopProcmgrService = originalStop
	})

	var stopped []service.Type
	stopProcmgrService = func(_ HookContext, manager service.Type) error {
		stopped = append(stopped, manager)
		return errors.New("not running")
	}
	ctx := HookContext{Context: context.Background(), PackagePath: t.TempDir()}

	currentInitSystem = func() service.Type { return service.SystemdType }
	t.Setenv("DD_PROCESS_MANAGER_ENABLED", "false")
	stopProcmgrOnOptOut(ctx)
	assert.Empty(t, stopped)

	currentInitSystem = func() service.Type { return service.UpstartType }
	stopProcmgrOnOptOut(ctx)
	assert.Equal(t, []service.Type{service.UpstartType}, stopped)

	require.NoError(t, os.Unsetenv("DD_PROCESS_MANAGER_ENABLED"))
	stopped = nil
	stopProcmgrOnOptOut(ctx)
	assert.Empty(t, stopped)

	t.Setenv("DD_PROCESS_MANAGER_ENABLED", "true")
	stopProcmgrOnOptOut(ctx)
	assert.Empty(t, stopped)

	currentInitSystem = func() service.Type { return service.SysvinitType }
	t.Setenv("DD_PROCESS_MANAGER_ENABLED", "FALSE")
	stopProcmgrOnOptOut(ctx)
	assert.Equal(t, []service.Type{service.SysvinitType}, stopped)
}

// TestOnlyOwnerOfProcmgrStopsItOnOptOut checks that DDOT, which shares EnableStable,
// does not stop the main Agent's procmgr.
func TestOnlyOwnerOfProcmgrStopsItOnOptOut(t *testing.T) {
	stubServiceManager(t, service.UpstartType, service.UpstartType)
	originalStop := stopProcmgrService
	t.Cleanup(func() {
		stopProcmgrService = originalStop
	})

	var stopped []service.Type
	stopProcmgrService = func(_ HookContext, manager service.Type) error {
		stopped = append(stopped, manager)
		return nil
	}
	t.Setenv("DD_PROCESS_MANAGER_ENABLED", "false")
	ctx := HookContext{Context: context.Background(), PackagePath: t.TempDir(), PackageType: PackageTypeDEB}

	require.NoError(t, agentDDOTService.EnableStable(ctx))
	assert.Empty(t, stopped)

	require.NoError(t, agentService.EnableStable(ctx))
	assert.Equal(t, []service.Type{service.UpstartType}, stopped)
}

func stubServiceManager(t *testing.T, manager service.Type, initSystem service.Type) {
	t.Helper()
	originalManager := currentServiceManager
	originalInitSystem := currentInitSystem
	currentServiceManager = func(string) service.Type { return manager }
	currentInitSystem = func() service.Type { return initSystem }
	t.Cleanup(func() {
		currentServiceManager = originalManager
		currentInitSystem = originalInitSystem
	})
}

// TestProcmgrOnSysVAndUpstartKeepsPlainResults covers the procmgr branches that do not shell out.
func TestProcmgrOnSysVAndUpstartKeepsPlainResults(t *testing.T) {
	t.Setenv("DD_PROCESS_MANAGER_ENABLED", "")
	for _, initSystem := range []service.Type{service.UpstartType, service.SysvinitType} {
		t.Run(string(initSystem), func(t *testing.T) {
			stubServiceManager(t, service.ProcmgrType, initSystem)
			ctx := HookContext{Context: context.Background(), PackagePath: t.TempDir(), PackageType: PackageTypeDEB}

			assert.NoError(t, agentService.WriteStable(ctx))
			assert.NoError(t, agentService.RemoveStable(ctx))
			assert.NoError(t, agentService.StopExperiment(ctx))
			assert.NoError(t, agentService.RemoveExperiment(ctx))
			assert.EqualError(t, agentService.StartExperiment(ctx), "experiments are not supported on "+string(initSystem))
			assert.EqualError(t, agentService.WriteExperiment(ctx), "experiments are not supported on "+string(initSystem))
			if initSystem == service.UpstartType {
				assert.NoError(t, agentService.EnableStable(ctx))
				assert.NoError(t, agentService.DisableStable(ctx))
			}
		})
	}
}

func TestWriteProcessesOnlyUnderProcmgr(t *testing.T) {
	require.NotEmpty(t, agentService.ProcmgrProcesses)
	stubServiceManager(t, service.UpstartType, service.UpstartType)
	packagePath := t.TempDir()
	require.NoError(t, agentService.WriteProcesses(packagePath))
	_, err := os.Stat(service.ConfigDir(packagePath))
	assert.ErrorIs(t, err, os.ErrNotExist)

	dir := service.ConfigDir(packagePath)
	require.NoError(t, os.MkdirAll(dir, 0755))
	for _, process := range agentService.ProcmgrProcesses {
		require.NoError(t, os.WriteFile(filepath.Join(dir, process), []byte("managed"), 0644))
	}
	custom := filepath.Join(dir, "custom.yaml")
	require.NoError(t, os.WriteFile(custom, []byte("admin"), 0644))
	require.NoError(t, agentService.WriteProcesses(packagePath))
	for _, process := range agentService.ProcmgrProcesses {
		_, err := os.Stat(filepath.Join(dir, process))
		assert.ErrorIs(t, err, os.ErrNotExist)
	}
	assert.FileExists(t, custom)

	stubServiceManager(t, service.ProcmgrType, service.UpstartType)
	require.NoError(t, agentService.WriteProcesses(packagePath))
	for _, process := range agentService.ProcmgrProcesses {
		path := filepath.Join(dir, process)
		assert.FileExists(t, path)
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0644), info.Mode().Perm())
	}
	assert.FileExists(t, custom)
}

// TestSysVAndUpstartServicesStartProcmgr checks the SysV and Upstart lists include procmgr
// ahead of the action service. StopStable reverses the lists.
func TestSysVAndUpstartServicesStartProcmgr(t *testing.T) {
	upstart := []string{"datadog-agent", "datadog-agent-trace", "datadog-agent-process", "datadog-agent-sysprobe", "datadog-agent-security", "datadog-agent-data-plane", "datadog-agent-procmgr", "datadog-agent-action"}
	sysvinit := []string{"datadog-agent", "datadog-agent-trace", "datadog-agent-process", "datadog-agent-security", "datadog-agent-data-plane", "datadog-agent-procmgr", "datadog-agent-action"}
	assert.Equal(t, upstart, agentService.UpstartServices)
	assert.Equal(t, sysvinit, agentService.SysvinitServices)
}

func TestRetiredIntegrationConfigPathsAreDefaultConfigs(t *testing.T) {
	require.NotEmpty(t, retiredIntegrationConfigPaths)
	for _, path := range retiredIntegrationConfigPaths {
		assert.True(t, strings.HasPrefix(path, "conf.d/"), "%s must be below conf.d", path)
		assert.True(t, strings.HasSuffix(path, ".yaml.default"), "%s must be a package-owned default config", path)
		assert.NotContains(t, path, "*", "%s must name one file, not a pattern", path)
	}
}

func TestRetiredIntegrationConfigPathsKeepUserConfigs(t *testing.T) {
	configDir := t.TempDir()
	files := map[string]bool{
		// path relative to configDir: whether it must be removed
		"conf.d/service_discovery.d/conf.yaml.default": true,
		"conf.d/service_discovery.d/conf.yaml":         false,
		"conf.d/discovery.d/conf.yaml.default":         false,
		"conf.d/disk.d/conf.yaml.default":              false,
	}
	for path := range files {
		fullPath := filepath.Join(configDir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0755))
		require.NoError(t, os.WriteFile(fullPath, []byte("instances:\n  - {}\n"), 0644))
	}

	removeRetiredIntegrationConfigs(configDir)
	// A second run, as on the next upgrade, finds nothing to remove.
	removeRetiredIntegrationConfigs(configDir)

	for path, removed := range files {
		_, err := os.Stat(filepath.Join(configDir, path))
		if removed {
			assert.ErrorIs(t, err, os.ErrNotExist, "%s should be removed", path)
		} else {
			assert.NoError(t, err, "%s should be kept", path)
		}
	}
	assert.DirExists(t, filepath.Join(configDir, "conf.d/service_discovery.d"), "the directory holds a user config and must be kept")
}

func TestRemoveRetiredIntegrationConfigsKeepsDirectories(t *testing.T) {
	configDir := t.TempDir()
	// An unexpected directory at a retired path must not be deleted recursively.
	userFile := filepath.Join(configDir, "conf.d/service_discovery.d/conf.yaml.default/keep.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(userFile), 0755))
	require.NoError(t, os.WriteFile(userFile, []byte("instances:\n  - {}\n"), 0644))

	removeRetiredIntegrationConfigs(configDir)

	assert.FileExists(t, userFile)
}

func TestRemoveRetiredIntegrationConfigsStaysInConfigDir(t *testing.T) {
	configDir := t.TempDir()
	outsideDir := t.TempDir()
	// A symlinked parent pointing out of the config directory must not be followed.
	outsideFile := filepath.Join(outsideDir, "conf.yaml.default")
	require.NoError(t, os.WriteFile(outsideFile, []byte("instances:\n  - {}\n"), 0644))
	require.NoError(t, os.MkdirAll(filepath.Join(configDir, "conf.d"), 0755))
	require.NoError(t, os.Symlink(outsideDir, filepath.Join(configDir, "conf.d/service_discovery.d")))

	removeRetiredIntegrationConfigs(configDir)

	assert.FileExists(t, outsideFile)
}

func TestRemoveRetiredIntegrationConfigsSkipsSymlinkedDirectories(t *testing.T) {
	configDir := t.TempDir()
	// A retired integration directory symlinked to an active one must not be cleaned up.
	activeFile := filepath.Join(configDir, "conf.d/discovery.d/conf.yaml.default")
	require.NoError(t, os.MkdirAll(filepath.Dir(activeFile), 0755))
	require.NoError(t, os.WriteFile(activeFile, []byte("instances:\n  - {}\n"), 0644))
	require.NoError(t, os.Symlink("discovery.d", filepath.Join(configDir, "conf.d/service_discovery.d")))

	removeRetiredIntegrationConfigs(configDir)

	assert.FileExists(t, activeFile)
}
