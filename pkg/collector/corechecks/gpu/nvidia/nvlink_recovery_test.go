// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package nvidia

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	gpuspec "github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/spec"
	"github.com/DataDog/datadog-agent/pkg/gpu/prm"
	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
)

func recoveryCounters(since, between uint64) map[string]uint64 {
	return map[string]uint64{
		prm.CounterKey(prm.CounterIDTimeSinceLastRecovery):        since,
		prm.CounterKey(prm.CounterIDTimeBetweenLastTwoRecoveries): between,
	}
}

func newRecoveryCollectorForTest(t *testing.T, cache prmMetricsSource, opts ...testutil.NvmlMockOption) Collector {
	t.Helper()
	device := setupMockDevice(t, append([]testutil.NvmlMockOption{testutil.WithArchitecture("blackwell"), testutil.WithNVLinkLinkCount(2)}, opts...)...)
	collector, err := newNVLinkRecoveryCollector(device, &CollectorDependencies{PRMCache: NewPRMCache(nil)})
	require.NoError(t, err)
	collector.(*nvlinkRecoveryCollector).prmCache = cache
	return collector
}

func TestNVLinkRecoveryCollector(t *testing.T) {
	cache := &fakePRMCache{
		responses: map[int]map[string]uint64{
			1: recoveryCounters(30, 2500),
			2: recoveryCounters(60, 500),
		},
		errors: map[int]error{},
	}
	collector := newRecoveryCollectorForTest(t, cache)

	samples, err := collector.Collect()
	require.NoError(t, err)
	got := map[string]float64{}
	for _, m := range requireMetrics(t, samples) {
		for _, tag := range m.Tags() {
			got[m.Name+"|"+tag] = m.Value
		}
	}
	require.Equal(t, map[string]float64{
		"nvlink.recovery.time_since_last|nvlink_port:1":       30,
		"nvlink.recovery.time_between_last_two|nvlink_port:1": 2.5, // raw 2500 ms assumed
		"nvlink.recovery.time_since_last|nvlink_port:2":       60,
		"nvlink.recovery.time_between_last_two|nvlink_port:2": 0.5,
	}, got)
}

func TestNVLinkRecoveryCollectorSkipsSentinelAndMissing(t *testing.T) {
	cache := &fakePRMCache{
		responses: map[int]map[string]uint64{
			1: recoveryCounters(prm.RecoveryCounterSaturated, 0),       // 0: link never recovered, kept as 0
			2: {prm.CounterKey(prm.CounterIDTimeSinceLastRecovery): 7}, // second counter unsupported
		},
		errors: map[int]error{},
	}
	collector := newRecoveryCollectorForTest(t, cache)

	samples, err := collector.Collect()
	require.NoError(t, err)
	metrics := requireMetrics(t, samples)
	require.Len(t, metrics, 2)
	require.Equal(t, "nvlink.recovery.time_between_last_two", metrics[0].Name)
	require.Equal(t, 0.0, metrics[0].Value)
	require.Equal(t, "nvlink.recovery.time_since_last", metrics[1].Name)
	require.Equal(t, 7.0, metrics[1].Value)
}

func TestNVLinkRecoveryCollectorCacheError(t *testing.T) {
	cache := &fakePRMCache{
		responses: map[int]map[string]uint64{1: recoveryCounters(1, 1000)},
		errors:    map[int]error{2: errors.New("not supported")},
	}
	collector := newRecoveryCollectorForTest(t, cache)

	samples, err := collector.Collect()
	require.Error(t, err)
	require.Len(t, samples, 2)
}

func TestNVLinkRecoveryCollectorRegistersTypedRequests(t *testing.T) {
	device := setupMockDevice(t, testutil.WithArchitecture("blackwell"), testutil.WithNVLinkLinkCount(2))
	cache := NewPRMCache(nil)
	_, err := newNVLinkRecoveryCollector(device, &CollectorDependencies{PRMCache: cache})
	require.NoError(t, err)
	require.Len(t, cache.requests, 2)
	for _, r := range cache.requests {
		require.Equal(t, prm.RecoveryCounterIDs, r.CounterIDs)
	}

	// A PLR registration on the same port is a distinct request and keeps its own response.
	_, err = newNVLinkPLRCollector(device, &CollectorDependencies{PRMCache: cache})
	require.NoError(t, err)
	require.Len(t, cache.requests, 4)
}

func TestNVLinkRecoveryCollectorRequiresCacheAndBlackwell(t *testing.T) {
	device := setupMockDevice(t, testutil.WithArchitecture("blackwell"), testutil.WithNVLinkLinkCount(2))
	_, err := newNVLinkRecoveryCollector(device, &CollectorDependencies{})
	require.ErrorContains(t, err, "PRM cache is required")

	hopper := setupMockDevice(t, testutil.WithArchitecture("hopper"), testutil.WithNVLinkLinkCount(2))
	_, err = newNVLinkRecoveryCollector(hopper, &CollectorDependencies{PRMCache: NewPRMCache(nil)})
	require.ErrorIs(t, err, errUnsupportedDevice)
	require.ErrorContains(t, err, "Blackwell or newer")
}

func TestNVLinkRecoveryMetricSpecEntries(t *testing.T) {
	spec, err := gpuspec.LoadMetricsSpec()
	require.NoError(t, err)
	for _, m := range nvlinkRecoveryMetrics {
		metricSpec, ok := spec.Metrics[m.name]
		require.True(t, ok, "metric %s missing from spec", m.name)
		require.Equal(t, "gauge", metricSpec.Metadata.MetricType)
		require.Contains(t, metricSpec.Tagsets, "nvlink")
		require.True(t, metricSpec.SupportsDeviceMode(gpuspec.DeviceModePhysical))
		require.False(t, metricSpec.SupportsDeviceMode(gpuspec.DeviceModeMIG))
	}
}
