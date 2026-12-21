// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package gpuenvironment

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSourceFailureTracker(t *testing.T) {
	tracker := NewSourceFailureTracker()
	start := time.Unix(100, 0)
	deadline := start.Add(SourceFailureThreshold)
	unavailable := errors.New("unavailable")
	timedOut := errors.New("timed out")
	classify := func(err error) string {
		if errors.Is(err, timedOut) {
			return SystemProbeErrorTimeout
		}
		return SystemProbeErrorSourceUnavailable
	}

	tracker.Record(SystemProbeSourcePRM, nil, start)
	tracker.Record(SystemProbeSourcePRM, unavailable, start)
	tracker.Record(SystemProbeSourceEBPF, unavailable, start)
	tracker.Record(SystemProbeSourcePRM, timedOut, deadline.Add(-time.Second))
	require.Empty(t, tracker.Failures(deadline.Add(-time.Nanosecond), classify))
	require.Equal(t, []SystemProbeSourceFailure{
		{Source: SystemProbeSourceEBPF, ErrorClass: SystemProbeErrorSourceUnavailable, Error: unavailable.Error()},
		{Source: SystemProbeSourcePRM, ErrorClass: SystemProbeErrorTimeout, Error: timedOut.Error()},
	}, tracker.Failures(deadline, classify))

	tracker.Record(SystemProbeSourceEBPF, nil, deadline)
	tracker.Record(SystemProbeSourcePRM, nil, deadline)
	require.Empty(t, tracker.Failures(deadline, classify))
	tracker.Record(SystemProbeSourceEBPF, timedOut, deadline)
	require.Empty(t, tracker.Failures(deadline.Add(SourceFailureThreshold-time.Second), classify))
	require.Equal(t, []SystemProbeSourceFailure{
		{Source: SystemProbeSourceEBPF, ErrorClass: SystemProbeErrorTimeout, Error: timedOut.Error()},
	}, tracker.Failures(deadline.Add(SourceFailureThreshold), classify))
}
