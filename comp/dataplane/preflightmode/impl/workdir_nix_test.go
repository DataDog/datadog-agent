// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || darwin

package preflightmodeimpl

import (
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run the whole pre-flight against the fake ADP, which is Unix-only. See
// preflightmode_test.go.

// TestPreflightModeFallsBackFromReadOnlyRunPath checks that a read-only run_path no longer stops
// the run: ADP runs from the fallback, the run is clean, and the fallback is removed afterwards.
func TestPreflightModeFallsBackFromReadOnlyRunPath(t *testing.T) {
	h := newHarness(t, modeNormal, nil)
	failRunPathWorkDir(t, syscall.EROFS)
	fallback := shortDir(t)
	useFallbackWorkDirParents(t, fallback)

	h.runToCompletion(t)

	assert.Equal(t, resultClean, h.result(t))
	assert.Zero(t, h.findingCount(t, findingSpawnFailed))
	assert.NotEmpty(t, h.captured(), "ADP must have run")
	assert.Empty(t, entries(t, fallback), "the fallback holds the Agent's credentials, so it must not outlive the run")
}

// TestPreflightModeSkippedWithoutWritableDirectory checks that a host with nowhere to write is
// reported as skipped, with its reason, and not as spawn_failed.
func TestPreflightModeSkippedWithoutWritableDirectory(t *testing.T) {
	h := newHarness(t, modeNormal, nil)
	failRunPathWorkDir(t, syscall.EROFS)
	failTempWorkDir(t, syscall.EROFS)
	useFallbackWorkDirParents(t, shortDir(t))

	h.runToCompletion(t)

	metrics, err := h.tlm.GetCountMetric(telemetrySubsystem, metricResult)
	require.NoError(t, err)
	require.Len(t, metrics, 1)
	assert.Equal(t, map[string]string{
		labelResult:     resultSkipped,
		labelSkipReason: string(skipReasonNoWritableDir),
	}, metrics[0].Tags())

	_, err = h.tlm.GetCountMetric(telemetrySubsystem, metricFinding)
	assert.Error(t, err, "a skipped run must not report any finding")
	assert.Empty(t, h.captured(), "the process must not have been started at all")
}
