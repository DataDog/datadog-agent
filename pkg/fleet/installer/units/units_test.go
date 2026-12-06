// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package units

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestServiceName(t *testing.T) {
	assert.Equal(t, "datadog-agent-trace.service", New(nil, Systemd, "datadog-agent-trace.service", "").ServiceName(false))
	assert.Equal(t, "datadog-agent-trace-exp.service", New(nil, Systemd, "datadog-agent-trace.service", "").ServiceName(true))
	assert.Equal(t, "datadog-agent-rshell-privileged-exp.socket", New(nil, Systemd, "datadog-agent-rshell-privileged.socket", "").ServiceName(true))
}

func TestSystemdLocationFollowsThePackageType(t *testing.T) {
	u := New(nil, Systemd, "datadog-agent.service", "")
	for pkg, dir := range map[PackageType]string{
		PackageTypeOCI: "/etc/systemd/system",
		PackageTypeDEB: "/lib/systemd/system",
		PackageTypeRPM: "/usr/lib/systemd/system",
	} {
		dest, err := u.Path(pkg, true)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dir, "datadog-agent-exp.service"), dest)
	}
	_, err := u.Path(PackageTypeMSI, false)
	assert.Error(t, err)
}

func TestRPMUsesTheDEBRendering(t *testing.T) {
	u := New(nil, Systemd, "datadog-agent.service", "")
	assert.Equal(t, u.embeddedPath(PackageTypeDEB, false), u.embeddedPath(PackageTypeRPM, false))
}

func TestProcessesLiveInThePackageRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Linux package roots are not Windows paths")
	}
	u := New(nil, Procmgr, "datadog-agent-ddot.yaml", "")
	for _, tc := range []struct {
		pkg  PackageType
		exp  bool
		dest string
	}{
		{PackageTypeOCI, false, "/opt/datadog-packages/datadog-agent/stable/processes.d/datadog-agent-ddot.yaml"},
		{PackageTypeOCI, true, "/opt/datadog-packages/datadog-agent/experiment/processes.d/datadog-agent-ddot.yaml"},
		{PackageTypeDEB, false, "/opt/datadog-agent/processes.d/datadog-agent-ddot.yaml"},
		{PackageTypeRPM, true, "/opt/datadog-agent/processes.d/datadog-agent-ddot.yaml"},
	} {
		dest, err := u.Path(tc.pkg, tc.exp)
		require.NoError(t, err)
		assert.Equal(t, tc.dest, dest)
	}
}

func TestLaunchDaemonsLiveInTheSystemDomain(t *testing.T) {
	u := New(nil, Launchd, "com.datadoghq.agent", "")
	dest, err := u.Path(PackageTypeDMG, true)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join("/Library/LaunchDaemons", "com.datadoghq.agent-exp.plist"), dest)
}

func TestNameOnlyUnitsAreNotWritten(t *testing.T) {
	assert.Error(t, New(nil, Upstart, "datadog-agent", "").Write(PackageTypeDEB, false))
	assert.Error(t, New(nil, Systemd, "datadog-installer.service", "").Write(PackageTypeOCI, false))
}

func TestWriteFileReplacesAtomically(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "processes.d", "a.yaml")
	require.NoError(t, writeFile(dest, []byte("old"), false))
	require.NoError(t, writeFile(dest, []byte("new"), false))

	content, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Equal(t, "new", string(content))
	if runtime.GOOS != "windows" {
		info, err := os.Stat(dest)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0644), info.Mode().Perm())
	}
	entries, err := os.ReadDir(filepath.Dir(dest))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "the temporary file must not be left behind")
}

func TestRemoveFileKeepsTheDirectory(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "a.yaml")
	require.NoError(t, writeFile(dest, nil, false))

	require.NoError(t, removeFile(dest))
	assert.NoFileExists(t, dest)
	assert.DirExists(t, filepath.Dir(dest))
	assert.NoError(t, removeFile(dest), "a missing file is not an error")
	assert.NoError(t, removeFile(filepath.Join(t.TempDir(), "missing", "a.yaml")), "a missing directory is not an error")
}

func TestRemoveFileDoesNotFollowSymlinkedDir(t *testing.T) {
	target := t.TempDir()
	require.NoError(t, writeFile(filepath.Join(target, "a.yaml"), nil, false))
	link := filepath.Join(t.TempDir(), "processes.d")
	require.NoError(t, os.Symlink(target, link))

	require.NoError(t, removeFile(filepath.Join(link, "a.yaml")))
	assert.FileExists(t, filepath.Join(target, "a.yaml"))
}

// TestResolvePlaceholdersEscapesApostrophesInRoots asserts through yaml.Unmarshal rather than on
// the rendered string: an install root containing an apostrophe used to close the single-quoted
// scalar early, and the resulting catalog entry failed to parse with nothing naming the install
// path as the cause.
func TestResolvePlaceholdersEscapesApostrophesInRoots(t *testing.T) {
	template := []byte("command: '" + InstallRootPlaceholder + "/bin/agent/privateactionrunner.exe'\n" +
		"args:\n  - '" + EtcRootPlaceholder + "/datadog.yaml'\n" +
		"condition_path_exists: '" + PackageRootPlaceholder + "/ext/ddot'\n")
	out := resolvePlaceholders(template, `C:/Program Files/D'atadog Agent`, `C:/ProgramData/D'atadog`, `C:/ProgramData/D'atadog/packages/datadog-agent/1.0`)

	var doc struct {
		Command             string   `yaml:"command"`
		Args                []string `yaml:"args"`
		ConditionPathExists string   `yaml:"condition_path_exists"`
	}
	require.NoError(t, yaml.Unmarshal(out, &doc))
	assert.Equal(t, `C:/Program Files/D'atadog Agent/bin/agent/privateactionrunner.exe`, doc.Command)
	assert.Equal(t, []string{`C:/ProgramData/D'atadog/datadog.yaml`}, doc.Args)
	assert.Equal(t, `C:/ProgramData/D'atadog/packages/datadog-agent/1.0/ext/ddot`, doc.ConditionPathExists)
}
