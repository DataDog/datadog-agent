// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build darwin || aix

package packages

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/experiment"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// The unit supervisor gives the configuration experiment what systemd gives the
// Linux experiment units and launchd and SRC do not: a deadline, a rollback to
// the stable units whenever the experiment ends, and the guarantee that the
// stable and experiment units never run together.
//
// It keeps no state of its own: every tick, and a relaunched supervisor, starts
// from the deadline and from what the service manager reports. It runs as its
// own unit, outside both installer daemon units, so it can replace either. This
// file holds the decisions; experimentPlatform holds what differs between
// platforms.

const (
	// configExperimentDeadlineWindow bounds how long an experiment may run; it
	// matches the EXPERIMENT_TIMEOUT=3000s of the Linux experiment unit.
	configExperimentDeadlineWindow = 50 * time.Minute

	// configExperimentDeadlineSkew is how far ahead of its window a deadline may
	// lie before it is taken for a clock that moved backwards.
	configExperimentDeadlineSkew = 10 * time.Minute
)

// Vars so tests can shorten them.
var (
	// unitsTickInterval is how often the supervisor checks the experiment.
	unitsTickInterval = 2 * time.Second
	// unitsStartGrace bounds how long the supervisor waits for an experiment Agent
	// that is not running yet while an installer command runs.
	unitsStartGrace = 2 * time.Minute
	// unitsStartTimeout bounds how long the start hook waits for the experiment
	// Agent to run; shorter than unitsStartGrace, so a failed start has rolled
	// back before the supervisor stops waiting for it.
	unitsStartTimeout = time.Minute
	// unitsStopTimeout bounds how long the stop and promote hooks wait for the stable Agent.
	unitsStopTimeout = 2 * time.Minute
	// unitsPollInterval is how often a platform polls for one unit to run.
	unitsPollInterval = 200 * time.Millisecond
)

// configExperimentLockPath is the installer's package database. Every installer
// command holds its lock for its whole run, hooks included, so the supervisor
// takes it before it swaps the installer daemon.
var configExperimentLockPath = filepath.Join(paths.PackagesPath, "packages.db")

// experimentPlatform is what the supervisor needs from a platform's service
// manager: launchd jobs on macOS, SRC subsystems on AIX. Each platform file
// implements it and assigns it to platform.
type experimentPlatform interface {
	// checkExperiment reads the deadline and asks the service manager about the experiment units.
	checkExperiment(ctx context.Context) (experimentCheck, error)
	// restoreStableAgent stops the experiment Agent units and starts the stable ones.
	restoreStableAgent(ctx context.Context) error
	// ensureSupportUnits makes sure the units that run throughout an experiment
	// still do, restarting them to pick up a promoted configuration when asked.
	ensureSupportUnits(ctx context.Context, restart bool)
	// daemonState reports whether the installer daemon in variant runs, and
	// whether its definition exists.
	daemonState(ctx context.Context, variant experiment.Variant) (running, present bool, err error)
	// swapDaemon replaces the installer daemon in from with the one in to,
	// restoring from when to cannot be started.
	swapDaemon(ctx context.Context, from, to experiment.Variant) error
	// startDaemon starts the installer daemon in variant, whose definition already exists.
	startDaemon(ctx context.Context, variant experiment.Variant) error
	// removeIdleDaemon removes what a daemon in variant left behind when it is
	// defined but not running.
	removeIdleDaemon(ctx context.Context, variant experiment.Variant)
	// ensureStableDaemon makes sure the host keeps an installer daemon.
	ensureStableDaemon(ctx context.Context) error
	// removeExperimentUnits removes the experiment unit definitions, the installer
	// daemon's last: it keeps the supervisor alive until here.
	removeExperimentUnits(ctx context.Context) error
	// waitAgent waits for the Agent unit in variant to run, until ctx is done.
	// With exitIsFinal, a unit that exits before it runs stops the wait: an
	// experiment unit is never relaunched.
	waitAgent(ctx context.Context, variant experiment.Variant, exitIsFinal bool) error
}

// experimentState is what checkExperiment finds.
type experimentState int

const (
	// experimentRunning is an experiment whose deadline lies ahead and whose units run.
	experimentRunning experimentState = iota
	// experimentPending is an experiment whose Agent does not run yet: an installer
	// command may still be starting it.
	experimentPending
	// experimentOver is an experiment with no deadline, a deadline that passed, or a unit that
	// failed.
	experimentOver
)

// experimentCheck is what checkExperiment finds, and why.
type experimentCheck struct {
	state  experimentState
	reason string
	// daemonPending reports a running experiment whose installer daemon is still the stable one.
	daemonPending bool
}

// checkExperiment reads the deadline and asks the platform about the experiment
// units.
func checkExperiment(ctx context.Context) (experimentCheck, error) {
	return platform.checkExperiment(ctx)
}

// superviseUnits is the supervisor's main loop: every unitsTickInterval it leaves
// a healthy experiment running or converges the host to its stable units, and
// exits once the host is back on them.
//
// It never returns an error and recovers panics: the next tick starts from the
// same facts anyway.
func superviseUnits(ctx context.Context) error {
	var pendingSince time.Time
	for {
		if ctx.Err() != nil {
			return nil
		}
		done, err := superviseUnitsStep(ctx, &pendingSince)
		if done {
			log.Infof("unit supervisor: the host runs its stable units")
			return nil
		}
		if err != nil {
			log.Errorf("unit supervisor: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(unitsTickInterval):
		}
	}
}

// superviseUnitsStep checks the experiment once and acts on it. pendingSince is
// when the supervisor first found an experiment Agent not running while an
// installer command runs. It reports done once the host is back on its stable
// units.
func superviseUnitsStep(ctx context.Context, pendingSince *time.Time) (done bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			done, err = false, fmt.Errorf("panic: %v", r)
		}
	}()
	check, err := checkExperiment(ctx)
	if err != nil {
		return false, err
	}
	switch check.state {
	case experimentRunning:
		*pendingSince = time.Time{}
		if check.daemonPending {
			return false, startExperimentDaemon(ctx)
		}
		return false, nil
	case experimentPending:
		if installerCommandRunning() {
			if pendingSince.IsZero() {
				*pendingSince = time.Now()
			}
			if time.Since(*pendingSince) < unitsStartGrace {
				return false, nil
			}
			check.reason = fmt.Sprintf("%s after %s", check.reason, unitsStartGrace)
		}
	}
	return convergeToStable(ctx, check.reason)
}

// startExperimentDaemon replaces the stable installer daemon with the experiment
// one, once no installer command runs: the command that started the experiment
// runs inside the stable daemon. If that fails, the experiment ends.
func startExperimentDaemon(ctx context.Context) error {
	if idle, err := awaitNoInstallerCommand(ctx); err != nil || !idle {
		return err
	}
	if err := platform.swapDaemon(ctx, experiment.Stable, experiment.Experiment); err != nil {
		log.Errorf("unit supervisor: %v; ending the experiment", err)
		if err := experimentDeadline().Clear(); err != nil {
			return fmt.Errorf("could not clear the deadline: %w", err)
		}
	}
	return nil
}

// awaitNoInstallerCommand waits up to unitsTickInterval for no installer command
// to run, and reports whether none does. The lock is not held across the swap: a
// daemon about to be swapped may be finishing a request that takes it.
func awaitNoInstallerCommand(ctx context.Context) (bool, error) {
	lock, err := awaitInstallerLock(ctx, unitsTickInterval)
	if err != nil || lock == nil {
		return false, err
	}
	releaseInstallerLock(lock)
	return true, nil
}

// convergeToStable brings the host back to its stable units, and reports done
// once nothing of the experiment is left. Each step is skipped when it is already
// done, so a tick that could not finish is picked up by the next one.
//
//  1. The experiment Agent units go and the stable ones start, without waiting
//     for any installer command.
//  2. The installer daemon is handed back once no installer command runs.
//  3. Under the installer's lock, the deadline and the experiment definitions
//     are removed. A start that came in since step 2 is left to the next tick.
func convergeToStable(ctx context.Context, reason string) (bool, error) {
	if reason != "" {
		log.Warnf("unit supervisor: %s; starting the stable units", reason)
	}
	if err := platform.restoreStableAgent(ctx); err != nil {
		return false, fmt.Errorf("could not bring the stable Agent units back: %w", err)
	}
	platform.ensureSupportUnits(ctx, false)

	// The command that ended the experiment may still be running in the
	// experiment daemon: hand it back as soon as the command exits.
	if idle, err := awaitNoInstallerCommand(ctx); err != nil || !idle {
		return false, err
	}
	// A start that came in while the Agent units were handed back is left to the
	// next tick: each deadline write is unique, so step 3 can tell one that comes
	// in during the swap.
	deadline, err := experimentDeadline().Read()
	if err != nil {
		return false, fmt.Errorf("could not read the deadline: %w", err)
	}
	if deadline != "" {
		if check, err := checkExperiment(ctx); err == nil && check.state == experimentRunning {
			return false, nil
		}
	}
	daemonRunning, daemonPresent, err := platform.daemonState(ctx, experiment.Experiment)
	if err != nil {
		return false, fmt.Errorf("could not ask the service manager about the experiment installer daemon: %w", err)
	}
	switch {
	case daemonRunning:
		if err := platform.swapDaemon(ctx, experiment.Experiment, experiment.Stable); err != nil {
			return false, err
		}
	case daemonPresent:
		platform.removeIdleDaemon(ctx, experiment.Experiment)
	}
	// Whatever happened to the experiment daemon, the host keeps a daemon.
	if err := platform.ensureStableDaemon(ctx); err != nil {
		return false, err
	}

	lock, err := awaitInstallerLock(ctx, unitsTickInterval)
	if err != nil || lock == nil {
		return false, err
	}
	defer releaseInstallerLock(lock)
	if current, err := experimentDeadline().Read(); err != nil || current != deadline {
		// A start wrote its own deadline during the swap: what is left belongs to it.
		return false, err
	}
	if err := experimentDeadline().Clear(); err != nil {
		return false, fmt.Errorf("could not clear the deadline: %w", err)
	}
	// A leftover experiment definition is not loaded at boot: failing to remove
	// one only keeps the supervisor coming back.
	if err := platform.removeExperimentUnits(ctx); err != nil {
		return false, fmt.Errorf("could not remove the experiment unit definitions: %w", err)
	}
	return true, nil
}

// endExperiment removes the deadline, makes sure the supervisor runs to act on
// it, and waits for the stable Agent.
func endExperiment(ctx context.Context) error {
	if err := experimentDeadline().Clear(); err != nil {
		return fmt.Errorf("could not clear the experiment deadline: %w", err)
	}
	if err := ensureUnitSupervisor(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, unitsStopTimeout)
	defer cancel()
	return platform.waitAgent(ctx, experiment.Stable, false)
}

// tryInstallerLock takes the installer's lock if no installer command holds it,
// and returns nil, with no error, if one does.
func tryInstallerLock() (*os.File, error) {
	return experiment.TryLock(configExperimentLockPath)
}

// awaitInstallerLock waits up to window for no installer command to hold the
// installer's lock, and returns it once taken.
func awaitInstallerLock(ctx context.Context, window time.Duration) (*os.File, error) {
	return experiment.AwaitLock(ctx, configExperimentLockPath, window)
}

// releaseInstallerLock releases a lock tryInstallerLock took.
func releaseInstallerLock(lock *os.File) {
	if err := lock.Close(); err != nil {
		log.Warnf("could not release the installer lock: %v", err)
	}
}

// installerCommandRunning reports whether an installer command holds the
// installer's lock.
func installerCommandRunning() bool {
	lock, err := tryInstallerLock()
	if err != nil {
		log.Warnf("unit supervisor: %v", err)
		return false
	}
	if lock == nil {
		return true
	}
	releaseInstallerLock(lock)
	return false
}
