// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package packages

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/config"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/launchd"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units/darwinunits"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// configExperimentDeadlineWindow bounds how long a configuration experiment may run before the
	// unit supervisor (unit_supervisor_darwin.go) treats it as failed. It matches the
	// EXPERIMENT_TIMEOUT=3000s the Linux experiment unit runs the Agent under
	// (datadog-agent.service.tmpl), so an experiment is bounded the same way on both platforms.
	configExperimentDeadlineWindow = 50 * time.Minute

	// configExperimentRestoreRetries bounds restoreStableJobs's attempts at handing each label back
	// to its stable job. A transient disk or launchd hiccup is the most plausible failure here.
	configExperimentRestoreRetries = 4
)

// configExperimentRestoreBackoff is the delay before the second restoreStableJobs attempt; it
// doubles before each further one. A package-level var, not a constant, so tests can shrink it
// instead of a retrying test taking several real seconds.
var configExperimentRestoreBackoff = 2 * time.Second

// configExperimentDeadlinePath is where the experiment's deadline is persisted. A package-level
// var, not a constant, so tests can point it at a temporary file instead of the real, root-owned
// directory — the same indirection launchdJobDir uses for job definitions.
//
// The unit supervisor and the experiment hooks act on this file, so it lives in a directory only
// root may write to (paths.ConfigExperimentStatePath), never in the Agent's run directory.
var configExperimentDeadlinePath = filepath.Join(paths.ConfigExperimentStatePath, "experiment-deadline")

// configExperimentStateOwner is the uid the deadline file and its directory must belong to before
// they are trusted: root. A package-level var so unprivileged tests can use their own uid.
var configExperimentStateOwner = 0

// experimentDeadline is the configuration experiment's deadline file.
func experimentDeadline() launchd.Deadline {
	return launchd.Deadline{Path: configExperimentDeadlinePath, OwnerUID: configExperimentStateOwner}
}

// configExperimentLockPath is the installer's package database. Every installer command holds its
// exclusive file lock for its whole run, hooks included, so the unit supervisor takes it before it
// swaps the installer daemon (tryInstallerLock). A package-level var for the same reason as
// configExperimentDeadlinePath: tests point it at a temporary file.
var configExperimentLockPath = filepath.Join(paths.PackagesPath, "packages.db")

// configExperimentDirs are the Agent's stable and experiment configuration directories, the same
// pair the installer's own config.Directories manages. A package-level var for the same reason as
// configExperimentDeadlinePath: tests point it at a temporary state root.
var configExperimentDirs = config.Directories{StablePath: paths.AgentConfigDir, ExperimentPath: paths.AgentConfigDirExp}

// secureExperimentConfig gives the experiment configuration the ownership, modes and access control
// entries the .dmg set-up gives the stable one (secureConfig). The installer's copy of the stable
// tree (cp -a) does not carry inherited access control entries, the only access the Agent's
// account has to a root-owned file added after the .dmg set-up, and Fleet operations write files
// with the Linux modes. The copy has been checked for hard links when it was made
// (config.Directories.WriteExperiment), so secureConfig hands the Agent only what the stable tree
// already holds. A var so tests can replace it.
var secureExperimentConfig = func(ctx context.Context) error {
	dir := configExperimentDirs.ExperimentPath
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("no configuration experiment is deployed at %s", dir)
	}
	return secureConfig(ctx, dir)
}

// discardExperimentConfig puts the experiment configuration path back to resting on the stable
// one, so the daemon no longer reports an experiment. A start that fails must call it, since the
// installer returns the error without removing what it published, and the next attempt's expected
// state would no longer match.
func discardExperimentConfig(ctx context.Context) error {
	if err := configExperimentDirs.RemoveExperiment(context.WithoutCancel(ctx)); err != nil {
		return fmt.Errorf("could not discard the experiment configuration directory: %w", err)
	}
	return nil
}

// configExperiment swaps a set of launchd jobs between their stable and experiment variants: the
// Agent jobs, which the start hook hands over and the unit supervisor hands back. The installer
// daemon is never in the set: only the supervisor, outside both daemon jobs, swaps it (see
// darwinunits.Launchd.Installer).
type configExperiment struct {
	jobs launchd.JobSet
}

// errRollbackFailed marks a start whose rollback could not restore every stable job either.
var errRollbackFailed = errors.New("could not be rolled back")

// Start hands the set over to its experiment jobs: the stable jobs are stopped, the experiment ones
// written and started. If that fails partway, after some of the stable jobs were already stopped,
// the stable jobs are put back rather than left down with nothing in their place.
func (e configExperiment) Start(ctx context.Context) error {
	err := e.jobs.Stop(ctx, false)
	if err == nil {
		err = writeJobs(e.jobs.Jobs, true)
	}
	if err == nil {
		err = e.jobs.Start(ctx, true)
	}
	if err == nil {
		return nil
	}
	if restoreErr := e.restoreStable(context.WithoutCancel(ctx)); restoreErr != nil {
		return fmt.Errorf("experiment failed to start (%w) and %w: %w", err, errRollbackFailed, restoreErr)
	}
	return err
}

// restoreStable unloads the experiment jobs, removes their definitions and starts the stable jobs.
//
// The definitions are removed, not just unloaded, so a host that has finished with an experiment
// is indistinguishable from one that never ran one — including to an operator reading
// /Library/LaunchDaemons.
func (e configExperiment) restoreStable(ctx context.Context) error {
	// Unloading the whole experiment set first keeps the reverse teardown order. It is best
	// effort: restoreStableJobs unloads each experiment job again before starting its stable twin,
	// so a job that failed to unload here is retried there rather than ending the restore.
	if err := e.jobs.Stop(ctx, true); err != nil {
		log.Warnf("could not unload every experiment job, retrying label by label: %v", err)
	}
	if err := e.restoreStableJobs(ctx); err != nil {
		return err
	}
	// A leftover experiment definition is not loaded at boot, so failing to remove one does not
	// undo the hand-back: it is logged, and the supervisor removes it again before it exits.
	if err := removeJobs(e.jobs.Jobs, true); err != nil {
		log.Warnf("could not remove the experiment job definitions: %v", err)
	}
	return nil
}

// ensureProcmgr makes sure the process manager is running on its stable job once an experiment
// ends, loading it if anything left it unloaded, and restarting it when restart is set so it picks
// up a promoted configuration.
//
// A configuration experiment never swaps the process manager (see darwinunits.Launchd.Procmgr), so nothing in the
// experiment should have stopped it. This is the backstop that keeps it from staying stopped if
// something did. Failures are logged rather than returned: the process manager is not part of the
// experiment, and failing a stop or a promote over it would misreport the experiment's outcome.
func ensureProcmgr(ctx context.Context, restart bool) {
	ctx = context.WithoutCancel(ctx)
	client := launchdClient()
	label := darwinunits.Launchd.Procmgr.ServiceName(false)
	loaded, err := client.Loaded(ctx, label)
	if err != nil {
		log.Warnf("could not tell whether %s is loaded: %v", label, err)
		return
	}
	if !loaded {
		log.Warnf("%s is not loaded after the configuration experiment, loading it", label)
		set := launchd.JobSet{Jobs: []units.Unit{darwinunits.Launchd.Procmgr}, Dir: launchdJobDir, Client: client}
		if err := set.Start(ctx, false); err != nil {
			log.Warnf("could not load %s: %v", label, err)
		}
		return
	}
	if restart {
		if err := client.Kickstart(ctx, label, true); err != nil {
			log.Warnf("could not restart %s on the promoted configuration: %v", label, err)
		}
	}
}

// errInstallerLock wraps every failure to take the installer's lock.
var errInstallerLock = errors.New("could not take the installer lock")

// tryInstallerLock takes the installer's lock if no installer command holds it, and returns nil,
// with no error, if one does. Closing the returned file releases it (releaseInstallerLock).
//
// The lock is the exclusive flock bbolt holds on packages.db for as long as an installer command has
// the database open. It is taken directly, without opening the database, so a corrupt database or
// a full disk does not keep the supervisor from handing the installer daemon back.
func tryInstallerLock() (*os.File, error) {
	f, err := os.OpenFile(configExperimentLockPath, os.O_RDONLY|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errInstallerLock, err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: %w", errInstallerLock, err)
	}
	return f, nil
}

// installerLockRetry is how often awaitInstallerLock tries the lock again, as bbolt does.
const installerLockRetry = 50 * time.Millisecond

// awaitInstallerLock waits up to window for no installer command to hold the installer's lock,
// trying it every installerLockRetry, and returns it once taken. It returns nil, with no error,
// when a command still holds it at the end of window. It lets the supervisor act within
// installerLockRetry of a command exiting, while still checking the experiment every window.
func awaitInstallerLock(ctx context.Context, window time.Duration) (*os.File, error) {
	giveUp := time.Now().Add(window)
	for {
		lock, err := tryInstallerLock()
		if err != nil || lock != nil {
			return lock, err
		}
		if time.Now().After(giveUp) {
			return nil, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(installerLockRetry):
		}
	}
}

// releaseInstallerLock releases a lock tryInstallerLock took.
func releaseInstallerLock(lock *os.File) {
	if err := lock.Close(); err != nil {
		log.Warnf("could not release the installer lock: %v", err)
	}
}

// restoreStableJobs hands every label back from the experiment job to the stable one, retrying a
// bounded number of times on failure before giving up.
//
// The labels are swapped one at a time: a stable job is started only once its experiment twin has
// left the domain, so the two never run at once, and a label that fails does not keep the others
// from coming back. Only the labels that failed are retried, after a doubling backoff. Once the
// retries are exhausted, or ctx is cancelled between attempts, the error is reported. Callers that
// must see the restore through pass a context without cancellation.
//
// The stable definitions are not written: an experiment only unloads the stable jobs, so a restore
// writes nothing and still works on a full disk.
//
// A label whose stable job is loaded and whose experiment job is not is already handed back, and is
// left alone (onStableJob): a retry, or a supervisor relaunched mid-restore, never restarts a
// stable job that already came back. A promote needs no restart either: the experiment start
// unloaded the stable Agent jobs, so they come back on the promoted configuration.
func (e configExperiment) restoreStableJobs(ctx context.Context) error {
	pending := e.jobs.Jobs
	var errs []error
	backoff := configExperimentRestoreBackoff
	for attempt := 0; attempt < configExperimentRestoreRetries && len(pending) > 0; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				errs = append(errs, ctx.Err())
				return fmt.Errorf("could not restore %s: %w", strings.Join(jobLabels(pending), ", "), errors.Join(errs...))
			case <-time.After(backoff):
			}
			backoff *= 2
		}
		var failed []units.Unit
		errs = nil
		for _, job := range pending {
			// A job launchctl cannot tell about is handed back as usual.
			if onStable, err := e.onStableJob(ctx, job); err == nil && onStable {
				continue
			}
			if err := e.jobs.Swap(ctx, job, false); err != nil {
				failed = append(failed, job)
				errs = append(errs, err)
			}
		}
		pending = failed
	}
	if len(pending) == 0 {
		return nil
	}
	return fmt.Errorf("could not restore %s after %d attempts: %w", strings.Join(jobLabels(pending), ", "), configExperimentRestoreRetries, errors.Join(errs...))
}

// onStableJob reports whether job is on its stable variant only: the stable job loaded and the
// experiment one not. With neither loaded -- a swap that failed halfway -- the job is not on its
// stable variant, and a hand-back still has to start it.
func (e configExperiment) onStableJob(ctx context.Context, job units.Unit) (bool, error) {
	experiment, err := e.jobs.Client.Loaded(ctx, job.ServiceName(true))
	if err != nil || experiment {
		return false, err
	}
	return e.jobs.Client.Loaded(ctx, job.ServiceName(false))
}

func jobLabels(jobs []units.Unit) []string {
	labels := make([]string, 0, len(jobs))
	for _, job := range jobs {
		labels = append(labels, job.ServiceName(false))
	}
	return labels
}
