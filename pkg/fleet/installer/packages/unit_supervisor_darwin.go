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
	"io/fs"
	"os"
	"time"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/launchd"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units/darwinunits"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// The unit supervisor gives the macOS launchd jobs what systemd gives the Linux experiment units
// (datadog-agent.service.tmpl, datadog-agent-installer.service.tmpl) and launchd does not:
//
//   - timeout $EXPERIMENT_TIMEOUT: the experiment ends once its deadline passes;
//   - ExecStopPost=/bin/false and OnFailure=datadog-agent.service: whenever the experiment ends --
//     its deadline removed by a stop or a promote, its deadline passed, or one of its jobs failed --
//     the stable jobs start;
//   - Conflicts=: the experiment and stable jobs never run together. The hook swaps the Agent jobs
//     when it starts the experiment; the supervisor swaps the installer daemon, the one job the
//     hook runs in;
//   - BindsTo= on the experiment installer daemon: it goes away with the experiment.
//
// It keeps no state of its own. Its only inputs are the deadline the hooks write and remove, and
// what launchd reports about the jobs, so every tick, and a relaunched supervisor, starts from the
// same facts. Unlike Linux, where the other experiment units are Restart=on-failure, a failed exit
// of any experiment job ends the experiment: Fleet's health check only sees the installer daemon's
// configuration, so a configuration under which a job cannot run would otherwise be promoted.
//
// It runs as its own launchd job, outside both installer daemon jobs, so it can replace either
// daemon. launchd keeps it running for as long as there is an experiment to supervise or to wind
// down (KeepAlive PathState in com.datadoghq.supervisor.plist.tmpl): while the deadline or the
// experiment installer daemon's definition exists. It removes that definition last, then exits.

// unitSupervisorJob is the supervisor's launchd job. It has no experiment variant and does not
// start at load; launchd starts it while its KeepAlive paths exist.
var unitSupervisorJob = darwinunits.Launchd.Supervisor.ServiceName(false)

const (
	// superviseUnitsCommand is the package command the supervisor job runs.
	superviseUnitsCommand = "superviseUnits"

	// configExperimentDeadlineSkew is how far past its window a deadline may lie before it is taken
	// for a clock that moved backwards rather than a real bound (launchd.Deadline.Expired). It keeps
	// a clock step of a few minutes from ending a healthy experiment.
	configExperimentDeadlineSkew = 10 * time.Minute
)

// Vars so tests can shorten them.
var (
	// unitsTickInterval is how often the supervisor checks the experiment.
	unitsTickInterval = 2 * time.Second
	// unitsStartGrace bounds how long the supervisor waits for an experiment Agent that is not
	// running yet while an installer command runs: the one starting the experiment.
	unitsStartGrace = 2 * time.Minute
	// unitsStartTimeout bounds how long the start hook waits for the experiment Agent to run. It is
	// shorter than unitsStartGrace, so a start that times out has rolled back before the supervisor
	// stops waiting for it.
	unitsStartTimeout = time.Minute
	// unitsStopTimeout bounds how long the stop and promote hooks wait for the stable Agent.
	unitsStopTimeout = 2 * time.Minute
	// unitsPollInterval is how often a hook checks launchd while it waits.
	unitsPollInterval = 200 * time.Millisecond
)

// ensureUnitSupervisor loads the supervisor's job (embedded/tmpl/
// com.datadoghq.supervisor.plist.tmpl) if it is not, and starts it. Starting a supervisor that runs
// already does nothing: it sees the change on its next tick.
//
// The definition is written only when it is missing: every .dmg install removes it
// (unloadUnitSupervisor), so one on disk was written by this binary.
var ensureUnitSupervisor = func(ctx context.Context) error {
	client := installerLaunchdClient()
	set := launchd.JobSet{Labels: []string{unitSupervisorJob}, Dir: launchdJobDir, Client: client}
	job := set.Job(unitSupervisorJob, launchd.Stable)
	if _, err := os.Lstat(job.Path()); errors.Is(err, fs.ErrNotExist) {
		if err := set.Write(launchd.Stable); err != nil {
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

// unloadUnitSupervisor stops the supervisor and removes its job definition, for an install or an
// uninstall that discards whatever experiment is left. It runs before any other job is unloaded: a
// running supervisor would read the experiment jobs going away as the experiment ending, and start
// the stable jobs on top of the install.
func unloadUnitSupervisor(ctx context.Context) {
	set := launchd.JobSet{Labels: []string{unitSupervisorJob}, Dir: launchdJobDir, Client: launchdClient()}
	if err := set.Client.Bootout(ctx, unitSupervisorJob); err != nil {
		log.Warnf("could not unload the unit supervisor: %v", err)
	}
	if err := set.Remove(launchd.Stable); err != nil {
		log.Warnf("could not remove the unit supervisor's job definition: %v", err)
	}
}

// superviseUnits is the supervisor's main loop. Every unitsTickInterval it either leaves a healthy
// experiment running, or converges the host to the stable jobs; once the host is back on them, it
// exits.
//
// It never returns an error, and recovers a panic in a step: an error exit would only have launchd
// start it again (KeepAlive), and the next tick starts from the same facts anyway. A stop by
// launchd (a bootout, during an install or an uninstall) returns at once.
func superviseUnits(ctx context.Context) error {
	var pendingSince time.Time
	for {
		if ctx.Err() != nil {
			return nil
		}
		done, err := superviseUnitsStep(ctx, &pendingSince)
		if done {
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

// superviseUnitsStep checks the experiment once and acts on it. pendingSince is when the
// supervisor first found an experiment Agent that is not running yet, while an installer command
// runs; it is reset once the experiment runs. It reports done once the host is back on its stable
// jobs.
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

// experimentState is what checkExperiment finds.
type experimentState int

const (
	// experimentRunning is an experiment whose deadline lies ahead and whose jobs run.
	experimentRunning experimentState = iota
	// experimentPending is an experiment whose deadline lies ahead but whose Agent does not run: an
	// installer command may still be starting it.
	experimentPending
	// experimentOver is an experiment with no deadline, a deadline that passed, or a job that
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

// checkExperiment reads the deadline and asks launchd about the experiment jobs.
//
// The experiment Agent and the experiment installer daemon must run for as long as the experiment
// does: they are the experiment's Agent, and the only process that can stop or promote it. Every
// other experiment job may exit cleanly, as one whose feature is off does, but not fail.
func checkExperiment(ctx context.Context) (experimentCheck, error) {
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

// startExperimentDaemon replaces the stable installer daemon with the experiment one, once no
// installer command runs: the command that started the experiment runs inside the stable daemon.
// If launchd cannot start the experiment daemon, the stable one is loaded back (swapInstallerDaemon)
// and the experiment ends.
func startExperimentDaemon(ctx context.Context) error {
	if idle, err := awaitNoInstallerCommand(ctx); err != nil || !idle {
		return err
	}
	if err := swapInstallerDaemon(ctx, launchd.Stable, launchd.Experiment); err != nil {
		log.Errorf("unit supervisor: %v; ending the experiment", err)
		if err := experimentDeadline().Clear(); err != nil {
			return fmt.Errorf("could not clear the deadline: %w", err)
		}
	}
	return nil
}

// awaitNoInstallerCommand waits up to unitsTickInterval for no installer command to run, and
// reports whether none does. It takes the installer's lock only to know that, and releases it at
// once: a daemon about to be swapped may be finishing a request, which reads the package states
// through a command that takes the same lock. Held across the swap, the lock would keep that
// daemon from exiting until launchd kills it, at the end of its ExitTimeOut.
func awaitNoInstallerCommand(ctx context.Context) (bool, error) {
	lock, err := awaitInstallerLock(ctx, unitsTickInterval)
	if err != nil || lock == nil {
		return false, err
	}
	releaseInstallerLock(lock)
	return true, nil
}

// convergeToStable brings the host back to its stable jobs, and reports done once nothing of the
// experiment is left. Each step is skipped when it is already done, so a tick that could not finish
// is picked up by the next one without restarting what already came back.
//
//  1. The experiment Agent jobs go and the stable ones start, without waiting for any installer
//     command: the host is never left without an Agent for longer than the swap takes.
//  2. The installer daemon is handed back once no installer command runs: the command that ended
//     the experiment may still be running in the experiment daemon. The lock is not held across the
//     swap (awaitNoInstallerCommand).
//  3. Under the installer's lock, the deadline and the experiment definitions are removed, the
//     experiment installer daemon's last: it is what keeps the supervisor alive until here. They are
//     left to the next tick if a start came in since step 2, which the deadline tells.
func convergeToStable(ctx context.Context, reason string) (bool, error) {
	if reason != "" {
		log.Warnf("unit supervisor: %s; starting the stable jobs", reason)
	}
	if err := (configExperiment{jobs: agentJobSet()}).restoreStable(ctx); err != nil {
		return false, fmt.Errorf("could not bring the stable Agent jobs back: %w", err)
	}
	ensureProcmgr(ctx, false)

	// The command that ended the experiment may still be running in the experiment daemon: hand the
	// daemon back as soon as it exits, rather than on the next tick.
	if idle, err := awaitNoInstallerCommand(ctx); err != nil || !idle {
		return false, err
	}
	// A start that came in while the Agent jobs were handed back is left to the next tick. Each
	// write of the deadline is unique (launchd.Deadline.Read), so step 3 can tell one that comes in
	// during the swap.
	deadline, err := experimentDeadline().Read()
	if err != nil {
		return false, fmt.Errorf("could not read the deadline: %w", err)
	}
	if deadline != "" {
		if check, err := checkExperiment(ctx); err == nil && check.state == experimentRunning {
			return false, nil
		}
	}
	daemon, err := launchdClient().Print(ctx, installerJob+string(launchd.Experiment))
	if err != nil {
		return false, fmt.Errorf("could not ask launchd about the experiment installer daemon: %w", err)
	}
	switch {
	case daemon.PID != 0:
		if err := swapInstallerDaemon(ctx, launchd.Experiment, launchd.Stable); err != nil {
			return false, err
		}
	case daemon.Loaded:
		// Loaded without running: what launchd leaves of it after a reboot mid-experiment, or after
		// it died.
		if err := installerLaunchdClient().Bootout(ctx, installerJob+string(launchd.Experiment)); err != nil {
			log.Warnf("unit supervisor: could not unload the idle experiment installer daemon: %v", err)
		}
	}
	// Whatever happened to the experiment daemon, the host keeps a daemon.
	if loaded, err := launchdClient().Loaded(ctx, installerJob); err == nil && !loaded {
		if err := startInstallerDaemon(ctx, installerJobSet(), launchd.Stable); err != nil {
			return false, fmt.Errorf("could not start the stable installer daemon: %w", err)
		}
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
	// A leftover experiment definition is not loaded at boot: failing to remove one only keeps the
	// supervisor coming back to try again.
	if err := agentJobSet().Remove(launchd.Experiment); err != nil {
		return false, fmt.Errorf("could not remove the experiment job definitions: %w", err)
	}
	if err := installerJobSet().Remove(launchd.Experiment); err != nil {
		return false, fmt.Errorf("could not remove the experiment installer daemon's job definition: %w", err)
	}
	log.Infof("unit supervisor: the host runs its stable jobs")
	return true, nil
}

// installerCommandRunning reports whether an installer command holds the installer's lock.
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

// swapInstallerDaemon replaces the installer daemon on its from job with the one on its to job. A
// launchd error starting the incoming daemon loads the outgoing one back, so the host is never left
// without a daemon.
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

// startInstallerDaemon loads the installer daemon in variant. Its definition is on disk: the
// stable one stays there throughout, and the experiment one is written with the other experiment
// jobs when the experiment starts.
func startInstallerDaemon(ctx context.Context, jobs launchd.JobSet, variant launchd.Variant) error {
	return jobs.Start(ctx, variant)
}

// waitForJobRunning waits for launchd to report label running, for up to timeout. With exitIsFinal,
// a job that exits before it is found running stops the wait: an experiment job is never relaunched.
// A stable job may be (KeepAlive), so its recorded exit is waited past.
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
