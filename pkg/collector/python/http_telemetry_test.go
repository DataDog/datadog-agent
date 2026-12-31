// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build python && test

package python

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
)

func TestHTTPTelemetryCounters(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "bin", "agent")
	require.NoError(t, os.MkdirAll(bin, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "requirements-agent-release.txt"), []byte(`
# Package inventory
 datadog-sonatype-nexus==1.2.3
 datadog-ambiguous-name==1.2.3
 datadog-ambiguous_name==1.2.3
 third-party==1.2.3
 datadog-without-pin
`), 0600))
	registry := mock.New(t)
	sink := newHTTPTelemetry(registry, loadShippedHTTPIntegrations(bin))
	sink.record("attempts", "sonatype_nexus", "httpx2", "connection_error")
	sink.record("attempts", "sonatype_nexus", "requests_fallback", "2xx")
	sink.record("requests", "sonatype_nexus", "requests_fallback", "2xx")
	sink.record("opt_ins", "sonatype_nexus", "", "accepted")
	sink.record("opt_ins", "ambiguous_name", "", "rejected")
	sink.record("opt_ins", "third_party", "", "rejected")
	sink.record("opt_ins", "without_pin", "", "rejected")
	sink.record("opt_ins", "sonatype-nexus", "", "rejected")
	sink.record("opt_ins", "private.instance", "", "rejected")

	// Reject invalid combinations and free-form values, even for callers that bypass Base.
	sink.record("opt_ins", "sonatype_nexus", "httpx2", "accepted")
	sink.record("attempts", "sonatype_nexus", "httpx2", "accepted")
	sink.record("attempts", "sonatype_nexus", "/customer/path", "2xx")
	sink.record("attempts", "sonatype_nexus", "httpx2", "fixture exception")
	sink.record("private.family", "sonatype_nexus", "httpx2", "2xx")

	attempts, err := registry.GetCountMetric("integration_http", "attempts")
	require.NoError(t, err)
	require.Len(t, attempts, 2)
	counts := make(map[string]float64)
	for _, metric := range attempts {
		tags := metric.Tags()
		assert.Equal(t, "sonatype_nexus", tags["integration"])
		counts[tags["path"]+"/"+tags["outcome"]] = metric.Value()
	}
	assert.Equal(t, map[string]float64{"httpx2/connection_error": 1, "requests_fallback/2xx": 1}, counts)

	requests, err := registry.GetCountMetric("integration_http", "requests")
	require.NoError(t, err)
	require.Len(t, requests, 1)
	assert.Equal(t, map[string]string{"integration": "sonatype_nexus", "path": "requests_fallback", "outcome": "2xx"}, requests[0].Tags())
	assert.Equal(t, float64(1), requests[0].Value())

	optIns, err := registry.GetCountMetric("integration_http", "opt_ins")
	require.NoError(t, err)
	require.Len(t, optIns, 2)
	counts = make(map[string]float64)
	for _, metric := range optIns {
		tags := metric.Tags()
		assert.Len(t, tags, 2)
		counts[tags["integration"]+"/"+tags["outcome"]] = metric.Value()
	}
	assert.Equal(t, map[string]float64{"sonatype_nexus/accepted": 1, "other/rejected": 5}, counts)
}

func TestHTTPTelemetryMissingOrUnusableInventoryUsesOther(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, path string)
	}{
		{name: "missing"},
		{name: "not a regular file", prepare: func(t *testing.T, path string) {
			require.NoError(t, os.Mkdir(path, 0700))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.prepare != nil {
				tc.prepare(t, filepath.Join(root, "requirements-agent-release.txt"))
			}
			registry := mock.New(t)
			sink := newHTTPTelemetry(registry, loadShippedHTTPIntegrations(root))
			sink.record("attempts", "sonatype_nexus", "requests", "2xx")
			series, err := registry.GetCountMetric("integration_http", "attempts")
			require.NoError(t, err)
			require.Len(t, series, 1)
			assert.Equal(t, "other", series[0].Tags()["integration"])
		})
	}
}
