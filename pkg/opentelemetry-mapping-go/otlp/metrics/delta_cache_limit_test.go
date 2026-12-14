// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package metrics

import (
	"context"
	"runtime"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	gocache "github.com/patrickmn/go-cache"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/attributes"
)

const deltaCacheFullMessage = "Cumulative-to-delta cache is full"

var (
	deltaCacheStart = pcommon.Timestamp(1_000_000_000)
	deltaCacheStep  = pcommon.Timestamp(10_000_000_000)
)

// cumulativeSums returns one cumulative monotonic sum per value, tagged series:<index>. Each sum is
// its own metric, so every point is first in its slice and can be reported as an initial value.
func cumulativeSums(ts pcommon.Timestamp, values ...int64) pmetric.Metrics {
	md := pmetric.NewMetrics()
	ms := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics()
	for i, v := range values {
		m := ms.AppendEmpty()
		m.SetName("test.cumulative")
		sum := m.SetEmptySum()
		sum.SetIsMonotonic(true)
		sum.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
		dp := sum.DataPoints().AppendEmpty()
		dp.Attributes().PutInt("series", int64(i))
		dp.SetStartTimestamp(deltaCacheStart)
		dp.SetTimestamp(ts)
		dp.SetIntValue(v)
	}
	return md
}

// cumulativeWorkload returns cumulative sums, a histogram and a summary whose values grow with round.
func cumulativeWorkload(round int) pmetric.Metrics {
	ts := deltaCacheStart + pcommon.Timestamp(round+1)*deltaCacheStep
	n := uint64(round + 1)
	md := pmetric.NewMetrics()
	ms := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics()

	sum := ms.AppendEmpty()
	sum.SetName("workload.sum")
	s := sum.SetEmptySum()
	s.SetIsMonotonic(true)
	s.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
	for i := 0; i < 3; i++ {
		dp := s.DataPoints().AppendEmpty()
		dp.Attributes().PutInt("series", int64(i))
		dp.SetStartTimestamp(deltaCacheStart)
		dp.SetTimestamp(ts)
		dp.SetIntValue(int64(n) * int64(i+1) * 10)
	}

	hist := ms.AppendEmpty()
	hist.SetName("workload.histogram")
	h := hist.SetEmptyHistogram()
	h.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
	hp := h.DataPoints().AppendEmpty()
	hp.SetStartTimestamp(deltaCacheStart)
	hp.SetTimestamp(ts)
	hp.ExplicitBounds().FromRaw([]float64{1, 10, 100})
	hp.BucketCounts().FromRaw([]uint64{n, 2 * n, 3 * n, n})
	hp.SetCount(7 * n)
	hp.SetSum(float64(150 * n))
	hp.SetMin(0.5)
	hp.SetMax(200)

	summary := ms.AppendEmpty()
	summary.SetName("workload.summary")
	sp := summary.SetEmptySummary().DataPoints().AppendEmpty()
	sp.SetStartTimestamp(deltaCacheStart)
	sp.SetTimestamp(ts)
	sp.SetCount(5 * n)
	sp.SetSum(float64(50 * n))
	return md
}

func newTelemetryTranslator(t *testing.T, logger *zap.Logger, options ...TranslatorOption) (*defaultTranslator, *componenttest.Telemetry) {
	t.Helper()
	tel := componenttest.NewTelemetry()
	t.Cleanup(func() { require.NoError(t, tel.Shutdown(context.Background())) })
	set := tel.NewTelemetrySettings()
	set.Logger = logger
	attributesTranslator, err := attributes.NewTranslator(set)
	require.NoError(t, err)
	tr, err := NewDefaultTranslator(set, attributesTranslator, options...)
	require.NoError(t, err)
	return tr.(*defaultTranslator), tel
}

func int64SumValue(t *testing.T, tel *componenttest.Telemetry, name string, monotonic bool) int64 {
	t.Helper()
	m, err := tel.GetMetric(name)
	require.NoError(t, err)
	assert.Equal(t, "{entry}", m.Unit)
	sum, ok := m.Data.(metricdata.Sum[int64])
	require.True(t, ok, "%s is a %T", name, m.Data)
	assert.Equal(t, monotonic, sum.IsMonotonic)
	require.Len(t, sum.DataPoints, 1)
	return sum.DataPoints[0].Value
}

// entriesValue reads the entries metric, keeping trs alive: its callback holds their caches weakly.
func entriesValue(t *testing.T, tel *componenttest.Telemetry, trs ...Provider) int64 {
	t.Helper()
	v := int64SumValue(t, tel, deltaCacheEntriesMetricName, false)
	runtime.KeepAlive(trs)
	return v
}

func TestWithDeltaCacheMaxEntries(t *testing.T) {
	assert.Nil(t, NewTestTranslator(t).prevPts.cache.limit)
	assert.Nil(t, NewTestTranslator(t, WithDeltaCacheMaxEntries(0)).prevPts.cache.limit)

	limit := NewTestTranslator(t, WithDeltaCacheMaxEntries(5)).prevPts.cache.limit
	require.NotNil(t, limit)
	assert.Equal(t, 5, limit.maxEntries)

	set := componenttest.NewNopTelemetrySettings()
	attributesTranslator, err := attributes.NewTranslator(set)
	require.NoError(t, err)
	_, err = NewDefaultTranslator(set, attributesTranslator, WithDeltaCacheMaxEntries(-1))
	assert.ErrorContains(t, err, "must not be negative")
}

func TestDeltaCacheWithoutCapKeepsOutput(t *testing.T) {
	run := func(t *testing.T, options ...TranslatorOption) *mockFullConsumer {
		tr := NewTestTranslator(t, append([]TranslatorOption{WithHistogramAggregations()}, options...)...)
		consumer := &mockFullConsumer{}
		for round := 0; round < 3; round++ {
			_, err := tr.MapMetrics(context.Background(), cumulativeWorkload(round), consumer, nil)
			require.NoError(t, err)
		}
		return consumer
	}
	want := run(t)
	require.NotEmpty(t, want.metrics)
	require.NotEmpty(t, want.sketches)

	for _, tc := range []struct {
		name   string
		option TranslatorOption
	}{
		{name: "zero", option: WithDeltaCacheMaxEntries(0)},
		{name: "cap above usage", option: WithDeltaCacheMaxEntries(1 << 20)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := run(t, tc.option)
			assert.Equal(t, want.metrics, got.metrics)
			assert.Equal(t, want.sketches, got.sketches)
		})
	}
}

func TestDeltaCacheMaxEntries(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	// Keep reports every first point, so an untracked series treated as one would repeat its total.
	tr, tel := newTelemetryTranslator(t, zap.New(core),
		WithDeltaCacheMaxEntries(2),
		WithInitialCumulMonoValueMode(InitialCumulMonoValueModeKeep),
	)

	ts1, ts2 := deltaCacheStart+deltaCacheStep, deltaCacheStart+2*deltaCacheStep
	consumer := &mockFullConsumer{}
	_, err := tr.MapMetrics(context.Background(), cumulativeSums(ts1, 10, 20, 30, 40, 50), consumer, nil)
	require.NoError(t, err)
	_, err = tr.MapMetrics(context.Background(), cumulativeSums(ts2, 15, 27, 39, 51, 63), consumer, nil)
	require.NoError(t, err)

	series := func(i int) *Dimensions {
		return &Dimensions{name: "test.cumulative", tags: []string{"series:" + strconv.Itoa(i)}}
	}
	// Series 0 and 1 filled the cache; 2 to 4 report nothing.
	assert.Equal(t, []metric{
		newCount(series(0), uint64(ts1), 10),
		newCount(series(1), uint64(ts1), 20),
		newCount(series(0), uint64(ts2), 5),
		newCount(series(1), uint64(ts2), 7),
	}, consumer.metrics)

	assert.EqualValues(t, 2, entriesValue(t, tel, tr))
	assert.EqualValues(t, 6, int64SumValue(t, tel, deltaCacheRejectedMetricName, true))

	warnings := logs.FilterMessageSnippet(deltaCacheFullMessage).All()
	require.Len(t, warnings, 1)
	assert.Equal(t, zap.WarnLevel, warnings[0].Level)
	assert.EqualValues(t, 2, warnings[0].ContextMap()["max_entries"])
}

func TestDeltaCacheMaxEntriesFullCacheSkipsHistogram(t *testing.T) {
	tr, tel := newTelemetryTranslator(t, zap.NewNop(), WithDeltaCacheMaxEntries(1), WithHistogramAggregations())
	consumer := &mockFullConsumer{}
	for round := 0; round < 2; round++ {
		ts := deltaCacheStart + pcommon.Timestamp(round+1)*deltaCacheStep
		md := cumulativeSums(ts, int64(10*(round+1)))
		cumulativeWorkload(round).ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().At(1).
			CopyTo(md.ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().AppendEmpty())
		_, err := tr.MapMetrics(context.Background(), md, consumer, nil)
		require.NoError(t, err)
	}

	// The sum took the only entry, so no key of the histogram is stored and it reports nothing.
	assert.Equal(t, []metric{
		newCount(&Dimensions{name: "test.cumulative", tags: []string{"series:0"}}, uint64(deltaCacheStart+2*deltaCacheStep), 10),
	}, consumer.metrics)
	assert.Empty(t, consumer.sketches)
	assert.EqualValues(t, 1, entriesValue(t, tel, tr))
}

func TestDeltaCacheMaxEntriesPartialHistogramReportsNoSketch(t *testing.T) {
	// Five entries hold the histogram's count, sum, min, max and first bucket, refusing its other three buckets.
	tr, _ := newTelemetryTranslator(t, zap.NewNop(), WithDeltaCacheMaxEntries(5), WithHistogramAggregations())
	consumer := &mockFullConsumer{}
	for round := 0; round < 2; round++ {
		md := pmetric.NewMetrics()
		cumulativeWorkload(round).ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().At(1).
			CopyTo(md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty())
		_, err := tr.MapMetrics(context.Background(), md, consumer, nil)
		require.NoError(t, err)
	}

	// A sketch of the first bucket alone, under the full count and sum, would misreport the distribution.
	assert.Empty(t, consumer.sketches)
	require.Len(t, consumer.metrics, 2)
	assert.Equal(t, "workload.histogram.count", consumer.metrics[0].name)
	assert.Equal(t, 7.0, consumer.metrics[0].value)
	assert.Equal(t, "workload.histogram.sum", consumer.metrics[1].name)
	assert.Equal(t, 150.0, consumer.metrics[1].value)
}

func TestDeltaCacheMaxEntriesMinimalTranslatorSummaries(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	attributesTranslator, err := attributes.NewTranslator(componenttest.NewNopTelemetrySettings())
	require.NoError(t, err)
	tr, err := NewMinimalTranslator(zap.New(core), attributesTranslator, WithSummaryCumulativeToDelta(), WithDeltaCacheMaxEntries(2))
	require.NoError(t, err)

	summaries := func(round int) pmetric.Metrics {
		md := pmetric.NewMetrics()
		m := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
		m.SetName("test.summary")
		dps := m.SetEmptySummary().DataPoints()
		for i := 0; i < 2; i++ {
			dp := dps.AppendEmpty()
			dp.Attributes().PutInt("series", int64(i))
			dp.SetStartTimestamp(deltaCacheStart)
			dp.SetTimestamp(deltaCacheStart + pcommon.Timestamp(round+1)*deltaCacheStep)
			dp.SetCount(uint64(10 * (round + 1)))
			dp.SetSum(float64(100 * (round + 1)))
		}
		return md
	}
	consumer := &mockFullConsumer{}
	for round := 0; round < 2; round++ {
		_, err = tr.MapMetrics(context.Background(), summaries(round), consumer, nil)
		require.NoError(t, err)
	}

	// Series 0 took both entries (count and sum); series 1 reports nothing.
	ts := uint64(deltaCacheStart + 2*deltaCacheStep)
	assert.Equal(t, []metric{
		newCount(&Dimensions{name: "test.summary.count", tags: []string{"series:0"}}, ts, 10),
		newCount(&Dimensions{name: "test.summary.sum", tags: []string{"series:0"}}, ts, 100),
	}, consumer.metrics)
	assert.Equal(t, 1, logs.FilterMessageSnippet(deltaCacheFullMessage).Len())
}

func TestDeltaCacheEntriesWithoutCap(t *testing.T) {
	tr, tel := newTelemetryTranslator(t, zap.NewNop())
	for round := 0; round < 2; round++ {
		ts := deltaCacheStart + pcommon.Timestamp(round+1)*deltaCacheStep
		_, err := tr.MapMetrics(context.Background(), cumulativeSums(ts, 1, 2, 3), &mockFullConsumer{}, nil)
		require.NoError(t, err)
	}

	assert.EqualValues(t, 3, entriesValue(t, tel, tr))
	_, err := tel.GetMetric(deltaCacheRejectedMetricName)
	assert.Error(t, err, "nothing is rejected without a cap")
}

func TestDeltaCacheEntriesAddUpAcrossTranslators(t *testing.T) {
	// Two translators on one MeterProvider, as two exporters can share one in a Collector.
	tel := componenttest.NewTelemetry()
	t.Cleanup(func() { require.NoError(t, tel.Shutdown(context.Background())) })
	set := tel.NewTelemetrySettings()
	attributesTranslator, err := attributes.NewTranslator(set)
	require.NoError(t, err)
	var trs []Provider
	for _, values := range [][]int64{{1, 2, 3}, {4, 5}} {
		tr, err := NewDefaultTranslator(set, attributesTranslator)
		require.NoError(t, err)
		_, err = tr.MapMetrics(context.Background(), cumulativeSums(deltaCacheStart+deltaCacheStep, values...), &mockFullConsumer{}, nil)
		require.NoError(t, err)
		trs = append(trs, tr)
	}

	assert.EqualValues(t, 5, entriesValue(t, tel, trs...))
}

func TestNewDefaultTranslatorWithoutMeterProvider(t *testing.T) {
	attributesTranslator, err := attributes.NewTranslator(componenttest.NewNopTelemetrySettings())
	require.NoError(t, err)
	_, err = NewDefaultTranslator(component.TelemetrySettings{Logger: zap.NewNop()}, attributesTranslator, WithDeltaCacheMaxEntries(1))
	assert.NoError(t, err)
}

func TestEntryLimitKeepsTrackedSeries(t *testing.T) {
	c := newLimitedTTLCache(translatorConfig{sweepInterval: 1800, deltaTTL: 3600, deltaCacheMaxEntries: 2}, noop.Int64Counter{}, zap.NewNop())
	monotonic, diff := &Dimensions{name: "tracked.monotonic"}, &Dimensions{name: "tracked.diff"}

	_, first, drop := c.MonotonicDiff(monotonic, 1, 2, 10)
	require.True(t, first)
	require.False(t, drop)
	_, ok := c.Diff(diff, 1, 2, 10)
	require.False(t, ok)

	// The cache is full: an untracked series is dropped, not taken as a first point, on every call.
	for ts := uint64(2); ts <= 3; ts++ {
		_, first, drop = c.MonotonicDiff(&Dimensions{name: "untracked.monotonic"}, 1, ts, 100)
		assert.False(t, first)
		assert.True(t, drop)
		_, ok = c.Diff(&Dimensions{name: "untracked.diff"}, 1, ts, 100)
		assert.False(t, ok)
		assert.False(t, c.PutAndCheckMin(&Dimensions{name: "untracked.min"}, 1, ts, 1))
	}

	dx, first, drop := c.MonotonicDiff(monotonic, 1, 3, 15)
	assert.Equal(t, 5.0, dx)
	assert.False(t, first)
	assert.False(t, drop)
	dx, ok = c.Diff(diff, 1, 3, 4)
	assert.True(t, ok)
	assert.Equal(t, -6.0, dx)
	assert.Equal(t, 2, c.cache.cache.ItemCount())
}

func TestEntryLimitCountsExpiredEntriesUntilSwept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// No janitor: the test sweeps explicitly.
		c := newKeyHashCache(gocache.New(time.Minute, 0))
		c.limit = &entryLimit{maxEntries: 2, rejected: noop.Int64Counter{}, logger: zap.NewNop()}
		require.True(t, c.set("a", 1, gocache.DefaultExpiration))
		require.True(t, c.set("b", 1, gocache.DefaultExpiration))
		require.False(t, c.set("new", 1, gocache.DefaultExpiration))

		time.Sleep(2 * time.Minute)
		// Expired entries keep their slots, and cannot be refreshed in place, until swept.
		assert.False(t, c.set("new", 1, gocache.DefaultExpiration))
		assert.False(t, c.set("a", 2, gocache.DefaultExpiration))

		c.cache.DeleteExpired()
		assert.True(t, c.set("new", 1, gocache.DefaultExpiration))
		assert.True(t, c.set("a", 2, gocache.DefaultExpiration))
		assert.False(t, c.set("b", 2, gocache.DefaultExpiration))
	})
}

// BenchmarkKeyHashCacheSet measures set with no cap, below the cap, and at the cap for keys
// the cache holds and for new keys it refuses.
func BenchmarkKeyHashCacheSet(b *testing.B) {
	const n = 100_000
	keys := make([]keyHashCacheKey, 2*n)
	for i := range keys {
		keys[i] = keyHashCacheKey(strconv.Itoa(i))
	}
	tel := componenttest.NewTelemetry()
	b.Cleanup(func() { require.NoError(b, tel.Shutdown(context.Background())) })
	rejected, err := tel.NewTelemetrySettings().MeterProvider.Meter("bench").Int64Counter(deltaCacheRejectedMetricName)
	require.NoError(b, err)

	newCache := func(maxEntries int) keyHashCache {
		c := newKeyHashCache(gocache.New(time.Hour, 0))
		if maxEntries > 0 {
			c.limit = &entryLimit{maxEntries: maxEntries, rejected: rejected, logger: zap.NewNop()}
		}
		for _, k := range keys[:n] {
			c.set(k, numberCounter{}, gocache.DefaultExpiration)
		}
		return c
	}
	for _, bc := range []struct {
		name       string
		maxEntries int
		keys       []keyHashCacheKey
	}{
		{name: "unlimited", keys: keys[:n]},
		{name: "below_cap", maxEntries: 2 * n, keys: keys[:n]},
		{name: "at_cap/held_keys", maxEntries: n, keys: keys[:n]},
		{name: "at_cap/new_keys", maxEntries: n, keys: keys[n:]},
	} {
		b.Run(bc.name, func(b *testing.B) {
			c := newCache(bc.maxEntries)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				c.set(bc.keys[i%n], numberCounter{ts: uint64(i)}, gocache.DefaultExpiration)
			}
		})
	}
	for _, bc := range []struct {
		name       string
		maxEntries int
	}{
		{name: "parallel/unlimited"},
		{name: "parallel/below_cap", maxEntries: 2 * n},
	} {
		b.Run(bc.name, func(b *testing.B) {
			c := newCache(bc.maxEntries)
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for i := 0; pb.Next(); i++ {
					c.set(keys[i%n], numberCounter{ts: uint64(i)}, gocache.DefaultExpiration)
				}
			})
		})
	}
}

// BenchmarkTTLCacheMonotonicDiff measures a whole cumulative point (key, get and set) with and without a cap.
func BenchmarkTTLCacheMonotonicDiff(b *testing.B) {
	const n = 10_000
	dims := make([]*Dimensions, n)
	for i := range dims {
		dims[i] = &Dimensions{name: "bench.cumulative", tags: []string{"series:" + strconv.Itoa(i)}}
	}
	for _, bc := range []struct {
		name       string
		maxEntries int
	}{
		{name: "unlimited"},
		{name: "below_cap", maxEntries: 2 * n},
		{name: "at_cap", maxEntries: n},
	} {
		b.Run(bc.name, func(b *testing.B) {
			cfg := translatorConfig{sweepInterval: 1800, deltaTTL: 3600, deltaCacheMaxEntries: bc.maxEntries}
			c := newLimitedTTLCache(cfg, noop.Int64Counter{}, zap.NewNop())
			for i, d := range dims {
				c.MonotonicDiff(d, 0, 1, float64(i))
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				c.MonotonicDiff(dims[i%n], 0, uint64(i/n)+2, float64(i))
			}
		})
	}
}
