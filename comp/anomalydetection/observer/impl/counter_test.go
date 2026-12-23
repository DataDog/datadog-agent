// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"fmt"
	"math"
	"testing"
	"time"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	"github.com/stretchr/testify/require"
)

func TestCounterNormalization(t *testing.T) {
	for _, tc := range []struct {
		name       string
		metricType metrics.MetricType
		values     []float64
		timestamps []int64
		want       []observer.Point
	}{
		{
			name:       "cumulative",
			metricType: metrics.MonotonicCountType,
			values:     []float64{1003, 1015, 1026},
			timestamps: []int64{1, 2, 3},
			want:       []observer.Point{{Timestamp: 2, Value: 12}, {Timestamp: 3, Value: 11}},
		},
		{
			name:       "offset independent",
			metricType: metrics.MonotonicCountType,
			values:     []float64{3, 15, 26},
			timestamps: []int64{1, 2, 3},
			want:       []observer.Point{{Timestamp: 2, Value: 12}, {Timestamp: 3, Value: 11}},
		},
		{
			name:       "direct count",
			metricType: metrics.CountType,
			values:     []float64{1003, 1015, 1026},
			timestamps: []int64{1, 2, 3},
			want:       []observer.Point{{Timestamp: 1, Value: 1003}, {Timestamp: 2, Value: 1015}, {Timestamp: 3, Value: 1026}},
		},
		{
			name:       "dogstatsd increments",
			metricType: metrics.CounterType,
			values:     []float64{3, 5, 2},
			timestamps: []int64{1, 1, 1},
			want:       []observer.Point{{Timestamp: 1, Value: 10}},
		},
		{
			name:       "reset",
			metricType: metrics.MonotonicCountType,
			values:     []float64{1000, 1010, 2, 8},
			timestamps: []int64{1, 2, 3, 4},
			want:       []observer.Point{{Timestamp: 2, Value: 10}, {Timestamp: 4, Value: 6}},
		},
		{
			name:       "explicit zero activity",
			metricType: metrics.MonotonicCountType,
			values:     []float64{1000, 1000},
			timestamps: []int64{1, 2},
			want:       []observer.Point{{Timestamp: 2, Value: 0}},
		},
		{
			name:       "out of order does not rewind",
			metricType: metrics.MonotonicCountType,
			values:     []float64{100, 130, 110, 150},
			timestamps: []int64{10, 30, 20, 40},
			want:       []observer.Point{{Timestamp: 30, Value: 30}, {Timestamp: 40, Value: 20}},
		},
		{
			name:       "difference before same second sum",
			metricType: metrics.MonotonicCountType,
			values:     []float64{100, 110, 125, 130},
			timestamps: []int64{1, 1, 1, 2},
			want:       []observer.Point{{Timestamp: 1, Value: 25}, {Timestamp: 2, Value: 5}},
		},
		{
			name:       "invalid samples do not reset",
			metricType: metrics.MonotonicCountType,
			values:     []float64{100, math.NaN(), math.Inf(1), -1, 110},
			timestamps: []int64{1, 2, 3, 4, 5},
			want:       []observer.Point{{Timestamp: 5, Value: 10}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newDetectorTestStorage()
			for i, value := range tc.values {
				s.addWithKeyAndHost("check", "requests", "host", value, tc.timestamps[i], tagset.CompositeTags{}, 1, tc.metricType, 0, true)
			}
			series := s.ListSeries(observer.WorkloadSeriesFilter())
			require.Len(t, series, 1)
			require.Equal(t, tc.metricType, series[0].MetricType, "retain the input type")
			got := s.GetSeriesRange(series[0].Ref, 0, 100, observer.AggregateSum)
			require.Equal(t, tc.want, got.Points)
		})
	}
}

func TestCounterNegativeMonotonicDoesNotEvictValidSeries(t *testing.T) {
	s := newTimeSeriesStorageWith(StorageConfig{MaxSeries: 1})
	add := func(key uint64, name string, value float64, timestamp int64) AddResult {
		return s.addWithKeyAndHost("check", name, "host", value, timestamp, tagset.CompositeTags{}, key, metrics.MonotonicCountType, 0, true)
	}
	valid := add(1, "valid", 100, 1)
	add(1, "valid", 110, 2)
	generation := s.SeriesGeneration()

	rejected := add(2, "invalid", -5, 3)

	require.Equal(t, observer.SeriesRef(-1), rejected.Ref)
	require.False(t, rejected.IsNew)
	require.Empty(t, rejected.CapacityEvictedRefs)
	require.Equal(t, 1, s.TotalSeriesCount())
	require.NotNil(t, s.GetSeriesMeta(valid.Ref))
	require.Equal(t, generation, s.SeriesGeneration())

	continued := add(1, "valid", 120, 4)
	require.False(t, continued.IsNew)
	require.Equal(t, valid.Ref, continued.Ref)
	require.Equal(t, []observer.Point{{Timestamp: 2, Value: 10}, {Timestamp: 4, Value: 10}}, s.GetSeriesRange(valid.Ref, 0, 4, observer.AggregateSum).Points)
}

func newCounterTestEngine(t testing.TB) *engine {
	pipeline, err := newDefaultMetricPipeline(nil, nil, nil, true)
	require.NoError(t, err)
	return mustNewEngine(engineConfig{
		storage: newDetectorTestStorage(), detectors: []detectorRegistration{{detector: pipeline}},
		trackAnomalyHistory: true,
	})
}

func ingestCounter(e *engine, metricType metrics.MetricType, key uint64, value float64, timestamp int64) {
	e.IngestMetric("check", &metricObs{
		name: fmt.Sprintf("requests_%d", key), host: "host", tags: tagset.CompositeTagsFromSlice([]string{"service:api"}),
		value: value, metricType: metricType, timestamp: timestamp, storageKey: key,
	})
}

func TestCounterPipelineStableDetection(t *testing.T) {
	for _, detector := range []string{"scanmw", "scanwelch", "bocpd"} {
		t.Run(detector, func(t *testing.T) {
			cfg := DefaultStablePipelineConfig()
			switch detector {
			case "scanmw":
				cfg.ScanMW = &StableScanMWConfig{}
			case "scanwelch":
				cfg.ScanWelch = &StableScanWelchConfig{}
			case "bocpd":
				cfg.BOCPD = &StableBOCPDConfig{}
			}
			linearOff := LinearPipelineConfig{Enabled: false}
			pipeline, err := newDefaultMetricPipeline(&cfg, &linearOff, nil, true)
			require.NoError(t, err)
			require.Len(t, pipeline.registrations, 1)
			e := mustNewEngine(engineConfig{storage: newDetectorTestStorage(), detectors: []detectorRegistration{{detector: pipeline}}})
			types := []metrics.MetricType{metrics.GaugeType, metrics.CountType, metrics.CounterType, metrics.MonotonicCountType}
			total := 1e6
			ingestCounter(e, metrics.MonotonicCountType, 4, total, 1)
			var anomalies []observer.Anomaly
			for second := int64(2); second <= 240; second++ {
				value := 100.0 + float64(second%3)
				if second > 120 {
					value += 100
				}
				for i, metricType := range types {
					key := uint64(i + 1)
					if metricType == metrics.MonotonicCountType {
						total += value
						ingestCounter(e, metricType, key, total, second)
					} else {
						part := value / 2
						if metricType == metrics.GaugeType {
							part = value
						}
						ingestCounter(e, metricType, key, part, second)
						ingestCounter(e, metricType, key, part, second)
					}
				}
				anomalies = append(anomalies, e.Advance(second-1).anomalies...)
			}
			anomalies = append(anomalies, e.Advance(240).anomalies...)
			seen := make(map[metrics.MetricType]bool)
			for _, anomaly := range anomalies {
				require.GreaterOrEqual(t, anomaly.Timestamp, int64(120), "steady activity must remain quiet")
				require.Equal(t, observer.STABLE, anomaly.MetricKind)
				require.NotNil(t, anomaly.SourceRef)
				meta := e.storage.GetSeriesMeta(anomaly.SourceRef.Ref)
				require.NotNil(t, meta)
				metricType := meta.MetricType
				aggregate := observer.AggregateSum
				if metricType == metrics.GaugeType {
					aggregate = observer.AggregateAverage
				}
				require.Equal(t, aggregate, anomaly.SourceRef.Aggregate)
				require.NotNil(t, anomaly.LevelChange)
				require.InDelta(t, 101, anomaly.LevelChange.BeforeMedian, 2)
				require.InDelta(t, 201, anomaly.LevelChange.AfterMedian, 2)
				require.Equal(t, "service:api", anomaly.Source.Tags.UnsafeToReadOnlySliceString()[0])
				seen[metricType] = true
			}
			for _, metricType := range types {
				require.True(t, seen[metricType], "missing anomaly for %s", metricType)
			}
		})
	}
}

func TestCounterPipelineSubthresholdChange(t *testing.T) {
	e := newCounterTestEngine(t)
	for second := int64(1); second <= 240; second++ {
		value := 100.0 + float64(second%3)
		if second > 120 {
			value += 3
		}
		ingestCounter(e, metrics.CountType, 1, value, second)
		require.Empty(t, e.Advance(second-1).anomalies)
	}
	require.Empty(t, e.Advance(240).anomalies)
}

func TestCounterPipelineActivityDrops(t *testing.T) {
	for _, metricType := range []metrics.MetricType{metrics.CountType, metrics.MonotonicCountType} {
		for _, after := range []float64{50, 0} {
			t.Run(fmt.Sprintf("%s/after=%g", metricType, after), func(t *testing.T) {
				e := newCounterTestEngine(t)
				total := 1000.0
				if metricType == metrics.MonotonicCountType {
					ingestCounter(e, metricType, 1, total, 1)
				}
				var anomalies []observer.Anomaly
				for second := int64(2); second <= 240; second++ {
					value := 100.0
					if second > 120 {
						value = after
					}
					if metricType == metrics.MonotonicCountType {
						total += value
						value = total
					}
					ingestCounter(e, metricType, 1, value, second)
					anomalies = append(anomalies, e.Advance(second-1).anomalies...)
				}
				anomalies = append(anomalies, e.Advance(240).anomalies...)
				require.NotEmpty(t, anomalies)
				for _, anomaly := range anomalies {
					require.GreaterOrEqual(t, anomaly.Timestamp, int64(120))
					require.Equal(t, 100.0, anomaly.LevelChange.BeforeMedian)
					require.Equal(t, after, anomaly.LevelChange.AfterMedian)
				}
			})
		}
	}
}

func TestCounterNormalizationOptInAndLifecycle(t *testing.T) {
	t.Run("legacy retains raw cumulative values", func(t *testing.T) {
		e := mustNewEngine(engineConfig{storage: newDetectorTestStorage()})
		ingestCounter(e, metrics.MonotonicCountType, 1, 100, 1)
		ingestCounter(e, metrics.MonotonicCountType, 1, 110, 2)
		series := e.storage.ListSeries(observer.WorkloadSeriesFilter())
		require.Equal(t, []observer.Point{{Timestamp: 1, Value: 100}, {Timestamp: 2, Value: 110}}, e.storage.GetSeriesRange(series[0].Ref, 0, 3, observer.AggregateSum).Points)
	})
	t.Run("analysis reset retains previous reading", func(t *testing.T) {
		e := newCounterTestEngine(t)
		ingestCounter(e, metrics.MonotonicCountType, 1, 100, 1)
		ingestCounter(e, metrics.MonotonicCountType, 1, 110, 2)
		e.Reset()
		ingestCounter(e, metrics.MonotonicCountType, 1, 125, 3)
		series := e.storage.ListSeries(observer.WorkloadSeriesFilter())
		require.Equal(t, []observer.Point{{Timestamp: 2, Value: 10}, {Timestamp: 3, Value: 15}}, e.storage.GetSeriesRange(series[0].Ref, 0, 3, observer.AggregateSum).Points)
	})
	t.Run("capacity eviction removes previous reading", func(t *testing.T) {
		e := newCounterTestEngine(t)
		e.storage.cfg.MaxSeries = 1
		ingestCounter(e, metrics.MonotonicCountType, 1, 100, 1)
		ingestCounter(e, metrics.MonotonicCountType, 1, 110, 2)
		ingestCounter(e, metrics.MonotonicCountType, 2, 500, 3)
		ingestCounter(e, metrics.MonotonicCountType, 1, 1000, 4)
		ingestCounter(e, metrics.MonotonicCountType, 1, 1010, 5)
		series := e.storage.ListSeries(observer.WorkloadSeriesFilter())
		require.Len(t, series, 1)
		require.Equal(t, []observer.Point{{Timestamp: 5, Value: 10}}, e.storage.GetSeriesRange(series[0].Ref, 0, 5, observer.AggregateSum).Points)
	})
	t.Run("inactive first reading is evicted", func(t *testing.T) {
		e := newCounterTestEngine(t)
		e.storage.cfg.InactiveSeriesTTLSeconds = 2
		e.storage.cfg.InactiveSeriesCheckIntervalSeconds = 1
		ingestCounter(e, metrics.MonotonicCountType, 1, 100, 1)
		e.Advance(4)
		require.Empty(t, e.storage.ListSeries(observer.WorkloadSeriesFilter()))
		ingestCounter(e, metrics.MonotonicCountType, 1, 1000, 5)
		ingestCounter(e, metrics.MonotonicCountType, 1, 1010, 6)
		series := e.storage.ListSeries(observer.WorkloadSeriesFilter())
		require.Len(t, series, 1)
		require.Equal(t, []observer.Point{{Timestamp: 6, Value: 10}}, e.storage.GetSeriesRange(series[0].Ref, 0, 6, observer.AggregateSum).Points)
	})
}

func TestCounterPipelineReplayParity(t *testing.T) {
	streaming, retained := newCounterTestEngine(t), newCounterTestEngine(t)
	var streamed, replayed []observer.Anomaly
	total := 1000.0
	for second := int64(1); second <= 240; second++ {
		increment := 100.0 + float64(second%3)
		if second > 120 {
			increment += 100
		}
		total += increment
		for _, e := range []*engine{streaming, retained} {
			ingestCounter(e, metrics.MonotonicCountType, 1, total, second)
		}
		streamed = append(streamed, streaming.Advance(second-1).anomalies...)
	}
	streamed = append(streamed, streaming.Advance(240).anomalies...)
	require.NoError(t, retained.resetAnalysisState())
	for second := int64(1); second <= 240; second++ {
		replayed = append(replayed, retained.Advance(second).anomalies...)
	}
	require.NotEmpty(t, streamed)
	require.Equal(t, streamed, replayed)
}

func TestCounterReplayRetainsObservationTimes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		samples []observer.Point
		points  []observer.Point
	}{
		{
			name:    "seed only",
			samples: []observer.Point{{Timestamp: 1, Value: 100}},
		},
		{
			name: "trailing reset",
			samples: []observer.Point{
				{Timestamp: 1, Value: 100},
				{Timestamp: 2, Value: 110},
				{Timestamp: 100, Value: 5},
			},
			points: []observer.Point{{Timestamp: 2, Value: 10}},
		},
		{
			name: "multiple resets",
			samples: []observer.Point{
				{Timestamp: 1, Value: 100},
				{Timestamp: 2, Value: 110},
				{Timestamp: 50, Value: 5},
				{Timestamp: 51, Value: 10},
				{Timestamp: 100, Value: 2},
			},
			points: []observer.Point{{Timestamp: 2, Value: 10}, {Timestamp: 51, Value: 5}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter, err := newDefaultMetricsFilterRules()
			require.NoError(t, err)
			e := newCounterTestEngine(t)
			obs := &observerImpl{engine: e, metricFilter: filter}
			var timestamps []int64
			for _, sample := range tc.samples {
				obs.IngestMetricSync("check", &metricObs{
					name: "requests", metricType: metrics.MonotonicCountType,
					value: sample.Value, timestamp: sample.Timestamp,
				}, 1)
				timestamps = append(timestamps, sample.Timestamp)
			}
			obs.FinishReplayStream()
			streamEnd := e.lastAnalyzedDataTime
			require.Equal(t, timestamps, e.storage.DataTimestamps())
			series := e.storage.ListSeries(observer.WorkloadSeriesFilter())
			require.Len(t, series, 1)
			require.Equal(t, len(tc.points), e.storage.PointCountUpTo(series[0].Ref, 100))
			if len(tc.points) > 0 {
				require.Equal(t, tc.points, e.storage.GetSeriesRange(series[0].Ref, 0, 100, observer.AggregateSum).Points)
			}
			require.NoError(t, obs.ReplayStoredData())
			require.Equal(t, streamEnd, e.lastAnalyzedDataTime)
			require.Equal(t, timestamps[len(timestamps)-1], e.latestDataTime)
		})
	}
}

func TestCounterLiveIngestionDoesNotRetainObservationHistory(t *testing.T) {
	e := newCounterTestEngine(t)
	ingestCounter(e, metrics.MonotonicCountType, 1, 100, 1)
	ingestCounter(e, metrics.MonotonicCountType, 1, 5, 2)
	require.Empty(t, e.storage.observationTimestamps)
}

func TestCounterPipelineTiming(t *testing.T) {
	pipeline, err := newDefaultMetricPipeline(nil, nil, nil, true)
	require.NoError(t, err)
	pipeline.registrations[0].timing.record(10 * time.Nanosecond)
	pipeline.registrations[0].timing.record(20 * time.Nanosecond)
	pipeline.registrations[0].timing.record(30 * time.Nanosecond)
	comp := telemetryimpl.NewMock(t)
	e := mustNewEngine(engineConfig{storage: newDetectorTestStorage(), detectors: []detectorRegistration{{detector: pipeline}}})
	e.publishMetricKindTelemetry(newObserverTelemetry(comp))
	labels := map[string]string{"detector": "stable_pipeline:scanmw", "kind": "stable"}
	require.Equal(t, 3.0, observerMetric(t, comp, telemetryKindProcessingCalls, labels).GetCounter().GetValue())
	require.Equal(t, 20.0, observerMetric(t, comp, telemetryKindProcessingTimeNs, labels).GetGauge().GetValue())
}

type counterLogExtractor struct{}

func (*counterLogExtractor) Name() string { return "counter_log_test" }
func (*counterLogExtractor) ProcessLog(log observer.LogView) observer.LogMetricsExtractorOutput {
	value := 100.0
	if log.GetTimestampUnixMilli() > 120_000 {
		value = 200
	}
	return observer.LogMetricsExtractorOutput{Metrics: []observer.MetricOutput{{
		Name: "log.count", MetricType: metrics.CountType, Value: value,
	}}}
}

func TestCounterPipelineMaterializedLogCounts(t *testing.T) {
	e := newCounterTestEngine(t)
	e.extractors = []observer.LogMetricsExtractor{&counterLogExtractor{}}
	e.logCounts = newMaterializedLogCountBucketizer(LogCountBucketConfig{BucketSeconds: 1})
	var anomalies []observer.Anomaly
	for second := int64(1); second <= 240; second++ {
		e.IngestLog("logs", &logObs{timestampMs: second * 1000})
		anomalies = append(anomalies, e.Advance(second-1).anomalies...)
	}
	anomalies = append(anomalies, e.Advance(240).anomalies...)
	require.NotEmpty(t, anomalies)
	for _, anomaly := range anomalies {
		require.Equal(t, observer.AggregateSum, anomaly.SourceRef.Aggregate)
		require.InDelta(t, 100, anomaly.LevelChange.BeforeMedian, 1)
		require.InDelta(t, 200, anomaly.LevelChange.AfterMedian, 1)
	}
}

func TestCounterNormalizationTypeAndRetention(t *testing.T) {
	e := newCounterTestEngine(t)
	ingestCounter(e, metrics.MonotonicCountType, 1, 100, 1)
	series := e.storage.ListSeries(observer.WorkloadSeriesFilter())
	require.Len(t, series, 1)
	require.Zero(t, e.storage.PointCountUpTo(series[0].Ref, 1), "the first total is only a starting reading")
	ingestCounter(e, metrics.CountType, 1, 9999, 2)
	ingestCounter(e, metrics.MonotonicCountType, 1, 110, 3)
	require.Equal(t, []observer.Point{{Timestamp: 3, Value: 10}}, e.storage.GetSeriesRange(series[0].Ref, 0, 3, observer.AggregateSum).Points)
	e.storage.cfg.MaxPointsPerSeries = 2
	for second := int64(4); second <= 20; second++ {
		ingestCounter(e, metrics.MonotonicCountType, 1, 110+float64(second-3)*10, second)
	}
	points := e.storage.GetSeriesRange(series[0].Ref, 0, 20, observer.AggregateSum).Points
	require.Len(t, points, 3, "two retained observations plus one pending second")
	for _, point := range points {
		require.Equal(t, 10.0, point.Value)
	}
}

func TestCounterPipelineSkipsExcludedNamespacesInAdvanceKinds(t *testing.T) {
	pipeline, err := newDefaultMetricPipeline(nil, nil, nil, true)
	require.NoError(t, err)
	e := mustNewEngine(engineConfig{
		storage: newDetectorTestStorage(),
		detectors: []detectorRegistration{{
			detector: pipeline,
			filter:   observer.DetectionFilter{ExcludeNamespaces: []string{"excluded_ns"}},
		}},
	})
	for second := int64(1); second <= 60; second++ {
		e.IngestMetric("excluded_ns", &metricObs{
			name: "requests", host: "host", tags: tagset.CompositeTagsFromSlice([]string{"service:api"}),
			value: 100, metricType: metrics.CountType, timestamp: second, storageKey: 1,
		})
		e.IngestMetric("included_ns", &metricObs{
			name: "requests", host: "host", tags: tagset.CompositeTagsFromSlice([]string{"service:api"}),
			value: 100, metricType: metrics.CountType, timestamp: second, storageKey: 2,
		})
		e.Advance(second - 1)
	}
	e.Advance(60)
	excludedSeries := e.storage.ListSeries(observer.SeriesFilter{Namespace: "excluded_ns"})
	require.Len(t, excludedSeries, 1)
	kind, ok := e.storage.SeriesKind(excludedSeries[0].Ref)
	require.True(t, ok)
	require.Equal(t, observer.UNSET, kind, "excluded namespace series must not be classified")
	require.NotContains(t, pipeline.series, excludedSeries[0].Ref)

	includedSeries := e.storage.ListSeries(observer.SeriesFilter{Namespace: "included_ns"})
	require.Len(t, includedSeries, 1)
	includedKind, ok := e.storage.SeriesKind(includedSeries[0].Ref)
	require.True(t, ok)
	require.Equal(t, observer.STABLE, includedKind, "non-excluded series must still be classified")
}

func TestRateNormalization(t *testing.T) {
	for _, tc := range []struct {
		name       string
		values     []float64
		timestamps []int64
		want       []observer.Point
	}{
		{
			name:       "variable dt",
			values:     []float64{1000, 1100, 1400, 2000},
			timestamps: []int64{10, 20, 35, 55},
			want:       []observer.Point{{Timestamp: 20, Value: 10}, {Timestamp: 35, Value: 20}, {Timestamp: 55, Value: 30}},
		},
		{
			name:       "offset independent",
			values:     []float64{0, 100, 400, 1000},
			timestamps: []int64{10, 20, 35, 55},
			want:       []observer.Point{{Timestamp: 20, Value: 10}, {Timestamp: 35, Value: 20}, {Timestamp: 55, Value: 30}},
		},
		{
			name:       "reset",
			values:     []float64{1000, 1100, 20, 100},
			timestamps: []int64{10, 20, 30, 40},
			want:       []observer.Point{{Timestamp: 20, Value: 10}, {Timestamp: 40, Value: 8}},
		},
		{
			name:       "explicit zero activity",
			values:     []float64{1000, 1000},
			timestamps: []int64{10, 20},
			want:       []observer.Point{{Timestamp: 20, Value: 0}},
		},
		{
			name:       "same second updates reference without dividing by zero",
			values:     []float64{100, 120, 150, 250},
			timestamps: []int64{10, 10, 10, 20},
			want:       []observer.Point{{Timestamp: 20, Value: 10}},
		},
		{
			name:       "same second reset preserves post-reset rate",
			values:     []float64{100, 5, 55},
			timestamps: []int64{10, 10, 20},
			want:       []observer.Point{{Timestamp: 20, Value: 5}},
		},
		{
			name:       "out of order does not rewind",
			values:     []float64{100, 400, 200, 600},
			timestamps: []int64{10, 30, 20, 40},
			want:       []observer.Point{{Timestamp: 30, Value: 15}, {Timestamp: 40, Value: 20}},
		},
		{
			name:       "invalid samples do not reset",
			values:     []float64{100, math.NaN(), math.Inf(1), math.Inf(-1), -1, 200},
			timestamps: []int64{10, 15, 16, 17, 18, 20},
			want:       []observer.Point{{Timestamp: 20, Value: 10}},
		},
		{
			name:       "sentinel MaxFloat64 rejected without corrupting state",
			values:     []float64{100, math.MaxFloat64, -math.MaxFloat64, 200},
			timestamps: []int64{10, 15, 16, 20},
			want:       []observer.Point{{Timestamp: 20, Value: 10}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newDetectorTestStorage()
			for idx, value := range tc.values {
				s.addWithKeyAndHost("check", "requests.rate", "host", value, tc.timestamps[idx], tagset.CompositeTags{}, 1, metrics.RateType, 0, true)
			}
			series := s.ListSeries(observer.WorkloadSeriesFilter())
			require.Len(t, series, 1)
			require.Equal(t, metrics.RateType, series[0].MetricType, "retain the input type")
			got := s.GetSeriesRange(series[0].Ref, 0, 100, observer.AggregateAverage)
			require.Equal(t, tc.want, got.Points)
		})
	}
}

func TestRateNegativeDoesNotEvictValidSeries(t *testing.T) {
	s := newTimeSeriesStorageWith(StorageConfig{MaxSeries: 1})
	add := func(key uint64, name string, value float64, timestamp int64) AddResult {
		return s.addWithKeyAndHost("check", name, "host", value, timestamp, tagset.CompositeTags{}, key, metrics.RateType, 0, true)
	}
	valid := add(1, "valid", 100, 1)
	add(1, "valid", 200, 11)
	generation := s.SeriesGeneration()

	rejected := add(2, "invalid", -5, 12)

	require.Equal(t, observer.SeriesRef(-1), rejected.Ref)
	require.False(t, rejected.IsNew)
	require.Empty(t, rejected.CapacityEvictedRefs)
	require.Equal(t, generation, s.SeriesGeneration())
	require.Equal(t, []observer.Point{{Timestamp: 11, Value: 10}}, s.GetSeriesRange(valid.Ref, 0, 20, observer.AggregateAverage).Points)
}

func TestRateTypeConflictAndEviction(t *testing.T) {
	s := newDetectorTestStorage()
	first := s.addWithKeyAndHost("check", "metric", "host", 100, 10, tagset.CompositeTags{}, 1, metrics.RateType, 0, true)
	s.addWithKeyAndHost("check", "metric", "host", 999, 15, tagset.CompositeTags{}, 1, metrics.GaugeType, 0, true)
	s.addWithKeyAndHost("check", "metric", "host", 999, 16, tagset.CompositeTags{}, 1, metrics.MonotonicCountType, 0, true)
	s.addWithKeyAndHost("check", "metric", "host", 200, 20, tagset.CompositeTags{}, 1, metrics.RateType, 0, true)
	require.Equal(t, []observer.Point{{Timestamp: 20, Value: 10}}, s.GetSeriesRange(first.Ref, 0, 30, observer.AggregateAverage).Points)

	s.RemoveSeriesByRefs([]observer.SeriesRef{first.Ref})
	recreated := s.addWithKeyAndHost("check", "metric", "host", 50, 30, tagset.CompositeTags{}, 1, metrics.RateType, 0, true)
	require.Zero(t, s.PointCountUpTo(recreated.Ref, 30), "eviction must clear rate state so re-admission seeds cleanly")
	s.addWithKeyAndHost("check", "metric", "host", 150, 40, tagset.CompositeTags{}, 1, metrics.RateType, 0, true)
	require.Equal(t, []observer.Point{{Timestamp: 40, Value: 10}}, s.GetSeriesRange(recreated.Ref, 0, 50, observer.AggregateAverage).Points)
}

func TestRateReplayObservationTimestampsAndSeriesCountByKind(t *testing.T) {
	filter, err := newDefaultMetricsFilterRules()
	require.NoError(t, err)
	e := newCounterTestEngine(t)
	obs := &observerImpl{engine: e, metricFilter: filter}
	samples := []observer.Point{
		{Timestamp: 10, Value: 100},
		{Timestamp: 10, Value: 120},
		{Timestamp: 20, Value: 220},
		{Timestamp: 30, Value: 5},
		{Timestamp: 40, Value: 45},
	}
	for _, sample := range samples {
		obs.IngestMetricSync("check", &metricObs{
			name: "requests.rate", metricType: metrics.RateType,
			value: sample.Value, timestamp: sample.Timestamp,
		}, 1)
	}
	obs.FinishReplayStream()
	require.Equal(t, []int64{10, 20, 30, 40}, e.storage.DataTimestamps())
	series := e.storage.ListSeries(observer.WorkloadSeriesFilter())
	require.Len(t, series, 1)
	require.Equal(t, []observer.Point{{Timestamp: 20, Value: 10}, {Timestamp: 40, Value: 4}},
		e.storage.GetSeriesRange(series[0].Ref, 0, 50, observer.AggregateAverage).Points)

	e.storage.SetSeriesKind(series[0].Ref, observer.STABLE)
	counts := e.storage.SeriesCountByKind()
	require.Equal(t, uint64(1), counts[observer.STABLE])
}
