// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build aix

package packages

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/config"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/experiment"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/user"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// configExperimentDeadlinePath is where the experiment's deadline is persisted,
// in a directory only root may write to (paths.RunPath). A var so tests can point
// it elsewhere.
var configExperimentDeadlinePath = filepath.Join(paths.RunPath, "experiment-deadline")

// configExperimentStateOwner is the uid the deadline file and its directory must
// belong to before they are trusted. A var so tests can use their own uid.
var configExperimentStateOwner = 0

// experimentDeadline is the configuration experiment's deadline file.
func experimentDeadline() experiment.Deadline {
	return experiment.Deadline{Path: configExperimentDeadlinePath, OwnerUID: configExperimentStateOwner}
}

// configExperimentDirs are the Agent's stable and experiment configuration
// directories. A var so tests can point it at a temporary root.
var configExperimentDirs = config.Directories{StablePath: paths.AgentConfigDir, ExperimentPath: paths.AgentConfigDirExp}

// discardExperimentConfig puts the experiment configuration path back to resting
// on the stable one, so no experiment is reported. A failed start must call it.
func discardExperimentConfig(ctx context.Context) error {
	if err := configExperimentDirs.RemoveExperiment(context.WithoutCancel(ctx)); err != nil {
		return fmt.Errorf("could not discard the experiment configuration directory: %w", err)
	}
	return nil
}

// configExperiment swaps a set of subsystems between their stable and experiment
// variants. The installer daemon is never in the set: only the supervisor, which
// runs outside it, swaps it.
type configExperiment struct {
	subsystems []string
}

// errRollbackFailed marks a start whose rollback could not restore every stable
// subsystem either.
var errRollbackFailed = errors.New("could not be rolled back")

// Start hands the set over to its experiment subsystems. If that fails partway,
// the stable subsystems are put back rather than left down.
func (e configExperiment) Start(ctx context.Context) error {
	for _, subsystem := range e.subsystems {
		if err := srcStop(ctx, subsystem); err != nil {
			log.Warnf("could not stop %s: %v", subsystem, err)
		}
	}
	err := func() error {
		for _, subsystem := range e.subsystems {
			if err := srcStart(ctx, experimentSubsystem(subsystem)); err != nil {
				return err
			}
		}
		return nil
	}()
	if err == nil {
		return nil
	}
	if restoreErr := e.restoreStable(context.WithoutCancel(ctx)); restoreErr != nil {
		return fmt.Errorf("experiment failed to start (%w) and %w: %w", err, errRollbackFailed, restoreErr)
	}
	return err
}

// restoreStable stops the experiment subsystems and starts the stable ones, one
// at a time so the two never run at once. It is idempotent, so a tick that could
// not finish is picked up by the next one.
func (e configExperiment) restoreStable(ctx context.Context) error {
	for _, subsystem := range e.subsystems {
		if err := srcStop(ctx, experimentSubsystem(subsystem)); err != nil {
			log.Warnf("could not stop %s: %v", experimentSubsystem(subsystem), err)
		}
	}
	var errs []error
	for _, subsystem := range e.subsystems {
		if err := srcStart(ctx, subsystem); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// srcUserID and srcGroupID resolve a subsystem's account, for the ownership of
// its stderr file.
func srcUserID(name string) (int, error) {
	return user.GetUserID(context.Background(), name)
}

func srcGroupID(name string) (int, error) {
	return user.GetGroupID(context.Background(), name)
}
