// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package observer provides a component for observing data flowing through the agent.
//
// The observer component allows other components to report metrics, logs, and other
// signals for sampling and analysis. It provides lightweight handles that can be
// passed to data pipelines without adding significant overhead.
package observer

import severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"

// team: agent-anomaly-detection

// Component is the central observer that receives data via handles.
type Component interface {
	// GetHandle returns a lightweight handle for a named source.
	// The source name is used to identify where observations originate.
	// Each Handle is owned by one caller goroutine; concurrent producers must
	// each call GetHandle(name) to obtain their own handle.
	GetHandle(name string) Handle

	// DumpMetrics writes all stored metrics to the specified file (for debugging).
	DumpMetrics(path string) error

	// SubscribeSeverityEvents registers listener, filtered/cooled down per
	// cfg, and returns the created dispatcher plus an unsubscribe function.
	SubscribeSeverityEvents(cfg severityeventsdef.SeverityEventsConfiguration, listener severityeventsdef.SeverityEventListener) (severityeventsdef.SeverityEventsSubscription, error)

	// SubscribeSeverityEventsReader is a convenience for pull-only consumers:
	// it registers its own internal listener per cfg and returns a Reader
	// whose GetSeverity() reflects the latest delivered level, plus the
	// unsubscribe function that stops the underlying subscription.
	SubscribeSeverityEventsReader(cfg severityeventsdef.SeverityEventsConfiguration) (severityeventsdef.SeverityEventsReaderSubscription, error)

	// SubscribeScopedSeverityEvents registers listener for per-scope severity
	// transitions, filtered and cooled down per cfg, and returns a subscription
	// handle whose Unsubscribe stops delivery.
	SubscribeScopedSeverityEvents(cfg severityeventsdef.SeverityEventsConfiguration, listener severityeventsdef.ScopedSeverityEventListener) (severityeventsdef.ScopedSeverityEventsSubscription, error)

	// WatchScope registers key in the scoped anomaly scorer allowlist when opt-in filtering is active.
	WatchScope(key severityeventsdef.ScopeKey)

	// UnwatchScope removes key from the scoped anomaly scorer allowlist and evicts its child scorer.
	UnwatchScope(key severityeventsdef.ScopeKey)
}
