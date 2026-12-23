// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || windows || darwin

package preflightmodeimpl

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// fallbackWorkDirPattern is the os.MkdirTemp pattern for a working directory created outside
// run_path.
const fallbackWorkDirPattern = "datadog-adp-preflight-"

// fallbackWorkDirParents returns the directories, in order, that the working directory is created
// in when run_path cannot hold it. A variable so tests can substitute their own.
//
// os.TempDir is the only candidate. On Linux and macOS it is $TMPDIR or /tmp, and on Windows it is
// the Agent account's %TMP%. A read-only root filesystem, such as an ECS Fargate task with
// readonlyRootFilesystem, makes run_path read-only, but such tasks often mount a writable volume at
// /tmp. When /tmp is read-only too, the run is skipped.
var fallbackWorkDirParents = func() []string {
	return []string{os.TempDir()}
}

// mkdirRunPathWorkDir and mkdirTempWorkDir create the working directory. Variables so tests can
// make a candidate fail the way a read-only filesystem does, which a real directory cannot do when
// the tests run as root.
var (
	mkdirRunPathWorkDir = os.MkdirAll
	mkdirTempWorkDir    = os.MkdirTemp
)

// errNoWritableWorkDir means that no candidate could hold the working directory because every one
// was read-only or denied access. The run is reported as skipped, not as a spawn failure: the
// environment does not let the pre-flight write anywhere, which says nothing about ADP itself.
var errNoWritableWorkDir = errors.New("no writable directory for the preflight working directory")

// prepareWorkDir creates and secures the working directory and returns it, together with the
// DogStatsD endpoint ADP binds.
//
// <run_path>/adp-preflight comes first. If it cannot be used, a uniquely named directory is
// created in each of fallbackWorkDirParents in turn. Each candidate must pass the same steps:
// creation, secureWorkDir, and the listener check. So a fallback directory has the same
// protection as the run_path one, and its socket path is checked against the same length limit.
// A candidate that fails a step is removed before the next one is tried.
//
// The fallback name is unique, not fixed, because the parent is usually shared and
// world-writable. A fixed name could be created in advance by another account, or collide with a
// second Agent that shares the same /tmp. os.MkdirTemp creates the directory atomically, with mode
// 0700, and fails rather than reuses an existing one. The cost is that a run killed before its
// cleanup leaves its directory behind, because the next run cannot know its name. On Linux, ADP
// dies with the Agent (see preflightProcAttr), so only the generated config stays, in a directory
// that only the Agent's account can read.
//
// The error is errNoWritableWorkDir when every candidate was read-only or denied access.
// Otherwise it is the first error with another cause, because that is the one worth reporting: a
// socket path that is too long, or a directory that cannot be restricted.
func (d *preflightModeComponent) prepareWorkDir() (string, listener, error) {
	var errs []error

	if runPath := d.config.GetString("run_path"); runPath != "" {
		dir := filepath.Join(runPath, workDirName)
		// A run that was killed mid-flight may have left a stale socket and config behind.
		if err := os.RemoveAll(dir); err != nil {
			d.log.Warnf("Could not clear a stale %s: %v", dir, err)
		}
		if err := mkdirRunPathWorkDir(dir, 0700); err != nil {
			errs = append(errs, atStage(spawnStageWorkDir, fmt.Errorf("could not create %s: %w", dir, err)))
		} else if l, err := secureAndCheckWorkDir(dir); err != nil {
			removeWorkDir(d, dir)
			errs = append(errs, err)
		} else {
			return dir, l, nil
		}
		d.log.Debugf("Agent Data Plane preflight mode cannot use %s, trying a fallback: %v", dir, errs[len(errs)-1])
	}

	for _, parent := range fallbackWorkDirParents() {
		if parent == "" {
			continue
		}
		dir, err := mkdirTempWorkDir(parent, fallbackWorkDirPattern)
		if err != nil {
			errs = append(errs, atStage(spawnStageWorkDir, fmt.Errorf("could not create a directory in %s: %w", parent, err)))
			continue
		}
		l, err := secureAndCheckWorkDir(dir)
		if err != nil {
			removeWorkDir(d, dir)
			errs = append(errs, err)
			continue
		}
		d.log.Infof("Agent Data Plane preflight mode is using %s, because run_path cannot hold its working directory", dir)
		return dir, l, nil
	}

	return "", listener{}, workDirError(errs)
}

// secureAndCheckWorkDir restricts dir and checks that the DogStatsD endpoint under it can be bound.
func secureAndCheckWorkDir(dir string) (listener, error) {
	// Lock the directory down before anything sensitive goes into it, so the generated config
	// is never on disk with weaker permissions than it ends up with. See secureWorkDir.
	if err := secureWorkDir(dir); err != nil {
		return listener{}, atStage(spawnStageWorkDirPermissions, err)
	}
	l := newListener(dir)
	if err := l.validate(); err != nil {
		return l, atStage(spawnStageSocketPath, fmt.Errorf("unusable DogStatsD endpoint under %s: %w", dir, err))
	}
	return l, nil
}

// removeWorkDir removes a candidate directory that prepareWorkDir does not use.
func removeWorkDir(d *preflightModeComponent, dir string) {
	if err := os.RemoveAll(dir); err != nil {
		d.log.Warnf("Could not remove %s: %v", dir, err)
	}
}

// workDirError picks the error that prepareWorkDir reports from the error of each candidate.
func workDirError(errs []error) error {
	for _, err := range errs {
		if !isNotWritable(err) {
			return err
		}
	}
	if len(errs) == 0 {
		return errNoWritableWorkDir
	}
	return fmt.Errorf("%w: %w", errNoWritableWorkDir, errors.Join(errs...))
}

// isNotWritable reports whether err means that a candidate directory could not be created because
// its filesystem is read-only or the Agent's account has no access to it.
func isNotWritable(err error) bool {
	f := newSpawnFailure(err)
	if f.stage != spawnStageWorkDir {
		return false
	}
	return f.class == spawnErrorReadOnly || f.class == spawnErrorPermissionDenied
}
