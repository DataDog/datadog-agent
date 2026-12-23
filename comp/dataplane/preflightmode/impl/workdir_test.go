// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || windows || darwin

package preflightmodeimpl

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
)

// These tests live outside preflightmode_test.go because that file is Unix-only. The fallback
// matters on Windows too, and nothing here needs the fake ADP.

// useFallbackWorkDirParents replaces the fallback candidates for one test.
func useFallbackWorkDirParents(t *testing.T, parents ...string) {
	t.Helper()
	original := fallbackWorkDirParents
	fallbackWorkDirParents = func() []string { return parents }
	t.Cleanup(func() { fallbackWorkDirParents = original })
}

// failRunPathWorkDir makes creating the working directory under run_path fail with errno, as a
// read-only filesystem does. A read-only directory cannot do this when the tests run as root.
func failRunPathWorkDir(t *testing.T, errno syscall.Errno) {
	t.Helper()
	original := mkdirRunPathWorkDir
	mkdirRunPathWorkDir = func(path string, _ fs.FileMode) error {
		return &fs.PathError{Op: "mkdir", Path: path, Err: errno}
	}
	t.Cleanup(func() { mkdirRunPathWorkDir = original })
}

// failTempWorkDir does the same for the fallback candidates.
func failTempWorkDir(t *testing.T, errno syscall.Errno) {
	t.Helper()
	original := mkdirTempWorkDir
	mkdirTempWorkDir = func(dir, _ string) (string, error) {
		return "", &fs.PathError{Op: "mkdirtemp", Path: dir, Err: errno}
	}
	t.Cleanup(func() { mkdirTempWorkDir = original })
}

// shortDir returns a temporary directory whose path is short enough for the DogStatsD socket. On
// macOS, t.TempDir() is under /var/folders/..., and a socket path under it can be longer than
// maxUnixSocketPath.
func shortDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return t.TempDir()
	}
	dir, err := os.MkdirTemp("/tmp", "ddadp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// newWorkDirComponent returns a component that can run prepareWorkDir, with run_path set.
func newWorkDirComponent(t *testing.T, runPath string) *preflightModeComponent {
	t.Helper()
	cfg := configmock.New(t)
	cfg.Set("run_path", runPath, pkgconfigmodel.SourceAgentRuntime)
	return &preflightModeComponent{config: cfg, log: logmock.New(t)}
}

// entries returns the names in dir.
func entries(t *testing.T, dir string) []string {
	t.Helper()
	des, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(des))
	for _, de := range des {
		names = append(names, de.Name())
	}
	return names
}

func TestPrepareWorkDirPrefersRunPath(t *testing.T) {
	runPath := shortDir(t)
	fallback := shortDir(t)
	useFallbackWorkDirParents(t, fallback)

	dir, _, err := newWorkDirComponent(t, runPath).prepareWorkDir()
	require.NoError(t, err)

	assert.Equal(t, filepath.Join(runPath, workDirName), dir)
	assert.Empty(t, entries(t, fallback), "the fallback must not be touched when run_path works")
}

// TestPrepareWorkDirFallsBackFromUnwritableRunPath covers the ECS Fargate case: a task with
// readonlyRootFilesystem makes run_path read-only (EROFS), and an Agent without access to
// run_path gets EACCES. Both must move to the fallback.
func TestPrepareWorkDirFallsBackFromUnwritableRunPath(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EROFS, syscall.EACCES} {
		t.Run(errno.Error(), func(t *testing.T) {
			failRunPathWorkDir(t, errno)
			fallback := shortDir(t)
			useFallbackWorkDirParents(t, fallback)

			dir, l, err := newWorkDirComponent(t, shortDir(t)).prepareWorkDir()
			require.NoError(t, err)

			assert.Equal(t, fallback, filepath.Dir(dir))
			assert.True(t, strings.HasPrefix(filepath.Base(dir), fallbackWorkDirPattern), dir)
			assert.NoError(t, l.validate())

			// The fallback must be as private as the run_path directory: it holds the generated
			// config, which carries the Agent's credentials. On Windows the ACL is the protection,
			// and TestSecureWorkDir covers it.
			info, err := os.Stat(dir)
			require.NoError(t, err)
			require.True(t, info.IsDir())
			if runtime.GOOS != "windows" {
				assert.Equal(t, os.FileMode(0700), info.Mode().Perm())
			}
		})
	}
}

// TestPrepareWorkDirFallbackSecuresTheDirectory checks that the fallback goes through
// secureWorkDir, not only os.MkdirTemp's mode.
func TestPrepareWorkDirFallbackSecuresTheDirectory(t *testing.T) {
	failRunPathWorkDir(t, syscall.EROFS)
	fallback := shortDir(t)
	useFallbackWorkDirParents(t, fallback)

	var secured []string
	original := secureWorkDir
	secureWorkDir = func(dir string) error {
		secured = append(secured, dir)
		return original(dir)
	}
	t.Cleanup(func() { secureWorkDir = original })

	dir, _, err := newWorkDirComponent(t, shortDir(t)).prepareWorkDir()
	require.NoError(t, err)
	assert.Equal(t, []string{dir}, secured)
}

// TestPrepareWorkDirFallbackIsUnique checks that the fallback never reuses a directory that is
// already there, which in a shared /tmp another account could have created.
func TestPrepareWorkDirFallbackIsUnique(t *testing.T) {
	failRunPathWorkDir(t, syscall.EROFS)
	fallback := shortDir(t)
	useFallbackWorkDirParents(t, fallback)
	comp := newWorkDirComponent(t, shortDir(t))

	first, _, err := comp.prepareWorkDir()
	require.NoError(t, err)
	second, _, err := comp.prepareWorkDir()
	require.NoError(t, err)
	assert.NotEqual(t, first, second)
}

func TestPrepareWorkDirTriesEachFallbackInOrder(t *testing.T) {
	failRunPathWorkDir(t, syscall.EROFS)
	missing := filepath.Join(shortDir(t), "does-not-exist")
	fallback := shortDir(t)
	useFallbackWorkDirParents(t, "", missing, fallback)

	dir, _, err := newWorkDirComponent(t, shortDir(t)).prepareWorkDir()
	require.NoError(t, err)
	assert.Equal(t, fallback, filepath.Dir(dir))
}

// TestPrepareWorkDirSkipsWithoutAWritableDirectory covers a host where run_path and the
// temporary directory are both read-only. The run is skipped, not reported as a spawn failure.
func TestPrepareWorkDirSkipsWithoutAWritableDirectory(t *testing.T) {
	failRunPathWorkDir(t, syscall.EROFS)
	failTempWorkDir(t, syscall.EACCES)
	useFallbackWorkDirParents(t, shortDir(t))

	_, _, err := newWorkDirComponent(t, shortDir(t)).prepareWorkDir()
	require.Error(t, err)
	assert.ErrorIs(t, err, errNoWritableWorkDir)
	// The underlying errors stay in the chain for the Agent log.
	assert.ErrorIs(t, err, syscall.EROFS)
	assert.ErrorIs(t, err, syscall.EACCES)
}

func TestPrepareWorkDirSkipsWithoutAnyCandidate(t *testing.T) {
	useFallbackWorkDirParents(t)

	_, _, err := newWorkDirComponent(t, "").prepareWorkDir()
	assert.ErrorIs(t, err, errNoWritableWorkDir)
}

// TestPrepareWorkDirReportsFailuresOtherThanUnwritable checks that a fallback that can be
// created but not restricted is a spawn failure, not a skip: that is a real problem, and it is the
// one worth reporting. The directory must not be left behind.
func TestPrepareWorkDirReportsFailuresOtherThanUnwritable(t *testing.T) {
	failRunPathWorkDir(t, syscall.EROFS)
	fallback := shortDir(t)
	useFallbackWorkDirParents(t, fallback)

	original := secureWorkDir
	secureWorkDir = func(string) error { return errors.New("boom") }
	t.Cleanup(func() { secureWorkDir = original })

	_, _, err := newWorkDirComponent(t, shortDir(t)).prepareWorkDir()
	require.Error(t, err)
	assert.NotErrorIs(t, err, errNoWritableWorkDir)
	assert.Equal(t, spawnFailure{spawnStageWorkDirPermissions, spawnErrorOther}, newSpawnFailure(err))
	assert.Empty(t, entries(t, fallback), "a directory that could not be restricted must be removed")
}

// TestPrepareWorkDirFallsBackFromALongSocketPath covers a run_path so long that the socket path
// under it is past the unix socket limit. Windows uses a named pipe, which has no such limit.
func TestPrepareWorkDirFallsBackFromALongSocketPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the DogStatsD endpoint is a named pipe on Windows")
	}
	deep := filepath.Join(shortDir(t), strings.Repeat("d/", 60))
	require.NoError(t, os.MkdirAll(deep, 0700))
	fallback := shortDir(t)
	useFallbackWorkDirParents(t, fallback)

	dir, _, err := newWorkDirComponent(t, deep).prepareWorkDir()
	require.NoError(t, err)
	assert.Equal(t, fallback, filepath.Dir(dir))
	assert.NoDirExists(t, filepath.Join(deep, workDirName), "the unusable run_path directory must be removed")
}

// TestReportSkipped checks what a skipped run ships: the result with its reason, and no finding.
func TestReportSkipped(t *testing.T) {
	o := &outcome{}
	o.skip(skipReasonNoWritableDir)

	tlm := telemetrymock.New(t)
	newReporter(logmock.New(t), tlm).report(o)

	metrics, err := tlm.GetCountMetric(telemetrySubsystem, metricResult)
	require.NoError(t, err)
	require.Len(t, metrics, 1)
	assert.Equal(t, map[string]string{labelResult: resultSkipped, labelSkipReason: "no_writable_dir"}, metrics[0].Tags())

	_, err = tlm.GetCountMetric(telemetrySubsystem, metricFinding)
	assert.Error(t, err, "a skipped run must not report any finding")
}

// TestReportNotSkipped checks that every other result carries the skip reason empty, so that it
// is not sent.
func TestReportNotSkipped(t *testing.T) {
	o := &outcome{}
	o.add(findingProbeFailed)

	tlm := telemetrymock.New(t)
	newReporter(logmock.New(t), tlm).report(o)

	metrics, err := tlm.GetCountMetric(telemetrySubsystem, metricResult)
	require.NoError(t, err)
	require.Len(t, metrics, 1)
	assert.Equal(t, map[string]string{labelResult: string(findingProbeFailed), labelSkipReason: ""}, metrics[0].Tags())
}

func TestWorkDirError(t *testing.T) {
	readOnly := atStage(spawnStageWorkDir, &fs.PathError{Op: "mkdir", Path: "/run", Err: syscall.EROFS})
	denied := atStage(spawnStageWorkDir, &fs.PathError{Op: "mkdir", Path: "/tmp", Err: syscall.EACCES})
	notADir := atStage(spawnStageWorkDir, &fs.PathError{Op: "mkdir", Path: "/run", Err: syscall.ENOTDIR})
	tooLong := atStage(spawnStageSocketPath, fmt.Errorf("too long: %w", syscall.ENAMETOOLONG))
	// Denied, but at the permissions stage: the directory exists and could not be restricted.
	cannotRestrict := atStage(spawnStageWorkDirPermissions, &fs.PathError{Op: "chmod", Path: "/tmp", Err: syscall.EACCES})

	t.Run("every candidate unwritable is a skip", func(t *testing.T) {
		assert.ErrorIs(t, workDirError([]error{readOnly, denied}), errNoWritableWorkDir)
	})
	t.Run("no candidate is a skip", func(t *testing.T) {
		assert.ErrorIs(t, workDirError(nil), errNoWritableWorkDir)
	})
	t.Run("the first other failure is reported", func(t *testing.T) {
		assert.Equal(t, tooLong, workDirError([]error{readOnly, tooLong, notADir}))
		assert.Equal(t, notADir, workDirError([]error{notADir, readOnly}))
		assert.Equal(t, cannotRestrict, workDirError([]error{readOnly, cannotRestrict}))
	})
}
