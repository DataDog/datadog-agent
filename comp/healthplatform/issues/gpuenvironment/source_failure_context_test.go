// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package gpuenvironment

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSourceFailuresContextRoundTrip(t *testing.T) {
	failures := []SystemProbeSourceFailure{
		{Source: SystemProbeSourcePRM, ErrorClass: SystemProbeErrorTimeout, Error: "timeout, retry: /gpu/prm-metrics\nnext line"},
		{Source: SystemProbeSourceEBPF, ErrorClass: SystemProbeErrorUnreachable, Error: "dial unix: no such file"},
		{Source: SystemProbeSourceDriverEvents, ErrorClass: SystemProbeErrorSourceUnavailable, Error: strings.Repeat("x", 2*maxSystemProbeErrorLength)},
	}
	original := append([]SystemProbeSourceFailure(nil), failures...)

	context := EncodeSourceFailures(failures)
	assert.Equal(t, map[string]string{
		"sources":                   "driver_events,ebpf,prm",
		"driver_events.error_class": SystemProbeErrorSourceUnavailable,
		"driver_events.error":       failures[2].Error,
		"ebpf.error_class":          SystemProbeErrorUnreachable,
		"ebpf.error":                failures[1].Error,
		"prm.error_class":           SystemProbeErrorTimeout,
		"prm.error":                 failures[0].Error,
	}, context)
	assert.Equal(t, original, failures, "encoding must not reorder the caller's failures")

	decoded, err := DecodeSourceFailures(context)
	require.NoError(t, err)
	assert.Equal(t, []SystemProbeSourceFailure{failures[2], failures[1], failures[0]}, decoded)
}

func TestDecodeSourceFailuresDefaults(t *testing.T) {
	tests := []struct {
		name    string
		context map[string]string
	}{
		{
			name:    "absent class",
			context: map[string]string{SystemProbeSourcesKey: SystemProbeSourceEBPF},
		},
		{
			name: "empty class",
			context: map[string]string{
				SystemProbeSourcesKey:                               SystemProbeSourceEBPF,
				SystemProbeSourceEBPF + SystemProbeErrorClassSuffix: "",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			failures, err := DecodeSourceFailures(tt.context)
			require.NoError(t, err)
			assert.Equal(t, []SystemProbeSourceFailure{{Source: SystemProbeSourceEBPF, ErrorClass: SystemProbeErrorOther}}, failures)
		})
	}
}

func TestDecodeSourceFailuresInvalidInput(t *testing.T) {
	tests := []struct {
		name    string
		context map[string]string
		error   string
	}{
		{name: "nil context", error: "no failing system-probe sources"},
		{name: "missing sources", context: map[string]string{}, error: "no failing system-probe sources"},
		{name: "empty sources", context: map[string]string{SystemProbeSourcesKey: ""}, error: "no failing system-probe sources"},
		{name: "unknown source", context: map[string]string{SystemProbeSourcesKey: "unknown"}, error: "unknown system-probe source: unknown"},
		{name: "unknown after valid source", context: map[string]string{SystemProbeSourcesKey: "ebpf,unknown"}, error: "unknown system-probe source: unknown"},
		{name: "duplicate source", context: map[string]string{SystemProbeSourcesKey: "ebpf,ebpf"}, error: "duplicate system-probe source: ebpf"},
		{name: "nonadjacent duplicate source", context: map[string]string{SystemProbeSourcesKey: "ebpf,prm,ebpf"}, error: "duplicate system-probe source: ebpf"},
		{name: "empty source entry", context: map[string]string{SystemProbeSourcesKey: "ebpf,"}, error: "unknown system-probe source: "},
		{name: "whitespace source", context: map[string]string{SystemProbeSourcesKey: " ebpf"}, error: "unknown system-probe source:  ebpf"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			failures, err := DecodeSourceFailures(tt.context)
			require.EqualError(t, err, tt.error)
			assert.Nil(t, failures)

			issue, err := NewSystemProbeDataIssue().BuildIssue(tt.context)
			require.EqualError(t, err, tt.error)
			assert.Nil(t, issue)
		})
	}
}

func TestEncodeSourceFailuresEmpty(t *testing.T) {
	assert.Equal(t, map[string]string{SystemProbeSourcesKey: ""}, EncodeSourceFailures(nil))
}
