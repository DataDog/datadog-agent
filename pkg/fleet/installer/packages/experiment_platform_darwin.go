// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package packages

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/embedded"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/experiment"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/launchd"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// unitSupervisorJob is the supervisor's launchd job. It has no experiment variant and does not
	// start at load; launchd starts it while its KeepAlive paths exist.
	unitSupervisorJob = "com.datadoghq.supervisor"

	// superviseUnitsCommand is the package command the supervisor job runs.
	superviseUnitsCommand = "superviseUnits"
)

// configExperimentDeadlinePath is where the experiment's deadline is persisted. A package-level
// var, not a constant, so tests can point it at a temporary file instead of the real, root-owned
// directory — the same indirection launchdJobDir uses for job definitions.
//
// The unit supervisor and the experiment hooks act on this file, so it lives in a directory only
// root may write to (paths.ConfigExperimentStatePath), never in the Agent's run directory.
var configExperimentDeadlinePath = filepath.Join(paths.ConfigExperimentStatePath, "experiment-deadline")

// darwinPlatform runs the experiment units as launchd jobs.
type darwinPlatform struct{}

var platform experimentPlatform = darwinPlatform{}

// launchdVariant translates the shared variant to the launchd job variant.
func launchdVariant(variant experiment.Variant) launchd.Variant {
	if variant == experiment.Experiment {
		return launchd.Experiment
	}
	return launchd.Stable
}

// ensureUnitSupervisor loads the supervisor's job (embedded/tmpl/
// com.datadoghq.supervisor.plist.tmpl) if it is not, and starts it. The
// definition is written only when missing: every .dmg install removes it.
var ensureUnitSupervisor = func(ctx context.Context) error {
	client := installerLaunchdClient()
	set := launchd.JobSet{Labels: []string{unitSupervisorJob}, Dir: launchdJobDir, Client: client}
	job := set.Job(unitSupervisorJob, launchd.Stable)
	if _, err := os.Lstat(job.Path()); err != nil {
		if err := job.Write(embedded.GetLaunchdUnitSupervisorJob()); err != nil {
			return fmt.Errorf("could not write the unit supervisor's job definition: %w", err)
		}
	}
	loaded, err := client.Loaded(ctx, unitSupervisorJob)
	if err != nil {
		return fmt.Errorf("could not tell whether the unit supervisor is loaded: %w", err)
	}
	if !loaded {
		// A disabled override survives a bootout and a rewritten definition, and launchd does not
		// bootstrap a disabled job: clear it, as JobSet.start does for every other job.
		if err := client.Enable(ctx, unitSupervisorJob); err != nil {
			return fmt.Errorf("could not enable the unit supervisor: %w", err)
		}
		if err := client.Bootstrap(ctx, job); err != nil {
			return fmt.Errorf("could not load the unit supervisor: %w", err)
		}
	}
	if err := client.Kickstart(ctx, unitSupervisorJob, false); err != nil {
		return fmt.Errorf("could not start the unit supervisor: %w", err)
	}
	return nil
}

// unloadUnitSupervisor stops the supervisor and removes its job definition, for an
// install or an uninstall that discards whatever experiment is left. It runs
// before any other job is unloaded: a running supervisor would read that as the
// experiment ending and start the stable jobs on top of the install.
func unloadUnitSupervisor(ctx context.Context) {
	set := launchd.JobSet{Labels: []string{unitSupervisorJob}, Dir: launchdJobDir, Client: launchdClient()}
	if err := set.Client.Bootout(ctx, unitSupervisorJob); err != nil {
		log.Warnf("could not unload the unit supervisor: %v", err)
	}
	if err := set.Remove(launchd.Stable); err != nil {
		log.Warnf("could not remove the unit supervisor's job definition: %v", err)
	}
}

// checkExperiment reads the deadline and asks launchd about the experiment jobs.
//
// The experiment Agent and installer daemon must keep running: they are the
// experiment's Agent and the only process that can stop or promote it. Every
// other experiment job may exit cleanly, as one whose feature is off does, but
// not fail.
func (darwinPlatform) checkExperiment(ctx context.Context) (experimentCheck, error) {
	deadline, err := experimentDeadline().Read()
	if err != nil {
		return experimentCheck{state: experimentOver, reason: fmt.Sprintf("the deadline cannot be read: %v", err)}, nil
	}
	if deadline == "" {
		return experimentCheck{state: experimentOver}, nil
	}
	if expired, _ := experimentDeadline().Expired(configExperimentDeadlineWindow + configExperimentDeadlineSkew); expired {
		return experimentCheck{state: experimentOver, reason: "the experiment timed out"}, nil
	}
	client := launchdClient()
	agent, err := client.Print(ctx, agentJob+string(launchd.Experiment))
	if err != nil {
		return experimentCheck{}, fmt.Errorf("could not ask launchd about the experiment Agent: %w", err)
	}
	if agent.PID == 0 && agent.HasExited {
		// It ran and stopped: an experiment job is never started again.
		return experimentCheck{state: experimentOver, reason: fmt.Sprintf("the experiment Agent exited (status %d)", agent.LastExitStatus)}, nil
	}
	if agent.PID == 0 {
		// Not started yet, or stopped with no exit recorded (jetsam). The start command, if one
		// runs, is given unitsStartGrace.
		return experimentCheck{state: experimentPending, reason: "the experiment Agent is not running"}, nil
	}
	for _, label := range withoutJob(agentJobs, agentJob) {
		status, err := client.Print(ctx, label+string(launchd.Experiment))
		if err != nil {
			return experimentCheck{}, fmt.Errorf("could not ask launchd about %s: %w", label+string(launchd.Experiment), err)
		}
		if !status.Loaded {
			return experimentCheck{state: experimentOver, reason: label + string(launchd.Experiment) + " is not loaded"}, nil
		}
		if status.PID == 0 && status.HasExited && status.LastExitStatus != 0 {
			return experimentCheck{state: experimentOver, reason: fmt.Sprintf("%s exited (status %d)", label+string(launchd.Experiment), status.LastExitStatus)}, nil
		}
	}
	daemon, err := client.Print(ctx, installerJob+string(launchd.Experiment))
	if err != nil {
		return experimentCheck{}, fmt.Errorf("could not ask launchd about the experiment installer daemon: %w", err)
	}
	if !daemon.Loaded {
		return experimentCheck{state: experimentRunning, daemonPending: true}, nil
	}
	if daemon.PID == 0 {
		return experimentCheck{state: experimentOver, reason: "the experiment installer daemon is not running"}, nil
	}
	return experimentCheck{state: experimentRunning}, nil
}

func (darwinPlatform) restoreStableAgent(ctx context.Context) error {
	return (configExperiment{jobs: agentJobSet()}).restoreStable(ctx)
}

func (darwinPlatform) ensureSupportUnits(ctx context.Context, restart bool) {
	ensureProcmgr(ctx, restart)
}

func (darwinPlatform) daemonState(ctx context.Context, variant experiment.Variant) (bool, bool, error) {
	status, err := launchdClient().Print(ctx, installerJob+string(launchdVariant(variant)))
	if err != nil {
		return false, false, err
	}
	return status.PID != 0, status.Loaded, nil
}

func (darwinPlatform) swapDaemon(ctx context.Context, from, to experiment.Variant) error {
	return swapInstallerDaemon(ctx, launchdVariant(from), launchdVariant(to))
}

func (darwinPlatform) startDaemon(ctx context.Context, variant experiment.Variant) error {
	return startInstallerDaemon(ctx, installerJobSet(), launchdVariant(variant))
}

func (darwinPlatform) removeIdleDaemon(ctx context.Context, variant experiment.Variant) {
	// Loaded without running: what launchd leaves of it after a reboot
	// mid-experiment, or after it died.
	if err := installerLaunchdClient().Bootout(ctx, installerJob+string(launchdVariant(variant))); err != nil {
		log.Warnf("unit supervisor: could not unload the idle %s installer daemon: %v", launchdVariant(variant), err)
	}
}

func (darwinPlatform) ensureStableDaemon(ctx context.Context) error {
	if loaded, err := launchdClient().Loaded(ctx, installerJob); err == nil && !loaded {
		if err := startInstallerDaemon(ctx, installerJobSet(), launchd.Stable); err != nil {
			return fmt.Errorf("could not start the stable installer daemon: %w", err)
		}
	}
	return nil
}

func (darwinPlatform) removeExperimentUnits(_ context.Context) error {
	if err := agentJobSet().Remove(launchd.Experiment); err != nil {
		return err
	}
	return installerJobSet().Remove(launchd.Experiment)
}

func (darwinPlatform) waitAgent(ctx context.Context, variant experiment.Variant, timeout time.Duration, exitIsFinal bool) error {
	return waitForJobRunning(ctx, agentJob+string(launchdVariant(variant)), timeout, exitIsFinal)
}

// swapInstallerDaemon replaces the installer daemon on its from job with the one
// on its to job, loading the outgoing one back when the incoming one cannot
// start.
func swapInstallerDaemon(ctx context.Context, from, to launchd.Variant) error {
	jobs := installerJobSet()
	if err := jobs.Client.Bootout(ctx, installerJob+string(from)); err != nil {
		return fmt.Errorf("could not stop the installer daemon: %w", err)
	}
	if err := startInstallerDaemon(ctx, jobs, to); err != nil {
		if restoreErr := startInstallerDaemon(ctx, jobs, from); restoreErr != nil {
			return fmt.Errorf("could not start the installer daemon (%w), nor restore the previous one: %w", err, restoreErr)
		}
		return fmt.Errorf("could not start the installer daemon: %w", err)
	}
	return nil
}

// startInstallerDaemon loads the installer daemon in variant, whose definition is
// already on disk.
func startInstallerDaemon(ctx context.Context, jobs launchd.JobSet, variant launchd.Variant) error {
	return jobs.Start(ctx, variant)
}

// waitForJobRunning waits for launchd to report label running. With exitIsFinal, a
// job that exits before it runs stops the wait: an experiment job is never
// relaunched.
func waitForJobRunning(ctx context.Context, label string, timeout time.Duration, exitIsFinal bool) error {
	giveUp := time.Now().Add(timeout)
	for {
		status, err := launchdClient().Print(ctx, label)
		switch {
		case err == nil && status.PID != 0:
			return nil
		case err == nil && exitIsFinal && status.HasExited:
			return fmt.Errorf("%s exited (status %d)", label, status.LastExitStatus)
		case time.Now().After(giveUp):
			if err != nil {
				return fmt.Errorf("%s is not running after %s: %w", label, timeout, err)
			}
			return fmt.Errorf("%s is not running after %s", label, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(unitsPollInterval):
		}
	}
}
