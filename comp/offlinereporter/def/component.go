// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package offlinereporter tracks the time gap between runs of a process by
// maintaining a heartbeat file in run_path, rewritten every
// telemetry.offlinereporter.heartbeat_interval. On startup it captures the
// last-written timestamp so callers can measure how long the process was
// offline. Each process that reports its offline duration uses its own file
// (see the fx packages).
package offlinereporter

// team: agent-metric-pipelines

// Sender delivers the offline duration gauge. The DogStatsD client used by the
// trace agent (github.com/DataDog/datadog-go/v5/statsd.ClientInterface)
// satisfies it.
type Sender interface {
	Gauge(name string, value float64, tags []string, rate float64) error
}

// Component is the component type.
type Component interface {
	// SendOfflineDuration sends a single gauge metric (value = seconds
	// offline) through the process's in-process sender, the demultiplexer in
	// the core agent. It is a no-op on the first run (no previous heartbeat
	// file), when the reporter is disabled, or in a process that has no
	// in-process sender.
	SendOfflineDuration(metricName string, tags []string)

	// ReportOfflineDuration measures the seconds offline once, sends the gauge
	// through sender, then sends the same value again on a fixed schedule for
	// a short window, until the window ends or the component stops. Use it
	// when the first packet can be lost, such as a DogStatsD client whose
	// server restarts at the same time as the caller. Consumers must aggregate
	// with max, so the duplicates don't matter. It is a no-op on the first run
	// or when the reporter is disabled.
	ReportOfflineDuration(sender Sender, metricName string, tags []string)
}
