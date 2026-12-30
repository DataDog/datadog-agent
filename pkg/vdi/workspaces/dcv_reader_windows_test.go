// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package workspaces

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestOpenDCVLogAllowsRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.log")
	require.NoError(t, os.WriteFile(path, []byte(dcvOldConnect+"\n"), 0600))
	first, info, err := openDCVLog(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Close() })

	require.NoError(t, os.Rename(path, path+".1"))
	require.NoError(t, os.WriteFile(path, []byte(dcvNewConnect+"\n"), 0600))
	second, nextInfo, err := openDCVLog(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close() })
	require.NotEqual(t, dcvFileID(info), dcvFileID(nextInfo))
}

func TestOpenDCVLogRejectsRedirects(t *testing.T) {
	dir := t.TempDir()
	targetDir := filepath.Join(dir, "fixture-target")
	require.NoError(t, os.Mkdir(targetDir, 0700))
	file := filepath.Join(targetDir, "fixture.log")
	require.NoError(t, os.WriteFile(file, []byte(dcvOldConnect+"\n"), 0600))

	t.Run("directory", func(t *testing.T) {
		_, _, err := openDCVLog(targetDir)
		require.ErrorIs(t, err, ErrDCVRead)
	})
	t.Run("symlink leaf", func(t *testing.T) {
		link := filepath.Join(dir, "fixture-link.log")
		err := os.Symlink(file, link)
		if errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
			t.Skip("symlink creation requires Windows privileges")
		}
		require.NoError(t, err)
		_, _, err = openDCVLog(link)
		require.ErrorIs(t, err, ErrDCVRead)
	})
	t.Run("junction ancestor", func(t *testing.T) {
		junction := filepath.Join(dir, "fixture-junction")
		out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, targetDir).CombinedOutput()
		require.NoError(t, err, "%s", out)
		_, _, err = openDCVLog(filepath.Join(junction, "fixture.log"))
		require.ErrorIs(t, err, ErrDCVRead)
	})
}
