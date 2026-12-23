// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"fmt"
	"math"
	"os"
	"sync"
	"testing"
	"unsafe"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testStorageKeyForIdentity preserves concise test fixtures while production identity is
// based on the metrics-pipeline context key.
func testStorageKeyForIdentity(namespace, name, host string, tags []string) uint64 {
	return storageKeyForIdentity(namespace, name, host, tags)
}

// GetSeries is a test-only convenience query. A nil tag slice matches the
// first series with the namespace and name regardless of tags.
func (s *timeSeriesStorage) GetSeries(namespace, name string, tags []string, _ Aggregate) *observer.Series {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if tags != nil {
		stats := s.series[testStorageKeyForIdentity(namespace, name, "", tags)]
		if stats == nil || stats.Namespace != namespace || stats.Name != name || stats.Host != "" {
			return nil
		}
		series := stats.toSeries()
		return &series
	}

	for _, stats := range s.seriesIDStats {
		if stats != nil && stats.Namespace == namespace && stats.Name == name {
			series := stats.toSeries()
			return &series
		}
	}
	return nil
}

func TestTimeSeriesStorage_Add(t *testing.T) {
	s := newTimeSeriesStorage()

	// Add first point
	s.Add("test", "my.metric", 10.0, 1000, []string{"env:prod"})
	series := s.GetSeries("test", "my.metric", []string{"env:prod"}, AggregateAverage)

	require.NotNil(t, series)
	assert.Equal(t, "test", series.Namespace)
	assert.Equal(t, "my.metric", series.Name)
	assert.Equal(t, []string{"env:prod"}, series.Tags.UnsafeToReadOnlySliceString())
	require.Len(t, series.Points, 1)
	assert.Equal(t, int64(1000), series.Points[0].Timestamp)
	assert.Equal(t, 10.0, series.Points[0].Value)
}

func TestTimeSeriesStorage_FreshSeriesCount(t *testing.T) {
	s := newTimeSeriesStorage()

	updated := s.Add("check", "updated", 1, 10, nil).Ref
	unchanged := s.Add("check", "unchanged", 1, 10, nil).Ref
	s.Add(observer.TelemetryNamespace, "internal", 1, 11, nil)

	// Both series are visible at cutoff 10 and newer than the previous cutoff 9.
	assert.Equal(t, 2, s.FreshSeriesCount(observer.TelemetryNamespace, 10, 9))
	// Visible, but not newer than the previous cutoff.
	assert.Equal(t, 0, s.FreshSeriesCount(observer.TelemetryNamespace, 10, 10))
	// Cutoff below the only visible bucket excludes both.
	assert.Equal(t, 0, s.FreshSeriesCount(observer.TelemetryNamespace, 9, 8))

	// A same-second merge is not a new visible bucket.
	s.Add("check", "updated", 2, 10, nil)
	assert.Equal(t, 0, s.FreshSeriesCount(observer.TelemetryNamespace, 10, 10))

	// A late historical write does not make the series fresh again.
	s.Add("check", "updated", 3, 9, nil)
	assert.Equal(t, 0, s.FreshSeriesCount(observer.TelemetryNamespace, 10, 10))

	// A bucket beyond the cutoff is not visible yet and must not count.
	s.Add("check", "future", 1, 100, nil)
	assert.Equal(t, 0, s.FreshSeriesCount(observer.TelemetryNamespace, 50, 49))
	// It counts once, on the advance that makes it visible.
	assert.Equal(t, 1, s.FreshSeriesCount(observer.TelemetryNamespace, 100, 99))
	assert.Equal(t, 0, s.FreshSeriesCount(observer.TelemetryNamespace, 101, 100))

	// Re-admission after eviction participates in the next sample.
	s.RemoveSeriesByRefs([]observer.SeriesRef{updated, unchanged})
	s.Add("check", "updated", 4, 11, nil)
	assert.Equal(t, 1, s.FreshSeriesCount(observer.TelemetryNamespace, 11, 10))
}

func TestTimeSeriesStorage_ContextSnapshots(t *testing.T) {
	s := newTimeSeriesStorage()
	result := s.Add("logs", "log.pattern.count", 1, 1, nil)
	_, ok := s.GetContext(result.Ref)
	require.False(t, ok)

	s.SetContext(result.Ref, observer.MetricContext{Pattern: "first", Example: "first log"})
	stored := s.seriesIDStats[result.Ref].context
	first, ok := s.GetContext(result.Ref)
	require.True(t, ok)

	s.SetContext(result.Ref, observer.MetricContext{Pattern: "second", Example: "second log"})
	require.Same(t, stored, s.seriesIDStats[result.Ref].context, "updates should reuse the series context allocation")
	second, ok := s.GetContext(result.Ref)
	require.True(t, ok)
	assert.Equal(t, "first", first.Pattern)
	assert.Equal(t, "first log", first.Example)
	assert.Equal(t, "second", second.Pattern)
	assert.Equal(t, "second log", second.Example)

	s.RemoveSeriesByRefs([]observer.SeriesRef{result.Ref})
	_, ok = s.GetContext(result.Ref)
	assert.False(t, ok)
}

func TestTimeSeriesStorage_AddWithKeyAndHost(t *testing.T) {
	s := newTimeSeriesStorage()
	tags := []string{"env:prod"}
	key := testStorageKeyForIdentity("dogstatsd", "metric.a", "host-a", tags)

	first := s.AddWithKeyAndHost("dogstatsd", "metric.a", "host-a", 1, 100, tags, key)
	second := s.AddWithKeyAndHost("dogstatsd", "metric.a", "host-a", 2, 100, tags, key)

	assert.True(t, first.IsNew)
	assert.False(t, second.IsNew)
	assert.Equal(t, first.Ref, second.Ref)
	storedKey, found := s.StorageKey(first.Ref)
	assert.True(t, found)
	assert.Equal(t, key, storedKey)
}

func TestTimeSeriesStorage_AddWithKeyAndHostCopiesRawTags(t *testing.T) {
	s := newTimeSeriesStorage()
	tags := []string{"env:prod"}
	key := testStorageKeyForIdentity("dogstatsd", "metric.a", "host-a", tags)
	result := s.AddWithKeyAndHost("dogstatsd", "metric.a", "host-a", 1, 100, tags, key)
	tags[0] = "env:dev"

	meta := s.GetSeriesMeta(result.Ref)
	require.NotNil(t, meta)
	assert.Equal(t, "env:prod", meta.Tags.Join(","))
	series := s.GetSeriesRange(result.Ref, 0, 100, AggregateAverage)
	require.NotNil(t, series)
	assert.Equal(t, "env:prod", series.Tags.Join(","))
}

func TestSeriesKeyHashIncludesNamespace(t *testing.T) {
	tags := []string{"env:prod"}
	assert.NotEqual(t,
		testStorageKeyForIdentity("check", "metric.a", "host-a", tags),
		testStorageKeyForIdentity("dogstatsd", "metric.a", "host-a", tags),
	)
}

func TestEngineIngestMetricUsesProvidedStorageKey(t *testing.T) {
	storage := newTimeSeriesStorage()
	engine := mustNewEngine(engineConfig{storage: storage})
	metric := &metricObs{
		name:      "metric.a",
		host:      "host-a",
		value:     1,
		timestamp: 100,
		tags:      testCompositeTags([]string{"env:prod"}),
	}
	metric.storageKey = testStorageKeyForMetric("dogstatsd", metric)
	engine.IngestMetric("dogstatsd", metric)

	metas := storage.ListSeries(observer.SeriesFilter{Namespace: "dogstatsd"})
	require.Len(t, metas, 1)
	series := storage.GetSeriesRange(metas[0].Ref, 0, 100, AggregateAverage)
	require.NotNil(t, series)
	assert.Equal(t, []observer.Point{{Timestamp: 100, Value: 1}}, series.Points)
	key, found := storage.StorageKey(metas[0].Ref)
	assert.True(t, found)
	assert.Equal(t, metric.storageKey, key)
}

func TestTimeSeriesStorage_AddWithKeyAndHostSeparatesIdenticalMetricAndTags(t *testing.T) {
	s := newTimeSeriesStorage()
	tags := []string{"env:prod"}
	first := s.AddWithKeyAndHost("test", "my.metric", "host-a", 10, 1000, tags, testStorageKeyForIdentity("test", "my.metric", "host-a", tags))
	second := s.AddWithKeyAndHost("test", "my.metric", "host-b", 20, 1000, tags, testStorageKeyForIdentity("test", "my.metric", "host-b", tags))

	require.NotEqual(t, first.Ref, second.Ref)
	firstMeta := s.GetSeriesMeta(first.Ref)
	secondMeta := s.GetSeriesMeta(second.Ref)
	require.NotNil(t, firstMeta)
	require.NotNil(t, secondMeta)
	assert.Equal(t, "host-a", firstMeta.Host)
	assert.Equal(t, "host-b", secondMeta.Host)
	ranged := s.GetSeriesRange(first.Ref, 0, 1000, AggregateAverage)
	require.NotNil(t, ranged)
	assert.Equal(t, "host-a", ranged.Host)
	assert.Equal(t, "test|my.metric:avg|host-a|env:prod", (observer.SeriesDescriptor{Namespace: "test", Name: "my.metric", Host: "host-a", Tags: testCompositeTags([]string{"env:prod"}), Aggregate: AggregateAverage}).Key())
	assert.Equal(t, "test|my.metric:avg||env:prod", (observer.SeriesDescriptor{Namespace: "test", Name: "my.metric", Tags: testCompositeTags([]string{"env:prod"}), Aggregate: AggregateAverage}).Key())
}

func TestSeriesDescriptorKeyIgnoresTagOrderAndDuplicates(t *testing.T) {
	base := observer.SeriesDescriptor{
		Namespace: "test", Name: "my.metric", Host: "host-a", Aggregate: AggregateAverage,
		Tags: tagset.NewCompositeTags([]string{"region:us", "env:prod"}, []string{"service:web"}),
	}
	permuted := base
	permuted.Tags = tagset.NewCompositeTags([]string{"service:web", "env:prod"}, []string{"region:us", "env:prod"})
	assert.Equal(t, "test|my.metric:avg|host-a|env:prod,region:us,service:web", base.Key())
	assert.Equal(t, base.Key(), permuted.Key())
	permuted.Host = "host-b"
	assert.NotEqual(t, base.Key(), permuted.Key())
}

func TestTimeSeriesStorage_ForEachLastPoints(t *testing.T) {
	s := newTimeSeriesStorage()
	var ref observer.SeriesRef
	for i := int64(1); i <= 5; i++ {
		res := s.Add("test", "my.metric", float64(i), i, []string{"env:prod"})
		ref = res.Ref
	}

	var got []observer.Point
	found := s.ForEachLastPoints(ref, 4, 3, AggregateAverage, func(series *observer.Series, p observer.Point) {
		assert.Equal(t, "my.metric", series.Name)
		got = append(got, p)
	})
	require.True(t, found)
	assert.Equal(t, []observer.Point{{Timestamp: 2, Value: 2}, {Timestamp: 3, Value: 3}, {Timestamp: 4, Value: 4}}, got)
}

func TestTimeSeriesStorage_ForEachLastPoints_Boundaries(t *testing.T) {
	s := newTimeSeriesStorage()
	res := s.Add("test", "my.metric", 1, 10, nil)
	s.Add("test", "my.metric", 2, 20, nil)

	called := false
	assert.False(t, s.ForEachLastPoints(res.Ref, 20, 0, AggregateAverage, func(*observer.Series, observer.Point) { called = true }))
	assert.False(t, called)

	var got []int64
	require.True(t, s.ForEachLastPoints(res.Ref, 100, 10, AggregateAverage, func(_ *observer.Series, p observer.Point) {
		got = append(got, p.Timestamp)
	}))
	assert.Equal(t, []int64{10, 20}, got)
}

func TestTimeSeriesStorage_SnapshotFirstPointsFrom(t *testing.T) {
	s := newTimeSeriesStorage()
	var ref observer.SeriesRef
	for _, timestamp := range []int64{10, 20, 40, 70, 90} {
		ref = s.Add("test", "metric", float64(timestamp), timestamp, nil).Ref
		if timestamp == 20 {
			s.Add("test", "metric", 60, 20, nil)
		}
	}

	for _, tc := range []struct {
		name string
		end  int64
		n    int
		agg  Aggregate
		want []observer.Point
	}{
		{name: "before boundary", end: 10, n: 2},
		{name: "future points excluded", end: 39, n: 2},
		{name: "inclusive bounds", end: 40, n: 2, want: []observer.Point{{Timestamp: 20, Value: 40}, {Timestamp: 40, Value: 40}}},
		{name: "first not latest", end: 90, n: 2, want: []observer.Point{{Timestamp: 20, Value: 40}, {Timestamp: 40, Value: 40}}},
		{name: "sparse points", end: 70, n: 3, want: []observer.Point{{Timestamp: 20, Value: 40}, {Timestamp: 40, Value: 40}, {Timestamp: 70, Value: 70}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := make([]observer.Point, 3)
			buf[0] = observer.Point{Timestamp: -1, Value: -1}
			if tc.agg == observer.AggregateNone {
				tc.agg = AggregateAverage
			}
			points, expired := s.snapshotFirstPointsFrom(ref, 20, tc.end, tc.n, tc.agg, buf)
			require.False(t, expired)
			if tc.want == nil {
				require.Empty(t, points)
				require.Equal(t, observer.Point{Timestamp: -1, Value: -1}, buf[0], "waiting must not copy points")
				return
			}
			require.Equal(t, tc.want, points)
			require.Same(t, &buf[0], &points[0], "reuse caller scratch")
			points[0].Value = -1
			require.Equal(t, float64(40), s.GetSeries("test", "metric", nil, AggregateAverage).Points[1].Value,
				"the snapshot must not alias storage")
		})
	}
}

func TestTimeSeriesStorage_SnapshotFirstPointsFromExpired(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  StorageConfig
	}{
		{name: "point retention", cfg: StorageConfig{MaxPointsPerSeries: 3}},
		{name: "duration retention", cfg: StorageConfig{PointRetentionSecs: 25}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTimeSeriesStorageWith(tc.cfg)
			var ref observer.SeriesRef
			for timestamp := int64(10); timestamp <= 30; timestamp += 10 {
				ref = s.Add("test", "metric", float64(timestamp), timestamp, nil).Ref
			}
			points, expired := s.snapshotFirstPointsFrom(ref, 10, 30, 3, AggregateAverage, nil)
			require.False(t, expired)
			require.Len(t, points, 3)
			for timestamp := int64(40); timestamp <= 60; timestamp += 10 {
				s.Add("test", "metric", float64(timestamp), timestamp, nil)
			}
			points, expired = s.snapshotFirstPointsFrom(ref, 10, 60, 3, AggregateAverage, points)
			require.True(t, expired)
			require.Empty(t, points, "must not substitute a later window")
		})
	}

	s := newTimeSeriesStorage()
	ref := s.Add("test", "metric", 10, 10, nil).Ref
	s.RemoveSeriesByRefs([]observer.SeriesRef{ref})
	points, expired := s.snapshotFirstPointsFrom(ref, 10, 60, 3, AggregateAverage, nil)
	require.True(t, expired)
	require.Empty(t, points)
}

func TestDefaultStorageConfigIncludesInactiveSeriesEviction(t *testing.T) {
	cfg := DefaultStorageConfig()
	assert.Equal(t, int64(5*60), cfg.InactiveSeriesTTLSeconds)
	assert.Equal(t, int64(5*60), cfg.InactiveSeriesCheckIntervalSeconds)
}

func TestTimeSeriesStorage_AddSameBucket_Average(t *testing.T) {
	s := newTimeSeriesStorage()

	// Add multiple points to same bucket
	s.Add("test", "my.metric", 10.0, 1000, []string{"env:prod"})
	s.Add("test", "my.metric", 20.0, 1000, []string{"env:prod"})
	s.Add("test", "my.metric", 5.0, 1000, []string{"env:prod"})
	series := s.GetSeries("test", "my.metric", []string{"env:prod"}, AggregateAverage)

	require.NotNil(t, series)
	require.Len(t, series.Points, 1)
	// Average of 10, 20, 5 = 35/3 = 11.67
	assert.InDelta(t, 11.67, series.Points[0].Value, 0.01)
}

func TestTimeSeriesStorage_AddSameBucket_CounterSum(t *testing.T) {
	s := newTimeSeriesStorage()

	key := testStorageKeyForIdentity("test", "my.metric", "", nil)
	s.AddWithKeyAndHostComposite("test", "my.metric", "", 10.0, 1000, tagset.CompositeTags{}, key, metrics.CountType)
	s.AddWithKeyAndHostComposite("test", "my.metric", "", 20.0, 1000, tagset.CompositeTags{}, key, metrics.CountType)
	s.AddWithKeyAndHostComposite("test", "my.metric", "", 5.0, 1000, tagset.CompositeTags{}, key, metrics.CountType)
	series := s.GetSeries("test", "my.metric", nil, AggregateSum)

	require.NotNil(t, series)
	require.Len(t, series.Points, 1)
	assert.Equal(t, 35.0, series.Points[0].Value)
}

func TestTimeSeriesStorage_AddSameBucket_UnknownUpgradeToCounter(t *testing.T) {
	s := newTimeSeriesStorage()
	key := testStorageKeyForIdentity("test", "my.metric", "", nil)
	res := s.AddWithKeyAndHostComposite("test", "my.metric", "", 10.0, 1000, tagset.CompositeTags{}, key, observer.UnknownType)
	s.AddWithKeyAndHostComposite("test", "my.metric", "", 20.0, 1000, tagset.CompositeTags{}, key, observer.UnknownType)
	s.AddWithKeyAndHostComposite("test", "my.metric", "", 5.0, 1000, tagset.CompositeTags{}, key, metrics.CountType)

	series := s.GetSeries("test", "my.metric", nil, AggregateSum)
	require.NotNil(t, series)
	require.Len(t, series.Points, 1)
	assert.Equal(t, 35.0, series.Points[0].Value)

	stats := s.resolveByID(res.Ref)
	require.NotNil(t, stats)
	assert.Zero(t, stats.lastBucketCount)
	assert.Zero(t, stats.lastBucketSum)
}

func TestTimeSeriesStorage_AddNewBucket_UnknownUpgradeToCounterResetsLastBucket(t *testing.T) {
	s := newTimeSeriesStorage()
	key := testStorageKeyForIdentity("test", "my.metric", "", nil)
	s.AddWithKeyAndHostComposite("test", "my.metric", "", 10.0, 1000, tagset.CompositeTags{}, key, observer.UnknownType)
	s.AddWithKeyAndHostComposite("test", "my.metric", "", 2.0, 1001, tagset.CompositeTags{}, key, metrics.CountType)
	s.AddWithKeyAndHostComposite("test", "my.metric", "", 3.0, 1001, tagset.CompositeTags{}, key, metrics.CountType)

	series := s.GetSeries("test", "my.metric", nil, AggregateSum)
	require.NotNil(t, series)
	assert.Equal(t, []observer.Point{
		{Timestamp: 1000, Value: 10.0},
		{Timestamp: 1001, Value: 5.0},
	}, series.Points)
}

func TestTimeSeriesStorage_StaleWriteDoesNotPromoteMetricTypeOrResetBuckets(t *testing.T) {
	s := newTimeSeriesStorage()
	key := testStorageKeyForIdentity("test", "my.metric", "", nil)
	res := s.AddWithKeyAndHostComposite("test", "my.metric", "", 10.0, 1000, tagset.CompositeTags{}, key, observer.UnknownType)
	genBefore := s.SeriesGeneration()

	s.addWithKeyAndHost("test", "my.metric", "", 50.0, 999, tagset.CompositeTags{}, key, metrics.MonotonicCountType, 0, true)
	assert.Equal(t, genBefore, s.SeriesGeneration())
	assert.Equal(t, observer.UnknownType, s.GetSeriesMeta(res.Ref).MetricType)
	series := s.GetSeries("test", "my.metric", nil, AggregateAverage)
	require.NotNil(t, series)
	assert.Equal(t, []observer.Point{{Timestamp: 1000, Value: 10.0}}, series.Points)
}

func TestTimeSeriesStorage_LatestBucketAverageResetsOnNewBucket(t *testing.T) {
	s := newTimeSeriesStorage()
	res := s.Add("test", "my.metric", 10, 1000, nil)
	s.Add("test", "my.metric", 20, 1001, nil)
	s.Add("test", "my.metric", 40, 1001, nil)

	stats := s.resolveByID(res.Ref)
	require.NotNil(t, stats)
	assert.Equal(t, uint32(2), stats.lastBucketCount)
	assert.Equal(t, 60.0, stats.lastBucketSum)
	assert.Equal(t, int64(2), s.TotalSampleCount(""))
}

func TestTimeSeriesStorage_AppendOnlyTrimKeepsLatestBucketAverage(t *testing.T) {
	s := newTimeSeriesStorageWith(StorageConfig{MaxPointsPerSeries: 2})
	s.Add("test", "my.metric", 10, 1000, nil)
	s.Add("test", "my.metric", 20, 1001, nil)
	s.Add("test", "my.metric", 30, 1002, nil)
	s.Add("test", "my.metric", 40, 1002, nil)
	s.Add("test", "my.metric", 50, 1003, nil)

	series := s.GetSeries("test", "my.metric", nil, AggregateAverage)
	require.NotNil(t, series)
	assert.Equal(t, []observer.Point{
		{Timestamp: 1001, Value: 20},
		{Timestamp: 1002, Value: 35},
		{Timestamp: 1003, Value: 50},
	}, series.Points)
}

func TestTimeSeriesStorage_AddDifferentBuckets(t *testing.T) {
	s := newTimeSeriesStorage()

	// Add points to different buckets
	s.Add("test", "my.metric", 10.0, 1000, []string{"env:prod"})
	s.Add("test", "my.metric", 20.0, 1001, []string{"env:prod"})
	s.Add("test", "my.metric", 30.0, 1002, []string{"env:prod"})
	series := s.GetSeries("test", "my.metric", []string{"env:prod"}, AggregateAverage)

	require.NotNil(t, series)
	require.Len(t, series.Points, 3)
	// Points should be sorted by timestamp
	assert.Equal(t, int64(1000), series.Points[0].Timestamp)
	assert.Equal(t, int64(1001), series.Points[1].Timestamp)
	assert.Equal(t, int64(1002), series.Points[2].Timestamp)
	assert.Equal(t, 10.0, series.Points[0].Value)
	assert.Equal(t, 20.0, series.Points[1].Value)
	assert.Equal(t, 30.0, series.Points[2].Value)
}

func TestTimeSeriesStorage_MaxPointsRetainsPendingBucket(t *testing.T) {
	s := newTimeSeriesStorageWith(StorageConfig{MaxPointsPerSeries: 3})
	for timestamp := int64(1); timestamp <= 6; timestamp++ {
		s.Add("ns", "metric", float64(timestamp), timestamp, nil)
	}

	series := s.GetSeriesRange(observer.SeriesRef(0), 0, 6, AggregateAverage)
	require.NotNil(t, series)
	require.Equal(t, []observer.Point{
		{Timestamp: 3, Value: 3},
		{Timestamp: 4, Value: 4},
		{Timestamp: 5, Value: 5},
		{Timestamp: 6, Value: 6},
	}, series.Points)
	assert.Equal(t, 3, s.PointCountUpTo(observer.SeriesRef(0), 5))
}

func TestTimeSeriesStorage_CombinesDurationAndPointRetention(t *testing.T) {
	s := newTimeSeriesStorageWith(StorageConfig{PointRetentionSecs: 3, MaxPointsPerSeries: 2})
	for timestamp := int64(1); timestamp <= 6; timestamp++ {
		s.Add("ns", "metric", float64(timestamp), timestamp, nil)
	}

	series := s.GetSeriesRange(observer.SeriesRef(0), 0, 6, AggregateAverage)
	require.NotNil(t, series)
	require.Equal(t, []observer.Point{
		{Timestamp: 4, Value: 4},
		{Timestamp: 5, Value: 5},
		{Timestamp: 6, Value: 6},
	}, series.Points)
}

func TestTimeSeriesStorage_DropsOutOfOrderPastWrites(t *testing.T) {
	s := newTimeSeriesStorage()

	res := s.Add("test", "my.metric", 10.0, 1000, nil)
	s.Add("test", "my.metric", 20.0, 1002, nil)
	genBefore := s.WriteGeneration(res.Ref)
	s.Add("test", "my.metric", 30.0, 1001, nil) // older than latest bucket: dropped
	assert.Equal(t, genBefore, s.WriteGeneration(res.Ref))
	s.Add("test", "my.metric", 40.0, 1002, nil) // same bucket: aggregated

	series := s.GetSeries("test", "my.metric", nil, AggregateAverage)
	require.NotNil(t, series)
	require.Len(t, series.Points, 2)
	assert.Equal(t, int64(1000), series.Points[0].Timestamp)
	assert.Equal(t, int64(1002), series.Points[1].Timestamp)
	assert.Equal(t, 10.0, series.Points[0].Value)
	assert.Equal(t, 30.0, series.Points[1].Value)
}

func TestTimeSeriesStorage_DifferentTags(t *testing.T) {
	s := newTimeSeriesStorage()

	// Different tags = different series
	s.Add("test", "my.metric", 10.0, 1000, []string{"env:prod"})
	s.Add("test", "my.metric", 20.0, 1000, []string{"env:staging"})

	prodSeries := s.GetSeries("test", "my.metric", []string{"env:prod"}, AggregateAverage)
	stagingSeries := s.GetSeries("test", "my.metric", []string{"env:staging"}, AggregateAverage)

	require.NotNil(t, prodSeries)
	require.NotNil(t, stagingSeries)
	assert.Equal(t, 10.0, prodSeries.Points[0].Value)
	assert.Equal(t, 20.0, stagingSeries.Points[0].Value)
}

func TestTimeSeriesStorage_TagOrderDoesNotMatter(t *testing.T) {
	s := newTimeSeriesStorage()

	// Tags in different order should be same series
	s.Add("test", "my.metric", 10.0, 1000, []string{"a:1", "b:2"})
	s.Add("test", "my.metric", 20.0, 1000, []string{"b:2", "a:1"})

	series := s.GetSeries("test", "my.metric", []string{"a:1", "b:2"}, AggregateAverage)
	require.NotNil(t, series)
	// Average of 10 and 20 = 15
	assert.Equal(t, 15.0, series.Points[0].Value)
}

func TestTimeSeriesStorage_GetSeries_NotFound(t *testing.T) {
	s := newTimeSeriesStorage()

	series := s.GetSeries("test", "nonexistent", nil, AggregateAverage)
	assert.Nil(t, series)
}

func TestTimeSeriesStorage_AllSeries(t *testing.T) {
	s := newTimeSeriesStorage()

	// Add series to different namespaces
	s.Add("ns1", "metric1", 10.0, 1000, nil)
	s.Add("ns1", "metric2", 20.0, 1000, nil)
	s.Add("ns2", "metric3", 30.0, 1000, nil)

	ns1Series := s.AllSeries("ns1", AggregateAverage)
	ns2Series := s.AllSeries("ns2", AggregateAverage)

	assert.Len(t, ns1Series, 2)
	assert.Len(t, ns2Series, 1)
}

func TestAggSuffix(t *testing.T) {
	// Test all aggregation types return correct suffixes.
	assert.Equal(t, "avg", aggSuffix(AggregateAverage))
	assert.Equal(t, "sum", aggSuffix(AggregateSum))
	assert.Equal(t, "count", aggSuffix(AggregateCount))

	// Unknown aggregation type
	assert.Equal(t, "unknown", aggSuffix(Aggregate(999)))
}

func TestTimeSeriesStorage_DropsNonFiniteValues(t *testing.T) {
	s := newTimeSeriesStorage()

	s.Add("test", "my.metric", math.Inf(1), 1000, nil)
	s.Add("test", "my.metric", math.NaN(), 1001, nil)

	series := s.GetSeries("test", "my.metric", nil, AggregateAverage)
	assert.Nil(t, series)
}

func TestTimeSeriesStorage_DropsExtremeFiniteValues(t *testing.T) {
	s := newTimeSeriesStorage()

	s.Add("test", "my.metric", math.MaxFloat64, 1000, nil)
	s.Add("test", "my.metric", math.MaxFloat64/4, 1001, nil)

	series := s.GetSeries("test", "my.metric", nil, AggregateAverage)
	require.NotNil(t, series)
	require.Len(t, series.Points, 1)
	assert.Equal(t, math.MaxFloat64/4, series.Points[0].Value)
}

// --- Binary-search-based range query tests ---

func makeRangeStorage() *timeSeriesStorage {
	s := newTimeSeriesStorage()
	// Insert points at timestamps 10, 20, 30, 40, 50
	for _, ts := range []int64{10, 20, 30, 40, 50} {
		s.Add("ns", "m", float64(ts), ts, nil)
	}
	return s
}

// rangeID is the numeric ID for the first (and only) series added by makeRangeStorage.
const rangeID = observer.SeriesRef(0)

func TestGetSeriesRange_EmptySeries(t *testing.T) {
	s := newTimeSeriesStorage()
	result := s.GetSeriesRange(observer.SeriesRef(-1), 0, 100, AggregateSum)
	assert.Nil(t, result)
}

func TestGetSeriesRange_SinglePoint(t *testing.T) {
	s := newTimeSeriesStorage()
	s.Add("ns", "m", 42.0, 100, nil)

	// First series added gets ID 0
	id := observer.SeriesRef(0)

	// Range that includes the point: (0, 100]
	result := s.GetSeriesRange(id, 0, 100, AggregateSum)
	require.NotNil(t, result)
	require.Len(t, result.Points, 1)
	assert.Equal(t, int64(100), result.Points[0].Timestamp)
	assert.Equal(t, 42.0, result.Points[0].Value)

	// Range that excludes the point: start == point timestamp (exclusive)
	result = s.GetSeriesRange(id, 100, 200, AggregateSum)
	require.NotNil(t, result)
	assert.Empty(t, result.Points)

	// Range before the point
	result = s.GetSeriesRange(id, 0, 99, AggregateSum)
	require.NotNil(t, result)
	assert.Empty(t, result.Points)
}

func TestGetSeriesRange_StartExclusiveEndInclusive(t *testing.T) {
	s := makeRangeStorage()

	// (20, 40] should include 30, 40 but not 20
	result := s.GetSeriesRange(rangeID, 20, 40, AggregateSum)
	require.NotNil(t, result)
	require.Len(t, result.Points, 2)
	assert.Equal(t, int64(30), result.Points[0].Timestamp)
	assert.Equal(t, int64(40), result.Points[1].Timestamp)
}

func TestGetSeriesRange_ExactBoundaryHits(t *testing.T) {
	s := makeRangeStorage()

	// (10, 50] should include 20, 30, 40, 50 but not 10
	result := s.GetSeriesRange(rangeID, 10, 50, AggregateSum)
	require.NotNil(t, result)
	require.Len(t, result.Points, 4)
	assert.Equal(t, int64(20), result.Points[0].Timestamp)
	assert.Equal(t, int64(50), result.Points[3].Timestamp)

	// (0, 10] should include only 10
	result = s.GetSeriesRange(rangeID, 0, 10, AggregateSum)
	require.NotNil(t, result)
	require.Len(t, result.Points, 1)
	assert.Equal(t, int64(10), result.Points[0].Timestamp)
}

func TestGetSeriesRange_StartZeroReadsAll(t *testing.T) {
	s := makeRangeStorage()

	// (0, 999] with start=0 should include all 5 points
	result := s.GetSeriesRange(rangeID, 0, 999, AggregateSum)
	require.NotNil(t, result)
	assert.Len(t, result.Points, 5)
}

func TestGetSeriesRange_NoOverlap(t *testing.T) {
	s := makeRangeStorage()

	// Range entirely before data
	result := s.GetSeriesRange(rangeID, 0, 5, AggregateSum)
	require.NotNil(t, result)
	assert.Empty(t, result.Points)

	// Range entirely after data
	result = s.GetSeriesRange(rangeID, 50, 100, AggregateSum)
	require.NotNil(t, result)
	assert.Empty(t, result.Points)
}

func TestGetSeriesRange_ReturnsFoldedValue(t *testing.T) {
	s := newTimeSeriesStorage()
	// Two gauge values in the same bucket: avg=15.
	s.Add("ns", "m", 10.0, 100, nil)
	s.Add("ns", "m", 20.0, 100, nil)

	id := observer.SeriesRef(0)

	for _, agg := range []Aggregate{AggregateSum, AggregateCount, AggregateAverage} {
		result := s.GetSeriesRange(id, 0, 200, agg)
		require.NotNil(t, result)
		require.Len(t, result.Points, 1)
		assert.Equal(t, 15.0, result.Points[0].Value, "agg=%d", agg)
	}
}

func TestPointCountUpTo_BinarySearch(t *testing.T) {
	s := makeRangeStorage()

	// All points <= 50
	assert.Equal(t, 5, s.PointCountUpTo(rangeID, 50))
	// Points <= 30: timestamps 10, 20, 30
	assert.Equal(t, 3, s.PointCountUpTo(rangeID, 30))
	// Points <= 25: timestamps 10, 20
	assert.Equal(t, 2, s.PointCountUpTo(rangeID, 25))
	// Points <= 9: none
	assert.Equal(t, 0, s.PointCountUpTo(rangeID, 9))
	// Points <= 10: just one
	assert.Equal(t, 1, s.PointCountUpTo(rangeID, 10))
	// Non-existent series
	assert.Equal(t, 0, s.PointCountUpTo(observer.SeriesRef(999), 100)) // non-existent ID
}

func TestGetSeriesRange_DropsOutOfOrderPastInsert(t *testing.T) {
	s := newTimeSeriesStorage()
	// Insert out of order — storage drops writes older than the latest bucket.
	s.Add("ns", "m", 30.0, 30, nil)
	s.Add("ns", "m", 10.0, 10, nil)
	s.Add("ns", "m", 20.0, 20, nil)

	result := s.GetSeriesRange(observer.SeriesRef(0), 0, 100, AggregateSum)
	require.NotNil(t, result)
	require.Equal(t, []observer.Point{{Timestamp: 30, Value: 30}}, result.Points)
}

func TestFindingH1_StorageNamespacesRace(_ *testing.T) {
	s := newTimeSeriesStorage()

	var wg sync.WaitGroup
	wg.Add(2)

	// Writer goroutine: continuously add data.
	go func() {
		defer wg.Done()
		for i := range 500 {
			s.Add("ns", "metric", float64(i), int64(i), nil)
		}
	}()

	// Reader goroutine: call Namespaces() concurrently.
	go func() {
		defer wg.Done()
		for range 500 {
			_ = s.Namespaces()
		}
	}()

	wg.Wait()
}

func TestFindingH1_StorageTimeBoundsRace(_ *testing.T) {
	s := newTimeSeriesStorage()

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for i := range 500 {
			s.Add("ns", "metric", float64(i), int64(i), nil)
		}
	}()

	go func() {
		defer wg.Done()
		for range 500 {
			_, _, _ = s.TimeBounds()
		}
	}()

	wg.Wait()
}

func TestFindingH1_StorageMaxTimestampRace(_ *testing.T) {
	s := newTimeSeriesStorage()

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for i := range 500 {
			s.Add("ns", "metric", float64(i), int64(i), nil)
		}
	}()

	go func() {
		defer wg.Done()
		for range 500 {
			_ = s.MaxTimestamp()
		}
	}()

	wg.Wait()
}

func TestFindingH1_StorageListAllSeriesCompactRace(_ *testing.T) {
	s := newTimeSeriesStorage()

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for i := range 500 {
			s.Add("ns", "metric", float64(i), int64(i), nil)
		}
	}()

	go func() {
		defer wg.Done()
		for range 500 {
			_ = s.ListAllSeriesCompact()
		}
	}()

	wg.Wait()
}

func TestFindingM5_NegativeMaxFloat64NotFiltered(t *testing.T) {
	s := newTimeSeriesStorage()

	// Add two -MaxFloat64 values at the same timestamp.
	s.Add("ns", "metric", -math.MaxFloat64, 1000, nil)
	s.Add("ns", "metric", -math.MaxFloat64, 1000, nil)

	series := s.GetSeries("ns", "metric", nil, AggregateSum)
	if series == nil {
		// If both were filtered, the series would be nil, which is acceptable.
		// But if only one was stored...
		t.Skip("both values were filtered (series is nil), finding may be partially addressed")
		return
	}

	require.Len(t, series.Points, 1)
	sum := series.Points[0].Value
	assert.False(t, math.IsInf(sum, -1),
		"sum of two -MaxFloat64 values is -Inf (%v), storage should filter -MaxFloat64 like it filters +MaxFloat64", sum)
	assert.False(t, math.IsNaN(sum),
		"sum of two -MaxFloat64 values is NaN (%v), storage should filter -MaxFloat64", sum)
}

func TestTimeBoundsSkipsNonPositivePrefixOnly(t *testing.T) {
	s := newTimeSeriesStorage()

	s.Add("test", "metric", 1, 0, nil)
	s.Add("test", "metric", 2, 10, nil)
	s.Add("test", "metric", 3, 20, nil)

	minTs, maxTs, ok := s.TimeBounds()
	assert.True(t, ok)
	assert.Equal(t, int64(10), minTs)
	assert.Equal(t, int64(20), maxTs)
}

func TestTimeSeriesStorage_ListSeries_ExcludeNamespaces(t *testing.T) {
	s := newTimeSeriesStorage()
	s.Add(observer.TelemetryNamespace, "internal.gauge", 1, 1000, nil)
	s.Add("work", "cpu", 2, 1000, nil)

	all := s.ListSeries(observer.SeriesFilter{})
	require.Len(t, all, 2)

	workload := s.ListSeries(observer.WorkloadSeriesFilter())
	require.Len(t, workload, 1)
	assert.Equal(t, "work", workload[0].Namespace)

	workloadRefs := s.ListSeriesRefsInto(observer.WorkloadSeriesFilter(), nil)
	require.Equal(t, []observer.SeriesRef{workload[0].Ref}, workloadRefs)

	onlyTel := s.ListSeries(observer.SeriesFilter{Namespace: observer.TelemetryNamespace})
	require.Len(t, onlyTel, 1)
	assert.Equal(t, observer.TelemetryNamespace, onlyTel[0].Namespace)

	telRefs := s.ListSeriesRefsInto(observer.SeriesFilter{Namespace: observer.TelemetryNamespace}, workloadRefs)
	require.Equal(t, []observer.SeriesRef{onlyTel[0].Ref}, telRefs)
}

func TestTimeSeriesStorage_ListSeriesRefsInto_MatchesListSeriesFilters(t *testing.T) {
	s := newTimeSeriesStorage()
	s.Add(observer.TelemetryNamespace, "internal.gauge", 1, 1000, []string{"env:prod"})
	s.Add("work", "cpu.usage", 2, 1000, []string{"env:prod", "service:web"})
	s.Add("work", "cpu.load", 3, 1000, []string{"env:prod", "service:api"})
	s.Add("work", "mem.rss", 4, 1000, []string{"env:stage", "service:web"})

	for name, filter := range map[string]observer.SeriesFilter{
		"all":                {},
		"workload":           observer.WorkloadSeriesFilter(),
		"namespace":          {Namespace: observer.TelemetryNamespace},
		"name_prefix":        {NamePattern: "cpu."},
		"tag_matcher":        {TagMatchers: map[string]string{"service": "web"}},
		"namespace_and_tags": {Namespace: "work", TagMatchers: map[string]string{"env": "prod"}},
	} {
		t.Run(name, func(t *testing.T) {
			metas := s.ListSeries(filter)
			want := make([]observer.SeriesRef, 0, len(metas))
			for _, meta := range metas {
				want = append(want, meta.Ref)
			}

			got := s.ListSeriesRefsInto(filter, []observer.SeriesRef{999})
			require.ElementsMatch(t, want, got)
		})
	}
}

func TestTimeSeriesStorage_RemoveSeriesByRefs(t *testing.T) {
	s := newTimeSeriesStorage()

	resA := s.Add("ns", "a", 1.0, 1000, []string{"k:1"})
	resB := s.Add("ns", "b", 2.0, 1000, []string{"k:2"})
	resC := s.Add("ns", "c", 3.0, 1000, []string{"k:3"})
	require.Equal(t, 3, s.TotalSeriesCount())
	genBefore := s.SeriesGeneration()

	refA, refB, refC := resA.Ref, resB.Ref, resC.Ref

	// Remove b and c; pass a bogus ref (-1) that should be silently ignored.
	removed := s.RemoveSeriesByRefs([]observer.SeriesRef{refB, refC, -1})
	require.Len(t, removed, 2, "out-of-range refs are silently ignored")
	require.ElementsMatch(t, []observer.SeriesRef{refB, refC}, removed, "freed refs are returned for fan-out to detectors")
	require.Equal(t, 1, s.TotalSeriesCount(), "only series 'a' should remain")
	require.Greater(t, s.SeriesGeneration(), genBefore, "seriesGen bumps on removal")

	require.Nil(t, s.GetSeriesMeta(refB), "removed ref resolves to nil")
	require.Nil(t, s.GetSeriesMeta(refC), "removed ref resolves to nil")
	require.NotNil(t, s.GetSeriesMeta(refA), "surviving series still resolvable")

	// A subsequent Add for the same series creates a fresh series with a new ref.
	res2B := s.Add("ns", "b", 99.0, 1100, []string{"k:2"})
	require.Equal(t, 2, s.TotalSeriesCount(), "re-add re-creates the series")
	require.NotEqual(t, refB, res2B.Ref, "new ref minted; old ref is retired")
	require.Nil(t, s.GetSeriesMeta(refB), "old ref still resolves to nil after re-add")
}

func TestTimeSeriesStorage_TotalSeriesCountTracksCatalogMutations(t *testing.T) {
	s := newTimeSeriesStorage()

	first := s.Add("workload", "requests", 1, 1, nil)
	s.Add("workload", "requests", 2, 2, nil) // existing series must not change counts
	s.Add("workload", "errors", 1, 1, nil)
	s.Add(observer.TelemetryNamespace, "internal", 1, 1, nil)
	require.Equal(t, 2, s.TotalSeriesCount())
	require.Equal(t, 2, s.TotalSeriesCount())

	// Rejected values do not create a series.
	s.Add("workload", "invalid", math.NaN(), 1, nil)
	require.Equal(t, 2, s.TotalSeriesCount())

	require.Equal(t, []observer.SeriesRef{first.Ref}, s.RemoveSeriesByRefs([]observer.SeriesRef{first.Ref}))
	require.Equal(t, 1, s.TotalSeriesCount())
	require.Equal(t, 1, s.TotalSeriesCount())

	removed := s.RemoveSeriesByMetricName("workload", "errors")
	require.Len(t, removed, 1)
	require.Zero(t, s.TotalSeriesCount())
	require.Zero(t, s.TotalSeriesCount())

	// Re-adding a removed key creates a fresh live series and restores its count.
	s.Add("workload", "requests", 3, 3, nil)
	require.Equal(t, 1, s.TotalSeriesCount())
	require.Equal(t, 1, s.TotalSeriesCount())
}

func TestTimeSeriesStorage_TotalSeriesCountTracksCapacityEviction(t *testing.T) {
	s := newTimeSeriesStorage()
	s.Add("workload", "old", 1, 1, nil)
	s.Add("workload", "middle", 1, 2, nil)
	s.Add("workload", "new", 1, 3, nil)

	freed := s.EvictToCapacity(2, 1)
	require.Len(t, freed, 2)
	require.Equal(t, 1, s.TotalSeriesCount())
	require.Equal(t, 1, s.TotalSeriesCount())
}

func TestTimeSeriesStorage_AddEvictsBeforeAdmissionAtCapacity(t *testing.T) {
	s := newTimeSeriesStorageWith(StorageConfig{
		MaxSeries:          4,
		EvictionFloorRatio: 0.5,
	})
	first := s.Add("workload", "first", 1, 1, nil).Ref
	second := s.Add("workload", "second", 1, 2, nil).Ref
	third := s.Add("workload", "third", 1, 3, nil).Ref
	fourth := s.Add("workload", "fourth", 1, 4, nil).Ref
	require.Equal(t, 4, s.TotalSeriesCount())

	admitted := s.Add("workload", "new", 1, 5, nil)

	require.True(t, admitted.IsNew)
	require.GreaterOrEqual(t, admitted.Ref, observer.SeriesRef(0))
	require.Equal(t, []observer.SeriesRef{first, second, third}, admitted.CapacityEvictedRefs)
	require.Equal(t, 2, s.TotalSeriesCount(), "admission must land on the configured eviction target")
	assert.Nil(t, s.GetSeriesMeta(first))
	assert.Nil(t, s.GetSeriesMeta(second))
	assert.Nil(t, s.GetSeriesMeta(third))
	assert.NotNil(t, s.GetSeriesMeta(fourth))
	assert.NotNil(t, s.GetSeriesMeta(admitted.Ref))

	updated := s.Add("workload", "new", 2, 6, nil)
	assert.False(t, updated.IsNew)
	assert.Empty(t, updated.CapacityEvictedRefs, "updating an admitted series must not trigger eviction")
	assert.Equal(t, 2, s.TotalSeriesCount())
}

func TestTimeSeriesStorage_AdmissionCapacityExcludesTelemetrySeries(t *testing.T) {
	s := newTimeSeriesStorageWith(StorageConfig{
		MaxSeries:          1,
		EvictionFloorRatio: 0.5,
	})
	workload := s.Add("workload", "first", 1, 1, nil).Ref
	telemetry := s.Add(observer.TelemetryNamespace, "internal", 1, 2, nil)
	require.Empty(t, telemetry.CapacityEvictedRefs)
	require.Equal(t, 1, s.TotalSeriesCount())

	admitted := s.Add("workload", "second", 1, 3, nil)

	require.Equal(t, []observer.SeriesRef{workload}, admitted.CapacityEvictedRefs)
	require.Equal(t, 1, s.TotalSeriesCount())
	assert.Nil(t, s.GetSeriesMeta(workload))
	assert.NotNil(t, s.GetSeriesMeta(telemetry.Ref), "capacity admission must not evict telemetry series")
	assert.NotNil(t, s.GetSeriesMeta(admitted.Ref))
}

func TestTimeSeriesStorage_EvictInactiveBefore(t *testing.T) {
	s := newTimeSeriesStorage()
	old := s.Add("workload", "old", 1, 100, []string{"env:test"}).Ref
	exact := s.Add("workload", "exact", 1, 300, nil).Ref
	newer := s.Add("workload", "newer", 1, 301, nil).Ref
	telemetry := s.Add(observer.TelemetryNamespace, "internal", 1, 100, nil).Ref
	genBefore := s.SeriesGeneration()

	freed := s.EvictInactiveBefore(300)

	require.ElementsMatch(t, []observer.SeriesRef{old, exact}, freed)
	assert.Nil(t, s.GetSeriesMeta(old))
	assert.Nil(t, s.GetSeriesMeta(exact))
	assert.NotNil(t, s.GetSeriesMeta(newer))
	assert.NotNil(t, s.GetSeriesMeta(telemetry), "telemetry series must not be evicted by inactivity")
	assert.Equal(t, 1, s.TotalSeriesCount(), "only the newer non-telemetry series remains live")
	assert.Greater(t, s.SeriesGeneration(), genBefore)
}

func TestTimeSeriesStorage_EvictToCapacityBreaksActivityTiesByRef(t *testing.T) {
	s := newTimeSeriesStorage()
	first := s.Add("workload", "first", 1, 100, nil).Ref
	second := s.Add("workload", "second", 1, 100, nil).Ref
	third := s.Add("workload", "third", 1, 100, nil).Ref

	freed := s.EvictToCapacity(2, 2)
	require.Equal(t, []observer.SeriesRef{first}, freed)
	require.Nil(t, s.GetSeriesMeta(first))
	require.NotNil(t, s.GetSeriesMeta(second))
	require.NotNil(t, s.GetSeriesMeta(third))
}

func TestTimeSeriesStorage_FindRefsByHashes(t *testing.T) {
	s := newTimeSeriesStorage()

	resA := s.Add("ns", "a", 1.0, 1000, []string{"k:1"})
	resB := s.Add("ns", "b", 2.0, 1000, []string{"k:2"})
	s.Add("ns", "c", 3.0, 1000, []string{"k:3"})

	hA := testStorageKeyForIdentity("ns", "a", "", []string{"k:1"})
	hB := testStorageKeyForIdentity("ns", "b", "", []string{"k:2"})
	hMissing := testStorageKeyForIdentity("ns", "ghost", "", nil)

	refs := s.FindRefsByHashes(map[uint64]struct{}{hA: {}, hB: {}, hMissing: {}})

	require.Len(t, refs, 2)
	require.ElementsMatch(t, []observer.SeriesRef{resA.Ref, resB.Ref}, refs)
}

func TestTimeSeriesStorage_RemoveSeriesByRefsEmptyOrUnknown(t *testing.T) {
	s := newTimeSeriesStorage()
	s.Add("ns", "a", 1.0, 1000, nil)
	genBefore := s.SeriesGeneration()

	require.Empty(t, s.RemoveSeriesByRefs(nil))
	require.Empty(t, s.RemoveSeriesByRefs([]observer.SeriesRef{}))
	// Out-of-range refs (-1, 999) are silently skipped.
	require.Empty(t, s.RemoveSeriesByRefs([]observer.SeriesRef{-1, 999}))
	require.Equal(t, genBefore, s.SeriesGeneration(), "no removal → no gen bump")
}

func TestTimeSeriesStorage_SeriesRefIndexBoundedUnderChurn(t *testing.T) {
	s := newTimeSeriesStorage()
	lastRef := observer.SeriesRef(-1)

	for i := range 1_000 {
		res := s.Add("workload", fmt.Sprintf("churn-%d", i), 1, int64(i), nil)
		require.Greater(t, res.Ref, lastRef, "new refs must be monotonic and never reused")
		lastRef = res.Ref

		switch i % 3 {
		case 0:
			require.Equal(t, []observer.SeriesRef{res.Ref}, s.RemoveSeriesByRefs([]observer.SeriesRef{res.Ref}))
		case 1:
			require.Equal(t, []observer.SeriesRef{res.Ref}, s.RemoveSeriesByMetricName("workload", fmt.Sprintf("churn-%d", i)))
		case 2:
			second := s.Add("workload", fmt.Sprintf("churn-extra-%d", i), 1, int64(i), nil)
			require.Greater(t, second.Ref, lastRef, "capacity eviction must not cause ref reuse")
			lastRef = second.Ref
			require.Len(t, s.EvictToCapacity(1, 0), 2)
		}

		require.Empty(t, s.seriesIDStats, "ref index must retain only live series")
		require.Zero(t, s.TotalSeriesCount())
	}

	newRef := s.Add("workload", "final", 1, 1_000, nil).Ref
	require.Greater(t, newRef, lastRef)
	require.Len(t, s.seriesIDStats, 1)
	require.Nil(t, s.GetSeriesMeta(lastRef), "retired refs must remain invalid")
}

func TestTimeSeriesStorage_AddReturnsRef(t *testing.T) {
	// Add returns a valid Ref (>= 0) for accepted points, and the same Ref
	// on subsequent writes. Each distinct series gets a unique Ref.
	s := newTimeSeriesStorage()

	cases := []struct {
		name      string
		namespace string
		metric    string
		tags      []string
	}{
		{"no_tags", "ns", "m1", nil},
		{"single_tag", "ns", "m2", []string{"env:prod"}},
		{"sorted_tags", "ns", "m3", []string{"a:1", "b:2", "c:3"}},
		{"unsorted_tags", "ns", "m4", []string{"c:3", "a:1", "b:2"}},
		{"empty_namespace", "", "m5", []string{"env:prod"}},
	}

	seen := make(map[observer.SeriesRef]bool)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := s.Add(tc.namespace, tc.metric, 1.0, 1000, tc.tags)
			assert.True(t, res.IsNew, "first write should report IsNew=true")
			assert.GreaterOrEqual(t, int(res.Ref), 0, "valid Ref must be >= 0")
			assert.False(t, seen[res.Ref], "each series must get a unique Ref")
			seen[res.Ref] = true

			// Second write returns same Ref and IsNew=false.
			res2 := s.Add(tc.namespace, tc.metric, 2.0, 1001, tc.tags)
			assert.False(t, res2.IsNew, "second write should report IsNew=false")
			assert.Equal(t, res.Ref, res2.Ref, "subsequent writes must return the same Ref")
		})
	}
}

func TestTimeSeriesStorage_AddDroppedReturnsNegativeRef(t *testing.T) {
	// Drops (non-finite, sentinel values) return Ref=-1.
	// Callers check res.Ref >= 0 before using Ref for downstream state.
	s := newTimeSeriesStorage()

	res := s.Add("ns", "m", math.NaN(), 1000, nil)
	assert.False(t, res.IsNew)
	assert.Equal(t, observer.SeriesRef(-1), res.Ref, "NaN drop must return Ref=-1")

	res = s.Add("ns", "m", math.Inf(1), 1000, nil)
	assert.False(t, res.IsNew)
	assert.Equal(t, observer.SeriesRef(-1), res.Ref, "+Inf drop must return Ref=-1")

	res = s.Add("ns", "m", math.MaxFloat64, 1000, nil)
	assert.False(t, res.IsNew)
	assert.Equal(t, observer.SeriesRef(-1), res.Ref, "MaxFloat64 sentinel drop must return Ref=-1")
}

func TestTimeSeriesStorage_TagIntern_PoolGrows(t *testing.T) {
	s := newTimeSeriesStorage()
	assert.Equal(t, 0, s.TagInternedCount())

	s.Add("ns", "m1", 1.0, 1000, []string{"env:prod", "host:a"})
	assert.Equal(t, 1, s.TagInternedCount(), "one combination interned")

	s.Add("ns", "m2", 1.0, 1000, []string{"env:prod", "host:b"})
	assert.Equal(t, 2, s.TagInternedCount(), "second distinct combination interned")

	// Same combination as m1 — pool must not grow.
	s.Add("ns2", "m1", 1.0, 1000, []string{"env:prod", "host:a"})
	assert.Equal(t, 2, s.TagInternedCount(), "repeated combination must not grow pool")
}

func TestTimeSeriesStorage_TagIntern_SharedSlice(t *testing.T) {
	s := newTimeSeriesStorage()

	// Build tags at runtime to defeat Go's compile-time string interning.
	tags := []string{"env:" + string([]byte{'p', 'r', 'o', 'd'}), "host:a"}

	res1 := s.Add("ns", "m1", 1.0, 1000, tags)
	res2 := s.Add("ns", "m2", 1.0, 1000, tags)

	s.mu.RLock()
	stats1 := s.resolveByID(res1.Ref)
	stats2 := s.resolveByID(res2.Ref)
	s.mu.RUnlock()

	require.NotNil(t, stats1)
	require.NotNil(t, stats2)

	tags1, _ := stats1.Tags.UnsafeGet()
	tags2, _ := stats2.Tags.UnsafeGet()
	ptr1 := uintptr(unsafe.Pointer(unsafe.SliceData(tags1)))
	ptr2 := uintptr(unsafe.Pointer(unsafe.SliceData(tags2)))
	assert.Equal(t, ptr1, ptr2, "storage should intern equivalent copied raw tags")
}

func TestTimeSeriesStorage_TagIntern_Eviction(t *testing.T) {
	s := newTimeSeriesStorage()

	tags := []string{"env:prod", "host:a"}
	res1 := s.Add("ns", "m1", 1.0, 1000, tags)
	res2 := s.Add("ns", "m2", 1.0, 1000, tags)
	assert.Equal(t, 1, s.TagInternedCount(), "one pool entry for the shared combination")

	s.RemoveSeriesByRefs([]observer.SeriesRef{res1.Ref})
	assert.Equal(t, 1, s.TagInternedCount(), "pool entry must survive while m2 still references it")

	s.RemoveSeriesByRefs([]observer.SeriesRef{res2.Ref})
	assert.Equal(t, 0, s.TagInternedCount(), "pool entry must be freed when last referencing series is evicted")
}

func TestTimeSeriesStorage_TagIntern_NilAndEmptyTags(t *testing.T) {
	s := newTimeSeriesStorage()

	res1 := s.Add("ns", "nil_tags", 1.0, 1000, nil)
	assert.Equal(t, 0, s.TagInternedCount(), "nil tags must not create an intern entry")

	res2 := s.Add("ns", "empty_tags", 1.0, 1000, []string{})
	assert.Equal(t, 0, s.TagInternedCount(), "empty tags must not create an intern entry")

	s.RemoveSeriesByRefs([]observer.SeriesRef{res1.Ref, res2.Ref})
	assert.Equal(t, 0, s.TagInternedCount(), "removal of uninterned series must leave pool empty")
}

func TestTimeSeriesStorage_TagIntern_UnsortedTagsShareEntry(t *testing.T) {
	s := newTimeSeriesStorage()

	tags1 := []string{"host:a", "env:prod"} // unsorted
	tags2 := []string{"env:prod", "host:a"} // sorted

	res1 := s.Add("ns", "m1", 1.0, 1000, tags1)
	res2 := s.Add("ns", "m2", 1.0, 1000, tags2)

	s.mu.RLock()
	stats1 := s.resolveByID(res1.Ref)
	stats2 := s.resolveByID(res2.Ref)
	s.mu.RUnlock()

	storedTags1, _ := stats1.Tags.UnsafeGet()
	storedTags2, _ := stats2.Tags.UnsafeGet()
	ptr1 := uintptr(unsafe.Pointer(unsafe.SliceData(storedTags1)))
	ptr2 := uintptr(unsafe.Pointer(unsafe.SliceData(storedTags2)))
	assert.Equal(t, ptr1, ptr2, "unordered equivalent tag views must share the canonical composite")
}

func TestTimeSeriesStorage_TagIntern_IgnoresDuplicateCompositeTags(t *testing.T) {
	s := newTimeSeriesStorage()
	firstTags := tagset.NewCompositeTags([]string{"service:api", "env:prod"}, nil)
	secondTags := tagset.NewCompositeTags([]string{"env:prod"}, []string{"service:api", "service:api"})

	first := s.AddWithKeyAndHostComposite("ns", "m1", "", 1, 1000, firstTags, storageKeyForCompositeIdentity("ns", "m1", "", firstTags), observer.UnknownType)
	second := s.AddWithKeyAndHostComposite("ns", "m2", "", 1, 1000, secondTags, storageKeyForCompositeIdentity("ns", "m2", "", secondTags), observer.UnknownType)

	assert.Equal(t, 1, s.TagInternedCount())
	s.mu.RLock()
	firstStats := s.resolveByID(first.Ref)
	secondStats := s.resolveByID(second.Ref)
	s.mu.RUnlock()
	firstStored, _ := firstStats.Tags.UnsafeGet()
	secondStored, _ := secondStats.Tags.UnsafeGet()
	assert.Equal(t,
		uintptr(unsafe.Pointer(unsafe.SliceData(firstStored))),
		uintptr(unsafe.Pointer(unsafe.SliceData(secondStored))),
	)
}

func TestTimeSeriesStorage_TagIntern_Cap(t *testing.T) {
	s := newTimeSeriesStorage()

	for i := range tagInternMaxSize {
		s.Add("ns", fmt.Sprintf("m%d", i), 1.0, 1000, []string{fmt.Sprintf("unique:tag%d", i)})
	}
	assert.Equal(t, tagInternMaxSize, s.TagInternedCount(), "pool should be at cap")

	s.Add("ns", "overflow", 1.0, 1000, []string{"unique:overflow"})
	assert.Equal(t, tagInternMaxSize, s.TagInternedCount(), "pool must not exceed cap")

	s.Add("ns2", "m0", 1.0, 1000, []string{"unique:tag0"})
	assert.Equal(t, tagInternMaxSize, s.TagInternedCount(), "hit on existing entry must not grow pool")
}

func TestTimeSeriesStorage_DumpToFileIncludesHost(t *testing.T) {
	s := newTimeSeriesStorage()
	tags := []string{"env:prod"}
	s.AddWithKeyAndHost("ns", "metric", "web-1", 1, 1000, tags, testStorageKeyForIdentity("ns", "metric", "web-1", tags))

	path := t.TempDir() + "/series.json"
	require.NoError(t, s.DumpToFile(path))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"host": "web-1"`)
}

func TestTimeSeriesStorage_ListSeriesMetadataIncludesHost(t *testing.T) {
	s := newTimeSeriesStorage()
	s.AddWithKeyAndHost("ns", "metric", "web-1", 1, 1000, nil, testStorageKeyForIdentity("ns", "metric", "web-1", nil))

	metas := s.ListSeriesMetadata("ns")
	require.Len(t, metas, 1)
	assert.Equal(t, "web-1", metas[0].Host)
}

func TestSeriesKeyHashIsUnordered(t *testing.T) {
	sorted := testStorageKeyForIdentity("ns", "metric", "web-1", []string{"env:prod", "service:api"})
	unsorted := testStorageKeyForIdentity("ns", "metric", "web-1", []string{"service:api", "env:prod"})

	assert.NotZero(t, sorted)
	assert.Equal(t, sorted, unsorted)
}

func TestStorageMetricTypeIsSeriesMetadata(t *testing.T) {
	s := newTimeSeriesStorageWith(StorageConfig{})
	tags := tagset.CompositeTags{}
	key := storageKeyForCompositeIdentity("check", "requests", "", tags)
	add := func(typ metrics.MetricType, ts int64) AddResult {
		return s.AddWithKeyAndHostComposite("check", "requests", "", 1, ts, tags, key, typ)
	}
	first := add(observer.UnknownType, 100)
	require.Equal(t, observer.UnknownType, s.GetSeriesMeta(first.Ref).MetricType)
	generation := s.SeriesGeneration()
	known := add(metrics.CountType, 101)
	require.Equal(t, first.Ref, known.Ref)
	require.Equal(t, generation+1, s.SeriesGeneration())
	generation = s.SeriesGeneration()
	// A conflicting type or a late sample with no type cannot change the series type.
	add(metrics.GaugeType, 102)
	add(observer.UnknownType, 99)
	require.Equal(t, generation, s.SeriesGeneration())
	require.Equal(t, metrics.CountType, s.GetSeriesMeta(first.Ref).MetricType)
	metas := s.ListSeries(observer.SeriesFilter{})
	require.Len(t, metas, 1)
	require.Equal(t, metrics.CountType, metas[0].MetricType)
	require.Equal(t, metrics.CountType, s.ListSeriesMetadata("check")[0].MetricType)
	require.Len(t, s.GetSeriesRange(first.Ref, 0, 102, observer.AggregateSum).Points, 3)
	s.RemoveSeriesByRefs([]observer.SeriesRef{first.Ref})
	require.Nil(t, s.GetSeriesMeta(first.Ref))
	recreated := add(metrics.GaugeType, 103)
	require.NotEqual(t, first.Ref, recreated.Ref)
	require.Equal(t, metrics.GaugeType, s.GetSeriesMeta(recreated.Ref).MetricType)
}

func TestStorageMetricKinds(t *testing.T) {
	s := newTimeSeriesStorage()
	s.ResetSeriesKinds()
	require.Zero(t, s.SeriesGeneration(), "empty reset must not invalidate")
	// Use distinct explicit keys: the storage API expects a resolved identity.
	ref := s.AddWithKeyAndHostComposite("check", "gauge", "", 10, 1, tagset.CompositeTags{}, 1, observer.UnknownType).Ref
	require.Equal(t, uint64(1), s.SeriesGeneration())
	generation := s.SeriesGeneration()
	require.Equal(t, observer.UNSET, s.GetSeriesMeta(ref).MetricKind)
	kind, ok := s.SeriesKind(ref)
	require.True(t, ok)
	require.Equal(t, observer.UNSET, kind)
	s.AddWithKeyAndHostComposite("check", "gauge", "", 11, 2, tagset.CompositeTags{}, 1, metrics.GaugeType)
	require.Equal(t, generation+1, s.SeriesGeneration())
	generation = s.SeriesGeneration()
	s.AddWithKeyAndHostComposite("check", "gauge", "", 12, 3, tagset.CompositeTags{}, 1, metrics.GaugeType)
	require.Equal(t, generation, s.SeriesGeneration())

	stable, gauge := observer.STABLE, metrics.GaugeType
	filter := observer.WorkloadSeriesFilter()
	filter.MetricType, filter.MetricKind = &gauge, &stable
	require.Empty(t, s.ListSeriesRefsInto(filter, nil))
	history := s.GetSeriesRange(ref, 0, 3, observer.AggregateAverage)
	writes := s.WriteGeneration(ref)
	s.SetSeriesKind(ref, stable)
	require.Equal(t, writes, s.WriteGeneration(ref))
	require.Equal(t, history, s.GetSeriesRange(ref, 0, 3, observer.AggregateAverage))
	require.Equal(t, stable, s.GetSeriesMeta(ref).MetricKind)
	require.Equal(t, generation+1, s.SeriesGeneration())
	require.Equal(t, []observer.SeriesRef{ref}, s.ListSeriesRefsInto(filter, nil))
	require.Equal(t, stable, s.ListSeries(filter)[0].MetricKind)
	require.Equal(t, stable, s.ListSeriesMetadata("check")[0].MetricKind)
	generation = s.SeriesGeneration()
	s.SetSeriesKind(ref, stable)
	s.SetSeriesKind(999, stable)
	require.Equal(t, generation, s.SeriesGeneration())

	second := s.AddWithKeyAndHostComposite("check", "count", "", 1, 1, tagset.CompositeTags{}, 2, metrics.CountType).Ref
	s.SetSeriesKind(second, stable)
	generation = s.SeriesGeneration()
	writes = s.WriteGeneration(ref)
	s.ResetSeriesKinds()
	require.Equal(t, generation+1, s.SeriesGeneration(), "reset invalidates once, not per changed kind")
	require.Equal(t, writes, s.WriteGeneration(ref), "kind reset must not count as a point write")
	require.Equal(t, history, s.GetSeriesRange(ref, 0, 3, observer.AggregateAverage))
	generation = s.SeriesGeneration()
	s.ResetSeriesKinds()
	require.Equal(t, generation, s.SeriesGeneration(), "no-op reset must not invalidate")
	require.Empty(t, s.ListSeriesRefsInto(filter, nil))
	require.Equal(t, 3, s.PointCountUpTo(ref, 3))
	unset := observer.UNSET
	filter.MetricKind = &unset
	require.Len(t, s.ListSeries(filter), 1)
	generation = s.SeriesGeneration()
	s.RemoveSeriesByRefs([]observer.SeriesRef{ref})
	require.Equal(t, generation+1, s.SeriesGeneration())
	generation = s.SeriesGeneration()
	s.RemoveSeriesByRefs([]observer.SeriesRef{ref, 999})
	require.Equal(t, generation, s.SeriesGeneration())
	_, ok = s.SeriesKind(ref)
	require.False(t, ok)
	require.Empty(t, s.ListSeries(filter))
}

func TestStorageMetricKindFilters(t *testing.T) {
	s := newTimeSeriesStorage()
	add := func(key uint64, namespace, name, host string, mt metrics.MetricType, kind observer.MetricKind) observer.SeriesRef {
		ref := s.AddWithKeyAndHostComposite(namespace, name, host, 10, 1,
			tagset.NewCompositeTags([]string{"env:test"}, nil), key, mt).Ref
		s.SetSeriesKind(ref, kind)
		return ref
	}
	stableGauge := add(1, "check", "cpu.user", "host-a", metrics.GaugeType, observer.STABLE)
	linearGauge := add(2, "check", "cpu.system", "host-b", metrics.GaugeType, observer.LINEAR)
	stableCount := add(3, "check", "requests", "host-a", metrics.CountType, observer.STABLE)
	unknown := add(4, "check", "untyped", "host-a", observer.UnknownType, observer.UNSET)
	telemetry := add(5, observer.TelemetryNamespace, "internal", "host-a", metrics.GaugeType, observer.STABLE)
	stable, gauge := observer.STABLE, metrics.GaugeType
	unset, unknownType := observer.UNSET, observer.UnknownType

	for _, tc := range []struct {
		name   string
		filter observer.SeriesFilter
		want   []observer.SeriesRef
	}{
		{"unrestricted", observer.SeriesFilter{}, []observer.SeriesRef{stableGauge, linearGauge, stableCount, unknown, telemetry}},
		{"kind only", observer.SeriesFilter{MetricKind: &stable}, []observer.SeriesRef{stableGauge, stableCount, telemetry}},
		{"type only", observer.SeriesFilter{MetricType: &gauge}, []observer.SeriesRef{stableGauge, linearGauge, telemetry}},
		{"unset", observer.SeriesFilter{MetricKind: &unset}, []observer.SeriesRef{unknown}},
		{"unknown input type", observer.SeriesFilter{MetricType: &unknownType}, []observer.SeriesRef{unknown}},
		{"workload intersection", observer.SeriesFilter{
			MetricKind: &stable, MetricType: &gauge, ExcludeNamespaces: []string{observer.TelemetryNamespace},
		}, []observer.SeriesRef{stableGauge}},
		{"namespace overrides exclusion", observer.SeriesFilter{
			MetricKind: &stable, Namespace: observer.TelemetryNamespace, ExcludeNamespaces: []string{observer.TelemetryNamespace},
		}, []observer.SeriesRef{telemetry}},
		{"existing criteria", observer.SeriesFilter{
			MetricType: &gauge, Namespace: "check", NamePattern: "cpu.", Host: "host-b", TagMatchers: map[string]string{"env": "test"},
		}, []observer.SeriesRef{linearGauge}},
		{"tag mismatch", observer.SeriesFilter{
			MetricKind: &stable, TagMatchers: map[string]string{"env": "prod"},
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var refs []observer.SeriesRef
			for _, meta := range s.ListSeries(tc.filter) {
				refs = append(refs, meta.Ref)
			}
			require.ElementsMatch(t, tc.want, refs)
			require.ElementsMatch(t, tc.want, s.ListSeriesRefsInto(tc.filter, nil))
		})
	}

	// Promotion changes eligibility without admitting another series or changing its kind.
	generation := s.SeriesGeneration()
	result := s.AddWithKeyAndHostComposite("check", "untyped", "host-a", 11, 2, tagset.CompositeTags{}, 4, metrics.GaugeType)
	require.Equal(t, unknown, result.Ref)
	require.False(t, result.IsNew)
	require.Equal(t, generation+1, s.SeriesGeneration())
	require.ElementsMatch(t, []observer.SeriesRef{stableGauge, linearGauge, unknown, telemetry},
		s.ListSeriesRefsInto(observer.SeriesFilter{MetricType: &gauge}, nil))
	kind, ok := s.SeriesKind(unknown)
	require.True(t, ok)
	require.Equal(t, observer.UNSET, kind)
}

func TestInstrumentedStorageSelectionFilters(t *testing.T) {
	build := func(order []int) *timeSeriesStorage {
		s := newTimeSeriesStorage()
		for _, key := range order {
			ref := s.AddWithKeyAndHostComposite("work", fmt.Sprintf("metric_%d", key), "", 100, 1,
				tagset.CompositeTags{}, uint64(key), metrics.GaugeType).Ref
			s.SetSeriesKind(ref, observer.STABLE)
		}
		return s
	}
	for _, method := range []string{"ListSeries", "ListSeriesRefsInto"} {
		t.Run(method, func(t *testing.T) {
			hash := func(s *timeSeriesStorage, filter observer.SeriesFilter) uint64 {
				instrumented := newInstrumentedStorage(s)
				if method == "ListSeries" {
					instrumented.ListSeries(filter)
				} else {
					instrumented.ListSeriesRefsInto(filter, nil)
				}
				return instrumented.digest("test", 1).Hash
			}
			s, reverse := build([]int{1, 2}), build([]int{2, 1})
			kind, mt := observer.STABLE, metrics.GaugeType
			filter := observer.SeriesFilter{MetricKind: &kind, MetricType: &mt}
			want := hash(s, filter)
			require.Equal(t, want, hash(reverse, filter), "refs and iteration order must not affect digests")
			otherKind, otherType := kind, mt
			require.Equal(t, want, hash(s, observer.SeriesFilter{MetricKind: &otherKind, MetricType: &otherType}))
			require.NotEqual(t, want, hash(s, observer.SeriesFilter{}), "different restrictions can select the same series")
			kind = observer.LINEAR
			require.NotEqual(t, want, hash(s, filter), "digest must reflect the current pointer value")

			empty := newTimeSeriesStorage()
			unrestricted := hash(empty, observer.SeriesFilter{})
			kind, mt = observer.UNSET, observer.UnknownType
			require.NotEqual(t, unrestricted, hash(empty, observer.SeriesFilter{MetricKind: &kind}))
			require.NotEqual(t, unrestricted, hash(empty, observer.SeriesFilter{MetricType: &mt}))
			unsetHash, unknownHash := hash(empty, observer.SeriesFilter{MetricKind: &kind}), hash(empty, observer.SeriesFilter{MetricType: &mt})
			kind, mt = observer.STABLE, metrics.CountType
			require.NotEqual(t, unsetHash, hash(empty, observer.SeriesFilter{MetricKind: &kind}))
			require.NotEqual(t, unknownHash, hash(empty, observer.SeriesFilter{MetricType: &mt}))
		})
	}
}

func TestStorageSeriesCountByKind(t *testing.T) {
	s := newDetectorTestStorage()
	stable := addPipelinePoints(s, 1, 1, 3, metrics.GaugeType)
	linear := addPipelinePoints(s, 2, 1, 3, metrics.GaugeType)
	addPipelinePoints(s, 3, 1, 3, metrics.CountType)
	s.AddWithKeyAndHostComposite(observer.TelemetryNamespace, "internal", "", 1, 1, tagset.CompositeTags{}, 4, metrics.GaugeType)
	s.SetSeriesKind(stable, observer.STABLE)
	s.SetSeriesKind(linear, observer.LINEAR)
	require.Equal(t, [metricKindCount]uint64{1, 0, 1, 1}, s.SeriesCountByKind())
	s.SetSeriesKind(stable, observer.UNKNOWN)
	require.Equal(t, [metricKindCount]uint64{1, 1, 0, 1}, s.SeriesCountByKind())
	s.ResetSeriesKinds()
	require.Equal(t, [metricKindCount]uint64{3, 0, 0, 0}, s.SeriesCountByKind())
	s.RemoveSeriesByRefs([]observer.SeriesRef{linear})
	require.Equal(t, [metricKindCount]uint64{2, 0, 0, 0}, s.SeriesCountByKind())
}

func TestTimeSeriesStorage_RemoveSeriesByMetricNameIndexConsistency(t *testing.T) {
	s := newTimeSeriesStorage()

	r1 := s.Add("ns", "pat.a", 1, 1, []string{"env:a"}).Ref
	r2 := s.Add("ns", "pat.a", 1, 2, []string{"env:b"}).Ref
	r3 := s.Add("ns", "pat.a", 1, 3, []string{"env:c"}).Ref
	otherNS := s.Add("other", "pat.a", 1, 4, []string{"env:a"}).Ref
	otherName := s.Add("ns", "pat.b", 1, 5, []string{"env:a"}).Ref

	// Remove middle slot via RemoveSeriesByRefs to exercise swap-with-last index update.
	require.Equal(t, []observer.SeriesRef{r2}, s.RemoveSeriesByRefs([]observer.SeriesRef{r2}))

	// Remove remaining variants of ("ns", "pat.a") via indexed metric-name lookup.
	removed := s.RemoveSeriesByMetricName("ns", "pat.a")
	require.ElementsMatch(t, []observer.SeriesRef{r1, r3}, removed)
	require.Empty(t, s.RemoveSeriesByMetricName("ns", "pat.a"))

	// Unrelated namespace and metric name remain untouched and indexed.
	require.NotNil(t, s.GetSeriesMeta(otherNS))
	require.NotNil(t, s.GetSeriesMeta(otherName))
	require.Equal(t, 2, s.TotalSeriesCount())
	require.Equal(t, []observer.SeriesRef{otherNS}, s.RemoveSeriesByMetricName("other", "pat.a"))
	require.Equal(t, []observer.SeriesRef{otherName}, s.RemoveSeriesByMetricName("ns", "pat.b"))
	require.Empty(t, s.seriesByMetricName)
}
