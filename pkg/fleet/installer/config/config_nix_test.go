// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !windows

package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	installerErrors "github.com/DataDog/datadog-agent/pkg/fleet/installer/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDirectories_GetState(t *testing.T) {
	tmpDir := t.TempDir()
	stablePath := filepath.Join(tmpDir, "stable")
	experimentPath := filepath.Join(tmpDir, "experiment")

	err := os.MkdirAll(stablePath, 0755)
	assert.NoError(t, err)
	err = os.MkdirAll(experimentPath, 0755)
	assert.NoError(t, err)

	dirs := &Directories{
		StablePath:     stablePath,
		ExperimentPath: experimentPath,
	}

	// Test with no deployment IDs
	state, err := dirs.GetState()
	assert.NoError(t, err)
	assert.Equal(t, "", state.StableDeploymentID)
	assert.Equal(t, "", state.ExperimentDeploymentID)

	// Test with stable deployment ID only
	err = os.WriteFile(filepath.Join(stablePath, deploymentIDFile), []byte("stable-123"), 0644)
	assert.NoError(t, err)

	state, err = dirs.GetState()
	assert.NoError(t, err)
	assert.Equal(t, "stable-123", state.StableDeploymentID)
	assert.Equal(t, "", state.ExperimentDeploymentID)

	// Test with both deployment IDs
	err = os.WriteFile(filepath.Join(experimentPath, deploymentIDFile), []byte("experiment-456"), 0644)
	assert.NoError(t, err)

	state, err = dirs.GetState()
	assert.NoError(t, err)
	assert.Equal(t, "stable-123", state.StableDeploymentID)
	assert.Equal(t, "experiment-456", state.ExperimentDeploymentID)

	// Test with symlinked experiment (should clear experiment deployment ID)
	err = os.Remove(filepath.Join(experimentPath, deploymentIDFile))
	assert.NoError(t, err)
	err = os.Symlink(filepath.Join(stablePath, deploymentIDFile), filepath.Join(experimentPath, deploymentIDFile))
	assert.NoError(t, err)

	state, err = dirs.GetState()
	assert.NoError(t, err)
	assert.Equal(t, "stable-123", state.StableDeploymentID)
	assert.Equal(t, "", state.ExperimentDeploymentID)
}

func writeConfigV2(t *testing.T, v2Dir string) {
	managedDir := filepath.Join(v2Dir, "managed", "datadog-agent")
	err := os.MkdirAll(managedDir, 0755)
	assert.NoError(t, err)
	err = os.MkdirAll(filepath.Join(managedDir, "v2"), 0755)
	assert.NoError(t, err)
	assert.NoError(t, os.WriteFile(filepath.Join(managedDir, "v2", "datadog.yaml"), []byte("log_level: debug\n"), 0644))
	assert.NoError(t, os.WriteFile(filepath.Join(managedDir, "v2", "application_monitoring.yaml"), []byte("enabled: true\n"), 0644))
	assert.NoError(t, os.MkdirAll(filepath.Join(managedDir, "v2", "conf.d", "mycheck.d"), 0755))
	assert.NoError(t, os.WriteFile(filepath.Join(managedDir, "v2", "conf.d", "mycheck.d", "config.yaml"), []byte("foo: bar\n"), 0644))

	// Create the stable and experiment symlinks
	err = os.Symlink(filepath.Join(managedDir, "v2"), filepath.Join(managedDir, "stable"))
	assert.NoError(t, err)
	err = os.Symlink(filepath.Join(managedDir, "v2"), filepath.Join(managedDir, "experiment"))
	assert.NoError(t, err)
}

func assertConfigV2(t *testing.T, v2Dir string) {
	// /managed/datadog-agent/stable -> /etc/datadog-agent/managed/datadog-agent/v2
	// /managed/datadog-agent/experiment -> /etc/datadog-agent/managed/datadog-agent/v2
	// /managed/datadog-agent/v2/
	//     datadog.yaml
	//     application_monitoring.yaml
	//     conf.d/mycheck.d/config.yaml
	managedDir := filepath.Join(v2Dir, "managed", "datadog-agent")
	info, err := os.Lstat(filepath.Join(managedDir, "v2"))
	assert.NoError(t, err)
	assert.True(t, info.Mode()&os.ModeDir != 0)
	info, err = os.Stat(filepath.Join(managedDir, "v2", "datadog.yaml"))
	assert.NoError(t, err)
	assert.True(t, info.Mode()&os.ModeSymlink == 0)
	info, err = os.Lstat(filepath.Join(managedDir, "v2", "application_monitoring.yaml"))
	assert.NoError(t, err)
	assert.True(t, info.Mode()&os.ModeSymlink == 0)
	info, err = os.Lstat(filepath.Join(managedDir, "v2", "conf.d", "mycheck.d", "config.yaml"))
	assert.NoError(t, err)
	assert.True(t, info.Mode()&os.ModeSymlink == 0)

	info, err = os.Lstat(filepath.Join(managedDir, "stable"))
	assert.NoError(t, err)
	assert.True(t, info.Mode()&os.ModeSymlink != 0)
	info, err = os.Lstat(filepath.Join(managedDir, "experiment"))
	assert.NoError(t, err)
	assert.True(t, info.Mode()&os.ModeSymlink != 0)

	// v2Dir/conf.d/mychecks.d/config.yaml does not exists
	_, err = os.Lstat(filepath.Join(v2Dir, "conf.d", "mycheck.d", "config.yaml"))
	assert.Error(t, err)
	assert.True(t, os.IsNotExist(err))
}

func assertConfigV3(t *testing.T, v3Dir string) {
	// Check the content of the v3 directory
	// /managed/datadog-agent/stable
	//     application_monitoring.yaml
	// No more symlinks
	managedDir := filepath.Join(v3Dir, "managed", "datadog-agent")
	_, err := os.Stat(filepath.Join(managedDir, "experiment"))
	assert.Error(t, err)
	assert.True(t, os.IsNotExist(err))

	_, err = os.Stat(filepath.Join(managedDir, "v2"))
	assert.Error(t, err)
	assert.True(t, os.IsNotExist(err))

	stableInfo, err := os.Lstat(filepath.Join(managedDir, "stable"))
	assert.NoError(t, err)
	assert.True(t, stableInfo.Mode()&os.ModeSymlink == 0)

	// Check the files are not here anymore, except application_monitoring.yaml
	_, err = os.Lstat(filepath.Join(managedDir, "stable", "datadog.yaml"))
	assert.Error(t, err)
	assert.True(t, os.IsNotExist(err))
	info, err := os.Lstat(filepath.Join(managedDir, "stable", "application_monitoring.yaml"))
	assert.NoError(t, err)
	assert.True(t, info.Mode()&os.ModeSymlink == 0)
	_, err = os.Lstat(filepath.Join(managedDir, "stable", "conf.d", "mycheck.d", "config.yaml"))
	assert.Error(t, err)
	assert.True(t, os.IsNotExist(err))

	// v3Dir/conf.d/mychecks.d/config.yaml exists
	_, err = os.Lstat(filepath.Join(v3Dir, "conf.d", "mycheck.d", "config.yaml"))
	assert.NoError(t, err)
	assert.True(t, info.Mode()&os.ModeSymlink == 0)
}

func assertDeploymentID(t *testing.T, dirs *Directories, stableDeploymentID string, experimentDeploymentID string) {
	state, err := dirs.GetState()
	assert.NoError(t, err)
	assert.Equal(t, stableDeploymentID, state.StableDeploymentID)
	assert.Equal(t, experimentDeploymentID, state.ExperimentDeploymentID)
}

// skipLegacyMigrationOnDarwin skips a test of the legacy layout migration, which macOS never runs.
func skipLegacyMigrationOnDarwin(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "darwin" {
		t.Skip("macOS never had the legacy installer's managed/ layout")
	}
}

// TestWriteExperimentSkipsTheLegacyMigrationOnDarwin pins that macOS never folds a managed/
// layout into an experiment: on macOS that layout can only be one the Agent's account planted.
func TestWriteExperimentSkipsTheLegacyMigrationOnDarwin(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the legacy layout migration runs on Linux")
	}
	stableDirPath := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(stableDirPath, "managed", "datadog-agent"), 0755))
	writeConfigV2(t, stableDirPath)

	dirs := &Directories{
		StablePath:     stableDirPath,
		ExperimentPath: filepath.Join(t.TempDir(), "experiment"),
	}
	require.NoError(t, dirs.WriteExperiment(context.Background(), Operations{DeploymentID: "experiment-1"}))

	assertConfigV2(t, dirs.ExperimentPath)
}

func TestConfigV2ToV3(t *testing.T) {
	skipLegacyMigrationOnDarwin(t)
	stableDirPath := t.TempDir()
	stableManagedDirPath := filepath.Join(stableDirPath, "managed", "datadog-agent")
	err := os.MkdirAll(stableManagedDirPath, 0755)
	assert.NoError(t, err)

	// Create a v2 tree
	writeConfigV2(t, stableDirPath)
	assertConfigV2(t, stableDirPath) // Make sure it's correct

	// Convert v2 to v3
	experimentDirPath := t.TempDir()
	dirs := &Directories{
		StablePath:     stableDirPath,
		ExperimentPath: experimentDirPath,
	}

	assertDeploymentID(t, dirs, "", "")

	err = dirs.WriteExperiment(context.Background(), Operations{
		DeploymentID: "experiment-456",
		FileOperations: []FileOperation{
			{FileOperationType: FileOperationMergePatch, FilePath: "/datadog.yaml", Patch: []byte(`{"log_level": "info"}`)},
		},
	})
	assert.NoError(t, err)

	assertDeploymentID(t, dirs, "", "experiment-456")

	assertConfigV2(t, stableDirPath) // Make sure nothing changed
	assertConfigV3(t, experimentDirPath)

	// Promote
	err = dirs.PromoteExperiment(context.Background())
	assert.NoError(t, err)
	assertConfigV3(t, stableDirPath) // Make sure it changed

	assertDeploymentID(t, dirs, "experiment-456", "")
}

func TestConfigV2Rollback(t *testing.T) {
	skipLegacyMigrationOnDarwin(t)
	stableDirPath := t.TempDir()
	stableManagedDirPath := filepath.Join(stableDirPath, "managed", "datadog-agent")
	err := os.MkdirAll(stableManagedDirPath, 0755)
	assert.NoError(t, err)

	// Create a v2 tree
	writeConfigV2(t, stableDirPath)
	assertConfigV2(t, stableDirPath) // Make sure it's correct

	// Convert v2 to v3
	experimentDirPath := t.TempDir()
	dirs := &Directories{
		StablePath:     stableDirPath,
		ExperimentPath: experimentDirPath,
	}

	err = dirs.WriteExperiment(context.Background(), Operations{
		DeploymentID: "experiment-456",
		FileOperations: []FileOperation{
			{FileOperationType: FileOperationMergePatch, FilePath: "/datadog.yaml", Patch: []byte(`{"log_level": "info"}`)},
		},
	})
	assert.NoError(t, err)

	assertConfigV2(t, stableDirPath) // Make sure nothing changed
	assertConfigV3(t, experimentDirPath)

	assertDeploymentID(t, dirs, "", "experiment-456")

	// Rollback
	err = dirs.RemoveExperiment(context.Background())
	assert.NoError(t, err)
	assertConfigV2(t, stableDirPath) // Make sure it's still v2

	// Write again
	err = dirs.WriteExperiment(context.Background(), Operations{
		DeploymentID: "experiment-789",
		FileOperations: []FileOperation{
			{FileOperationType: FileOperationMergePatch, FilePath: "/datadog.yaml", Patch: []byte(`{"log_level": "info"}`)},
		},
	})
	assert.NoError(t, err)
	assertConfigV2(t, stableDirPath) // Make sure it's still v2
	assertConfigV3(t, experimentDirPath)

	// Promote
	err = dirs.PromoteExperiment(context.Background())
	assert.NoError(t, err)
	assertConfigV3(t, stableDirPath) // Make sure it changed

	assertDeploymentID(t, dirs, "experiment-789", "")
}

// filepath.Match's '*' matches any run of non-Separator characters, and Separator
// is '\\' on Windows while these paths are normalised to forward slashes. So on
// Windows '*' already spans '/' and the patterns admit nested paths regardless of
// this entry — these assertions only hold where '/' is the separator.
func TestOperationApply_NestedPathsStayDisallowed(t *testing.T) {
	for _, filePath := range []string{
		"/conf.d/mycheck.d/credentials/creds.yaml",
		"/conf.d/snmp.d/profiles/my-profile.yaml",
		"/conf.d/snmp.d/credentials/nested/creds.yaml",
	} {
		t.Run(filePath, func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			require.NoError(t, err)
			defer root.Close()

			op := &FileOperation{
				FileOperationType: FileOperationMergePatch,
				FilePath:          filePath,
				Patch:             []byte(`{"foo": "bar"}`),
			}

			err = op.apply(context.Background(), root)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "not allowed")
		})
	}
}

// TestWriteExperimentRefusesAHardLinkedFile pins that an experiment is not built from a tree holding
// a regular file with more than one link: the Agent's account could have linked a file it cannot
// read, which the copy would turn into an independent file.
func TestWriteExperimentRefusesAHardLinkedFile(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Linux's fs.protected_hardlinks keeps the Agent's account from linking files it does not own")
	}
	tmpDir := t.TempDir()
	dirs := &Directories{
		StablePath:     filepath.Join(tmpDir, "stable"),
		ExperimentPath: filepath.Join(tmpDir, "experiment"),
	}
	require.NoError(t, os.MkdirAll(dirs.StablePath, 0755))
	outside := filepath.Join(tmpDir, "outside.yaml")
	require.NoError(t, os.WriteFile(outside, []byte("secret: 1\n"), 0600))
	require.NoError(t, os.Link(outside, filepath.Join(dirs.StablePath, "linked.yaml")))

	err := dirs.WriteExperiment(context.Background(), Operations{DeploymentID: "experiment-1"})
	require.ErrorContains(t, err, "refusing to copy linked.yaml")
}

// TestWriteExperimentCopiesASingleLinkTree pins that the copy check lets an ordinary tree through,
// symlinks and nested files included.
func TestWriteExperimentCopiesASingleLinkTree(t *testing.T) {
	tmpDir := t.TempDir()
	dirs := &Directories{
		StablePath:     filepath.Join(tmpDir, "stable"),
		ExperimentPath: filepath.Join(tmpDir, "experiment"),
	}
	require.NoError(t, os.MkdirAll(filepath.Join(dirs.StablePath, "conf.d"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dirs.StablePath, "datadog.yaml"), []byte("api_key: x\n"), 0640))
	require.NoError(t, os.WriteFile(filepath.Join(dirs.StablePath, "conf.d", "check.yaml"), nil, 0640))
	require.NoError(t, os.Symlink("datadog.yaml", filepath.Join(dirs.StablePath, "link.yaml")))

	require.NoError(t, dirs.WriteExperiment(context.Background(), Operations{DeploymentID: "experiment-1"}))
	content, err := os.ReadFile(filepath.Join(dirs.ExperimentPath, "datadog.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "api_key: x\n", string(content))
	target, err := os.Readlink(filepath.Join(dirs.ExperimentPath, "link.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "datadog.yaml", target)
}

// TestPromoteExperimentWithoutExperiment pins that a promote with no experiment deployed, where
// the experiment path is the link to the stable directory, leaves the stable directory in place.
func TestPromoteExperimentWithoutExperiment(t *testing.T) {
	dirs := setupPromote(t)
	require.NoError(t, dirs.RemoveExperiment(context.Background()))

	require.Error(t, dirs.PromoteExperiment(context.Background()))

	info, err := os.Lstat(dirs.StablePath)
	require.NoError(t, err)
	assert.True(t, info.IsDir())
	assertDeploymentID(t, dirs, "stable-1", "")
}

// setupPromote returns directories with a stable configuration and an experiment that changes it.
func setupPromote(t *testing.T) *Directories {
	t.Helper()
	root := t.TempDir()
	dirs := &Directories{
		StablePath:     filepath.Join(root, "etc"),
		ExperimentPath: filepath.Join(root, "etc-exp"),
	}
	require.NoError(t, os.Mkdir(dirs.StablePath, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dirs.StablePath, deploymentIDFile), []byte("stable-1"), 0640))
	require.NoError(t, os.WriteFile(filepath.Join(dirs.StablePath, "datadog.yaml"), []byte("log_level: info\n"), 0640))
	require.NoError(t, dirs.WriteExperiment(context.Background(), Operations{
		DeploymentID: "experiment-1",
		FileOperations: []FileOperation{
			{FileOperationType: FileOperationMergePatch, FilePath: "/datadog.yaml", Patch: []byte(`{"log_level": "debug"}`)},
		},
	}))
	assertDeploymentID(t, dirs, "stable-1", "experiment-1")
	return dirs
}

// assertPromoted checks that the experiment set up by setupPromote is now the stable configuration
// and that nothing is left beside it.
func assertPromoted(t *testing.T, dirs *Directories) {
	t.Helper()
	assertDeploymentID(t, dirs, "experiment-1", "")
	target, err := os.Readlink(dirs.ExperimentPath)
	require.NoError(t, err)
	assert.Equal(t, dirs.StablePath, target)
	content, err := os.ReadFile(filepath.Join(dirs.StablePath, "datadog.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(content), "debug")
	backups, err := filepath.Glob(filepath.Join(filepath.Dir(dirs.StablePath), "datadog-backup*"))
	require.NoError(t, err)
	assert.Empty(t, backups)
}

// overrideExchange replaces exchangeDirectories for the duration of the test.
func overrideExchange(t *testing.T, exchange func(a, b string) error) {
	t.Helper()
	original := exchangeDirectories
	exchangeDirectories = exchange
	t.Cleanup(func() { exchangeDirectories = original })
}

func TestPromoteExperimentExchanges(t *testing.T) {
	dirs := setupPromote(t)
	require.NoError(t, dirs.PromoteExperiment(context.Background()))
	assertPromoted(t, dirs)
}

func TestPromoteExperimentFallsBackToRenames(t *testing.T) {
	dirs := setupPromote(t)
	overrideExchange(t, func(string, string) error { return errors.ErrUnsupported })
	require.NoError(t, dirs.PromoteExperiment(context.Background()))
	assertPromoted(t, dirs)
}

func TestPromoteExperimentReturnsExchangeErrors(t *testing.T) {
	dirs := setupPromote(t)
	overrideExchange(t, func(string, string) error { return syscall.EIO })
	require.ErrorIs(t, dirs.PromoteExperiment(context.Background()), syscall.EIO)
	assertDeploymentID(t, dirs, "stable-1", "experiment-1")
}

// TestPromoteExperimentRefusesAnIncompleteExperiment pins that a promote leaves the stable
// configuration in place when the experiment has no deployment ID, as a write that did not
// complete leaves it.
func TestPromoteExperimentRefusesAnIncompleteExperiment(t *testing.T) {
	dirs := setupPromote(t)
	require.NoError(t, os.Remove(filepath.Join(dirs.ExperimentPath, deploymentIDFile)))

	require.Error(t, dirs.PromoteExperiment(context.Background()))

	assertDeploymentID(t, dirs, "stable-1", "")
	content, err := os.ReadFile(filepath.Join(dirs.StablePath, "datadog.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "log_level: info\n", string(content))
	info, err := os.Lstat(dirs.ExperimentPath)
	require.NoError(t, err)
	assert.True(t, info.IsDir())
}

// TestWriteExperimentWithSymlinkedDatadogYAML pins that an experiment never writes through a
// datadog.yaml symlink that leaves the config directory, and patches one that stays inside it.
func TestWriteExperimentWithSymlinkedDatadogYAML(t *testing.T) {
	tests := []struct {
		name          string
		target        func(outside string) string
		escapesConfig bool
	}{
		{name: "absolute symlink outside", target: func(outside string) string { return outside }, escapesConfig: true},
		{name: "relative symlink outside", target: func(string) string { return "../outside/datadog.yaml" }, escapesConfig: true},
		{name: "relative symlink inside", target: func(string) string { return "managed.yaml" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			dirs := &Directories{
				StablePath:     filepath.Join(tmpDir, "stable"),
				ExperimentPath: filepath.Join(tmpDir, "experiment"),
			}
			require.NoError(t, os.MkdirAll(dirs.StablePath, 0755))
			require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "outside"), 0755))
			outside := filepath.Join(tmpDir, "outside", "datadog.yaml")
			require.NoError(t, os.WriteFile(outside, []byte("api_key: x\n"), 0640))
			require.NoError(t, os.WriteFile(filepath.Join(dirs.StablePath, "managed.yaml"), []byte("api_key: x\n"), 0640))
			require.NoError(t, os.Symlink(tt.target(outside), filepath.Join(dirs.StablePath, "datadog.yaml")))

			err := dirs.WriteExperiment(context.Background(), Operations{
				DeploymentID: "experiment-1",
				FileOperations: []FileOperation{{
					FileOperationType: FileOperationMergePatch,
					FilePath:          "/datadog.yaml",
					Patch:             []byte(`{"log_level": "debug"}`),
				}},
			})

			outsideContent, readErr := os.ReadFile(outside)
			require.NoError(t, readErr)
			assert.Equal(t, "api_key: x\n", string(outsideContent))
			if tt.escapesConfig {
				require.Error(t, err)
				assert.Equal(t, installerErrors.ErrFilesystemIssue, installerErrors.GetCode(err))
				assert.ErrorContains(t, err, "/datadog.yaml is a symbolic link to a file outside the configuration directory")
				return
			}
			require.NoError(t, err)
			stableContent, readErr := os.ReadFile(filepath.Join(dirs.StablePath, "managed.yaml"))
			require.NoError(t, readErr)
			assert.Equal(t, "api_key: x\n", string(stableContent))
			experimentContent, readErr := os.ReadFile(filepath.Join(dirs.ExperimentPath, "managed.yaml"))
			require.NoError(t, readErr)
			assert.Contains(t, string(experimentContent), "log_level: debug")
		})
	}
}
