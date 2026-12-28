// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import (
	"context"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/scheduler"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
)

// SchedulerWrapperFactory wraps the downstream cluster-check scheduler for a single leader
// dispatch session. The returned scheduler is registered with Autodiscovery before replay
// and explicitly stopped (after deregistration and before dispatcher reset) when leadership ends.
type SchedulerWrapperFactory func(ctx context.Context, downstream scheduler.Scheduler) scheduler.Scheduler

// PlacementPredicate reports whether config may be placed on runner.
// Implementations must be bounded, lock-free with respect to dispatcher internals, and perform no network I/O.
type PlacementPredicate func(config integration.Config, runner types.RunnerSnapshot) bool

// SetSchedulerWrapperFactory installs an optional scheduler wrapper factory used on every
// subsequent leader dispatch session. Passing nil restores the default direct dispatcher registration.
func (h *Handler) SetSchedulerWrapperFactory(factory SchedulerWrapperFactory) {
	h.m.Lock()
	defer h.m.Unlock()
	h.schedulerWrapperFactory = factory
}

// SetPlacementPredicate installs an optional placement predicate enforced across initial placement,
// dangling recovery, sharding, and rebalancing. Passing nil restores the default (allow all).
func (h *Handler) SetPlacementPredicate(pred PlacementPredicate) {
	if pred == nil {
		h.dispatcher.placementPredicate.Store(nil)
		return
	}
	h.dispatcher.placementPredicate.Store(&pred)
}

// SetRunnerChangeCallback installs an optional non-blocking notification invoked outside dispatcher
// store locks when a runner joins, changes IP or node type, or expires.
func (h *Handler) SetRunnerChangeCallback(cb func()) {
	if cb == nil {
		h.dispatcher.runnerChangeCallback.Store(nil)
		return
	}
	h.dispatcher.runnerChangeCallback.Store(&cb)
}

// GetRunnerSnapshots returns a read-only point-in-time snapshot of all registered runners.
func (h *Handler) GetRunnerSnapshots() []types.RunnerSnapshot {
	return h.dispatcher.getRunnerSnapshots()
}
