// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package severityprovider defines the severity provider component.
package severityprovider

import severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"

// team: agent-log-pipelines agent-anomaly-detection

// Component exposes the current anomaly-detection severity to log samplers.
type Component interface {
	// Current returns the global severity level, if available (unavailable when scoped mode is active).
	Current() (severityeventsdef.SeverityLevel, bool)

	// CurrentForScope returns the severity level for getScope, if available.
	CurrentForScope(getScope func() severityeventsdef.ScopeKey) (severityeventsdef.SeverityLevel, bool)

	// AcquireScope increments the watch reference count for key and returns an idempotent release function.
	AcquireScope(key severityeventsdef.ScopeKey) func()
}
