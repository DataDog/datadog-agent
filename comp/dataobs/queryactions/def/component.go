// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package queryactions provides the Data Observability query actions component
package queryactions

import (
	"context"
	"sync/atomic"
)

// team: data-observability

// Component is the Data Observability query actions component interface.
// This component subscribes to RC DO_QUERY_ACTIONS product to receive declarative query configs,
// each containing the full set of active monitor queries for a DB instance.
// It injects data_observability config into matching supported database check instances.
// Activates when a supported integration instance with data_observability.enabled: true is detected.
type Component interface{}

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
