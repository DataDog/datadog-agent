// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package packages

import (
	"context"
	"fmt"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units/darwinunits"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// launchdAgentService manages the Agent's launchd jobs for a configuration experiment. It mirrors
// the Linux datadogAgentService's experiment methods (datadog_agent_linux.go), so the darwin
// configuration-experiment hooks read like the Linux ones.
//
// The deadline (experimentDeadline) is what the hooks and the unit supervisor share, as the unit
// files are on Linux: it exists from a start until a stop or a promote, and the supervisor
// (unit_supervisor_darwin.go) brings the stable jobs back whenever it is gone. Removing it is
// always a hook's last change, so the supervisor never acts on an experiment halfway through being
// stopped or promoted.
//
// Keep the method set and the hook bodies in step with Linux:
//   - WriteExperiment  datadog_agent_linux.go WriteExperiment
//   - StartExperiment  datadog_agent_linux.go StartExperiment
//   - StopExperiment   datadog_agent_linux.go StopExperiment
//   - RemoveExperiment datadog_agent_linux.go RemoveExperiment
//   - RestartStable    datadog_agent_linux.go RestartStable
type launchdAgentService struct{}

// agentService is the darwin counterpart of the Linux agentService.
var agentService = launchdAgentService{}

// WriteExperiment writes the deadline, then the experiment job definitions, the installer daemon's
// included. The deadline goes first: a supervisor that the definitions start (KeepAlive PathState)
// then finds an experiment being started, rather than none, and waits for it.
func (launchdAgentService) WriteExperiment(_ HookContext) error {
	if err := experimentDeadline().Write(configExperimentDeadlineWindow); err != nil {
		return fmt.Errorf("could not write the experiment deadline: %w", err)
	}
	if err := writeJobs(configExperimentJobs, true); err != nil {
		return fmt.Errorf("could not write the experiment job definitions: %w", err)
	}
	return nil
}

// StartExperiment starts the unit supervisor, then hands the Agent jobs over to their experiment
// variants (Conflicts), and waits for the experiment Agent to run. The supervisor replaces the
// installer daemon once the command running this hook has exited.
//
// A start that fails ends the experiment: the Agent jobs were put back already (configExperiment
// Start), and removing the deadline has the supervisor clear what is left. If they could not all be
// put back, the supervisor keeps restoring them.
func (launchdAgentService) StartExperiment(ctx HookContext) (err error) {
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
	if err := (configExperiment{jobs: agentJobs, client: launchdClient()}).Start(ctx); err != nil {
		return fmt.Errorf("could not start the experiment jobs: %w", err)
	}
	return waitForJobRunning(ctx, darwinunits.Launchd.Agent.ServiceName(true), unitsStartTimeout, true)
}

// StopExperiment ends the experiment: the supervisor sees its deadline gone, and starts the stable
// jobs. It waits for the stable Agent, so a stop that does not bring it back fails.
func (launchdAgentService) StopExperiment(ctx HookContext) error {
	return endExperiment(ctx)
}

// RemoveExperiment removes the Agent's experiment job definitions. The installer daemon's is
// removed by the unit supervisor once it has replaced that daemon.
func (launchdAgentService) RemoveExperiment(_ HookContext) error {
	return removeJobs(agentJobs, true)
}

// RestartStable has the stable jobs read the promoted configuration, and stops the experiment ones.
//
// The configuration is promoted before this hook runs, so a stable job started from here on reads
// it. One that is already loaded started before: the stable Agent jobs a start stopped are not, and
// the supervisor starts them once the deadline is gone, but the experiment may have ended on the
// host first, or failed while this command waited for the installer lock, and the supervisor then
// brought them back on the old configuration. Those are restarted. The process manager runs
// throughout, on its stable job, so it is restarted too. The installer daemon, which runs this hook,
// is started again by the supervisor when it was the experiment's, and otherwise keeps the
// configuration it read at start until it next starts.
func (launchdAgentService) RestartStable(ctx HookContext) error {
	ensureProcmgr(ctx, true)
	client := launchdClient()
	for _, label := range jobLabels(agentJobs) {
		// A stable job that is not loaded runs nothing on the old configuration.
		if loaded, err := client.Loaded(ctx, label); err != nil || !loaded {
			continue
		}
		if err := client.Kickstart(ctx, label, true); err != nil {
			return fmt.Errorf("could not restart %s on the promoted configuration: %w", label, err)
		}
	}
	if deadline, err := experimentDeadline().Read(); err == nil && deadline != "" {
		return endExperiment(ctx)
	}
	return nil
}

// endExperiment removes the deadline, makes sure the supervisor runs to act on it, and waits for
// the stable Agent.
func endExperiment(ctx HookContext) error {
	if err := experimentDeadline().Clear(); err != nil {
		return fmt.Errorf("could not clear the experiment deadline: %w", err)
	}
	if err := ensureUnitSupervisor(ctx); err != nil {
		return err
	}
	return waitForJobRunning(ctx, darwinunits.Launchd.Agent.ServiceName(false), unitsStopTimeout, false)
}
