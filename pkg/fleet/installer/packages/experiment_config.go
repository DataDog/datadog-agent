// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build darwin || aix

package packages

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/config"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/experiment"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// configExperimentRestoreRetries bounds restoreStableJobs's attempts at handing
	// each label back to its stable unit.
	configExperimentRestoreRetries = 4
)

// configExperimentRestoreBackoff is the delay before the second restoreStableJobs
// attempt; it doubles before each further one. A var so tests can shrink it.
var configExperimentRestoreBackoff = 2 * time.Second

// configExperimentDirs are the Agent's stable and experiment configuration
// directories. A var so tests can point it at a temporary state root.
var configExperimentDirs = config.Directories{StablePath: paths.AgentConfigDir, ExperimentPath: paths.AgentConfigDirExp}

// errRollbackFailed marks a start whose rollback could not restore every stable
// unit either.
var errRollbackFailed = errors.New("could not be rolled back")

// discardExperimentConfig puts the experiment configuration path back to resting
// on the stable one, so no experiment is reported. A failed start must call it.
func discardExperimentConfig(ctx context.Context) error {
	if err := configExperimentDirs.RemoveExperiment(context.WithoutCancel(ctx)); err != nil {
		return fmt.Errorf("could not discard the experiment configuration directory: %w", err)
	}
	return nil
}

// unitSet is what a configuration experiment swaps: launchd job sets on macOS,
// SRC subsystem sets on AIX. The two variants are separate units, not one unit
// restarted with different arguments, so an experiment that exits is terminal.
type unitSet interface {
	// Labels are the units, without their variant suffix.
	Labels() []string
	// Write writes the experiment units' definitions.
	Write(variant experiment.Variant) error
	// Remove removes the experiment units' definitions, succeeding when absent.
	Remove(variant experiment.Variant) error
	// Start starts every unit of a variant.
	Start(ctx context.Context, variant experiment.Variant) error
	// Stop stops every unit of a variant.
	Stop(ctx context.Context, variant experiment.Variant) error
	// Swap hands one label over from one variant to the other, starting the
	// incoming unit only once the outgoing one has stopped.
	Swap(ctx context.Context, label string, from, to experiment.Variant) error
	// Loaded reports whether a unit of a variant is defined and loaded.
	Loaded(ctx context.Context, label string, variant experiment.Variant) (bool, error)
}

// configExperiment swaps a set of units between their stable and experiment
// variants: the Agent units, which the start hook hands over and the unit
// supervisor hands back. The installer daemon is never in the set.
type configExperiment struct {
	units unitSet
}

// Start hands the set over to its experiment units: the stable ones are stopped,
// the experiment definitions written and the experiment units started. If that
// fails partway, the stable units are put back rather than left down.
func (e configExperiment) Start(ctx context.Context) error {
	err := e.units.Stop(ctx, experiment.Stable)
	if err == nil {
		err = e.units.Write(experiment.Experiment)
	}
	if err == nil {
		err = e.units.Start(ctx, experiment.Experiment)
	}
	if err == nil {
		return nil
	}
	if restoreErr := e.restoreStable(context.WithoutCancel(ctx)); restoreErr != nil {
		return fmt.Errorf("experiment failed to start (%w) and %w: %w", err, errRollbackFailed, restoreErr)
	}
	return err
}

// restoreStable stops the experiment units, hands every label back to its stable
// unit and removes the experiment definitions.
func (e configExperiment) restoreStable(ctx context.Context) error {
	// Stopping the whole set first keeps the reverse teardown order. It is best
	// effort: restoreStableJobs stops each experiment unit again before starting
	// its stable twin, so a unit that failed here is retried there.
	if err := e.units.Stop(ctx, experiment.Experiment); err != nil {
		log.Warnf("could not stop every experiment unit, retrying label by label: %v", err)
	}
	if err := e.restoreStableJobs(ctx); err != nil {
		return err
	}
	// A leftover definition is not started at boot, so failing to remove one only
	// keeps the supervisor coming back.
	if err := e.units.Remove(experiment.Experiment); err != nil {
		log.Warnf("could not remove the experiment unit definitions: %v", err)
	}
	return nil
}

// restoreStableJobs hands every label back from the experiment unit to the stable
// one, retrying a bounded number of times on failure.
//
// Only the labels that failed are retried, after a doubling backoff. A label
// whose stable unit is running and whose experiment unit is not is already handed
// back, and is left alone, so a retry never restarts a unit that already came
// back.
func (e configExperiment) restoreStableJobs(ctx context.Context) error {
	pending := e.units.Labels()
	var errs []error
	backoff := configExperimentRestoreBackoff
	for attempt := 0; attempt < configExperimentRestoreRetries && len(pending) > 0; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				errs = append(errs, ctx.Err())
				return fmt.Errorf("could not restore %s: %w", strings.Join(pending, ", "), errors.Join(errs...))
			case <-time.After(backoff):
			}
			backoff *= 2
		}
		var failed []string
		errs = nil
		for _, label := range pending {
			// A label the service manager cannot tell about is handed back as usual.
			if onStable, err := e.onStableJob(ctx, label); err == nil && onStable {
				continue
			}
			if err := e.units.Swap(ctx, label, experiment.Experiment, experiment.Stable); err != nil {
				failed = append(failed, label)
				errs = append(errs, err)
			}
		}
		pending = failed
	}
	if len(pending) == 0 {
		return nil
	}
	return fmt.Errorf("could not restore %s after %d attempts: %w", strings.Join(pending, ", "), configExperimentRestoreRetries, errors.Join(errs...))
}

// onStableJob reports whether label is on its stable unit only.
func (e configExperiment) onStableJob(ctx context.Context, label string) (bool, error) {
	experimentLoaded, err := e.units.Loaded(ctx, label, experiment.Experiment)
	if err != nil || experimentLoaded {
		return false, err
	}
	return e.units.Loaded(ctx, label, experiment.Stable)
}
