// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package gpuenvironment

import (
	"slices"
	"strings"
	"time"
)

// SourceFailureThreshold is how long a source must fail continuously before it is reported.
const SourceFailureThreshold = 5 * time.Minute

type sourceFailure struct {
	since time.Time
	err   error
}

// SourceFailureTracker tracks consecutive errors for each data source. Callers must synchronize concurrent access.
type SourceFailureTracker struct {
	sources map[string]sourceFailure
}

// NewSourceFailureTracker creates a tracker with no failing sources.
func NewSourceFailureTracker() *SourceFailureTracker {
	return &SourceFailureTracker{}
}

// Record updates the source with its latest error or clears it on success.
func (t *SourceFailureTracker) Record(source string, err error, now time.Time) {
	if err == nil {
		delete(t.sources, source)
		return
	}
	if t.sources == nil {
		t.sources = make(map[string]sourceFailure)
	}
	state, ok := t.sources[source]
	if !ok {
		state.since = now
	}
	state.err = err
	t.sources[source] = state
}

// Failures returns persistent failures in source-name order, classified by their latest error.
func (t *SourceFailureTracker) Failures(now time.Time, classify func(error) string) []SystemProbeSourceFailure {
	var failures []SystemProbeSourceFailure
	for source, state := range t.sources {
		if now.Sub(state.since) >= SourceFailureThreshold {
			failures = append(failures, SystemProbeSourceFailure{
				Source:     source,
				ErrorClass: classify(state.err),
				Error:      state.err.Error(),
			})
		}
	}
	slices.SortFunc(failures, func(a, b SystemProbeSourceFailure) int { return strings.Compare(a.Source, b.Source) })
	return failures
}
