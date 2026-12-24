// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package aggregator

import (
	"math"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	nooptagger "github.com/DataDog/datadog-agent/comp/core/tagger/impl-noop"
	filterlist "github.com/DataDog/datadog-agent/comp/filterlist/impl"
	"github.com/DataDog/datadog-agent/pkg/aggregator/ckey"
	"github.com/DataDog/datadog-agent/pkg/aggregator/internal/tags"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/metrics/metricname"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	"github.com/DataDog/datadog-agent/pkg/util/quantile"
)

func generateSerieContextKey(serie *metrics.Serie) ckey.ContextKey {
	l := ckey.NewKeyGenerator()
	var tags []string
	serie.Tags.ForEach(func(tag string) {
		tags = append(tags, tag)
	})
	return l.Generate(serie.Name, serie.Host, tagset.NewHashingTagsAccumulatorWithTags(tags))
}

func testTimeSampler(store *tags.Store) *TimeSampler {
	sampler := NewTimeSampler(TimeSamplerID(0), 10, store, nooptagger.NewComponent(), "host")
	return sampler
}

type recordingFinalDogStatsDSerieObserver struct {
	series []*metrics.Serie
}

func (r *recordingFinalDogStatsDSerieObserver) ObserveFinalDogStatsDSerie(serie *metrics.Serie) {
	r.series = append(r.series, serie)
}

type recordingDogStatsDLookback struct {
	wanted       map[string]struct{}
	observations []recordedDogStatsDLookbackObservation
	flushes      []recordedDogStatsDLookbackFlush
}

type recordedDogStatsDLookbackObservation struct {
	sample    metrics.MetricSample
	timestamp float64
	ctx       DogStatsDLookbackContext
}

type recordedDogStatsDLookbackFlush struct {
	timestamp     float64
	forceFlushAll bool
}

func (r *recordingDogStatsDLookback) WantsDogStatsDMetric(name string) bool {
	_, found := r.wanted[name]
	return found
}

func (r *recordingDogStatsDLookback) ObserveDogStatsDSample(sample *metrics.MetricSample, timestamp float64, ctx DogStatsDLookbackContext) {
	r.observations = append(r.observations, recordedDogStatsDLookbackObservation{
		sample:    *sample,
		timestamp: timestamp,
		ctx:       ctx,
	})
}

func (r *recordingDogStatsDLookback) FlushDogStatsDBuckets(timestamp float64, forceFlushAll bool) {
	r.flushes = append(r.flushes, recordedDogStatsDLookbackFlush{timestamp: timestamp, forceFlushAll: forceFlushAll})
}

func (r *recordingDogStatsDLookback) AppendDogStatsDNoAggSerie(*metrics.Serie) {}

// TimeSampler
func TestCalculateBucketStart(t *testing.T) {
	sampler := testTimeSampler(tags.NewStore("test"))

	assert.Equal(t, int64(123450), sampler.calculateBucketStart(123456.5))
	assert.Equal(t, int64(123460), sampler.calculateBucketStart(123460.5))
}

func TestBucketSampling(t *testing.T) {
	store := tags.NewStore("test")
	sampler := testTimeSampler(store)
	matcher := filterlist.NewNoopTagMatcher()

	mSample := metrics.MetricSample{
		Name:       "my.metric.name",
		Value:      1,
		Mtype:      metrics.GaugeType,
		Tags:       []string{"foo", "bar"},
		SampleRate: 1,
	}
	sampler.sample(&mSample, 12345.0, matcher)
	sampler.sample(&mSample, 12355.0, matcher)
	sampler.sample(&mSample, 12365.0, matcher)

	series, _ := flushSerie(sampler, 12360.0, false)

	expectedSerie := &metrics.Serie{
		Name:       "my.metric.name",
		Tags:       tagset.CompositeTagsFromSlice([]string{"foo", "bar"}),
		Points:     []metrics.Point{{Ts: 12340.0, Value: mSample.Value}, {Ts: 12350.0, Value: mSample.Value}},
		MType:      metrics.APIGaugeType,
		Interval:   10,
		NameSuffix: "",
	}

	assert.Equal(t, 1, len(sampler.metricsByTimestamp))
	if assert.Equal(t, 1, len(series)) {
		metrics.AssertSerieEqual(t, expectedSerie, series[0])
	}
}

func TestTimeSamplerDogStatsDLookbackReceivesSelectedResolvedContext(t *testing.T) {
	samper := testTimeSampler(tags.NewStore("test"))
	lookback := &recordingDogStatsDLookback{wanted: map[string]struct{}{"target.metric": {}}}
	samper.dogStatsDLookback = lookback
	matcher := filterlist.NewNoopTagMatcher()

	samper.sample(&metrics.MetricSample{
		Name:       "other.metric",
		Value:      1,
		Mtype:      metrics.GaugeType,
		Tags:       []string{"env:test"},
		SampleRate: 1,
	}, 10, matcher)
	samper.sample(&metrics.MetricSample{
		Name:       "target.metric",
		Value:      2,
		Mtype:      metrics.GaugeType,
		Tags:       []string{"env:test", "role:web"},
		Host:       "sample-host",
		SampleRate: 1,
		NoIndex:    true,
		Source:     metrics.MetricSource(9),
	}, 11, matcher)

	require.Len(t, lookback.observations, 1)
	observation := lookback.observations[0]
	require.Equal(t, "target.metric", observation.sample.Name)
	require.Equal(t, float64(11), observation.timestamp)
	require.Equal(t, "target.metric", observation.ctx.Name)
	require.Equal(t, "sample-host", observation.ctx.Host)
	require.ElementsMatch(t, []string{"env:test", "role:web"}, observation.ctx.Tags)
	require.True(t, observation.ctx.NoIndex)
	require.Equal(t, metrics.MetricSource(9), observation.ctx.Source)
	require.False(t, observation.ctx.ContextKey.IsZero())
}

func TestTimeSamplerDogStatsDLookbackFlushesBuckets(t *testing.T) {
	samper := testTimeSampler(tags.NewStore("test"))
	lookback := &recordingDogStatsDLookback{wanted: map[string]struct{}{"target.metric": {}}}
	samper.dogStatsDLookback = lookback

	series, sketches := flushSerie(samper, 123, false)
	require.Empty(t, series)
	require.Empty(t, sketches)
	require.Equal(t, []recordedDogStatsDLookbackFlush{{timestamp: 123}}, lookback.flushes)
}

func TestTimeSamplerDogStatsDLookbackForceFlushesAllBuckets(t *testing.T) {
	samper := testTimeSampler(tags.NewStore("test"))
	lookback := &recordingDogStatsDLookback{wanted: map[string]struct{}{"target.metric": {}}}
	samper.dogStatsDLookback = lookback

	series, sketches := flushSerie(samper, 123, true)
	require.Empty(t, series)
	require.Empty(t, sketches)
	require.Equal(t, []recordedDogStatsDLookbackFlush{{timestamp: 123, forceFlushAll: true}}, lookback.flushes)
}

func TestTimeSamplerDogStatsDLookbackUsesFilteredCounterContext(t *testing.T) {
	configmock.New(t).SetInTest("metric_tag_filterlist_adp_only", false)
	samper := testTimeSampler(tags.NewStore("test"))
	lookback := &recordingDogStatsDLookback{wanted: map[string]struct{}{"counter.metric": {}}}
	samper.dogStatsDLookback = lookback
	matcher := filterlist.NewTagMatcher(map[string]filterlist.MetricTagList{
		"counter.metric": {
			Tags:   []string{"env"},
			Action: "exclude",
		},
	}, logmock.New(t))

	samper.sample(&metrics.MetricSample{
		Name:       "counter.metric",
		Value:      5,
		Mtype:      metrics.CounterType,
		Tags:       []string{"env:prod", "instance:a"},
		SampleRate: 1,
	}, 1001, matcher)
	samper.sample(&metrics.MetricSample{
		Name:       "counter.metric",
		Value:      7,
		Mtype:      metrics.CounterType,
		Tags:       []string{"env:dev", "instance:a"},
		SampleRate: 1,
	}, 1005, matcher)

	require.Len(t, lookback.observations, 2)
	require.Equal(t, lookback.observations[0].ctx.ContextKey, lookback.observations[1].ctx.ContextKey)
	for _, observation := range lookback.observations {
		require.Equal(t, []string{"instance:a"}, observation.ctx.Tags)
	}
}

func TestTimeSamplerFinalDogStatsDSerieObserversReceiveOnlyUnfilteredFinalSeries(t *testing.T) {
	sampler := testTimeSampler(tags.NewStore("test"))
	observer := &recordingFinalDogStatsDSerieObserver{}
	sampler.finalDogStatsDSerieObservers = []FinalDogStatsDSerieObserver{observer}

	tagMatcher := filterlist.NewNoopTagMatcher()
	sampler.sample(&metrics.MetricSample{
		Name:       "filtered.metric",
		Value:      7,
		Mtype:      metrics.CounterType,
		Tags:       []string{"client:go"},
		SampleRate: 1,
	}, 1001, tagMatcher)
	sampler.sample(&metrics.MetricSample{
		Name:       "accepted.metric",
		Value:      5,
		Mtype:      metrics.CounterType,
		Tags:       []string{"client:java"},
		SampleRate: 1,
	}, 1001, tagMatcher)

	filter := metricname.NewMatcher([]string{"filtered.metric"}, false)
	series, _ := flushSerieWithFilterList(sampler, 1020, &filter, true)

	require.Len(t, series, 1)
	assert.Equal(t, "accepted.metric", series[0].Name)
	require.Len(t, observer.series, 1)
	assert.Same(t, series[0], observer.series[0])
	assert.Equal(t, "accepted.metric", observer.series[0].Name)
}

func TestTimeSamplerDogStatsDLookbackIgnoresRejectedSamples(t *testing.T) {
	samper := testTimeSampler(tags.NewStore("test"))
	lookback := &recordingDogStatsDLookback{wanted: map[string]struct{}{"target.metric": {}}}
	samper.dogStatsDLookback = lookback
	matcher := filterlist.NewNoopTagMatcher()

	samper.sample(&metrics.MetricSample{
		Name:       "target.metric",
		Value:      math.NaN(),
		Mtype:      metrics.GaugeType,
		SampleRate: 1,
	}, 10, matcher)

	require.Empty(t, lookback.observations)
}

func TestTimeSamplerDogStatsDLookbackIgnoresRejectedDistributionSamples(t *testing.T) {
	samper := testTimeSampler(tags.NewStore("test"))
	lookback := &recordingDogStatsDLookback{wanted: map[string]struct{}{"target.metric": {}}}
	samper.dogStatsDLookback = lookback
	matcher := filterlist.NewNoopTagMatcher()

	samper.sample(&metrics.MetricSample{
		Name:       "target.metric",
		Value:      math.NaN(),
		Mtype:      metrics.DistributionType,
		SampleRate: 1,
	}, 10, matcher)

	require.Empty(t, lookback.observations)
}

func TestContextSampling(t *testing.T) {
	store := tags.NewStore("test")
	sampler := testTimeSampler(store)
	matcher := filterlist.NewNoopTagMatcher()

	mSample1 := metrics.MetricSample{
		Name:       "my.metric.name1",
		Value:      1,
		Mtype:      metrics.GaugeType,
		Tags:       []string{"foo", "bar"},
		SampleRate: 1,
	}
	mSample2 := metrics.MetricSample{
		Name:       "my.metric.name2",
		Value:      1,
		Mtype:      metrics.GaugeType,
		Tags:       []string{"foo", "bar"},
		SampleRate: 1,
	}
	mSample3 := metrics.MetricSample{
		Name:       "my.metric.name3",
		Value:      1,
		Mtype:      metrics.GaugeType,
		Tags:       []string{"foo", "bar"},
		Host:       "metric-hostname",
		SampleRate: 1,
	}

	sampler.sample(&mSample1, 12346.0, matcher)
	sampler.sample(&mSample2, 12346.0, matcher)
	sampler.sample(&mSample3, 12346.0, matcher)

	series, _ := flushSerie(sampler, 12360.0, false)

	expectedSerie1 := &metrics.Serie{
		Name:     "my.metric.name1",
		Points:   []metrics.Point{{Ts: 12340.0, Value: float64(1)}},
		Tags:     tagset.CompositeTagsFromSlice([]string{"bar", "foo"}),
		Host:     "",
		MType:    metrics.APIGaugeType,
		Interval: 10,
	}
	expectedSerie1.ContextKey = generateSerieContextKey(expectedSerie1)
	expectedSerie2 := &metrics.Serie{
		Name:     "my.metric.name3",
		Points:   []metrics.Point{{Ts: 12340.0, Value: float64(1)}},
		Tags:     tagset.CompositeTagsFromSlice([]string{"bar", "foo"}),
		Host:     "metric-hostname",
		MType:    metrics.APIGaugeType,
		Interval: 10,
	}
	expectedSerie2.ContextKey = generateSerieContextKey(expectedSerie2)
	expectedSerie3 := &metrics.Serie{
		Name:     "my.metric.name2",
		Points:   []metrics.Point{{Ts: 12340.0, Value: float64(1)}},
		Tags:     tagset.CompositeTagsFromSlice([]string{"bar", "foo"}),
		Host:     "",
		MType:    metrics.APIGaugeType,
		Interval: 10,
	}
	expectedSerie3.ContextKey = generateSerieContextKey(expectedSerie3)

	expectedSeries := metrics.Series{expectedSerie1, expectedSerie2, expectedSerie3}
	metrics.AssertSeriesEqual(t, expectedSeries, series)
}

func TestCounterExpirySeconds(t *testing.T) {
	store := tags.NewStore("test")
	sampler := testTimeSampler(store)
	matcher := filterlist.NewNoopTagMatcher()

	math.Abs(1)
	sampleCounter1 := &metrics.MetricSample{
		Name:       "my.counter1",
		Value:      1,
		Mtype:      metrics.CounterType,
		Tags:       []string{"foo", "bar"},
		SampleRate: 1,
	}

	sampleCounter2 := &metrics.MetricSample{
		Name:       "my.counter2",
		Value:      2,
		Mtype:      metrics.CounterType,
		Tags:       []string{"foo", "bar"},
		SampleRate: 1,
	}

	sampleGauge3 := &metrics.MetricSample{
		Name:       "my.gauge",
		Value:      2,
		Mtype:      metrics.GaugeType,
		Tags:       []string{"foo", "bar"},
		SampleRate: 1,
	}

	sampler.sample(sampleCounter1, 1004.0, matcher)
	sampler.sample(sampleCounter2, 1002.0, matcher)
	sampler.sample(sampleGauge3, 1003.0, matcher)

	series, _ := flushSerie(sampler, 1010.0, false)

	expectedSerie1 := &metrics.Serie{
		Name:       "my.counter1",
		Points:     []metrics.Point{{Ts: 1000.0, Value: .1}},
		Tags:       tagset.CompositeTagsFromSlice([]string{"bar", "foo"}),
		Host:       "",
		MType:      metrics.APIRateType,
		ContextKey: generateContextKey(sampleCounter1),
		Interval:   10,
	}

	expectedSerie2 := &metrics.Serie{
		Name:       "my.counter2",
		Points:     []metrics.Point{{Ts: 1000.0, Value: .2}},
		Tags:       tagset.CompositeTagsFromSlice([]string{"bar", "foo"}),
		Host:       "",
		MType:      metrics.APIRateType,
		ContextKey: generateContextKey(sampleCounter2),
		Interval:   10,
	}

	expectedSerie3 := &metrics.Serie{
		Name:       "my.gauge",
		Points:     []metrics.Point{{Ts: 1000.0, Value: 2}},
		Tags:       tagset.CompositeTagsFromSlice([]string{"bar", "foo"}),
		Host:       "",
		MType:      metrics.APIGaugeType,
		ContextKey: generateContextKey(sampleGauge3),
		Interval:   10,
	}
	expectedSeries := metrics.Series{expectedSerie1, expectedSerie2, expectedSerie3}

	metrics.AssertSeriesEqual(t, expectedSeries, series)

	sampleCounter1 = &metrics.MetricSample{
		Name:       "my.counter1",
		Value:      1,
		Mtype:      metrics.CounterType,
		Tags:       []string{"foo", "bar"},
		SampleRate: 1,
	}

	sampler.sample(sampleCounter2, 1034.0, matcher)
	sampler.sample(sampleCounter1, 1010.0, matcher)
	sampler.sample(sampleCounter2, 1020.0, matcher)

	series, _ = flushSerie(sampler, 1040.0, false)

	expectedSerie1 = &metrics.Serie{
		Name:       "my.counter1",
		Points:     []metrics.Point{{Ts: 1010.0, Value: .1}, {Ts: 1020.0, Value: 0.0}, {Ts: 1030.0, Value: 0.0}},
		Tags:       tagset.CompositeTagsFromSlice([]string{"bar", "foo"}),
		Host:       "",
		MType:      metrics.APIRateType,
		ContextKey: generateContextKey(sampleCounter1),
		Interval:   10,
	}

	expectedSerie2 = &metrics.Serie{
		Name:       "my.counter2",
		Points:     []metrics.Point{{Ts: 1010, Value: 0}, {Ts: 1020.0, Value: .2}, {Ts: 1030.0, Value: .2}},
		Tags:       tagset.CompositeTagsFromSlice([]string{"bar", "foo"}),
		Host:       "",
		MType:      metrics.APIRateType,
		ContextKey: generateContextKey(sampleCounter2),
		Interval:   10,
	}
	expectedSeries = metrics.Series{expectedSerie1, expectedSerie2}

	metrics.AssertSeriesEqual(t, expectedSeries, series)

	// We shouldn't get any empty counter since the last flushSeries was during the same interval
	series, _ = flushSerie(sampler, 1045.0, false)
	assert.Equal(t, 0, len(series))

	// Now we should get the empty counters
	series, _ = flushSerie(sampler, 1050.0, false)
	assert.Equal(t, 2, len(series))

	series, _ = flushSerie(sampler, 1329.0, false)
	// Counter1 should have stopped reporting but the context is not expired yet
	// Counter2 should still report
	assert.Equal(t, 1, len(series))
	assert.Equal(t, 2, len(sampler.contextResolver.resolver.contextsByKey))

	series, _ = flushSerie(sampler, 1800.0, false)
	// Everything stopped reporting and is expired
	assert.Equal(t, 0, len(series))
	assert.Equal(t, 0, len(sampler.contextResolver.resolver.contextsByKey))
}

// TestCounterNoZeroBeforeFirstSample verifies that a counter gets no zero value in the buckets that ended before its
// first sample, even if these buckets are flushed because they hold samples of other metrics.
func TestCounterNoZeroBeforeFirstSample(t *testing.T) {
	sampler := testTimeSampler(tags.NewStore("test"))
	matcher := filterlist.NewNoopTagMatcher()

	gauge := &metrics.MetricSample{Name: "my.gauge", Value: 1, Mtype: metrics.GaugeType, SampleRate: 1}
	counter := &metrics.MetricSample{Name: "my.counter", Value: 10, Mtype: metrics.CounterType, SampleRate: 1}

	counterPoints := func(series metrics.Series) []metrics.Point {
		var points []metrics.Point
		for _, serie := range series {
			if serie.Name == counter.Name {
				points = append(points, serie.Points...)
			}
		}
		sort.Slice(points, func(i, j int) bool { return points[i].Ts < points[j].Ts })
		return points
	}

	// The bucket at 1000 only has the gauge. The counter is first seen in the next bucket, before the flush.
	sampler.sample(gauge, 1003, matcher)
	sampler.sample(counter, 1012, matcher)

	series, _ := flushSerie(sampler, 1015, false)
	require.Len(t, series, 1)
	assert.Equal(t, gauge.Name, series[0].Name)

	// The counter reports from the bucket of its first sample, then zeros while it is idle.
	sampler.sample(gauge, 1023, matcher)
	series, _ = flushSerie(sampler, 1030, false)
	assert.Equal(t, []metrics.Point{{Ts: 1010, Value: 1}, {Ts: 1020, Value: 0}}, counterPoints(series))

	series, _ = flushSerie(sampler, 1040, false)
	assert.Equal(t, []metrics.Point{{Ts: 1030, Value: 0}}, counterPoints(series))
}

// TestCounterZeroWithLateSample verifies that a sample older than the first one received moves back the time from which
// the counter gets zero values.
func TestCounterZeroWithLateSample(t *testing.T) {
	sampler := testTimeSampler(tags.NewStore("test"))
	matcher := filterlist.NewNoopTagMatcher()

	gauge := &metrics.MetricSample{Name: "my.gauge", Value: 1, Mtype: metrics.GaugeType, SampleRate: 1}
	counter := &metrics.MetricSample{Name: "my.counter", Value: 10, Mtype: metrics.CounterType, SampleRate: 1}

	for _, timestamp := range []float64{1003, 1013, 1023, 1033} {
		sampler.sample(gauge, timestamp, matcher)
	}
	sampler.sample(counter, 1034, matcher)
	sampler.sample(counter, 1014, matcher)

	series, _ := flushSerie(sampler, 1040, false)
	require.Len(t, series, 2)
	for _, serie := range series {
		if serie.Name != counter.Name {
			continue
		}
		sort.Slice(serie.Points, func(i, j int) bool { return serie.Points[i].Ts < serie.Points[j].Ts })
		assert.Equal(t, []metrics.Point{{Ts: 1010, Value: 1}, {Ts: 1020, Value: 0}, {Ts: 1030, Value: 1}}, serie.Points)
	}
}

func TestSketch(t *testing.T) {
	store := tags.NewStore("test")
	const (
		defaultBucketSize = 10
	)

	var (
		sampler = testTimeSampler(store)
		matcher = filterlist.NewNoopTagMatcher()

		insert = func(t *testing.T, ts float64, name string, tags []string, host string, values ...float64) {
			t.Helper()
			for _, v := range values {
				sampler.sample(&metrics.MetricSample{
					Name:       name,
					Tags:       tags,
					Host:       host,
					Value:      v,
					Mtype:      metrics.DistributionType,
					SampleRate: 1,
				}, ts, matcher)
			}
		}
	)

	assert.EqualValues(t, defaultBucketSize, sampler.interval,
		"interval should default to 10")

	t.Run("empty flush", func(t *testing.T) {
		_, flushed := flushSerie(sampler, timeNowNano(), false)
		require.Len(t, flushed, 0)
	})

	t.Run("single bucket", func(t *testing.T) {
		var (
			now  float64
			name = "m.0"
			tags = []string{"a"}
			host = "host"
			exp  = &quantile.Sketch{}
		)

		for i := range bucketSize {
			v := float64(i)
			insert(t, now, name, tags, host, v)
			exp.Insert(quantile.Default(), v)

			now++
		}

		_, flushed := flushSerie(sampler, now, false)
		metrics.AssertSketchSeriesEqual(t, &metrics.SketchSeries{
			DistributionMetadata: metrics.DistributionMetadata{
				Name:     name,
				Tags:     tagset.CompositeTagsFromSlice(tags),
				Host:     host,
				Interval: 10,
			},
			Points: []metrics.SketchPoint{
				{
					Sketch: exp,
					Ts:     0,
				},
			},
		}, flushed[0])

		_, flushed = flushSerie(sampler, now, false)
		require.Len(t, flushed, 0, "these points have already been flushed")
	})

}

func TestSketchBucketSampling(t *testing.T) {
	store := tags.NewStore("test")
	sampler := testTimeSampler(store)
	matcher := filterlist.NewNoopTagMatcher()

	mSample1 := metrics.MetricSample{
		Name:       "test.metric.name",
		Value:      1,
		Mtype:      metrics.DistributionType,
		Tags:       []string{"a", "b"},
		SampleRate: 1,
	}
	mSample2 := metrics.MetricSample{
		Name:       "test.metric.name",
		Value:      2,
		Mtype:      metrics.DistributionType,
		Tags:       []string{"a", "b"},
		SampleRate: 1,
	}
	sampler.sample(&mSample1, 10001, matcher)
	sampler.sample(&mSample2, 10002, matcher)
	sampler.sample(&mSample1, 10011, matcher)
	sampler.sample(&mSample2, 10012, matcher)
	sampler.sample(&mSample1, 10021, matcher)

	_, flushed := flushSerie(sampler, 10020.0, false)
	expSketch := &quantile.Sketch{}
	expSketch.Insert(quantile.Default(), 1, 2)

	assert.Equal(t, 1, len(flushed))
	metrics.AssertSketchSeriesEqual(t, &metrics.SketchSeries{
		DistributionMetadata: metrics.DistributionMetadata{
			Name:     "test.metric.name",
			Tags:     tagset.CompositeTagsFromSlice([]string{"a", "b"}),
			Interval: 10,
		},
		Points: []metrics.SketchPoint{
			{Ts: 10000, Sketch: expSketch},
			{Ts: 10010, Sketch: expSketch},
		},
	}, flushed[0])

	// The samples added after the flush time remains in the dist sampler
	assert.Equal(t, 1, sampler.sketchMap.Len())
}

func TestSketchContextSampling(t *testing.T) {
	store := tags.NewStore("test")
	sampler := testTimeSampler(store)
	matcher := filterlist.NewNoopTagMatcher()

	mSample1 := metrics.MetricSample{
		Name:       "test.metric.name1",
		Value:      1,
		Mtype:      metrics.DistributionType,
		Tags:       []string{"a", "b"},
		SampleRate: 1,
	}
	mSample2 := metrics.MetricSample{
		Name:       "test.metric.name2",
		Value:      1,
		Mtype:      metrics.DistributionType,
		Tags:       []string{"a", "c"},
		SampleRate: 1,
	}
	sampler.sample(&mSample1, 10011, matcher)
	sampler.sample(&mSample2, 10011, matcher)

	_, flushed := flushSerie(sampler, 10020, false)
	expSketch := &quantile.Sketch{}
	expSketch.Insert(quantile.Default(), 1)

	assert.Equal(t, 2, len(flushed))
	sort.Slice(flushed, func(i, j int) bool {
		return flushed[i].GetName() < flushed[j].GetName()
	})

	metrics.AssertSketchSeriesEqual(t, &metrics.SketchSeries{
		DistributionMetadata: metrics.DistributionMetadata{
			Name:     "test.metric.name1",
			Tags:     tagset.CompositeTagsFromSlice([]string{"a", "b"}),
			Interval: 10,
		},
		Points: []metrics.SketchPoint{
			{Ts: 10010, Sketch: expSketch},
		},
	}, flushed[0])

	metrics.AssertSketchSeriesEqual(t, &metrics.SketchSeries{
		DistributionMetadata: metrics.DistributionMetadata{
			Name:     "test.metric.name2",
			Tags:     tagset.CompositeTagsFromSlice([]string{"a", "c"}),
			Interval: 10,
		},
		Points: []metrics.SketchPoint{
			{Ts: 10010, Sketch: expSketch},
		},
	}, flushed[1])
}

func TestBucketSamplingWithSketchAndSeries(t *testing.T) {
	store := tags.NewStore("test")
	sampler := testTimeSampler(store)
	matcher := filterlist.NewNoopTagMatcher()

	dSample1 := metrics.MetricSample{
		Name:       "distribution.metric.name1",
		Value:      1,
		Mtype:      metrics.DistributionType,
		Tags:       []string{"a", "b"},
		SampleRate: 1,
	}
	sampler.sample(&dSample1, 12345.0, matcher)
	sampler.sample(&dSample1, 12355.0, matcher)
	sampler.sample(&dSample1, 12365.0, matcher)

	mSample := metrics.MetricSample{
		Name:       "my.metric.name",
		Value:      1,
		Mtype:      metrics.GaugeType,
		Tags:       []string{"foo", "bar"},
		SampleRate: 1,
	}
	sampler.sample(&mSample, 12345.0, matcher)
	sampler.sample(&mSample, 12355.0, matcher)
	sampler.sample(&mSample, 12365.0, matcher)

	series, sketches := flushSerie(sampler, 12360.0, false)

	expectedSerie := &metrics.Serie{
		Name:       "my.metric.name",
		Tags:       tagset.CompositeTagsFromSlice([]string{"foo", "bar"}),
		Points:     []metrics.Point{{Ts: 12340.0, Value: mSample.Value}, {Ts: 12350.0, Value: mSample.Value}},
		MType:      metrics.APIGaugeType,
		Interval:   10,
		NameSuffix: "",
	}

	assert.Equal(t, 1, len(sampler.metricsByTimestamp))
	if assert.Equal(t, 1, len(series)) {
		metrics.AssertSerieEqual(t, expectedSerie, series[0])
	}

	expSketch := &quantile.Sketch{}
	expSketch.Insert(quantile.Default(), 1)

	metrics.AssertSketchSeriesEqual(t, &metrics.SketchSeries{
		DistributionMetadata: metrics.DistributionMetadata{
			Name:     "distribution.metric.name1",
			Tags:     tagset.CompositeTagsFromSlice([]string{"a", "b"}),
			Interval: 10,
		},
		Points: []metrics.SketchPoint{
			{Ts: 12340.0, Sketch: expSketch},
			{Ts: 12350.0, Sketch: expSketch},
		},
	}, sketches[0])
}

func TestFlushMissingContext(t *testing.T) {
	store := tags.NewStore("test")
	sampler := testTimeSampler(store)
	matcher := filterlist.NewNoopTagMatcher()

	sampler.sample(&metrics.MetricSample{
		Name:       "test.gauge",
		Value:      1,
		Mtype:      metrics.GaugeType,
		SampleRate: 1,
	}, 1000, matcher)
	sampler.sample(&metrics.MetricSample{
		Name:       "test.sketch",
		Value:      1,
		Mtype:      metrics.DistributionType,
		SampleRate: 1,
	}, 1000, matcher)

	// Simulate a sutation where contexts are expired prematurely.
	sampler.contextResolver.expireContexts(10000)

	assert.Len(t, sampler.contextResolver.resolver.contextsByKey, 0)

	metrics, sketches := flushSerie(sampler, 1100, false)

	assert.Len(t, metrics, 0)
	assert.Len(t, sketches, 0)
}
func TestFlushFilterList(t *testing.T) {
	store := tags.NewStore("test")
	sampler := testTimeSampler(store)
	matcher := metricname.NewMatcher([]string{
		"test.histogram.avg",
		"test.histogram.count",
	}, false)

	tagmatcher := filterlist.NewNoopTagMatcher()

	sampler.sample(&metrics.MetricSample{
		Name:       "test.gauge",
		Value:      1,
		Mtype:      metrics.GaugeType,
		SampleRate: 1,
	}, 1000, tagmatcher)
	sampler.sample(&metrics.MetricSample{
		Name:       "test.histogram",
		Value:      1,
		Mtype:      metrics.HistogramType,
		SampleRate: 1,
	}, 1000, tagmatcher)
	sampler.sample(&metrics.MetricSample{
		Name:       "test.sketch",
		Value:      1,
		Mtype:      metrics.DistributionType,
		SampleRate: 1,
	}, 1000, tagmatcher)

	metrics, sketches := flushSerieWithFilterList(sampler, 1100, &matcher, false)

	assert.Len(t, metrics, 4)
	assert.Len(t, sketches, 1)

	names := []string{}
	for _, metric := range metrics {
		names = append(names, metric.Name)
	}
	for _, sketch := range sketches {
		names = append(names, sketch.GetName())
	}
	assert.ElementsMatch(t, names, []string{
		"test.histogram.max",
		"test.histogram.median",
		"test.histogram.95percentile",
		"test.gauge",
		"test.sketch",
	})
}

func TestForcedFlush(t *testing.T) {
	sampler := testTimeSampler(tags.NewStore("test"))
	matcher := filterlist.NewNoopTagMatcher()

	testMetric1 := &metrics.MetricSample{
		Name:       "test.count1",
		Value:      1,
		Mtype:      metrics.CountType,
		SampleRate: 1,
	}
	testMetric2 := &metrics.MetricSample{
		Name:       "test.count2",
		Value:      1,
		Mtype:      metrics.CountType,
		SampleRate: 1,
	}
	testSketch := &metrics.MetricSample{
		Name:       "test.sketch",
		Value:      1,
		Mtype:      metrics.DistributionType,
		SampleRate: 1,
	}

	sampler.sample(testMetric1, 999, matcher)
	sampler.sample(testMetric2, 1010, matcher)
	sampler.sample(testMetric2, 1022, matcher)

	sampler.sample(testSketch, 999, matcher)
	sampler.sample(testSketch, 1010, matcher)
	sampler.sample(testSketch, 1021, matcher)

	mSerie, sSerie := flushSerie(sampler, 1000, true)

	expMetric1 := &metrics.Serie{
		Name:     testMetric1.Name,
		Points:   []metrics.Point{{Ts: 990.0, Value: float64(1)}},
		Tags:     tagset.CompositeTags{},
		Host:     "",
		MType:    metrics.APICountType,
		Interval: 10,
	}

	expMetric2 := &metrics.Serie{
		Name: testMetric2.Name,
		Points: []metrics.Point{
			{Ts: 1010.0, Value: float64(1)},
			{Ts: 1020.0, Value: float64(1)},
		},
		Tags:     tagset.CompositeTags{},
		Host:     "",
		MType:    metrics.APICountType,
		Interval: 10,
	}

	require.Len(t, mSerie, 2)
	if mSerie[0].Name == testMetric1.Name {
		metrics.AssertSerieEqual(t, expMetric1, mSerie[0])
		metrics.AssertSerieEqual(t, expMetric2, mSerie[1])
	} else {
		metrics.AssertSerieEqual(t, expMetric1, mSerie[1])
		metrics.AssertSerieEqual(t, expMetric2, mSerie[0])
	}

	expSketch := &quantile.Sketch{}
	expSketch.Insert(quantile.Default(), 1)
	metrics.AssertSketchSeriesEqual(t, &metrics.SketchSeries{
		DistributionMetadata: metrics.DistributionMetadata{
			Name:     testSketch.Name,
			Tags:     tagset.CompositeTags{},
			Interval: 10,
		},
		Points: []metrics.SketchPoint{
			{Ts: 990.0, Sketch: expSketch},
			{Ts: 1010.0, Sketch: expSketch},
			{Ts: 1020.0, Sketch: expSketch},
		},
	}, sSerie[0])
}

// TestTimeSamplerStripCountAggregates verifies the numeric aggregation:
// two CountType samples whose only differing tag is stripped by the
// filterlist must collapse to a single context AND their values must
// sum in the resulting Serie's Point.
func TestTimeSamplerStripCountAggregates(t *testing.T) {
	store := tags.NewStore("test")
	configmock.New(t).SetInTest("metric_tag_filterlist_adp_only", false)
	sampler := testTimeSampler(store)
	matcher := filterlist.NewTagMatcher(map[string]filterlist.MetricTagList{
		"count.metric": {
			Tags:   []string{"env"},
			Action: "exclude",
		},
	}, logmock.New(t))

	// Both samples land in bucket 1000 (bucket size = 10).
	sampler.sample(&metrics.MetricSample{
		Name:       "count.metric",
		Value:      5,
		Mtype:      metrics.CounterType,
		Tags:       []string{"env:prod", "instance:a"},
		SampleRate: 1,
	}, 1001, matcher)
	sampler.sample(&metrics.MetricSample{
		Name:       "count.metric",
		Value:      7,
		Mtype:      metrics.CounterType,
		Tags:       []string{"env:dev", "instance:a"},
		SampleRate: 1,
	}, 1005, matcher)

	series, _ := flushSerie(sampler, 1020, true)

	require.Len(t, series, 1)
	expected := &metrics.Serie{
		Name:     "count.metric",
		Points:   []metrics.Point{{Ts: 1000.0, Value: float64(1.2)}},
		Tags:     tagset.CompositeTagsFromSlice([]string{"instance:a"}),
		Host:     "",
		MType:    metrics.APIRateType,
		Interval: 10,
	}
	metrics.AssertSerieEqual(t, expected, series[0])
}

// TestTimeSamplerStripCounterAggregates verifies the numeric aggregation for
// CounterType (DogStatsD `|c`): two samples whose only differing tag is
// stripped must collapse to a single context, with each sample's value
// inflated by 1/SampleRate before accumulation, and the bucket total then
// normalised to a per-second rate by dividing by the bucket interval.
//
// Sample inflation (addSample):  value * (1/SampleRate)
// Rate normalisation (flush):    accumulated_total / interval
//
// With bucket_interval=10:
//
//	sample1: 4 * (1/0.5)  =  8
//	sample2: 3 * (1/0.25) = 12
//	total = 20  →  rate = 20/10 = 2.0
func TestTimeSamplerStripCounterAggregates(t *testing.T) {
	store := tags.NewStore("test")
	configmock.New(t).SetInTest("metric_tag_filterlist_adp_only", false)
	sampler := testTimeSampler(store)
	matcher := filterlist.NewTagMatcher(map[string]filterlist.MetricTagList{
		"counter.metric": {
			Tags:   []string{"env"},
			Action: "exclude",
		},
	}, logmock.New(t))

	// Both samples land in bucket 1000 (bucket size = 10).
	sampler.sample(&metrics.MetricSample{
		Name:       "counter.metric",
		Value:      4,
		Mtype:      metrics.CounterType,
		Tags:       []string{"env:prod", "instance:a"},
		SampleRate: 0.5, // inflated to 8
	}, 1001, matcher)
	sampler.sample(&metrics.MetricSample{
		Name:       "counter.metric",
		Value:      3,
		Mtype:      metrics.CounterType,
		Tags:       []string{"env:dev", "instance:a"},
		SampleRate: 0.25, // inflated to 12
	}, 1005, matcher)

	series, _ := flushSerie(sampler, 1020, true)

	require.Len(t, series, 1)
	expected := &metrics.Serie{
		Name:     "counter.metric",
		Points:   []metrics.Point{{Ts: 1000.0, Value: 2.0}}, // (8+12)/10
		Tags:     tagset.CompositeTagsFromSlice([]string{"instance:a"}),
		Host:     "",
		MType:    metrics.APIRateType,
		Interval: 10,
	}
	metrics.AssertSerieEqual(t, expected, series[0])
}

func BenchmarkTimeSampler(b *testing.B) {
	store := tags.NewStore("test")
	sampler := NewTimeSampler(TimeSamplerID(0), 10, store, nooptagger.NewComponent(), "host")
	matcher := filterlist.NewNoopTagMatcher()

	sample := metrics.MetricSample{
		Name:       "my.metric.name",
		Value:      1,
		Mtype:      metrics.GaugeType,
		Tags:       []string{"foo", "bar"},
		SampleRate: 1,
		Timestamp:  12345.0,
	}
	for n := 0; n < b.N; n++ {
		sampler.sample(&sample, 12345.0, matcher)
	}
}

func flushSerie(sampler *TimeSampler, timestamp float64, forceFlushAll bool) (metrics.Series, metrics.SketchSeriesList) {
	var series metrics.Series
	var sketches metrics.SketchSeriesList

	sampler.flush(timestamp, &series, &sketches, nil, forceFlushAll)
	return series, sketches
}

func flushSerieWithFilterList(sampler *TimeSampler, timestamp float64, filter *metricname.Matcher, forceFlushAll bool) (metrics.Series, metrics.SketchSeriesList) {
	var series metrics.Series
	var sketches metrics.SketchSeriesList

	sampler.flush(timestamp, &series, &sketches, filter, forceFlushAll)
	return series, sketches
}
