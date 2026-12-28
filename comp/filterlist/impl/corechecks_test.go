// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package filterlistimpl

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetrynoop "github.com/DataDog/datadog-agent/comp/core/telemetry/fx-noop"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func TestCoreChecksLeastUsedListIsUnique(t *testing.T) {
	require.Len(t, coreChecksLeastUsed, 80)
	seen := map[string]bool{}
	for _, name := range coreChecksLeastUsed {
		require.False(t, seen[name], "duplicate %q", name)
		seen[name] = true
	}
}

func TestCoreChecksRemoveLeastUsed(t *testing.T) {
	for _, tc := range []struct {
		value   int
		removed int
	}{
		{value: 0, removed: 0},
		{value: 50, removed: 50},
		{value: 80, removed: 80},
		{value: 30, removed: 0}, // invalid
		{value: -1, removed: 0}, // invalid
	} {
		matcher := newTestFilterList(t, map[string]interface{}{
			"metric_filterlist_core_checks.remove_least_used": tc.value,
		}).GetMetricFilterList()

		for i, name := range coreChecksLeastUsed {
			require.Equal(t, i < tc.removed, matcher.Test(name), "value %d, position %d: %s", tc.value, i+1, name)
		}
		require.False(t, matcher.Test("system.cpu.user"), "value %d", tc.value)
		require.False(t, matcher.Test("system.load.1"), "value %d", tc.value)
	}
}

func TestCoreChecksKeepsMetricFilterList(t *testing.T) {
	matcher := newTestFilterList(t, map[string]interface{}{
		"metric_filterlist": []string{"custom.metric"},
		"metric_filterlist_core_checks.remove_least_used": 50,
	}).GetMetricFilterList()

	require.True(t, matcher.Test("custom.metric"))
	require.True(t, matcher.Test("system.cpu.guestnice.total"))
}

func TestCoreChecksFromYAML(t *testing.T) {
	matcher := newTestFilterListFromYAML(t, `
metric_filterlist_core_checks:
  remove_least_used: 50
  except_exact:
    - system.cpu.guestnice.total
    - system.net.tcp.in_csum_errors
`).GetMetricFilterList()

	require.False(t, matcher.Test("system.cpu.guestnice.total"))
	require.False(t, matcher.Test("system.net.tcp.in_csum_errors"))
	require.True(t, matcher.Test("system.cpu.guest.total"))
	require.False(t, matcher.Test("system.net.tcp.to_zero_window"))
}

func TestCoreChecksFromEnv(t *testing.T) {
	t.Setenv("DD_METRIC_FILTERLIST_CORE_CHECKS_REMOVE_LEAST_USED", "80")
	t.Setenv("DD_METRIC_FILTERLIST_CORE_CHECKS_EXCEPT_EXACT", "system.mem.slab system.cpu.guest.total")
	fl := NewFilterList(logmock.New(t), config.NewMock(t), fxutil.Test[telemetry.Component](t, telemetrynoop.Module()))
	matcher := fl.GetMetricFilterList()

	require.False(t, matcher.Test("system.mem.slab"))
	require.False(t, matcher.Test("system.cpu.guest.total"))
	require.True(t, matcher.Test("system.fs.file_handles.allocated"))
}

func TestCoreChecksExceptExact(t *testing.T) {
	matcher := newTestFilterList(t, map[string]interface{}{
		"metric_filterlist_core_checks.remove_least_used": 80,
		"metric_filterlist_core_checks.except_exact": []string{
			"system.mem.slab_reclaimable",
			"system.cpu.guestnice.total",
			"system.cpu.user", // not in the list: no effect
		},
	}).GetMetricFilterList()

	require.False(t, matcher.Test("system.mem.slab_reclaimable"))
	require.False(t, matcher.Test("system.cpu.guestnice.total"))
	require.False(t, matcher.Test("system.cpu.user"))
	require.True(t, matcher.Test("system.mem.slab"))
	require.True(t, matcher.Test("system.cpu.guest.total"))
}

func TestCoreChecksExceptExactAloneRemovesNothing(t *testing.T) {
	matcher := newTestFilterList(t, map[string]interface{}{
		"metric_filterlist_core_checks.except_exact": []string{"system.cpu.guestnice.total"},
	}).GetMetricFilterList()

	for _, name := range coreChecksLeastUsed {
		require.False(t, matcher.Test(name), name)
	}
}

func TestCoreChecksExceptExactDoesNotOverrideMetricFilterList(t *testing.T) {
	matcher := newTestFilterList(t, map[string]interface{}{
		"metric_filterlist": []string{"system.cpu.guestnice.total"},
		"metric_filterlist_core_checks.remove_least_used": 50,
		"metric_filterlist_core_checks.except_exact":      []string{"system.cpu.guestnice.total"},
	}).GetMetricFilterList()

	require.True(t, matcher.Test("system.cpu.guestnice.total"))
}

func TestCoreChecksIgnoreMatchPrefix(t *testing.T) {
	matcher := newTestFilterList(t, map[string]interface{}{
		"metric_filterlist":                               []string{"custom"},
		"metric_filterlist_match_prefix":                  true,
		"metric_filterlist_core_checks.remove_least_used": 80,
		"metric_filterlist_core_checks.except_exact":      []string{"system.mem.slab_reclaimable"},
	}).GetMetricFilterList()

	// The core check names match exactly.
	require.True(t, matcher.Test("system.net.tcp.in_csum_errors"))
	require.False(t, matcher.Test("system.net.tcp.in_csum_errors.count"))
	require.True(t, matcher.Test("system.mem.slab"))
	require.False(t, matcher.Test("system.mem.slab_reclaimable"))
	// metric_filterlist entries still match as prefixes.
	require.True(t, matcher.Test("custom.metric"))
}

func TestCoreChecksSurviveRemoteConfig(t *testing.T) {
	fl := newTestFilterList(t, map[string]interface{}{
		"metric_filterlist_core_checks.remove_least_used": 50,
		"metric_filterlist_core_checks.except_exact":      []string{"system.cpu.guest.total"},
	})
	callback := func(string, state.ApplyStatus) {}

	fl.onFilterListUpdateCallback(map[string]state.RawConfig{
		"config1": {Config: []byte(`{"blocked_metrics": {"by_name": {"values": [{"metric_name": "rc.metric"}]}}}`)},
	}, callback)
	matcher := fl.GetMetricFilterList()
	require.True(t, matcher.Test("rc.metric"))
	require.True(t, matcher.Test("system.cpu.guestnice.total"))
	require.False(t, matcher.Test("system.cpu.guest.total"))

	// No RC configuration: restore from the local config.
	fl.onFilterListUpdateCallback(map[string]state.RawConfig{}, callback)
	matcher = fl.GetMetricFilterList()
	require.False(t, matcher.Test("rc.metric"))
	require.True(t, matcher.Test("system.cpu.guestnice.total"))
	require.False(t, matcher.Test("system.cpu.guest.total"))
}

func TestCoreChecksIgnoreMatchPrefixWithRemoteConfig(t *testing.T) {
	fl := newTestFilterList(t, map[string]interface{}{
		"metric_filterlist":                               []string{"local"},
		"metric_filterlist_match_prefix":                  true,
		"metric_filterlist_core_checks.remove_least_used": 50,
	})
	callback := func(string, state.ApplyStatus) {}

	// An update with only prefix rules keeps the local metric_filterlist_match_prefix.
	fl.onFilterListUpdateCallback(map[string]state.RawConfig{
		"config1": {Config: []byte(`{"metric_filterlist_prefix": {"by_prefix": {"values": [{"prefix": "rc.prefixed."}]}}}`)},
	}, callback)
	matcher := fl.GetMetricFilterList()
	require.True(t, matcher.Test("rc.prefixed.metric"))
	require.True(t, matcher.Test("local.metric"), "metric_filterlist_match_prefix is still on")
	require.True(t, matcher.Test("system.net.tcp.in_csum_errors"))
	require.False(t, matcher.Test("system.net.tcp.in_csum_errors.count"))

	// No RC configuration: restore from the local config.
	fl.onFilterListUpdateCallback(map[string]state.RawConfig{}, callback)
	matcher = fl.GetMetricFilterList()
	require.False(t, matcher.Test("rc.prefixed.metric"))
	require.True(t, matcher.Test("local.metric"))
	require.True(t, matcher.Test("system.net.tcp.in_csum_errors"))
	require.False(t, matcher.Test("system.net.tcp.in_csum_errors.count"))
}
