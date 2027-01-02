// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package queryactions provides the Data Observability query actions component
package queryactions

import (
	"context"
	"sync/atomic"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/scheduler"
	clustercheckstypes "github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
)

// team: data-observability

// Component is the Data Observability query actions component interface.
// This component subscribes to RC DO_QUERY_ACTIONS product to receive declarative query configs,
// each containing the full set of active monitor queries for a DB instance.
// It injects data_observability config into matching supported database check instances.
// Activates when a supported integration instance with data_observability.enabled: true is detected.
type Component interface{}

// RCSubscriber is the narrow Remote Configuration subscription contract accepted by the
// Cluster Agent query-actions runtime. The Cluster Agent concrete RC client satisfies it directly.
type RCSubscriber interface {
	Subscribe(product string, cb func(updates map[string]state.RawConfig, applyStatus func(string, state.ApplyStatus)))
}

// ClusterStatus summarizes the Cluster Agent query-actions runtime state for diagnostics.
type ClusterStatus struct {
	Enabled         bool
	Leader          bool
	DesiredConfigs  int
	ActiveOverlays  int
	PendingOverlays int
	EligibleRunners map[string]int
	ErrorReasons    map[string]int
	DisabledReason  string
}

// ClusterComponent is the Cluster Agent runtime interface for Data Observability query actions.
// It consumes the same DO_QUERY_ACTIONS recurring payloads as the local runtime and overlays
// monitor queries onto canonical cluster-check configurations before dispatcher placement.
type ClusterComponent interface {
	// CheckPrerequisites validates startup-only configuration and runtime prerequisites before
	// advertising DO_QUERY_ACTIONS on the Cluster Agent Remote Configuration client.
	// Returns enabled=true only when the feature is configured on and every prerequisite passes.
	CheckPrerequisites(clusterID string, rcAvailable bool) (enabled bool, reason string)
	// Subscribe registers the DO_QUERY_ACTIONS callback on sub before RC polling starts.
	Subscribe(sub RCSubscriber)
	// AttachRunnerSnapshots binds the read-only cluster-checks runner snapshot source.
	AttachRunnerSnapshots(getSnapshots func() []clustercheckstypes.RunnerSnapshot)
	// OnRunnersChanged triggers an asynchronous runner eligibility sync outside dispatcher locks.
	OnRunnersChanged()
	// PlacementPredicate returns the lock-free placement predicate enforced by cluster-check core.
	PlacementPredicate() func(config integration.Config, runner clustercheckstypes.RunnerSnapshot) bool
	// SchedulerWrapperFactory returns the per-leadership-term scheduler wrapper factory.
	SchedulerWrapperFactory() func(ctx context.Context, downstream scheduler.Scheduler) scheduler.Scheduler
	// Status returns a read-only diagnostic snapshot of the cluster runtime.
	Status() ClusterStatus
}

// OracleQueryPlan holds the queries from one Remote Configuration entry.
type OracleQueryPlan struct {
	ConfigID    string
	QueriesYAML string
	Context     context.Context // Canceled when this plan is withdrawn or replaced.
}

type oracleQueryPlanLookup func(uint64, [32]byte) []OracleQueryPlan

var oracleLookup atomic.Pointer[oracleQueryPlanLookup]

// SetOracleQueryPlanLookup makes the running query actions component available to
// the Oracle core check, whose factory is registered outside the Fx graph.
func SetOracleQueryPlanLookup(lookup func(uint64, [32]byte) []OracleQueryPlan) func() {
	source := oracleQueryPlanLookup(lookup)
	oracleLookup.Store(&source)
	return func() { oracleLookup.CompareAndSwap(&source, nil) }
}

// OracleQueryPlans returns the current, read-only plans for the scheduled instance.
func OracleQueryPlans(configDigest uint64, instanceDigest [32]byte) []OracleQueryPlan {
	if lookup := oracleLookup.Load(); lookup != nil {
		return (*lookup)(configDigest, instanceDigest)
	}
	return nil
}
