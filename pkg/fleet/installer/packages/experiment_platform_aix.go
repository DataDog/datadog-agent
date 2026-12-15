// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build aix

package packages

import (
	"context"
	"fmt"
	"time"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/experiment"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// aixPlatform runs the experiment units as SRC subsystems.
type aixPlatform struct{}

var platform experimentPlatform = aixPlatform{}

// checkExperiment reads the deadline and asks SRC about the experiment subsystems.
// Only the experiment Agent and installer daemon must keep running: the trace
// agent and the data plane may be down, as when disabled by the configuration.
// SRC reports no exit codes, so the Agent is what the rollback decision is made
// on.
func (aixPlatform) checkExperiment(ctx context.Context) (experimentCheck, error) {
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
	agent, err := srcSubsystemActive(experimentSubsystem(srcAgentSubsystem))
	if err != nil {
		return experimentCheck{}, fmt.Errorf("could not ask SRC about the experiment Agent: %w", err)
	}
	if !agent {
		// Not started yet, or stopped. The start command, if one runs, is given
		// unitsStartGrace.
		return experimentCheck{state: experimentPending, reason: "the experiment Agent is not running"}, nil
	}
	daemon, err := srcSubsystemActive(experimentSubsystem(srcInstallerSubsystem))
	if err != nil {
		return experimentCheck{}, fmt.Errorf("could not ask SRC about the experiment installer daemon: %w", err)
	}
	if !daemon {
		return experimentCheck{state: experimentRunning, daemonPending: true}, nil
	}
	return experimentCheck{state: experimentRunning}, nil
}

func (aixPlatform) restoreStableAgent(ctx context.Context) error {
	return (configExperiment{subsystems: agentSrcSubsystems}).restoreStable(ctx)
}

func (aixPlatform) ensureSupportUnits(context.Context, bool) {
	// The trace agent and the data plane are part of the swapped set: nothing else
	// runs throughout an experiment on AIX.
}

func (aixPlatform) daemonState(ctx context.Context, variant experiment.Variant) (bool, bool, error) {
	subsystem := srcInstallerSubsystem
	if variant == experiment.Experiment {
		subsystem = experimentSubsystem(srcInstallerSubsystem)
	}
	running, err := srcSubsystemActive(subsystem)
	if err != nil {
		return false, false, err
	}
	registered, err := srcSubsystemRegistered(subsystem)
	if err != nil {
		return false, false, err
	}
	return running, registered, nil
}

func (aixPlatform) swapDaemon(ctx context.Context, from, to experiment.Variant) error {
	return swapSrcDaemon(ctx, daemonSubsystem(from), daemonSubsystem(to))
}

func (aixPlatform) startDaemon(ctx context.Context, variant experiment.Variant) error {
	return srcStart(ctx, daemonSubsystem(variant))
}

func (aixPlatform) removeIdleDaemon(context.Context, experiment.Variant) {
	// A registered but idle subsystem is left to the registration removal, which
	// runs last.
}

func (aixPlatform) ensureStableDaemon(ctx context.Context) error {
	if active, err := srcSubsystemActive(srcInstallerSubsystem); err == nil && !active {
		if err := srcStart(ctx, srcInstallerSubsystem); err != nil {
			return fmt.Errorf("could not start the stable installer daemon: %w", err)
		}
	}
	return nil
}

func (aixPlatform) removeExperimentUnits(ctx context.Context) error {
	unregisterExperimentSubsystems()
	return nil
}

func (aixPlatform) waitAgent(ctx context.Context, variant experiment.Variant, timeout time.Duration, exitIsFinal bool) error {
	subsystem := srcAgentSubsystem
	if variant == experiment.Experiment {
		subsystem = experimentSubsystem(srcAgentSubsystem)
	}
	err := waitSubsystemActive(ctx, subsystem, timeout)
	if err == nil || !exitIsFinal {
		return err
	}
	// An experiment subsystem that stopped before it ran is never restarted.
	if registered, regErr := srcSubsystemRegistered(subsystem); regErr == nil && !registered {
		return fmt.Errorf("%s is not registered: %w", subsystem, err)
	}
	return err
}

// daemonSubsystem returns the installer daemon subsystem of a variant.
func daemonSubsystem(variant experiment.Variant) string {
	if variant == experiment.Experiment {
		return experimentSubsystem(srcInstallerSubsystem)
	}
	return srcInstallerSubsystem
}

// swapSrcDaemon replaces the installer daemon in from with the one in to,
// restoring from when to cannot be started.
func swapSrcDaemon(ctx context.Context, from, to string) error {
	if err := srcStop(ctx, from); err != nil {
		return fmt.Errorf("could not stop the installer daemon: %w", err)
	}
	if err := srcStart(ctx, to); err != nil {
		if restoreErr := srcStart(ctx, from); restoreErr != nil {
			return fmt.Errorf("could not start the installer daemon (%w), nor restore the previous one: %w", err, restoreErr)
		}
		return fmt.Errorf("could not start the installer daemon: %w", err)
	}
	return nil
}

// ensureUnitSupervisor starts the supervisor subsystem; starting a running one
// does nothing, it sees the change on its next tick.
func ensureUnitSupervisor(ctx context.Context) error {
	if err := srcStart(ctx, srcSupervisorSubsystem); err != nil {
		return fmt.Errorf("could not start the unit supervisor: %w", err)
	}
	return nil
}

// unloadUnitSupervisor stops the supervisor, for an install or an uninstall that
// discards whatever experiment is left.
func unloadUnitSupervisor(ctx context.Context) {
	if err := srcStop(ctx, srcSupervisorSubsystem); err != nil {
		log.Warnf("could not stop the unit supervisor: %v", err)
	}
}
