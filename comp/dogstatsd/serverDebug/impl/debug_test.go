// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-2021 Datadog, Inc.

//go:build test

package serverdebugimpl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	serverdebug "github.com/DataDog/datadog-agent/comp/dogstatsd/serverDebug/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/ckey"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	pkglog "github.com/DataDog/datadog-agent/pkg/util/log"
)

func fulfillDeps(t testing.TB, overrides map[string]interface{}) serverdebug.Component {
	return fxutil.Test[serverdebug.Component](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component {
			return config.NewMockWithOverrides(t, overrides)
		}),
		fx.Provide(func(l log.Component, cfg config.Component) serverdebug.Component {
			return NewComponent(Requires{Log: l, Config: cfg}).Comp
		}),
	))
}

func TestDebugStatsSpike(t *testing.T) {
	cfg := make(map[string]interface{})
	cfg["dogstatsd_logging_enabled"] = false
	debug := fulfillDeps(t, cfg)
	d := debug.(*serverDebugImpl)

	assert := assert.New(t)

	clk := clock.NewMock()
	d.clock = clk

	d.SetMetricStatsEnabled(true)
	sample := metrics.MetricSample{Name: "some.metric1", Tags: make([]string, 0)}

	send := func(count int) {
		for i := 0; i < count; i++ {
			d.StoreMetricStats(sample)
		}
	}

	send(10)

	clk.Add(1050 * time.Millisecond)
	send(10)

	clk.Add(1050 * time.Millisecond)
	send(10)

	clk.Add(1050 * time.Millisecond)
	send(10)

	clk.Add(1050 * time.Millisecond)
	send(500)

	// stop the debug loop to avoid data race
	d.SetMetricStatsEnabled(false)
	time.Sleep(500 * time.Millisecond)

	assert.True(d.hasSpike())

	d.SetMetricStatsEnabled(true)
	// This sleep is necessary as we need to wait for the goroutine function within 'EnableMetricsStats' to start.
	// If we remove the sleep, the debug loop ticker will not be triggered by the clk.Add() call and the 500 samples
	// added with 'send(500)' will be considered as if they had been added in the same second as the previous 500 samples.
	// This will lead to a spike because we have 1000 samples in 1 second instead of having 500 and 500 in 2 different seconds.
	time.Sleep(1050 * time.Millisecond)

	clk.Add(1050 * time.Millisecond)
	send(500)

	// stop the debug loop to avoid data race
	d.SetMetricStatsEnabled(false)
	time.Sleep(500 * time.Millisecond)

	// it is no more considered a spike because we had another second with 500 metrics
	assert.False(d.hasSpike())

}

func TestDebugStats(t *testing.T) {
	cfg := make(map[string]interface{})
	cfg["dogstatsd_logging_enabled"] = false
	debug := fulfillDeps(t, cfg)
	d := debug.(*serverDebugImpl)

	clk := clock.NewMock()
	d.clock = clk

	d.SetMetricStatsEnabled(true)

	keygen := ckey.NewKeyGenerator()

	// data
	sample1 := metrics.MetricSample{Name: "some.metric1", Tags: make([]string, 0)}
	sample2 := metrics.MetricSample{Name: "some.metric2", Tags: []string{"a"}}
	sample3 := metrics.MetricSample{Name: "some.metric3", Tags: make([]string, 0)}
	sample4 := metrics.MetricSample{Name: "some.metric4", Tags: []string{"b", "c"}}
	sample5 := metrics.MetricSample{Name: "some.metric4", Tags: []string{"c", "b"}}
	hash1 := keygen.Generate(sample1.Name, "", tagset.NewHashingTagsAccumulatorWithTags(sample1.Tags))
	hash2 := keygen.Generate(sample2.Name, "", tagset.NewHashingTagsAccumulatorWithTags(sample2.Tags))
	hash3 := keygen.Generate(sample3.Name, "", tagset.NewHashingTagsAccumulatorWithTags(sample3.Tags))
	hash4 := keygen.Generate(sample4.Name, "", tagset.NewHashingTagsAccumulatorWithTags(sample4.Tags))
	hash5 := keygen.Generate(sample5.Name, "", tagset.NewHashingTagsAccumulatorWithTags(sample5.Tags))

	// test ingestion and ingestion time
	d.StoreMetricStats(sample1)
	d.StoreMetricStats(sample2)
	clk.Add(10 * time.Millisecond)
	d.StoreMetricStats(sample1)

	data, err := d.GetJSONDebugStats()
	require.NoError(t, err, "cannot get debug stats")
	require.NotNil(t, data)
	require.NotEmpty(t, data)

	var stats map[ckey.ContextKey]metricStat
	err = json.Unmarshal(data, &stats)
	require.NoError(t, err, "data is not valid")
	require.Len(t, stats, 2, "two metrics should have been captured")

	require.True(t, stats[hash1].LastSeen.After(stats[hash2].LastSeen), "some.metric1 should have appeared again after some.metric2")

	d.StoreMetricStats(sample3)
	clk.Add(10 * time.Millisecond)
	d.StoreMetricStats(sample1)

	d.StoreMetricStats(sample4)
	d.StoreMetricStats(sample5)
	data, _ = d.GetJSONDebugStats()
	err = json.Unmarshal(data, &stats)
	require.NoError(t, err, "data is not valid")
	require.Len(t, stats, 4, "4 metrics should have been captured")

	// test stats array
	metric1 := stats[hash1]
	metric2 := stats[hash2]
	metric3 := stats[hash3]
	metric4 := stats[hash4]
	metric5 := stats[hash5]

	require.True(t, metric1.LastSeen.After(metric2.LastSeen), "some.metric1 should have appeared again after some.metric2")
	require.True(t, metric1.LastSeen.After(metric3.LastSeen), "some.metric1 should have appeared again after some.metric3")
	require.True(t, metric3.LastSeen.After(metric2.LastSeen), "some.metric3 should have appeared again after some.metric2")

	require.Equal(t, metric1.Count, uint64(3))
	require.Equal(t, metric2.Count, uint64(1))
	require.Equal(t, metric3.Count, uint64(1))

	// test context correctness
	require.Equal(t, metric4.Tags, "c b")
	require.Equal(t, metric5.Tags, "c b")
	require.Equal(t, hash4, hash5)

}

func newEnabledDebug(t *testing.T) *serverDebugImpl {
	d := fulfillDeps(t, map[string]interface{}{"dogstatsd_logging_enabled": false}).(*serverDebugImpl)
	d.clock = clock.NewMock()
	d.SetMetricStatsEnabled(true)
	t.Cleanup(func() { d.SetMetricStatsEnabled(false) })
	return d
}

func getDebugStats(t *testing.T, d *serverDebugImpl) map[ckey.ContextKey]metricStat {
	data, err := d.GetJSONDebugStats()
	require.NoError(t, err)
	var stats map[ckey.ContextKey]metricStat
	require.NoError(t, json.Unmarshal(data, &stats))
	return stats
}

func contextKey(sample metrics.MetricSample) ckey.ContextKey {
	return ckey.NewKeyGenerator().Generate(sample.Name, "", tagset.NewHashingTagsAccumulatorWithTags(sample.Tags))
}

func TestDebugStatsContextLimit(t *testing.T) {
	d := newEnabledDebug(t)

	first := metrics.MetricSample{Name: "metric.0"}
	for i := 0; i < maxStatsContexts; i++ {
		d.StoreMetricStats(metrics.MetricSample{Name: fmt.Sprintf("metric.%d", i)})
	}
	extra := metrics.MetricSample{Name: "metric.extra"}
	d.StoreMetricStats(extra)
	d.StoreMetricStats(first)

	stats := getDebugStats(t, d)
	assert.Len(t, stats, maxStatsContexts)
	assert.NotContains(t, stats, contextKey(extra))
	assert.Equal(t, uint64(2), stats[contextKey(first)].Count)
}

func TestDebugStatsByteLimit(t *testing.T) {
	d := newEnabledDebug(t)

	bigName := strings.Repeat("x", 1<<20)
	for i := 0; i < 40; i++ {
		d.StoreMetricStats(metrics.MetricSample{Name: bigName, Tags: []string{fmt.Sprintf("i:%d", i)}})
	}
	small := metrics.MetricSample{Name: "small"}
	d.StoreMetricStats(small)

	stats := getDebugStats(t, d)
	// 31 entries of ~1MiB fit in 32MiB, the 32nd does not; the small one still fits.
	assert.Len(t, stats, 32)
	assert.Contains(t, stats, contextKey(small))
	assert.LessOrEqual(t, d.statsBytes, maxStatsBytes)

	total := 0
	for _, ms := range stats {
		total += len(ms.Name) + len(ms.Tags)
	}
	assert.Equal(t, total, d.statsBytes)
}

func TestDebugStatsByteLimitExistingContext(t *testing.T) {
	d := newEnabledDebug(t)

	sample := metrics.MetricSample{Name: strings.Repeat("x", maxStatsBytes-1), Tags: []string{"a"}}
	d.StoreMetricStats(sample)
	// an empty tag does not change the context key but makes the tags text longer
	grown := metrics.MetricSample{Name: sample.Name, Tags: []string{"a", ""}}
	require.Equal(t, contextKey(sample), contextKey(grown))
	d.StoreMetricStats(grown)

	stats := getDebugStats(t, d)
	require.Len(t, stats, 1)
	ms := stats[contextKey(sample)]
	assert.Equal(t, uint64(2), ms.Count)
	assert.Equal(t, "a", ms.Tags)
	assert.Equal(t, maxStatsBytes, d.statsBytes)
}

func TestDebugStatsLogUntrackedContext(t *testing.T) {
	d := newEnabledDebug(t)
	var buf bytes.Buffer
	logger, err := pkglog.LoggerFromWriterWithMinLevel(&buf, pkglog.InfoLvl)
	require.NoError(t, err)
	d.dogstatsdDebugLogger = logger

	for i := 0; i < maxStatsContexts; i++ {
		d.StoreMetricStats(metrics.MetricSample{Name: fmt.Sprintf("metric.%d", i)})
	}
	buf.Reset()

	d.StoreMetricStats(metrics.MetricSample{Name: "metric.extra"})
	d.StoreMetricStats(metrics.MetricSample{Name: "metric.extra"})
	d.StoreMetricStats(metrics.MetricSample{Name: "metric.0"})
	logger.Flush()

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 3)
	for _, line := range lines[:2] {
		assert.Contains(t, line, "Metric Name: metric.extra")
		assert.Contains(t, line, "Not tracked: metric stats limit reached")
		assert.NotContains(t, line, "Count:")
	}
	assert.Contains(t, lines[2], "Metric Name: metric.0")
	assert.Contains(t, lines[2], "Count: 2")
}

func TestDebugStatsDisableClears(t *testing.T) {
	d := newEnabledDebug(t)

	for i := 0; i < maxStatsContexts; i++ {
		d.StoreMetricStats(metrics.MetricSample{Name: fmt.Sprintf("metric.%d", i)})
	}
	require.Len(t, getDebugStats(t, d), maxStatsContexts)

	d.SetMetricStatsEnabled(false)
	assert.Empty(t, getDebugStats(t, d))
	assert.Zero(t, d.statsBytes)
	assert.Nil(t, d.tagsAccumulator)

	d.SetMetricStatsEnabled(true)
	extra := metrics.MetricSample{Name: "metric.extra"}
	d.StoreMetricStats(extra)
	stats := getDebugStats(t, d)
	assert.Len(t, stats, 1)
	assert.Contains(t, stats, contextKey(extra))
}

func TestFormatDebugStats(t *testing.T) {
	// Create test data
	stats := map[uint64]metricStat{
		123: {
			Name:     "test.metric1",
			Count:    10,
			LastSeen: time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC),
			Tags:     "env:prod service:api",
		},
		456: {
			Name:     "test.metric2",
			Count:    15,
			LastSeen: time.Date(2025, 1, 1, 11, 0, 0, 0, time.UTC),
			Tags:     "env:dev",
		},
	}

	// Convert test data to JSON (expected input format)
	statsJSON, err := json.Marshal(stats)
	require.NoError(t, err)

	// Call FormatDebugStats
	result, err := FormatDebugStats(statsJSON)
	require.NoError(t, err)

	// Expected formatted table
	expectedResult := `Metric                                   | Tags                 | Count      | Last Seen           
-----------------------------------------|----------------------|------------|---------------------
test.metric2                             | env:dev              | 15         | 2025-01-01 11:00:00 +0000 UTC
test.metric1                             | env:prod service:api | 10         | 2025-01-01 12:00:00 +0000 UTC
`

	// Verify the entire formatted result
	assert.Equal(t, expectedResult, result)

	// Verify sorting (metrics should be sorted by count in descending order)
	assert.True(t, strings.Index(result, "test.metric2") < strings.Index(result, "test.metric1"))

	// Test empty stats
	emptyStats := map[uint64]metricStat{}
	emptyStatsJSON, err := json.Marshal(emptyStats)
	require.NoError(t, err)

	emptyResult, err := FormatDebugStats(emptyStatsJSON)
	require.NoError(t, err)
	assert.Contains(t, emptyResult, "No metrics processed yet.")

	// Test invalid JSON
	_, err = FormatDebugStats([]byte("invalid json"))
	assert.Error(t, err)
}
