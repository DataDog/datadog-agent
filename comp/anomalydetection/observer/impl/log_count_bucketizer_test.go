// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"testing"

	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fixedLogCountExtractor struct{}

func testLogStorageKey(namespace string, metric observerdef.MetricOutput, host string, tags tagset.CompositeTags) uint64 {
	return storageKeyForCompositeIdentity(namespace, metric.Name, host, tags)
}

func (*fixedLogCountExtractor) Name() string { return "fixed_log_count" }
func (*fixedLogCountExtractor) ProcessLog(log observerdef.LogView) observerdef.LogMetricsExtractorOutput {
	return observerdef.LogMetricsExtractorOutput{Metrics: []observerdef.MetricOutput{{
		MetricType: metrics.CountType,
		Name:       "log.fixed.count",
		Value:      1,
		Tags:       tagset.CompositeTagsFromSlice(log.Tags()),
		HasContext: true,
		Context:    observerdef.MetricContext{Pattern: "fixed"},
	}}}
}

func TestMaterializedLogCountBucketizerCountsAndZeros(t *testing.T) {
	storage := newTimeSeriesStorageWith(StorageConfig{})
	b := newMaterializedLogCountBucketizer(LogCountBucketConfig{BucketSeconds: 5, IdleTTLSeconds: 10})
	metric := observerdef.MetricOutput{
		MetricType: metrics.CountType,
		Name:       "log.pattern.count",
		Value:      1,
		HasContext: true,
		Context:    observerdef.MetricContext{Pattern: "request <*>"},
	}
	tags := tagset.CompositeTagsFromSlice([]string{"service:api"})

	require.True(t, b.observe("logs", metric, "", 1, tags, testLogStorageKey("logs", metric, "", tags)))
	require.True(t, b.observe("logs", metric, "", 3, tags, testLogStorageKey("logs", metric, "", tags)))
	b.flush(storage, 15)

	series := storage.GetSeries("logs", "log.pattern.count", []string{"service:api"}, observerdef.AggregateAverage)
	require.NotNil(t, series)
	assert.Equal(t, []observerdef.Point{
		{Timestamp: 5, Value: 2},
		{Timestamp: 10, Value: 0},
	}, series.Points)
	meta := storage.ListSeries(observerdef.WorkloadSeriesFilter())
	require.Len(t, meta, 1)
	assert.Equal(t, metrics.CountType, meta[0].MetricType)
	context, ok := storage.GetContext(meta[0].Ref)
	require.True(t, ok)
	assert.Equal(t, "request <*>", context.Pattern)
	assert.True(t, storage.SupportsAggregate(meta[0].Ref, observerdef.AggregateAverage))
	assert.True(t, storage.SupportsAggregate(meta[0].Ref, observerdef.AggregateSum))
	assert.False(t, storage.SupportsAggregate(meta[0].Ref, observerdef.AggregateCount))
}

func TestMaterializedLogCountBucketizerKeepsLatestContext(t *testing.T) {
	storage := newTimeSeriesStorageWith(StorageConfig{})
	b := newMaterializedLogCountBucketizer(LogCountBucketConfig{BucketSeconds: 5, IdleTTLSeconds: 0})
	metric := observerdef.MetricOutput{
		MetricType: metrics.CountType,
		Name:       "log.pattern.count",
		Value:      1,
		HasContext: true,
		Context:    observerdef.MetricContext{Example: "first"},
	}
	tags := tagset.CompositeTags{}
	key := testLogStorageKey("logs", metric, "", tags)
	require.True(t, b.observe("logs", metric, "", 1, tags, key))
	metric.Context.Example = "second"
	require.True(t, b.observe("logs", metric, "", 2, tags, key))
	metric.HasContext = false
	require.True(t, b.observe("logs", metric, "", 3, tags, key))
	b.flush(storage, 5)

	series := storage.ListSeries(observerdef.WorkloadSeriesFilter())
	require.Len(t, series, 1)
	context, ok := storage.GetContext(series[0].Ref)
	require.True(t, ok)
	assert.Equal(t, "second", context.Example)
}

func TestMaterializedLogCountBucketizerRetainsSeriesKey(t *testing.T) {
	storage := newTimeSeriesStorageWith(StorageConfig{})
	b := newMaterializedLogCountBucketizer(LogCountBucketConfig{BucketSeconds: 5, IdleTTLSeconds: 0})
	metric := observerdef.MetricOutput{MetricType: metrics.CountType, Name: "log.pattern.count", Value: 1}

	require.True(t, b.observe("logs", metric, "host-a", 1, tagset.CompositeTagsFromSlice([]string{"service:api"}), 42))
	b.flush(storage, 5)

	metas := storage.ListSeries(observerdef.WorkloadSeriesFilter())
	require.Len(t, metas, 1)
	key, found := storage.StorageKey(metas[0].Ref)
	assert.True(t, found)
	assert.Equal(t, uint64(42), key)
}

func TestMaterializedLogCountBucketizerStopsAtIdleTTLAndReactivates(t *testing.T) {
	storage := newTimeSeriesStorageWith(StorageConfig{})
	b := newMaterializedLogCountBucketizer(LogCountBucketConfig{BucketSeconds: 5, IdleTTLSeconds: 10})
	metric := observerdef.MetricOutput{MetricType: metrics.CountType, Name: "log.pattern.count", Value: 1}

	require.True(t, b.observe("logs", metric, "", 1, tagset.CompositeTags{}, testLogStorageKey("logs", metric, "", tagset.CompositeTags{})))
	b.flush(storage, 20)
	require.True(t, b.observe("logs", metric, "", 21, tagset.CompositeTags{}, testLogStorageKey("logs", metric, "", tagset.CompositeTags{})))
	b.flush(storage, 35)

	series := storage.GetSeries("logs", "log.pattern.count", nil, observerdef.AggregateAverage)
	require.NotNil(t, series)
	assert.Equal(t, []observerdef.Point{
		{Timestamp: 5, Value: 1},
		{Timestamp: 10, Value: 0},
		{Timestamp: 25, Value: 1},
		{Timestamp: 30, Value: 0},
	}, series.Points)
}

func TestMaterializedLogCountBucketizerRejectsFlushedLateBucket(t *testing.T) {
	storage := newTimeSeriesStorageWith(StorageConfig{})
	b := newMaterializedLogCountBucketizer(LogCountBucketConfig{BucketSeconds: 5, IdleTTLSeconds: 0})
	metric := observerdef.MetricOutput{MetricType: metrics.CountType, Name: "log.pattern.count", Value: 1}

	require.True(t, b.observe("logs", metric, "", 1, tagset.CompositeTags{}, testLogStorageKey("logs", metric, "", tagset.CompositeTags{})))
	b.flush(storage, 5)
	assert.False(t, b.observe("logs", metric, "", 2, tagset.CompositeTags{}, testLogStorageKey("logs", metric, "", tagset.CompositeTags{})))
}

func TestMaterializedLogCountBucketizerAcceptsLateObservationForOpenBucket(t *testing.T) {
	storage := newTimeSeriesStorageWith(StorageConfig{})
	b := newMaterializedLogCountBucketizer(LogCountBucketConfig{BucketSeconds: 5, IdleTTLSeconds: 0})
	metric := observerdef.MetricOutput{MetricType: metrics.CountType, Name: "log.pattern.count", Value: 1}

	require.True(t, b.observe("logs", metric, "", 1, tagset.CompositeTags{}, testLogStorageKey("logs", metric, "", tagset.CompositeTags{})))
	b.flush(storage, 4)
	require.True(t, b.observe("logs", metric, "", 3, tagset.CompositeTags{}, testLogStorageKey("logs", metric, "", tagset.CompositeTags{})))
	b.flush(storage, 5)

	series := storage.GetSeries("logs", "log.pattern.count", nil, observerdef.AggregateAverage)
	require.NotNil(t, series)
	assert.Equal(t, []observerdef.Point{{Timestamp: 5, Value: 2}}, series.Points)
}

func TestLogCountBucketEndBeforeAnchor(t *testing.T) {
	assert.Equal(t, int64(4), logCountBucketEnd(3, 5, 5))
}

func TestMaterializedLogCountBucketizerOverridesRetentionForLogSeries(t *testing.T) {
	storage := newTimeSeriesStorageWith(StorageConfig{PointRetentionSecs: 10})
	b := newMaterializedLogCountBucketizer(LogCountBucketConfig{
		BucketSeconds:    5,
		IdleTTLSeconds:   0,
		RetentionSeconds: 60,
	})
	metric := observerdef.MetricOutput{MetricType: metrics.CountType, Name: "log.pattern.count", Value: 1}

	require.True(t, b.observe("logs", metric, "", 1, tagset.CompositeTags{}, testLogStorageKey("logs", metric, "", tagset.CompositeTags{})))
	b.flush(storage, 5)
	require.True(t, b.observe("logs", metric, "", 21, tagset.CompositeTags{}, testLogStorageKey("logs", metric, "", tagset.CompositeTags{})))
	b.flush(storage, 25)

	series := storage.GetSeries("logs", "log.pattern.count", nil, observerdef.AggregateAverage)
	require.NotNil(t, series)
	assert.Equal(t, []observerdef.Point{
		{Timestamp: 5, Value: 1},
		{Timestamp: 25, Value: 1},
	}, series.Points)
}

func TestMergeLogCountBucketIntervalHandlesOutOfOrderActivity(t *testing.T) {
	intervals := []logCountBucketInterval{{firstEnd: 20, lastEnd: 30}}
	intervals = mergeLogCountBucketInterval(intervals, logCountBucketInterval{firstEnd: 5, lastEnd: 15}, 5)
	intervals = mergeLogCountBucketInterval(intervals, logCountBucketInterval{firstEnd: 40, lastEnd: 45}, 5)

	assert.Equal(t, []logCountBucketInterval{
		{firstEnd: 5, lastEnd: 30},
		{firstEnd: 40, lastEnd: 45},
	}, intervals)
}

func TestEngineMaterializesLogCountBucketsBeforeDetection(t *testing.T) {
	storage := newTimeSeriesStorageWith(StorageConfig{})
	e := mustNewEngine(engineConfig{
		storage:    storage,
		extractors: []observerdef.LogMetricsExtractor{&fixedLogCountExtractor{}},
		logCountBuckets: LogCountBucketConfig{
			Enabled:        true,
			BucketSeconds:  5,
			IdleTTLSeconds: 5,
		},
	})

	e.IngestLog("logs", &logObs{timestampMs: 1_000, tags: []string{"service:api"}})
	e.IngestLog("logs", &logObs{timestampMs: 3_000, tags: []string{"service:api"}})
	seriesTags := []string{"observer_source:logs", "service:api"}
	assert.Nil(t, storage.GetSeries(
		"fixed_log_count", "log.fixed.count", seriesTags, observerdef.AggregateAverage,
	))

	e.Advance(5)
	series := storage.GetSeries(
		"fixed_log_count", "log.fixed.count", seriesTags, observerdef.AggregateAverage,
	)
	require.NotNil(t, series)
	assert.Equal(t, []observerdef.Point{{Timestamp: 5, Value: 2}}, series.Points)
}

func TestEngineCapacityEvictionDropsIdleBucketizerState(t *testing.T) {
	storage := newTimeSeriesStorageWith(StorageConfig{
		MaxSeries:          1,
		PointRetentionSecs: 60,
	})
	e := mustNewEngine(engineConfig{
		storage:    storage,
		extractors: []observerdef.LogMetricsExtractor{&fixedLogCountExtractor{}},
		logCountBuckets: LogCountBucketConfig{
			Enabled:        true,
			BucketSeconds:  5,
			IdleTTLSeconds: 20,
		},
	})

	e.IngestLog("logs", &logObs{timestampMs: 1_000})
	e.Advance(5)
	logTags := []string{"observer_source:logs"}
	require.NotNil(t, storage.GetSeries(
		"fixed_log_count", "log.fixed.count", logTags, observerdef.AggregateAverage,
	))

	// A real metric observed later reaches the hard admission limit and evicts
	// the log series before it is stored. Engine cleanup must immediately remove
	// the corresponding bucketizer state.
	e.IngestMetric("native", &metricObs{name: "metric", value: 1, timestamp: 7, storageKey: storageKeyForCompositeIdentity("native", "metric", "", testCompositeTags(nil))})
	require.Empty(t, e.logCounts.series)
	e.Advance(10)
	require.Nil(t, storage.GetSeries(
		"fixed_log_count", "log.fixed.count", logTags, observerdef.AggregateAverage,
	))
	require.Empty(t, e.logCounts.series, "capacity eviction must stop scheduled zero buckets")

	// If bucketizer state survived eviction, the next zero would recreate the
	// series before storage evicted it again.
	e.Advance(15)
	assert.Nil(t, storage.GetSeries(
		"fixed_log_count", "log.fixed.count", logTags, observerdef.AggregateAverage,
	))
	assert.Equal(t, 1, storage.TotalSeriesCount())
}

func TestLogCountBucketConfigFromAgent(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  logs:
    time_buckets:
      enabled: true
      bucket_width: 10s
      idle_ttl: 2m
`)

	got := logCountBucketConfigFromAgent(cfg)
	assert.Equal(t, LogCountBucketConfig{
		Enabled:          true,
		BucketSeconds:    10,
		IdleTTLSeconds:   120,
		RetentionSeconds: 600,
	}, got)
}

func TestLogDerivedMetricTypesReachStorage(t *testing.T) {
	for _, bucketed := range []bool{false, true} {
		name := "sparse"
		if bucketed {
			name = "bucketed"
		}
		t.Run(name, func(t *testing.T) {
			pattern := NewLogPatternExtractor(DefaultLogPatternExtractorConfig())
			pattern.config.MinClusterSizeBeforeEmit = 1
			lmeCfg := DefaultLogMetricsExtractorConfig()
			lmeCfg.MinClusterSizeBeforeEmit = 1
			storage := newTimeSeriesStorageWith(StorageConfig{})
			e := mustNewEngine(engineConfig{
				storage:         storage,
				extractors:      []observerdef.LogMetricsExtractor{NewLogMetricsExtractor(lmeCfg), pattern, &ConnectionErrorExtractor{}},
				logCountBuckets: LogCountBucketConfig{Enabled: bucketed, BucketSeconds: 5, IdleTTLSeconds: 10},
			})
			// A numeric JSON field named count is still a gauge, despite the suffix.
			e.IngestLog("logs", &logObs{timestampMs: 1000, content: `{"message":"connection refused","duration":42,"count":7}`})
			e.Advance(15)
			metas := storage.ListSeries(observerdef.WorkloadSeriesFilter())
			require.Len(t, metas, 5)
			for _, meta := range metas {
				want := metrics.CountType
				if meta.Name == "log.field.duration" || meta.Name == "log.field.count" {
					want = metrics.GaugeType
				}
				require.Equal(t, want, meta.MetricType, meta.Name)
				require.Equal(t, want, storage.GetSeriesMeta(meta.Ref).MetricType, meta.Name)
			}
		})
	}
}

func TestEngineCapacityEvictionDuringLogFlushPreservesRealObservations(t *testing.T) {
	// Exercise different map traversal orders: the idle series can be visited
	// either before or after the new series that evicts it.
	for range 64 {
		storage := newTimeSeriesStorageWith(StorageConfig{MaxSeries: 1})
		detector := &inactiveEvictionDetector{}
		e := mustNewEngine(engineConfig{
			storage:         storage,
			detectors:       []detectorRegistration{{detector: detector}},
			extractors:      []observerdef.LogMetricsExtractor{&fixedLogCountExtractor{}},
			logCountBuckets: LogCountBucketConfig{Enabled: true, BucketSeconds: 5, IdleTTLSeconds: 20},
		})
		e.IngestLog("logs", &logObs{timestampMs: 1_000, tags: []string{"service:idle"}})
		e.Advance(5)
		metas := storage.ListSeries(observerdef.WorkloadSeriesFilter())
		require.Len(t, metas, 1)
		idleRef := metas[0].Ref

		e.IngestLog("logs", &logObs{timestampMs: 6_000, tags: []string{"service:active"}})
		e.Advance(10)

		require.Equal(t, []observerdef.SeriesRef{idleRef}, detector.removed)
		require.Nil(t, storage.GetSeriesMeta(idleRef))
		require.Len(t, e.logCounts.series, 1)
		activeTags := []string{"observer_source:logs", "service:active"}
		active := storage.GetSeries("fixed_log_count", "log.fixed.count", activeTags, observerdef.AggregateAverage)
		require.NotNil(t, active)
		require.Equal(t, []observerdef.Point{{Timestamp: 10, Value: 1}}, active.Points)

		e.Advance(15)
		require.Equal(t, []observerdef.SeriesRef{idleRef}, detector.removed)
		require.Equal(t, 1, storage.TotalSeriesCount())
		active = storage.GetSeries("fixed_log_count", "log.fixed.count", activeTags, observerdef.AggregateAverage)
		require.NotNil(t, active)
		require.Equal(t, []observerdef.Point{{Timestamp: 10, Value: 1}, {Timestamp: 15, Value: 0}}, active.Points)
	}
}

func TestLogCountBucketizer_IndexedRemovalConsistency(t *testing.T) {
	b := newMaterializedLogCountBucketizer(LogCountBucketConfig{Enabled: true, BucketSeconds: 5, IdleTTLSeconds: 60})
	storage := newTimeSeriesStorage()

	obs := func(key uint64, name string, tag string) {
		ok := b.observe("ns", observerdef.MetricOutput{
			Name:       name,
			Value:      1,
			MetricType: metrics.CountType,
		}, "", 1, tagset.CompositeTagsFromSlice([]string{tag}), key)
		require.True(t, ok)
	}

	obs(1, "pat.a", "env:1")
	obs(2, "pat.a", "env:2")
	obs(3, "pat.a", "env:3")
	obs(4, "pat.b", "env:1")
	b.flush(storage, 5)
	require.Len(t, b.series, 4)
	require.Len(t, b.byStorageRef, 4)

	// Remove middle slot by storageRef (exercises swap-with-last on byMetricName).
	midRef := b.series[2].storageRef
	b.removeSeriesByRefs([]observerdef.SeriesRef{midRef})
	require.Len(t, b.series, 3)
	require.Len(t, b.byStorageRef, 3)

	// Remove remaining variants of ("ns", "pat.a") by metric name.
	b.removeMetricName("ns", "pat.a")
	require.Len(t, b.series, 1)
	require.Contains(t, b.series, uint64(4))
	require.Len(t, b.byStorageRef, 1)
	require.Len(t, b.byMetricName, 1)

	b.reset()
	require.Empty(t, b.series)
	require.Empty(t, b.byMetricName)
	require.Empty(t, b.byStorageRef)
}
