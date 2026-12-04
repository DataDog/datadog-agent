// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package nvidia

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/model"
	gpuspec "github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/spec"
	"github.com/DataDog/datadog-agent/pkg/gpu/prm"
	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
)

func recoveryCounters(since, between uint64) map[string]uint64 {
	return map[string]uint64{
		prm.RecoveryTimeSinceLastMetric:      since,
		prm.RecoveryTimeBetweenLastTwoMetric: between,
	}
}

func newPLRCollectorForRecoveryTest(t *testing.T, cache prmMetricsSource) Collector {
	t.Helper()
	device := setupMockDevice(t, testutil.WithArchitecture("blackwell"), testutil.WithNVLinkLinkCount(2))
	collector, err := newNVLinkCollectorWithCacheForTest(device, cache)
	require.NoError(t, err)
	return collector
}

func TestNVLinkRecoveryCollector(t *testing.T) {
	cache := &fakePRMCache{
		recoveryResponses: map[int]map[string]uint64{
			1: recoveryCounters(30, 2500),
			2: recoveryCounters(60, 500),
		},
		errors: map[int]error{},
	}
	cache.responses = map[int]map[string]uint64{1: makeCounters(100), 2: makeCounters(200)}
	collector := newPLRCollectorForRecoveryTest(t, cache)

	samples, err := collector.Collect()
	require.NoError(t, err)
	got := map[string]float64{}
	for _, m := range requireMetrics(t, samples) {
		for _, tag := range m.Tags() {
			if strings.HasPrefix(m.Name, "nvlink.recovery.") {
				got[m.Name+"|"+tag] = m.Value
			}
		}
	}
	require.Equal(t, map[string]float64{
		"nvlink.recovery.time_since_last|nvlink_port:1":       30,
		"nvlink.recovery.time_between_last_two|nvlink_port:1": 2.5,
		"nvlink.recovery.time_since_last|nvlink_port:2":       60,
		"nvlink.recovery.time_between_last_two|nvlink_port:2": 0.5,
	}, got)
}

func TestNVLinkRecoveryCollectorReportsSaturationAndSkipsMissing(t *testing.T) {
	cache := &fakePRMCache{
		recoveryResponses: map[int]map[string]uint64{
			1: recoveryCounters(65535, 65535),
			2: {prm.RecoveryTimeSinceLastMetric: 0}, // second counter unsupported
		},
		errors: map[int]error{},
	}
	cache.responses = map[int]map[string]uint64{1: makeCounters(100), 2: makeCounters(200)}
	collector := newPLRCollectorForRecoveryTest(t, cache)

	samples, err := collector.Collect()
	require.NoError(t, err)
	got := map[string]float64{}
	for _, metric := range requireMetrics(t, samples) {
		if strings.HasPrefix(metric.Name, "nvlink.recovery.") {
			require.Len(t, metric.Tags(), 1)
			got[metric.Name+"|"+metric.Tags()[0]] = metric.Value
		}
	}
	require.Equal(t, map[string]float64{
		"nvlink.recovery.time_since_last|nvlink_port:1":       65535,
		"nvlink.recovery.time_between_last_two|nvlink_port:1": 65.535,
		"nvlink.recovery.time_since_last|nvlink_port:2":       0,
	}, got)
}

func TestNVLinkPLRCollectorIndependentQueries(t *testing.T) {
	cache := &fakePRMCache{
		responses:         map[int]map[string]uint64{1: makeCounters(100)},
		recoveryResponses: map[int]map[string]uint64{2: recoveryCounters(1000, 2000)},
		recoveryErrors:    map[int]error{1: errors.New("typed counters unavailable")},
	}
	collector := newPLRCollectorForRecoveryTest(t, cache)

	samples, err := collector.Collect()
	require.Error(t, err)
	require.Len(t, samples, len(prm.PLRCounterFields)+2)
	for _, m := range requireMetrics(t, samples) {
		if strings.HasPrefix(m.Name, "nvlink.recovery.") {
			require.Contains(t, m.Tags(), "nvlink_port:2")
		} else {
			require.Contains(t, m.Tags(), "nvlink_port:1")
		}
	}
}

func TestNVLinkPLRCollectorRegistersBothRequests(t *testing.T) {
	device := setupMockDevice(t, testutil.WithArchitecture("blackwell"), testutil.WithNVLinkLinkCount(2))
	cache := NewPRMCache(nil)
	_, err := newNVLinkPLRCollector(device, &CollectorDependencies{PRMCache: cache})
	require.NoError(t, err)
	require.Len(t, cache.requests, 4)
	for _, port := range []int{1, 2} {
		uuid := device.GetDeviceInfo().UUID
		require.Contains(t, cache.requests, model.PRMRequest{DeviceUUID: uuid, Port: port, Group: prm.PPCNTGroupPLR})
		require.Contains(t, cache.requests, model.PRMRequest{DeviceUUID: uuid, Port: port, Group: prm.PPCNTGroupRecovery})
	}
}

func TestNVLinkRecoveryMetricSpecEntries(t *testing.T) {
	spec, err := gpuspec.LoadMetricsSpec()
	require.NoError(t, err)
	for name := range nvlinkRecoveryMetrics {
		metricSpec, ok := spec.Metrics[name]
		require.True(t, ok, "metric %s missing from spec", name)
		require.Equal(t, "gauge", metricSpec.Metadata.MetricType)
		require.Contains(t, metricSpec.Tagsets, "nvlink")
		require.True(t, metricSpec.SupportsDeviceMode(gpuspec.DeviceModePhysical))
		require.False(t, metricSpec.SupportsDeviceMode(gpuspec.DeviceModeMIG))
	}
}
