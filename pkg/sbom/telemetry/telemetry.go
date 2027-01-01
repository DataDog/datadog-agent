// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

// Package telemetry holds telemetry related files
package telemetry

import (
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	workqueuetelemetry "github.com/DataDog/datadog-agent/pkg/util/workqueue/telemetry"
)

const (
	// Subsystem is the subsystem name for the provided telemetry for sbom
	Subsystem = "sbom"
)

var commonOpts = telemetry.Options{NoDoubleUnderscoreSep: true}

var (
	// SBOMAttempts tracks sbom collection attempts.
	SBOMAttempts = telemetryimpl.GetCompatComponent().NewCounterWithOpts(
		Subsystem,
		"attempts",
		[]string{"source", "type"},
		"Number of sbom failures by (source, type)",
		commonOpts,
	)
	// SBOMFailures tracks sbom collection attempts that fail.
	SBOMFailures = telemetryimpl.GetCompatComponent().NewCounterWithOpts(
		Subsystem,
		"errors",
		[]string{"source", "type", "reason"},
		"Number of sbom failures by (source, type, reason)",
		commonOpts,
	)
	// SBOMOSFallbacks tracks sbom scans with application analyzers that
	// reported the OS packages alone, by reason: error, timeout or size.
	SBOMOSFallbacks = telemetryimpl.GetCompatComponent().NewCounterWithOpts(
		Subsystem,
		"os_fallbacks",
		[]string{"source", "type", "reason"},
		"Number of sbom scans that reported the OS packages alone by (source, type, reason)",
		commonOpts,
	)

	// SBOMGenerationDuration measures the time that it takes to generate SBOMs
	// in seconds.
	SBOMGenerationDuration = telemetryimpl.GetCompatComponent().NewHistogramWithOpts(
		Subsystem,
		"generation_duration",
		[]string{"source", "scan_type"},
		"SBOM generation duration (in seconds)",
		[]float64{10, 30, 60, 120, 180, 240, 300, 360, 420, 480, 540, 600},
		commonOpts,
	)

	// SBOMExportSize is the size of the archive written on disk
	SBOMExportSize = telemetryimpl.GetCompatComponent().NewHistogramWithOpts(
		Subsystem,
		"export_size",
		[]string{"source"},
		"Size of the archive written on disk",
		[]float64{10_000_000, 50_000_000, 100_000_000, 200_000_000, 400_000_000, 600_000_000, 800_000_000, 1_000_000_000, 1_500_000_000},
		commonOpts,
	)

	// SBOMUsageIndexSize is the size in bytes of the usage index of each SBOM,
	// which runtime usage enrichment builds with its scan.
	SBOMUsageIndexSize = telemetryimpl.GetCompatComponent().NewHistogramWithOpts(
		Subsystem,
		"usage_index_size",
		[]string{},
		"Size in bytes of the usage index of an SBOM",
		[]float64{10_000, 50_000, 100_000, 250_000, 500_000, 1_000_000, 2_500_000, 5_000_000, 10_000_000},
		commonOpts,
	)

	// SBOMUsageReports counts the reports of the files that ran that the
	// core agent receives from system-probe, by the kind of the message and
	// whether the core agent took the report.
	SBOMUsageReports = telemetryimpl.GetCompatComponent().NewCounterWithOpts(
		Subsystem,
		"usage_reports",
		[]string{"kind", "status"},
		"Number of usage reports received from system-probe by (kind, status)",
		commonOpts,
	)

	// SBOMEntitiesSent tracks the SBOM entities handed over to the event
	// platform forwarder. It counts what the agent emits, not what the intake
	// acknowledges: entities dropped further down the logs pipeline are still
	// counted here.
	SBOMEntitiesSent = telemetryimpl.GetCompatComponent().NewCounterWithOpts(
		Subsystem,
		"entities_sent",
		[]string{"type", "status", "heartbeat", "enriched"},
		"Number of SBOM entities sent by (type, status, heartbeat, enriched)",
		commonOpts,
	)

	// SBOMComponentsFound is the number of components found in a SBOM
	SBOMComponentsFound = telemetryimpl.GetCompatComponent().NewGaugeWithOpts(
		Subsystem,
		"components_found",
		[]string{"source", "type"},
		"Number of components found in a SBOM",
		commonOpts,
	)

	// QueueMetricsProvider is the metrics provider for the sbom scanner retry queue
	QueueMetricsProvider = workqueuetelemetry.NewQueueMetricsProvider()
)
