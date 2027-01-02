// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package testutil

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveCurDir(t *testing.T) {
	const (
		staging = "/opt/kmt-ramfs/system-probe-tests"
		pkgDir  = staging + "/pkg/discovery/module"
	)
	getwdErr := func() (string, error) {
		return "", errors.New("getwd should not be called")
	}

	tests := []struct {
		name       string
		caller     string
		executable string
		cwd        string
		getwd      func() (string, error)
		srcDir     string
		workspace  string
		want       string
	}{
		{
			name:       "trimpath basename uses the staged test binary",
			caller:     "impl_linux_test.go",
			executable: pkgDir + "/testsuite",
			getwd:      getwdErr,
			want:       pkgDir,
		},
		{
			name:       "trimpath basename ignores executable without pkg segment",
			caller:     "impl_linux_test.go",
			executable: "/tmp/go-build/test.test",
			cwd:        staging,
			want:       staging,
		},
		{
			name:       "trimpath basename with empty executable falls back to cwd",
			caller:     "impl_linux_test.go",
			executable: "",
			cwd:        staging,
			want:       staging,
		},
		{
			name:       "repo-relative trimpath caller path is relocated onto the working tree",
			caller:     "pkg/discovery/module/impl_linux_test.go",
			executable: "/tmp/go-build/test.test",
			cwd:        staging,
			want:       pkgDir,
		},
		{
			name:       "full caller path is relocated onto the working tree",
			caller:     "/repo/pkg/discovery/module/impl_linux_test.go",
			executable: "/tmp/go-build/test.test",
			cwd:        staging,
			want:       pkgDir,
		},
		{
			name:      "bazel runfiles",
			caller:    "/repo/pkg/discovery/module/impl_linux_test.go",
			getwd:     getwdErr,
			srcDir:    "/tmp/runfiles",
			workspace: "datadog-agent",
			want:      "/tmp/runfiles/datadog-agent/pkg/discovery/module",
		},
		{
			name:       "bazel runfiles takes precedence over pkg executable and does not call getwd",
			caller:     "pkg/discovery/module/impl_linux_test.go",
			executable: pkgDir + "/testsuite",
			getwd:      getwdErr,
			srcDir:     "/tmp/runfiles",
			workspace:  "datadog-agent",
			want:       "/tmp/runfiles/datadog-agent/pkg/discovery/module",
		},
		{
			name:       "bazel runfiles takes precedence over pkg executable even with basename caller",
			caller:     "impl_linux_test.go",
			executable: pkgDir + "/testsuite",
			getwd:      getwdErr,
			srcDir:     "/tmp/runfiles",
			workspace:  "datadog-agent",
			want:       "/tmp/runfiles/datadog-agent",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getwd := tt.getwd
			if getwd == nil {
				cwd := filepath.FromSlash(tt.cwd)
				getwd = func() (string, error) { return cwd, nil }
			}
			got, err := resolveCurDir(
				filepath.FromSlash(tt.caller),
				filepath.FromSlash(tt.executable),
				getwd,
				filepath.FromSlash(tt.srcDir),
				tt.workspace,
			)
			require.NoError(t, err)
			require.Equal(t, filepath.FromSlash(tt.want), got)
		})
	}
}

func TestCurDir(t *testing.T) {
	_, callerFile, _, ok := runtime.Caller(0)
	require.True(t, ok)

	got, err := CurDir()
	require.NoError(t, err)
	t.Logf("runtime.Caller(0)=%q CurDir()=%q", callerFile, got)

	pkgRel := filepath.FromSlash("pkg/network/protocols/http/testutil")
	if srcDir := os.Getenv("TEST_SRCDIR"); srcDir != "" {
		want := filepath.Join(srcDir, os.Getenv("TEST_WORKSPACE"), pkgRel)
		require.Equal(t, want, got)
		return
	}

	exe, err := os.Executable()
	require.NoError(t, err)
	if exeDir := filepath.Dir(exe); filepath.Base(exe) == "testsuite" && rootDir(exeDir) != exeDir {
		require.Equal(t, exeDir, got)
		return
	}

	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(rootDir(cwd), pkgRel), got)

	_, err = os.Stat(filepath.Join(got, "testutil.go"))
	require.NoError(t, err)
}
