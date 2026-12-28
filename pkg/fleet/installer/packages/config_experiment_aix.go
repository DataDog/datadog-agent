// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build aix

package packages

import (
	"context"
	"path/filepath"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/experiment"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/user"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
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

// srcUnits adapts the SRC subsystem sets to unitSet.
type srcUnits struct{ subsystems []string }

func (u srcUnits) Labels() []string { return u.subsystems }

// Write registers the experiment subsystems, the installer daemon's included: it
// is part of the experiment even though it is not swapped with the Agent.
func (u srcUnits) Write(variant experiment.Variant) error {
	if variant != experiment.Experiment {
		return nil
	}
	return registerExperimentSubsystems()
}

// Remove unregisters the experiment Agent subsystems. The installer daemon's is
// left to the supervisor, which removes it last.
func (u srcUnits) Remove(variant experiment.Variant) error {
	if variant != experiment.Experiment {
		return nil
	}
	unregisterExperimentAgentSubsystems()
	return nil
}

func (u srcUnits) Start(ctx context.Context, variant experiment.Variant) error {
	for _, label := range u.subsystems {
		if err := srcStart(ctx, srcSubsystem(label, variant)); err != nil {
			return err
		}
	}
	return nil
}

func (u srcUnits) Stop(ctx context.Context, variant experiment.Variant) error {
	for _, label := range u.subsystems {
		if err := srcStop(ctx, srcSubsystem(label, variant)); err != nil {
			return err
		}
	}
	return nil
}

func (u srcUnits) Swap(ctx context.Context, label string, from, to experiment.Variant) error {
	if err := srcStop(ctx, srcSubsystem(label, from)); err != nil {
		return err
	}
	return srcStart(ctx, srcSubsystem(label, to))
}

func (u srcUnits) Loaded(_ context.Context, label string, variant experiment.Variant) (bool, error) {
	return srcSubsystemRegistered(srcSubsystem(label, variant))
}

// srcSubsystem returns the subsystem of a label in a variant.
func srcSubsystem(label string, variant experiment.Variant) string {
	if variant == experiment.Experiment {
		return experimentSubsystem(label)
	}
	return label
}

// srcUserID and srcGroupID resolve a subsystem's account, for the ownership of
// its stderr file.
func srcUserID(name string) (int, error) {
	return user.GetUserID(context.Background(), name)
}

func srcGroupID(name string) (int, error) {
	return user.GetGroupID(context.Background(), name)
}
