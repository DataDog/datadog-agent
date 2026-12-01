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

// TODO: Add benchmarks for counter ingestion and mixed-type metric-pipeline routing.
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
				s.addWithKeyAndHost("check", "requests", "host", value, tc.timestamps[i], tagset.CompositeTags{}, 1, tc.metricType, 0, true, "")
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
		return s.addWithKeyAndHost("check", name, "host", value, timestamp, tagset.CompositeTags{}, key, metrics.MonotonicCountType, 0, true, "")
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

func TestCounterIndependentProducers(t *testing.T) {
	for _, live := range []bool{false, true} {
		t.Run(fmt.Sprintf("live=%t", live), func(t *testing.T) {
			filter, err := newDefaultMetricsFilterRules()
			require.NoError(t, err)
			e := newCounterTestEngine(t)
			obs := &observerImpl{engine: e, metricFilter: filter}
			ch := make(chan observation, 1)
			h := &handle{metricsCh: ch, source: "check", filter: filter}
			for _, reading := range []struct {
				producer  string
				value     float64
				timestamp int64
			}{
				{"a", 100, 1}, {"a", 110, 2}, {"b", 1000, 3},
				{"a", 120, 4}, {"b", 1010, 4},
				{"a", 1, 5}, {"b", 1020, 5}, // Only a resets.
				{"a", 3, 6}, {"b", 1030, 6},
			} {
				sample := &metricObs{name: "requests", metricType: metrics.MonotonicCountType, producerID: reading.producer, value: reading.value, timestamp: reading.timestamp}
				if live {
					h.ObserveMetric(sample, 1)
					queued := <-ch
					decision := prepareMetricHandoff(queued.source, queued.metric, filter, nil)
					e.IngestMetric(decision.source, decision.metric)
				} else {
					obs.IngestMetricSync("check", sample, 1)
				}
			}
			series := e.storage.ListSeries(observer.WorkloadSeriesFilter())
			require.Len(t, series, 1, "producers still contribute to the same output series")
			require.Equal(t, []observer.Point{{Timestamp: 2, Value: 10}, {Timestamp: 4, Value: 20}, {Timestamp: 5, Value: 10}, {Timestamp: 6, Value: 12}}, e.storage.GetSeriesRange(series[0].Ref, 0, 6, observer.AggregateSum).Points)
		})
	}
}

func TestCounterProducersShareStorageBudget(t *testing.T) {
	s := newTimeSeriesStorageWith(StorageConfig{MaxSeries: 2})
	add := func(key uint64, producer string, timestamp int64) AddResult {
		return s.addWithKeyAndHost("check", "requests", "", 100, timestamp, tagset.CompositeTags{}, key, metrics.MonotonicCountType, 0, true, producer)
	}
	first := add(1, "a", 1)
	add(1, "b", 2)
	second := add(2, "c", 3)
	require.Equal(t, []observer.SeriesRef{first.Ref}, second.CapacityEvictedRefs)
	require.Zero(t, s.extraCounterProducers, "series eviction releases every producer baseline")
	add(2, "d", 4)
	third := add(2, "e", 5)
	require.Equal(t, []observer.SeriesRef{second.Ref}, third.CapacityEvictedRefs)
	require.NotEqual(t, second.Ref, third.Ref)
	require.Equal(t, 1, s.TotalSeriesCount())
	require.Zero(t, s.extraCounterProducers, "a newly admitted producer starts a fresh baseline after eviction")
}

func newCounterTestEngine(t testing.TB) *engine {
	pipeline, err := newStableMetricPipeline(nil, true)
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
		for _, metricType := range []metrics.MetricType{metrics.CountType, metrics.CounterType, metrics.MonotonicCountType} {
			t.Run(fmt.Sprintf("%s/%s", detector, metricType), func(t *testing.T) {
				cfg := DefaultStablePipelineConfig()
				switch detector {
				case "scanmw":
					cfg.ScanMW = &StableScanMWConfig{}
				case "scanwelch":
					cfg.ScanWelch = &StableScanWelchConfig{}
				case "bocpd":
					cfg.BOCPD = &StableBOCPDConfig{}
				}
				pipeline, err := newStableMetricPipeline(&cfg, true)
				require.NoError(t, err)
				e := mustNewEngine(engineConfig{storage: newDetectorTestStorage(), detectors: []detectorRegistration{{detector: pipeline}}})
				var anomalies []observer.Anomaly
				total := 1e6
				if metricType == metrics.MonotonicCountType {
					ingestCounter(e, metricType, 1, total, 1)
				}
				for second := int64(2); second <= 240; second++ {
					value := 100.0 + float64(second%3)
					if second > 120 {
						value += 100
					}
					if metricType == metrics.MonotonicCountType {
						total += value
						ingestCounter(e, metricType, 1, total, second)
					} else {
						// Classification and detection must sum both submissions.
						ingestCounter(e, metricType, 1, value/2, second)
						ingestCounter(e, metricType, 1, value/2, second)
					}
					anomalies = append(anomalies, e.Advance(second-1).anomalies...)
				}
				anomalies = append(anomalies, e.Advance(240).anomalies...)
				require.NotEmpty(t, anomalies)
				for _, anomaly := range anomalies {
					require.GreaterOrEqual(t, anomaly.Timestamp, int64(120), "steady activity must remain quiet")
					require.Equal(t, observer.STABLE, anomaly.MetricKind)
					require.Equal(t, observer.AggregateSum, anomaly.SourceRef.Aggregate)
					require.NotNil(t, anomaly.LevelChange)
					require.InDelta(t, 101, anomaly.LevelChange.BeforeMedian, 2)
					require.InDelta(t, 201, anomaly.LevelChange.AfterMedian, 2)
					require.Equal(t, "service:api", anomaly.Source.Tags.UnsafeToReadOnlySliceString()[0])
				}
			})
		}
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

func TestCounterPipelineSharedTimingLabels(t *testing.T) {
	pipeline, err := newStableMetricPipeline(nil, true)
	require.NoError(t, err)
	pipeline.registrations[0].timing.record(10 * time.Nanosecond)
	pipeline.registrations[1].timing.record(20 * time.Nanosecond)
	pipeline.registrations[1].timing.record(30 * time.Nanosecond)
	comp := telemetryimpl.NewMock(t)
	pipeline.publishTimings(newObserverTelemetry(comp))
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
