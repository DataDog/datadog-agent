// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !clusterchecks

//nolint:revive // TODO(CINT) Fix revive linter
package clusterchecks

import (
	"context"
	"errors"

	autodiscovery "github.com/DataDog/datadog-agent/comp/core/autodiscovery/def"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/scheduler"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	healthplatformdef "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
)

var (
	// ErrNotCompiled is returned if cluster check support is not compiled in.
	// User classes should handle that case as gracefully as possible.
	ErrNotCompiled = errors.New("cluster-check support not compiled in")
)

// Handler not implemented
type Handler struct{}

// GetState not implemented
func (h *Handler) GetState(scrub bool) (types.StateResponse, error) {
	return types.StateResponse{}, ErrNotCompiled
}

// NewHandler not implemented
func NewHandler(_ autodiscovery.Component, _ tagger.Component, _ healthplatformdef.Component) (*Handler, error) {
	return nil, ErrNotCompiled
}

// Run not implemented
func (h *Handler) Run(_ context.Context) error {
	return ErrNotCompiled
}

// GetStats not implemented
func GetStats() (*types.Stats, error) {
	return nil, ErrNotCompiled
}

// SchedulerWrapperFactory is a stub when clusterchecks is not compiled in.
type SchedulerWrapperFactory func(ctx context.Context, downstream scheduler.Scheduler) scheduler.Scheduler

// PlacementPredicate is a stub when clusterchecks is not compiled in.
type PlacementPredicate func(config integration.Config, runner types.RunnerSnapshot) bool

// SetSchedulerWrapperFactory is a no-op when clusterchecks is not compiled in.
func (h *Handler) SetSchedulerWrapperFactory(_ SchedulerWrapperFactory) {}

// SetPlacementPredicate is a no-op when clusterchecks is not compiled in.
func (h *Handler) SetPlacementPredicate(_ PlacementPredicate) {}

// SetRunnerChangeCallback is a no-op when clusterchecks is not compiled in.
func (h *Handler) SetRunnerChangeCallback(_ func()) {}

// GetRunnerSnapshots returns nil when clusterchecks is not compiled in.
func (h *Handler) GetRunnerSnapshots() []types.RunnerSnapshot {
	return nil
}
