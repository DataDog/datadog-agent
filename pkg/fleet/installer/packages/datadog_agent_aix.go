// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build aix

package packages

import (
	"context"
	"fmt"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/experiment"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// superviseUnitsCommand is the package command the supervisor subsystem runs.
const superviseUnitsCommand = "superviseUnits"

var (
	// datadogAgentPackage holds the hooks for the datadog-agent package. The agent
	// is installed by the installp BFF, so only the config experiment lifecycle is
	// hooked.
	datadogAgentPackage = hooks{
		postStartConfigExperiment:   postStartConfigExperimentDatadogAgent,
		preStopConfigExperiment:     preStopConfigExperimentDatadogAgent,
		postPromoteConfigExperiment: postPromoteConfigExperimentDatadogAgent,
	}

	// agentService is the darwin counterpart of the Linux agentService.
	agentService = aixAgentService{}
)

// aixAgentService drives the Agent's SRC subsystems, the AIX counterpart of
// launchdAgentService.
type aixAgentService struct{}

// WriteExperiment writes the deadline, then registers the experiment subsystems:
// a supervisor that starts meanwhile finds an experiment being started.
func (aixAgentService) WriteExperiment(_ HookContext) error {
	if err := experimentDeadline().Write(configExperimentDeadlineWindow); err != nil {
		return fmt.Errorf("could not write the experiment deadline: %w", err)
	}
	if err := registerExperimentSubsystems(); err != nil {
		return fmt.Errorf("could not register the experiment subsystems: %w", err)
	}
	return nil
}

// StartExperiment starts the supervisor, hands the Agent subsystems to their
// experiment variants and waits for the experiment Agent to run. The supervisor
// replaces the installer daemon once this command has exited.
//
// A failed start ends the experiment; the supervisor clears what is left.
func (aixAgentService) StartExperiment(ctx HookContext) (err error) {
	defer func() {
		if err == nil {
			return
		}
		if clearErr := experimentDeadline().Clear(); clearErr != nil {
			log.Errorf("could not clear the experiment deadline after a failed start: %v", clearErr)
		}
		if ensureErr := ensureUnitSupervisor(context.WithoutCancel(ctx)); ensureErr != nil {
			log.Errorf("could not start the unit supervisor after a failed start: %v", ensureErr)
		}
	}()
	if err := ensureUnitSupervisor(ctx); err != nil {
		return err
	}
	if err := (configExperiment{units: srcUnits{agentSrcSubsystems}}).Start(ctx); err != nil {
		return fmt.Errorf("could not start the experiment subsystems: %w", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, unitsStartTimeout)
	defer cancel()
	return platform.waitAgent(waitCtx, experiment.Experiment, true)
}

// StopExperiment ends the experiment and waits for the stable Agent.
func (aixAgentService) StopExperiment(ctx HookContext) error {
	return endExperiment(ctx)
}

// RemoveExperiment removes the Agent's experiment subsystem registrations. The
// installer daemon's is removed by the unit supervisor once it has replaced
// that daemon.
func (aixAgentService) RemoveExperiment(_ HookContext) error {
	unregisterExperimentAgentSubsystems()
	return nil
}

// RestartStable restarts the stable subsystems on the promoted configuration. The
// installer daemon, which runs this hook, is handed back by the supervisor.
func (aixAgentService) RestartStable(ctx HookContext) error {
	ctx.Context = context.WithoutCancel(ctx.Context)
	for _, subsystem := range agentSrcSubsystems {
		active, err := srcSubsystemActive(subsystem)
		if err != nil || !active {
			// A stable subsystem that is not running runs nothing on the old
			// configuration: starting it reads the promoted one.
			if err := srcStart(ctx, subsystem); err != nil {
				return fmt.Errorf("could not restart %s on the promoted configuration: %w", subsystem, err)
			}
			continue
		}
		if err := srcStop(ctx, subsystem); err != nil {
			return fmt.Errorf("could not restart %s on the promoted configuration: %w", subsystem, err)
		}
		if err := srcStart(ctx, subsystem); err != nil {
			return fmt.Errorf("could not restart %s on the promoted configuration: %w", subsystem, err)
		}
	}
	if deadline, err := experimentDeadline().Read(); err == nil && deadline != "" {
		return endExperiment(ctx)
	}
	waitCtx, cancel := context.WithTimeout(ctx, unitsStopTimeout)
	defer cancel()
	return platform.waitAgent(waitCtx, experiment.Stable, false)
}

// postStartConfigExperimentDatadogAgent performs post-start steps for the config
// experiment, as on Linux and macOS.
func postStartConfigExperimentDatadogAgent(ctx HookContext) (err error) {
	defer func() {
		if err == nil {
			return
		}
		if discardErr := discardExperimentConfig(ctx); discardErr != nil {
			err = fmt.Errorf("%w, and %w", err, discardErr)
		}
	}()
	if err := agentService.WriteExperiment(ctx); err != nil {
		return err
	}
	if err := agentService.StartExperiment(ctx); err != nil {
		return err
	}
	return nil
}

// preStopConfigExperimentDatadogAgent performs pre-stop steps for the config
// experiment, as on Linux and macOS.
func preStopConfigExperimentDatadogAgent(ctx HookContext) error {
	if err := agentService.StopExperiment(ctx); err != nil {
		return fmt.Errorf("failed to stop experiment unit: %s", err)
	}
	if err := agentService.RemoveExperiment(ctx); err != nil {
		return fmt.Errorf("failed to remove experiment unit: %s", err)
	}
	return nil
}

// postPromoteConfigExperimentDatadogAgent performs post-promote steps for the
// config experiment, as on Linux and macOS.
func postPromoteConfigExperimentDatadogAgent(ctx HookContext) error {
	return agentService.RestartStable(ctx)
}

// RestartDatadogAgent restarts the stable agent subsystems.
func RestartDatadogAgent(ctx context.Context) error {
	return (aixAgentService{}).RestartStable(HookContext{Context: ctx})
}

// runDatadogAgentPackageCommand dispatches the package commands a subsystem
// runs.
func runDatadogAgentPackageCommand(ctx context.Context, command string) (err error) {
	switch command {
	case superviseUnitsCommand:
		return superviseUnits(ctx)
	default:
		return fmt.Errorf("unknown package command: %s", command)
	}
}
