// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package queryactionsimpl

import (
	"github.com/DataDog/datadog-agent/comp/core/telemetry/def"
)

const clusterTelemetrySubsystem = "dataobs_cluster_queryactions"

type clusterTelemetry struct {
	reconciliations telemetry.Counter
	pendingOverlays telemetry.Gauge
	eligibleRunners telemetry.Gauge
	dispatchChanges telemetry.Counter
}

func newClusterTelemetry(tel telemetry.Component) *clusterTelemetry {
	if tel == nil {
		return nil
	}
	return &clusterTelemetry{
		reconciliations: tel.NewCounter(
			clusterTelemetrySubsystem,
			"reconciliations_total",
			[]string{"result", "reason"},
			"Number of Cluster Agent DO query actions reconciliation outcomes.",
		),
		pendingOverlays: tel.NewGauge(
			clusterTelemetrySubsystem,
			"pending_overlays",
			[]string{"integration"},
			"Current number of desired DO query overlays pending application on the Cluster Agent leader.",
		),
		eligibleRunners: tel.NewGauge(
			clusterTelemetrySubsystem,
			"eligible_runners",
			[]string{"integration"},
			"Current number of qualified cluster-check runners per integration.",
		),
		dispatchChanges: tel.NewCounter(
			clusterTelemetrySubsystem,
			"dispatch_changes_total",
			[]string{"integration", "action"},
			"Number of effective cluster-check dispatch mutations performed by DO query actions.",
		),
	}
}

func (t *clusterTelemetry) recordReconciliation(result, reason string) {
	if t == nil {
		return
	}
	t.reconciliations.Inc(result, reason)
}

func (t *clusterTelemetry) setPendingOverlays(integrationName string, count int) {
	if t == nil {
		return
	}
	t.pendingOverlays.Set(float64(count), integrationName)
}

func (t *clusterTelemetry) setEligibleRunners(counts map[string]int) {
	if t == nil {
		return
	}
	for integName, count := range counts {
		t.eligibleRunners.Set(float64(count), integName)
	}
}

func (t *clusterTelemetry) recordDispatchChange(integrationName, action string) {
	if t == nil {
		return
	}
	t.dispatchChanges.Inc(integrationName, action)
}
