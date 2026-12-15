// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"fmt"
	"maps"
	"sync"
	"testing"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	"github.com/stretchr/testify/require"
)

type pipelineStubDetector struct {
	name               string
	ref                observer.SeriesRef
	ready              bool
	calls              int
	detected           []observer.MetricKind
	types              []metrics.MetricType
	aggregates         []observer.Aggregate
	removed            []observer.SeriesRef
	resetCalls         int
	metricAggregations map[metrics.MetricType]observer.Aggregate
}

func (d *pipelineStubDetector) Name() string { return d.name }
func (d *pipelineStubDetector) Ready() bool  { return d.ready }

func (d *pipelineStubDetector) Detect(
	storage observer.StorageReader,
	_ int64,
	filter observer.DetectionFilter,
) observer.DetectionResult {
	d.calls++
	d.metricAggregations = maps.Clone(filter.MetricAggregations)
	if filter.MetricKind != nil {
		d.detected = append(d.detected, *filter.MetricKind)
	}
	if filter.MetricType != nil {
		d.types = append(d.types, *filter.MetricType)
	}
	d.aggregates = append(d.aggregates, filter.Aggregations...)
	if storage != nil && storage.GetSeriesMeta(d.ref) == nil {
		return observer.DetectionResult{}
	}
	return observer.DetectionResult{Anomalies: []observer.Anomaly{{
		Timestamp: 1,
		SourceRef: &observer.QueryHandle{Ref: d.ref, Aggregate: observer.AggregateAverage},
	}}}
}

func (d *pipelineStubDetector) RemoveSeries(refs []observer.SeriesRef) {
	d.removed = append(d.removed, refs...)
}
func (d *pipelineStubDetector) Reset() { d.resetCalls++ }

func newPipelineStub(kind observer.MetricKind, name string) (pipelineRegistration, *pipelineStubDetector) {
	detector := &pipelineStubDetector{name: name, ready: true}
	return pipelineRegistration{
		kind:               kind,
		metricAggregations: map[metrics.MetricType]observer.Aggregate{metrics.GaugeType: observer.AggregateAverage},
		detector:           detector,
	}, detector
}

func newScriptedPipelineMatcher(
	minPoints, maxPoints, confirmations int,
	predictions ...observer.MetricKind,
) *metricKindMatcher {
	idx := 0
	return newMetricKindMatcherWithClassifier(
		observer.MetricKindMatcherConfig{
			MinPoints:               minPoints,
			MaxPoints:               maxPoints,
			TransitionConfirmations: confirmations,
		},
		func(_ []observer.Point, _ *matcherWorkspace) observer.MetricKind {
			if idx >= len(predictions) {
				return predictions[len(predictions)-1]
			}
			prediction := predictions[idx]
			idx++
			return prediction
		},
	)
}

func newPipelineEngine(
	t *testing.T,
	s *timeSeriesStorage,
	predictions ...observer.MetricKind,
) (*engine, *MetricPipeline, *pipelineStubDetector) {
	registration, detector := newPipelineStub(observer.STABLE, "pipeline")
	pipeline, err := newMetricPipeline(
		[]pipelineRegistration{registration}, NewMetricKindMatcher(DefaultMetricKindMatcherConfig()),
	)
	require.NoError(t, err)
	pipeline.matcher = newScriptedPipelineMatcher(3, 3, 1, predictions...)
	engine := mustNewEngine(engineConfig{
		storage:                    s,
		detectors:                  []detectorRegistration{{detector: pipeline}},
		trackDetectorOutputHistory: true,
	})
	return engine, pipeline, detector
}

func addPipelinePoints(s *timeSeriesStorage, key uint64, start, end int64, metricType metrics.MetricType) observer.SeriesRef {
	var ref observer.SeriesRef
	for ts := start; ts <= end; ts++ {
		ref = s.AddWithKeyAndHostComposite("work", fmt.Sprintf("metric_%d", key), "", 100, ts,
			tagset.CompositeTags{}, key, metricType).Ref
	}
	return ref
}

func addPipelineValues(s *timeSeriesStorage, key uint64, start, end int64, value float64) observer.SeriesRef {
	var ref observer.SeriesRef
	for ts := start; ts <= end; ts++ {
		ref = s.AddWithKeyAndHostComposite("work", fmt.Sprintf("metric_%d", key), "", value, ts,
			tagset.CompositeTags{}, key, metrics.GaugeType).Ref
	}
	return ref
}

func newScanMWPipelineWithMatcher(
	t *testing.T,
	cfg ScanMWConfig,
	minPoints, maxPoints, confirmations int,
	predictions ...observer.MetricKind,
) (*MetricPipeline, *ScanMWDetector) {
	scan := NewScanMWDetector(cfg)
	registration := pipelineRegistration{
		kind:               observer.STABLE,
		metricAggregations: map[metrics.MetricType]observer.Aggregate{metrics.GaugeType: observer.AggregateAverage},
		detector:           scan,
	}
	p, err := newMetricPipeline(
		[]pipelineRegistration{registration}, NewMetricKindMatcher(DefaultMetricKindMatcherConfig()),
	)
	require.NoError(t, err)
	p.matcher = newScriptedPipelineMatcher(minPoints, maxPoints, confirmations, predictions...)
	return p, scan
}

func newScanMWPipeline(tb testing.TB, cfg ScanMWConfig) *MetricPipeline {
	stable, err := newStablePipeline(NewScanMWDetector(cfg), DefaultStablePipelineConfig())
	if err != nil {
		tb.Fatalf("build stable pipeline: %v", err)
	}
	p, err := newMetricPipeline([]pipelineRegistration{{
		kind:               observer.STABLE,
		metricAggregations: map[metrics.MetricType]observer.Aggregate{metrics.GaugeType: observer.AggregateAverage},
		detector:           stable,
	}}, NewMetricKindMatcher(DefaultMetricKindMatcherConfig()))
	require.NoError(tb, err)
	return p
}

func testScanMWPipelineConfig() ScanMWConfig {
	return ScanMWConfig{
		MinPoints: 6, MinSegment: 2, MaxPoints: 40,
		SignificanceThreshold: 1e-3, MinEffectSize: 0.85, MinDeviationMAD: 3,
	}
}

func TestMetricPipelineStableAnomalyScoringAndFormatting(t *testing.T) {
	for _, detectorName := range []string{"scanmw", "scanwelch"} {
		t.Run(detectorName, func(t *testing.T) {
			original := observer.Anomaly{
				Source:       observer.SeriesDescriptor{Name: "memory"},
				DetectorName: detectorName,
				Score:        scorePtr(20),
				LevelChange:  &observer.LevelChangeEvidence{BeforeMedian: 100, AfterMedian: 106},
				DebugInfo:    &observer.AnomalyDebugInfo{BaselineMedian: 100, CurrentValue: 106, PValue: 1e-20},
			}
			stable, err := newStablePipeline(&stableStubDetector{
				name: detectorName, anomalies: []observer.Anomaly{original},
			}, DefaultStablePipelineConfig())
			require.NoError(t, err)
			pipeline, err := newMetricPipeline([]pipelineRegistration{{
				kind: observer.STABLE, metricAggregations: map[metrics.MetricType]observer.Aggregate{metrics.GaugeType: observer.AggregateAverage}, detector: stable,
			}}, NewMetricKindMatcher(DefaultMetricKindMatcherConfig()))
			require.NoError(t, err)
			result := pipeline.Detect(nil, 1000, observer.DetectionFilter{})
			require.Len(t, result.Anomalies, 1)
			anomaly := result.Anomalies[0]
			require.Equal(t, "stable_pipeline:"+detectorName, anomaly.DetectorName)
			cfg := DefaultAnomalyScorerConfig().AnomalyScorerConfig
			require.Equal(t, 1, anomalyLevel(anomaly, cfg))
			require.Equal(t, levelWeights[1], contributorWeight(anomaly, cfg))
			wantTitle, wantDescription := observer.FormatAnomaly(original)
			title, description := observer.FormatAnomaly(anomaly)
			require.NotEmpty(t, description)
			require.Equal(t, wantTitle, title)
			require.Equal(t, wantDescription, description)
		})
	}
}

func TestMetricPipelineRoutedDetection(t *testing.T) {
	stableReg, stable := newPipelineStub(observer.STABLE, "stable")
	linearReg, linear := newPipelineStub(observer.LINEAR, "linear")
	p, err := newMetricPipeline([]pipelineRegistration{stableReg, linearReg}, NewMetricKindMatcher(DefaultMetricKindMatcherConfig()))
	require.NoError(t, err)

	result := p.Detect(nil, 1, observer.DetectionFilter{})
	require.Len(t, result.Anomalies, 2)
	require.Equal(t, []observer.MetricKind{observer.STABLE}, stable.detected)
	require.Equal(t, []observer.MetricKind{observer.LINEAR}, linear.detected)
	require.Empty(t, stable.types)
	require.Equal(t, map[metrics.MetricType]observer.Aggregate{metrics.GaugeType: observer.AggregateAverage}, stable.metricAggregations)
	require.Empty(t, stable.aggregates)

	filter := observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateCount}}
	p.Detect(nil, 1, filter)
	require.Empty(t, stable.aggregates)
	require.Equal(t, 1, stable.calls)
	require.Equal(t, 1, linear.calls)

	mismatch := observer.UNSET
	result = p.Detect(nil, 1, observer.DetectionFilter{MetricKind: &mismatch})
	require.Empty(t, result.Anomalies)
	require.Equal(t, 1, stable.calls)
	require.Equal(t, 1, linear.calls)
}

func TestMetricPipelineValidationAndLifecycle(t *testing.T) {
	stableReg, stable := newPipelineStub(observer.STABLE, "scanmw")
	linearReg, linear := newPipelineStub(observer.LINEAR, "linear")
	p, err := newMetricPipeline([]pipelineRegistration{stableReg, linearReg}, NewMetricKindMatcher(DefaultMetricKindMatcherConfig()))
	require.NoError(t, err)
	require.Equal(t, "scanmw", p.Name())
	require.True(t, p.Ready())
	require.Equal(t, observer.DetectorPointWindow{MinPoints: 30, MaxPoints: 30}, p.DetectorPointWindow(),
		"MinPoints uses the earliest warmup; MaxPoints uses the broadest history")
	stable.ready = false
	linear.ready = false

	stable.ready = false
	require.False(t, p.Ready())
	refs := []observer.SeriesRef{1, 2}
	p.RemoveSeries(refs)
	require.Equal(t, refs, stable.removed)
	p.Reset()
	require.Equal(t, 1, stable.resetCalls)
	require.Len(t, p.matcher.(*metricKindMatcher).series, 0)

	duplicate := stableReg
	_, err = newMetricPipeline([]pipelineRegistration{stableReg, duplicate}, NewMetricKindMatcher(DefaultMetricKindMatcherConfig()))
	require.Error(t, err)
}

func TestScanMWMetricPipelineRouting(t *testing.T) {
	s := newTimeSeriesStorage()
	add := func(key uint64, kind observer.MetricKind, metricType metrics.MetricType) observer.SeriesRef {
		var ref observer.SeriesRef
		for ts := int64(1); ts <= 40; ts++ {
			value := 10.0
			if ts > 20 {
				value = 100
			}
			ref = s.AddWithKeyAndHostComposite("work", fmt.Sprintf("metric_%d", key), "", value, ts,
				tagset.CompositeTags{}, key, metricType).Ref
		}
		s.SetSeriesKind(ref, kind)
		return ref
	}
	stable := add(1, observer.STABLE, metrics.GaugeType)
	linear := add(2, observer.LINEAR, metrics.GaugeType)
	count := add(3, observer.STABLE, metrics.CountType)
	addConstant := func(key uint64, kind observer.MetricKind) observer.SeriesRef {
		var ref observer.SeriesRef
		for ts := int64(1); ts <= 40; ts++ {
			ref = s.AddWithKeyAndHostComposite("work", fmt.Sprintf("metric_%d", key), "", 100, ts,
				tagset.CompositeTags{}, key, metrics.GaugeType).Ref
		}
		s.SetSeriesKind(ref, kind)
		return ref
	}
	constant := addConstant(4, observer.STABLE)
	for ts := int64(1); ts <= 40; ts++ {
		s.AddWithKeyAndHostComposite(observer.TelemetryNamespace, "metric_5", "", 100, ts,
			tagset.CompositeTags{}, 5, metrics.GaugeType)
	}

	p := newScanMWPipeline(t, testScanMWPipelineConfig())
	filter := observer.WorkloadSeriesFilter()
	stableKind, gaugeType := observer.STABLE, metrics.GaugeType
	filter.MetricKind, filter.MetricType = &stableKind, &gaugeType
	require.ElementsMatch(t, []observer.SeriesRef{stable, constant}, s.ListSeriesRefsInto(filter, nil))
	result := p.Detect(s, 40, observer.DetectionFilter{})
	require.Len(t, result.Anomalies, 1)
	require.Equal(t, stable, result.Anomalies[0].SourceRef.Ref)
	require.Equal(t, observer.AggregateAverage, result.Anomalies[0].SourceRef.Aggregate)
	require.Len(t, stablePipelineInnerScanMW(p).series, 2)
	require.Contains(t, stablePipelineInnerScanMW(p).series,
		scanmwStateKey{ref: stable, agg: observer.AggregateAverage})
	require.Contains(t, stablePipelineInnerScanMW(p).series,
		scanmwStateKey{ref: constant, agg: observer.AggregateAverage})
	require.NotContains(t, stablePipelineInnerScanMW(p).series,
		scanmwStateKey{ref: linear, agg: observer.AggregateAverage})
	require.NotContains(t, stablePipelineInnerScanMW(p).series,
		scanmwStateKey{ref: count, agg: observer.AggregateAverage})
}

func enabledLinearPipelineConfig() *LinearPipelineConfig {
	cfg := DefaultLinearPipelineConfig()
	cfg.Enabled = true
	return &cfg
}

func linearPipelineInnerScanMW(p *MetricPipeline) *ScanMWDetector {
	return p.registrations[p.byKind[observer.LINEAR]].detector.(*LinearPipeline).detector.(*ScanMWDetector)
}

func TestDefaultMetricPipelineLinearDisabledByDefault(t *testing.T) {
	p, err := newDefaultMetricPipeline(nil, nil, nil, true)
	require.NoError(t, err)
	require.Len(t, p.registrations, 1)
	_, hasStable := p.byKind[observer.STABLE]
	_, hasLinear := p.byKind[observer.LINEAR]
	require.True(t, hasStable)
	require.False(t, hasLinear, "linear route must be disabled by default")
}

func TestDefaultMetricPipelineLinearRoutingAndCleanup(t *testing.T) {
	p, err := newDefaultMetricPipeline(nil, enabledLinearPipelineConfig(), nil, true)
	require.NoError(t, err)
	linear := p.registrations[p.byKind[observer.LINEAR]].detector.(*LinearPipeline)
	scanmw := linearPipelineInnerScanMW(p)
	require.True(t, scanmw.slopeMode)
	s := newTimeSeriesStorage()
	series := []struct {
		kind       observer.MetricKind
		metricType metrics.MetricType
		wantAgg    observer.Aggregate
		ref        observer.SeriesRef
	}{
		{kind: observer.LINEAR, metricType: metrics.GaugeType, wantAgg: observer.AggregateAverage},
		{kind: observer.LINEAR, metricType: metrics.RateType, wantAgg: observer.AggregateAverage},
		{kind: observer.LINEAR, metricType: metrics.CountType, wantAgg: observer.AggregateSum},
		{kind: observer.LINEAR, metricType: metrics.CounterType, wantAgg: observer.AggregateSum},
		{kind: observer.LINEAR, metricType: metrics.MonotonicCountType, wantAgg: observer.AggregateSum},
		{kind: observer.STABLE, metricType: metrics.GaugeType},
		{kind: observer.UNKNOWN, metricType: metrics.GaugeType},
		{kind: observer.LINEAR, metricType: metrics.HistogramType},
	}
	emittedByRef := make(map[observer.SeriesRef][]observer.Anomaly)
	value := 100.0
	for ts := int64(1); ts <= 240; ts++ {
		slope := 1.0
		if ts >= 160 {
			slope = 5.0
		}
		value += slope
		for i := range series {
			key := uint64(i + 1)
			series[i].ref = s.AddWithKeyAndHostComposite("work", fmt.Sprintf("metric_%d", key), "", value, ts,
				tagset.CompositeTags{}, key, series[i].metricType).Ref
			if ts == 1 {
				s.SetSeriesKind(series[i].ref, series[i].kind)
			}
		}
		for _, anomaly := range p.Detect(s, ts-1, observer.DetectionFilter{}).Anomalies {
			if anomaly.DetectorName == linear.Name() {
				require.NotNil(t, anomaly.SourceRef)
				emittedByRef[anomaly.SourceRef.Ref] = append(emittedByRef[anomaly.SourceRef.Ref], anomaly)
			}
		}
	}
	require.Len(t, scanmw.series, 5, "slope ScanMW must retain only routable linear series with their configured aggregate")
	for _, entry := range series {
		if entry.wantAgg == observer.AggregateNone {
			require.Empty(t, emittedByRef[entry.ref])
			continue
		}
		require.NotEmpty(t, emittedByRef[entry.ref], "expected linear slope ScanMW anomaly for %v", entry.metricType)
		for _, anomaly := range emittedByRef[entry.ref] {
			require.Equal(t, entry.wantAgg, anomaly.SourceRef.Aggregate)
			require.Equal(t, observer.LINEAR, anomaly.MetricKind)
		}
		require.Contains(t, scanmw.series, scanmwStateKey{ref: entry.ref, agg: entry.wantAgg})
	}
	require.True(t, scanmw.Ready())

	// Exercise the real linear cleanup path when committed linear kinds change.
	gaugePoints := s.PointCountUpTo(series[0].ref, 240)
	countPoints := s.PointCountUpTo(series[1].ref, 240)
	p.matcher = newScriptedPipelineMatcher(3, 3, 1, observer.STABLE)
	p.advanceKinds(s, 240)
	for i := 0; i < 5; i++ {
		kind, _ := s.SeriesKind(series[i].ref)
		require.Equal(t, observer.STABLE, kind)
	}
	require.Empty(t, scanmw.series)
	require.Equal(t, gaugePoints, s.PointCountUpTo(series[0].ref, 240), "transition must preserve stored observations")
	require.Equal(t, countPoints, s.PointCountUpTo(series[1].ref, 240), "transition must preserve stored observations")

	// Re-entry starts fresh and series removal/reset release the owned state.
	s.SetSeriesKind(series[0].ref, observer.LINEAR)
	s.SetSeriesKind(series[1].ref, observer.LINEAR)
	p.Detect(s, 240, observer.DetectionFilter{})
	require.Len(t, scanmw.series, 2)
	p.RemoveSeries([]observer.SeriesRef{series[0].ref, series[1].ref})
	require.Empty(t, scanmw.series)
	p.Reset()
	require.False(t, scanmw.Ready())
	require.Equal(t, DefaultScanMWConfig(), scanmw.config)
}

func TestEngineMetricPipelineClassifiesAndDetectsLinearMetrics(t *testing.T) {
	cases := []struct {
		name       string
		metricType metrics.MetricType
		wantAgg    observer.Aggregate
	}{
		{name: "gauge", metricType: metrics.GaugeType, wantAgg: observer.AggregateAverage},
		{name: "rate", metricType: metrics.RateType, wantAgg: observer.AggregateAverage},
		{name: "monotonic_count", metricType: metrics.MonotonicCountType, wantAgg: observer.AggregateSum},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := newDefaultMetricPipeline(nil, enabledLinearPipelineConfig(), nil, true)
			require.NoError(t, err)
			s := newTimeSeriesStorage()
			e := mustNewEngine(engineConfig{storage: s, detectors: []detectorRegistration{{detector: p}}})
			total := 1e6
			if tc.metricType == metrics.MonotonicCountType || tc.metricType == metrics.RateType {
				ingestCounter(e, tc.metricType, 1, total, 1)
			}
			var emitted []observer.Anomaly
			value := 100.0
			for ts := int64(2); ts <= 210; ts++ {
				slope := 0.5
				if ts >= 170 {
					slope = 3.0
				}
				value += slope
				if tc.metricType == metrics.MonotonicCountType || tc.metricType == metrics.RateType {
					total += value
					ingestCounter(e, tc.metricType, 1, total, ts)
				} else {
					ingestCounter(e, tc.metricType, 1, value, ts)
				}
				emitted = append(emitted, e.Advance(ts-1).anomalies...)
				if ts == 169 {
					refs := s.ListSeries(observer.WorkloadSeriesFilter())
					require.Len(t, refs, 1)
					kind, _ := s.SeriesKind(refs[0].Ref)
					require.Equal(t, observer.LINEAR, kind)
					require.True(t, p.registrations[p.byKind[observer.LINEAR]].detector.Ready())
					require.Empty(t, emitted, "unchanged linear data must not generate an anomaly in this fixture")
				}
			}
			require.NotEmpty(t, emitted)
			require.Equal(t, "linear_pipeline:scanmw", emitted[0].DetectorName)
			require.Equal(t, observer.LINEAR, emitted[0].MetricKind)
			require.NotNil(t, emitted[0].SourceRef)
			require.Equal(t, tc.wantAgg, emitted[0].SourceRef.Aggregate)
			e.Reset()
			require.Empty(t, linearPipelineInnerScanMW(p).series)
		})
	}
}

func TestEngineMetricPipelineDetectsStableRateWithVariableDt(t *testing.T) {
	p, err := newDefaultMetricPipeline(nil, nil, nil, true)
	require.NoError(t, err)
	s := newDetectorTestStorage()
	e := mustNewEngine(engineConfig{storage: s, detectors: []detectorRegistration{{detector: p}}})
	total := 1000.0
	ts := int64(10)
	ingestCounter(e, metrics.RateType, 1, total, ts)
	var anomalies []observer.Anomaly
	for step := 1; step <= 160; step++ {
		dt := int64(10)
		if step%2 == 0 {
			dt = 15
		}
		rate := 100.0 + float64(step%3)
		if step > 100 {
			rate += 100.0
		}
		total += rate * float64(dt)
		ts += dt
		ingestCounter(e, metrics.RateType, 1, total, ts)
		anomalies = append(anomalies, e.Advance(ts-1).anomalies...)
	}
	anomalies = append(anomalies, e.Advance(ts).anomalies...)
	require.NotEmpty(t, anomalies)
	for _, anomaly := range anomalies {
		require.Equal(t, observer.STABLE, anomaly.MetricKind)
		require.Equal(t, observer.AggregateAverage, anomaly.SourceRef.Aggregate)
	}
}

func TestMetricPipelineInitialAndFreshMatching(t *testing.T) {
	s := newDetectorTestStorage()
	gauge := addPipelinePoints(s, 1, 1, 3, metrics.GaugeType)
	addPipelinePoints(s, 2, 1, 3, metrics.CountType)
	stableReg, _ := newPipelineStub(observer.STABLE, "scanmw")
	p, err := newMetricPipeline([]pipelineRegistration{stableReg}, NewMetricKindMatcher(DefaultMetricKindMatcherConfig()))
	require.NoError(t, err)
	p.matcher = newScriptedPipelineMatcher(3, 3, 1, observer.STABLE, observer.UNKNOWN)

	p.advanceKinds(s, 3)
	kind, _ := s.SeriesKind(gauge)
	require.Equal(t, observer.STABLE, kind)
	require.Len(t, p.series, 1)
	require.Equal(t, int64(3), p.series[gauge].lastMatchedTime)

	p.advanceKinds(s, 3)
	kind, _ = s.SeriesKind(gauge)
	require.Equal(t, observer.STABLE, kind, "unchanged data must not classify again")
	p.advanceKinds(s, 3)
	kind, _ = s.SeriesKind(gauge)
	require.Equal(t, observer.STABLE, kind, "future points do not create fresh evidence")

	addPipelinePoints(s, 1, 4, 4, metrics.GaugeType)
	p.advanceKinds(s, 4)
	kind, _ = s.SeriesKind(gauge)
	require.Equal(t, observer.STABLE, kind, "fresh data alone must not reclassify assigned kinds")
	p.Detect(s, 4, observer.DetectionFilter{})
	p.advanceKinds(s, 4)
	kind, _ = s.SeriesKind(gauge)
	require.Equal(t, observer.UNKNOWN, kind)
	require.Len(t, p.series, 1, "count series must not enter matching state")
}

func TestMetricPipelineTransitionCleanupAndHistory(t *testing.T) {
	s := newDetectorTestStorage()
	ref := addPipelinePoints(s, 1, 1, 3, metrics.GaugeType)
	stableReg, stable := newPipelineStub(observer.STABLE, "scanmw")
	p, err := newMetricPipeline([]pipelineRegistration{stableReg}, NewMetricKindMatcher(DefaultMetricKindMatcherConfig()))
	require.NoError(t, err)
	p.matcher = newScriptedPipelineMatcher(3, 3, 3,
		observer.STABLE, observer.LINEAR, observer.LINEAR, observer.LINEAR,
	)

	p.advanceKinds(s, 3)
	kind, _ := s.SeriesKind(ref)
	require.Equal(t, observer.STABLE, kind)

	// Fresh points cannot replace an assigned kind without an accepted anomaly.
	addPipelinePoints(s, 1, 4, 4, metrics.GaugeType)
	p.advanceKinds(s, 4)
	kind, _ = s.SeriesKind(ref)
	require.Equal(t, observer.STABLE, kind)
	addPipelinePoints(s, 1, 5, 5, metrics.GaugeType)
	p.advanceKinds(s, 5)
	kind, _ = s.SeriesKind(ref)
	require.Equal(t, observer.STABLE, kind)
	addPipelinePoints(s, 1, 6, 6, metrics.GaugeType)
	p.advanceKinds(s, 6)
	kind, _ = s.SeriesKind(ref)
	require.Equal(t, observer.STABLE, kind)
	p.Detect(s, 6, observer.DetectionFilter{})
	p.advanceKinds(s, 6)
	kind, _ = s.SeriesKind(ref)
	require.Equal(t, observer.LINEAR, kind)
	require.Equal(t, []observer.SeriesRef{ref}, stable.removed)
	require.EqualValues(t, 6, s.PointCountUpTo(ref, 6), "transition must retain history")
}

func newOneShotPipeline(t *testing.T, cfg StorageConfig) (*MetricPipeline, *timeSeriesStorage, *stableStubDetector, observer.SeriesRef) {
	s := newTimeSeriesStorageWith(cfg)
	ref := addPipelineValues(s, 1, 1, 3, 100)
	s.SetSeriesKind(ref, observer.STABLE)
	detector := &stableStubDetector{name: "scanmw"}
	stable, err := newStablePipeline(detector, DefaultStablePipelineConfig())
	require.NoError(t, err)
	p, err := newMetricPipeline([]pipelineRegistration{{
		kind: observer.STABLE, metricAggregations: map[metrics.MetricType]observer.Aggregate{metrics.GaugeType: observer.AggregateAverage}, detector: stable,
	}}, NewMetricKindMatcher(observer.MetricKindMatcherConfig{MinPoints: 3, MaxPoints: 5, TransitionConfirmations: 3}))
	require.NoError(t, err)
	return p, s, detector, ref
}

func oneShotAnomaly(ref observer.SeriesRef, timestamp int64, after float64) observer.Anomaly {
	return observer.Anomaly{
		Timestamp:   timestamp,
		SourceRef:   &observer.QueryHandle{Ref: ref, Aggregate: observer.AggregateAverage},
		LevelChange: &observer.LevelChangeEvidence{BeforeMedian: 100, AfterMedian: after},
	}
}

func TestMetricPipelineOneShotMatching(t *testing.T) {
	p, s, detector, ref := newOneShotPipeline(t, StorageConfig{})
	var windows [][]observer.Point
	next := observer.STABLE
	p.matcher.(*metricKindMatcher).classify = func(points []observer.Point, _ *matcherWorkspace) observer.MetricKind {
		windows = append(windows, append([]observer.Point(nil), points...))
		return next
	}
	p.advanceKinds(s, 3)
	require.Empty(t, windows)
	require.Empty(t, p.scratch, "assigned kinds without requests must skip window reads")

	withoutRef := oneShotAnomaly(ref, 1, 120)
	withoutRef.SourceRef = nil
	detector.anomalies = []observer.Anomaly{withoutRef}
	p.Detect(s, 3, observer.DetectionFilter{})
	require.Empty(t, p.series, "outputs without a source ref must not arm matching")

	detector.anomalies = []observer.Anomaly{oneShotAnomaly(ref, 1, 104)}
	require.Empty(t, p.Detect(s, 3, observer.DetectionFilter{}).Anomalies)
	p.advanceKinds(s, 3)
	require.Empty(t, p.series, "muted anomalies must not arm matching")

	addPipelineValues(s, 1, 4, 9, 120)
	p.series[ref] = &metricPipelineSeriesState{lastMatchedTime: 9}
	detector.anomalies = []observer.Anomaly{oneShotAnomaly(ref, 4, 120)}
	require.Len(t, p.Detect(s, 5, observer.DetectionFilter{}).Anomalies, 1)
	detector.anomalies = nil
	p.advanceKinds(s, 5)
	require.Empty(t, windows, "future points cannot complete the pending window")
	require.Equal(t, int64(4), p.series[ref].kindMatchFrom)

	p.advanceKinds(s, 6)
	require.Equal(t, [][]observer.Point{{
		{Timestamp: 4, Value: 120}, {Timestamp: 5, Value: 120}, {Timestamp: 6, Value: 120},
	}}, windows)
	require.Zero(t, p.series[ref].kindMatchFrom)
	require.Empty(t, detector.removed, "same-kind classification must preserve detector state")
	p.advanceKinds(s, 9)
	require.Len(t, windows, 1, "one request permits one classification")

	next = observer.LINEAR
	addPipelineValues(s, 1, 10, 12, 130)
	detector.anomalies = []observer.Anomaly{oneShotAnomaly(ref, 7, 120)}
	p.Detect(s, 12, observer.DetectionFilter{})
	p.advanceKinds(s, 12)
	require.Len(t, windows, 2)
	require.Equal(t, []observer.Point{
		{Timestamp: 7, Value: 120}, {Timestamp: 8, Value: 120}, {Timestamp: 9, Value: 120},
	}, windows[1], "delayed detection uses the first post-change points")
	kind, _ := s.SeriesKind(ref)
	require.Equal(t, observer.LINEAR, kind, "one-shot classification needs no confirmations")
	require.Equal(t, []observer.SeriesRef{ref}, detector.removed)
	require.Equal(t, uint64(1), p.kindTransitions[observer.STABLE][observer.LINEAR])
}

func TestMetricPipelineNewerAnomalyReplacesPendingBoundary(t *testing.T) {
	p, s, detector, ref := newOneShotPipeline(t, StorageConfig{})
	addPipelineValues(s, 1, 4, 8, 120)
	var starts []int64
	p.matcher.(*metricKindMatcher).classify = func(points []observer.Point, _ *matcherWorkspace) observer.MetricKind {
		starts = append(starts, points[0].Timestamp)
		return observer.STABLE
	}
	detector.anomalies = []observer.Anomaly{oneShotAnomaly(ref, 4, 120)}
	p.Detect(s, 4, observer.DetectionFilter{})
	p.advanceKinds(s, 4)
	detector.anomalies = []observer.Anomaly{oneShotAnomaly(ref, 6, 120), oneShotAnomaly(ref, 5, 120)}
	p.Detect(s, 6, observer.DetectionFilter{})
	require.Equal(t, int64(6), p.series[ref].kindMatchFrom)
	p.advanceKinds(s, 6)
	require.Empty(t, starts, "the replaced window must not classify")
	p.advanceKinds(s, 8)
	require.Equal(t, []int64{6}, starts)
}

func TestMetricPipelinePendingRequestCleanup(t *testing.T) {
	for _, cleanup := range []string{"retention", "eviction", "reset"} {
		t.Run(cleanup, func(t *testing.T) {
			p, s, detector, ref := newOneShotPipeline(t, StorageConfig{MaxPointsPerSeries: 3})
			calls := 0
			p.matcher.(*metricKindMatcher).classify = func([]observer.Point, *matcherWorkspace) observer.MetricKind {
				calls++
				return observer.STABLE
			}
			addPipelineValues(s, 1, 4, 4, 120)
			detector.anomalies = []observer.Anomaly{oneShotAnomaly(ref, 4, 120)}
			p.Detect(s, 4, observer.DetectionFilter{})
			detector.anomalies = nil
			p.advanceKinds(s, 4)
			require.Equal(t, int64(4), p.series[ref].kindMatchFrom)
			switch cleanup {
			case "retention":
				addPipelineValues(s, 1, 5, 10, 120)
				p.advanceKinds(s, 10)
				require.Zero(t, p.series[ref].kindMatchFrom)
				addPipelineValues(s, 1, 11, 11, 120)
				p.advanceKinds(s, 11)
			case "eviction":
				s.RemoveSeriesByRefs([]observer.SeriesRef{ref})
				p.RemoveSeries([]observer.SeriesRef{ref})
				require.Empty(t, p.series)
			case "reset":
				p.Reset()
				require.Empty(t, p.series)
			}
			require.Zero(t, calls)
		})
	}
}

func TestMetricPipelineAssignedKindPolicy(t *testing.T) {
	for _, kind := range []observer.MetricKind{observer.UNSET, observer.UNKNOWN, observer.STABLE, observer.LINEAR} {
		for _, registered := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/registered=%t", kind, registered), func(t *testing.T) {
				s := newDetectorTestStorage()
				ref := addPipelineValues(s, 1, 1, 5, 100)
				s.SetSeriesKind(ref, kind)
				var registrations []pipelineRegistration
				if registered {
					registration, _ := newPipelineStub(kind, "test")
					registrations = append(registrations, registration)
				}
				matcher := newScriptedPipelineMatcher(3, 3, 3, observer.STABLE)
				calls := 0
				matcher.classify = func([]observer.Point, *matcherWorkspace) observer.MetricKind {
					calls++
					return observer.STABLE
				}
				p, err := newMetricPipeline(registrations, matcher)
				require.NoError(t, err)
				for now := int64(3); now <= 5; now++ {
					p.advanceKinds(s, now)
				}
				got, _ := s.SeriesKind(ref)
				if registered && kind != observer.UNSET {
					require.Zero(t, calls)
					require.Empty(t, p.scratch)
					require.Equal(t, kind, got)
					p.Detect(s, 5, observer.DetectionFilter{})
					p.advanceKinds(s, 5)
					require.Equal(t, 1, calls, "every assigned kind can classify after an accepted anomaly")
					require.Zero(t, p.series[ref].kindMatchFrom)
				} else {
					require.Positive(t, calls)
					require.Equal(t, observer.STABLE, got)
				}
			})
		}
	}
}

func TestMetricPipelineEligibilityAndLifecycle(t *testing.T) {
	s := newDetectorTestStorage()
	ref := addPipelinePoints(s, 1, 1, 3, observer.UnknownType)
	stableReg, stable := newPipelineStub(observer.STABLE, "scanmw")
	p, err := newMetricPipeline([]pipelineRegistration{stableReg}, NewMetricKindMatcher(DefaultMetricKindMatcherConfig()))
	require.NoError(t, err)
	p.matcher = newScriptedPipelineMatcher(3, 3, 1, observer.STABLE)

	p.advanceKinds(s, 3)
	require.Empty(t, p.series, "unknown input type is not gauge-eligible")

	addPipelinePoints(s, 1, 4, 4, metrics.GaugeType)
	p.advanceKinds(s, 4)
	kind, _ := s.SeriesKind(ref)
	require.Equal(t, observer.STABLE, kind, "type promotion must refresh matching")
	require.Len(t, stable.removed, 0)

	p.RemoveSeries([]observer.SeriesRef{ref})
	require.Empty(t, p.series)
	require.Empty(t, p.matcher.(*metricKindMatcher).series)
	require.Equal(t, uint64(0), p.cachedGen)

	addPipelinePoints(s, 1, 5, 5, metrics.GaugeType)
	p.advanceKinds(s, 5)
	require.EqualValues(t, 5, s.PointCountUpTo(ref, 5), "pipeline reset must not delete storage")
	p.Reset()
	require.Empty(t, p.series)
	require.Empty(t, p.matcher.(*metricKindMatcher).series)
	require.EqualValues(t, 5, s.PointCountUpTo(ref, 5))
}

func TestMetricPipelineInitialHistoricalOutput(t *testing.T) {
	s := newDetectorTestStorage()
	ref := addPipelineValues(s, 1, 1, 20, 10)
	addPipelineValues(s, 1, 21, 40, 100)
	p, _ := newScanMWPipelineWithMatcher(t,
		testScanMWPipelineConfig(), 30, 30, 3, observer.STABLE,
	)
	p.advanceKinds(s, 40)
	kind, _ := s.SeriesKind(ref)
	require.Equal(t, observer.STABLE, kind)

	result := p.Detect(s, 40, observer.DetectionFilter{})
	require.NotEmpty(t, result.Anomalies, "initial assignment keeps normal cold-start detection")
	require.Less(t, result.Anomalies[0].Timestamp, int64(40))
}

func TestMetricPipelineReactivationCutoff(t *testing.T) {
	s := newDetectorTestStorage()
	ref := addPipelineValues(s, 1, 1, 40, 10)
	p, scan := newScanMWPipelineWithMatcher(t,
		testScanMWPipelineConfig(), 30, 30, 3,
		observer.STABLE, observer.UNKNOWN, observer.STABLE,
	)
	p.advanceKinds(s, 40)
	kind, _ := s.SeriesKind(ref)
	require.Equal(t, observer.STABLE, kind)

	// Leave STABLE, then recover through three fresh STABLE predictions. The
	// detector rediscovers the change made while it was inactive.
	for ts := int64(41); ts <= 73; ts++ {
		addPipelineValues(s, 1, ts, ts, 100)
		p.Detect(s, ts, observer.DetectionFilter{})
		p.advanceKinds(s, ts)
	}
	kind, _ = s.SeriesKind(ref)
	require.Equal(t, observer.STABLE, kind)
	require.True(t, p.series[ref].reactivated)
	require.Equal(t, int64(73), p.series[ref].outputAfter)

	suppressed := p.Detect(s, 73, observer.DetectionFilter{})
	require.Empty(t, suppressed.Anomalies)
	require.True(t, p.series[ref].reactivated)
	require.Zero(t, p.series[ref].kindMatchFrom, "suppressed history must not arm matching")
	require.NotEmpty(t, scan.series, "suppression must not prevent detector state updates")

	addPipelineValues(s, 1, 74, 90, 200)
	fresh := p.Detect(s, 90, observer.DetectionFilter{})
	require.NotEmpty(t, fresh.Anomalies)
	require.Greater(t, fresh.Anomalies[0].Timestamp, int64(73))

	p.Reset()
}

func TestMetricPipelineReactivationCutoffDisabled(t *testing.T) {
	s := newDetectorTestStorage()
	ref := addPipelineValues(s, 1, 1, 40, 10)
	p, _ := newScanMWPipelineWithMatcher(t,
		testScanMWPipelineConfig(), 30, 30, 3,
		observer.STABLE, observer.UNKNOWN, observer.STABLE,
	)
	p.anomalyCutoff = false

	p.advanceKinds(s, 40)
	for ts := int64(41); ts <= 73; ts++ {
		addPipelineValues(s, 1, ts, ts, 100)
		p.Detect(s, ts, observer.DetectionFilter{})
		p.advanceKinds(s, ts)
		if ts == 70 {
			kind, _ := s.SeriesKind(ref)
			require.Equal(t, observer.UNKNOWN, kind, "the post-change window must trigger a transition")
		}
	}

	kind, _ := s.SeriesKind(ref)
	require.Equal(t, observer.STABLE, kind)
	require.False(t, p.series[ref].reactivated)
	historical := p.Detect(s, 73, observer.DetectionFilter{}).Anomalies
	require.NotEmpty(t, historical)
	require.Equal(t, int64(41), historical[0].Timestamp)
	require.Equal(t, int64(41), p.series[ref].kindMatchFrom, "cutoff-disabled history can arm matching")
}

func TestMetricPipelineReplayParity(t *testing.T) {
	streaming, preloaded := newDetectorTestStorage(), newDetectorTestStorage()
	for ts := int64(1); ts <= 120; ts++ {
		value := 10.0
		if ts > 60 {
			value = 100
		}
		preloaded.AddWithKeyAndHostComposite("work", "metric", "", value, ts,
			tagset.CompositeTags{}, 1, metrics.GaugeType)
	}
	live := newScanMWPipeline(t, testScanMWPipelineConfig())
	replayed := newScanMWPipeline(t, testScanMWPipelineConfig())
	found := 0
	for ts := int64(1); ts <= 100; ts++ {
		value := 10.0
		if ts > 60 {
			value = 100
		}
		ref := streaming.AddWithKeyAndHostComposite("work", "metric", "", value, ts,
			tagset.CompositeTags{}, 1, metrics.GaugeType).Ref
		got := live.Detect(streaming, ts, observer.DetectionFilter{}).Anomalies
		want := replayed.Detect(preloaded, ts, observer.DetectionFilter{}).Anomalies
		require.ElementsMatch(t, want, got, "at observation %d", ts)
		require.Empty(t, live.Detect(streaming, ts, observer.DetectionFilter{}).Anomalies)
		live.advanceKinds(streaming, ts)
		replayed.advanceKinds(preloaded, ts)
		liveKind, _ := streaming.SeriesKind(ref)
		replayKind, _ := preloaded.SeriesKind(ref)
		require.Equal(t, replayKind, liveKind, "kind parity at %d", ts)
		require.Equal(t, replayed.series[ref], live.series[ref], "pending request parity at %d", ts)
		found += len(got)
	}
	require.Positive(t, found, "fixture must exercise anomaly output")
}

func TestEngineMetricPipelineDetectionAndKinds(t *testing.T) {
	s := newDetectorTestStorage()
	ref := addPipelineValues(s, 1, 1, 40, 10)
	p, _ := newScanMWPipelineWithMatcher(t,
		testScanMWPipelineConfig(), 30, 30, 3,
		observer.STABLE, observer.UNKNOWN, observer.STABLE,
	)
	e := mustNewEngine(engineConfig{
		storage:                    s,
		detectors:                  []detectorRegistration{{detector: p}},
		trackDetectorOutputHistory: true,
	})

	// Detection precedes matching, so the first advance assigns the initial
	// kind and the next pass performs cold-start detection.
	e.Advance(40)
	addPipelineValues(s, 1, 41, 42, 100)
	result := e.Advance(42)
	accepted := len(result.anomalies)
	require.Positive(t, accepted, "initial assignment preserves cold-start detection")
	kind, _ := s.SeriesKind(ref)
	require.Equal(t, observer.STABLE, kind)

	for ts := int64(43); ts <= 73; ts++ {
		addPipelineValues(s, 1, ts, ts, 100)
		result = e.Advance(ts)
		accepted += len(result.anomalies)
	}
	kind, _ = s.SeriesKind(ref)
	require.Equal(t, observer.STABLE, kind)
	require.True(t, p.series[ref].reactivated)

	require.Len(t, e.DetectorOutputAnomalies(), accepted,
		"record emitted outputs exactly once without suppressed candidates")

	p.advanceKinds(s, 73)
	e.resetAnalysisState()
	kind, _ = s.SeriesKind(ref)
	require.Equal(t, observer.UNSET, kind, "replay reset clears committed kinds")

	e.Reset()
	kind, _ = s.SeriesKind(ref)
	require.Equal(t, observer.UNSET, kind, "analysis restart clears committed kinds")
	require.Empty(t, p.series)
	require.Empty(t, p.matcher.(*metricKindMatcher).series)
	require.EqualValues(t, 6, s.PointCountUpTo(ref, 6), "kind reset retains observations")
}

func TestEngineMetricPipelineBaseline(t *testing.T) {
	newStorage := func() *timeSeriesStorage {
		s := newDetectorTestStorage()
		addPipelinePoints(s, 1, 1, 3, metrics.GaugeType)
		return s
	}

	disabled, _, _ := newPipelineEngine(t, newStorage(), observer.STABLE)
	require.Len(t, disabled.Advance(3).anomalies, 1)

	enabled, pipeline, _ := newPipelineEngine(t, newStorage(), observer.STABLE)
	enabled.baseline = newBaselineController(
		BaselineConfig{Enabled: true, DurationSec: 10, MuteNoisyMetrics: true},
		detectorNames(enabled.detectors),
	)
	require.Empty(t, enabled.Advance(3).anomalies)
	require.Len(t, enabled.baseline.detectors["pipeline"].pendingHashes, 1)
	enabled.Advance(13)
	require.Len(t, enabled.baseline.mutedHashes, 1)
	require.Zero(t, enabled.storage.TotalSeriesCount())
	require.Empty(t, pipeline.series)
}

type pipelineBaselineTestDetector struct {
	baselineTestDetector
}

func (d *pipelineBaselineTestDetector) Reset() { d.ready = false }

const pipelineBaselineNever = int64(1 << 62)

func newTwoRouteBaselineEngine(t *testing.T, first observer.MetricKind, laterReady int64) (*engine, *pipelineBaselineTestDetector, *pipelineBaselineTestDetector) {
	t.Helper()
	s := newDetectorTestStorage()
	var registrations []pipelineRegistration
	var early, late *pipelineBaselineTestDetector
	for i, kind := range []observer.MetricKind{observer.STABLE, observer.LINEAR} {
		name := "stable_pipeline:scanmw"
		if kind == observer.LINEAR {
			name = "holt_residual"
		}
		detector := &pipelineBaselineTestDetector{baselineTestDetector: baselineTestDetector{
			name: name, readyAtSec: laterReady, emitAfterSec: pipelineBaselineNever,
		}}
		if kind == first {
			detector.readyAtSec = 100
			early = detector
		} else {
			late = detector
		}
		if detector.readyAtSec != pipelineBaselineNever {
			detector.ref = addPipelinePoints(s, uint64(i+1), 100, 100, metrics.GaugeType)
			s.SetSeriesKind(detector.ref, kind)
		}
		registrations = append(registrations, pipelineRegistration{
			kind:     kind,
			detector: detector,
			metricAggregations: map[metrics.MetricType]observer.Aggregate{
				metrics.GaugeType: observer.AggregateAverage,
			},
		})
	}
	pipeline, err := newMetricPipeline(registrations, NewMetricKindMatcher(DefaultMetricKindMatcherConfig()))
	require.NoError(t, err)
	e := mustNewEngine(engineConfig{
		storage: s, detectors: []detectorRegistration{{detector: pipeline}},
		baseline: BaselineConfig{Enabled: true, DurationSec: 10, MuteNoisyMetrics: true},
	})
	return e, early, late
}

func TestEngineMetricPipelineIndependentBaselines(t *testing.T) {
	for _, first := range []observer.MetricKind{observer.STABLE, observer.LINEAR} {
		t.Run(first.String()+"_first", func(t *testing.T) {
			e, early, late := newTwoRouteBaselineEngine(t, first, 120)
			e.Advance(100)
			e.Advance(110)
			early.emitAfterSec = 111
			result := e.Advance(111)
			require.Len(t, result.anomalies, 1, "a qualified route must not wait for the other route")
			require.Equal(t, early.Name(), result.anomalies[0].DetectorName)
			early.emitAfterSec = pipelineBaselineNever

			late.emitAfterSec = 120
			require.Empty(t, e.Advance(120).anomalies, "the later route needs its own qualification window")
			require.Len(t, e.baseline.detectors, 2)
			earlyState := e.baseline.detectors[early.Name()]
			lateState := e.baseline.detectors[late.Name()]
			require.NotNil(t, earlyState)
			require.NotNil(t, lateState)
			require.True(t, earlyState.completed)
			require.EqualValues(t, 100, earlyState.warmupEndSec)
			require.EqualValues(t, 120, lateState.warmupEndSec)
			require.EqualValues(t, 130, lateState.baselineEndSec)
			require.Len(t, lateState.pendingHashes, 1)
			late.emitAfterSec = pipelineBaselineNever
			e.Advance(130)
			require.True(t, lateState.completed)
			require.Equal(t, 1, lateState.mutedCount)
			require.Nil(t, e.storage.GetSeriesMeta(late.ref), "the later route must still qualify noisy series")
			require.NotNil(t, e.storage.GetSeriesMeta(early.ref))
			require.Contains(t, early.removed, late.ref, "muting must reclaim the series from every route")
			require.Contains(t, late.removed, late.ref)
		})
	}
}

func TestEngineMetricPipelineAbsentRouteBaseline(t *testing.T) {
	for _, first := range []observer.MetricKind{observer.STABLE, observer.LINEAR} {
		t.Run(first.String()+"_only", func(t *testing.T) {
			e, active, absent := newTwoRouteBaselineEngine(t, first, pipelineBaselineNever)
			e.Advance(100)
			e.Advance(110)
			active.emitAfterSec = 111
			result := e.Advance(111)
			require.Len(t, result.anomalies, 1, "an absent kind must not prevent the active route from qualifying")
			require.Equal(t, active.Name(), result.anomalies[0].DetectorName)
			require.NotContains(t, e.baseline.mutedHashes, e.anomalyStorageKey(result.anomalies[0]))
			waiting := e.baseline.detectors[absent.Name()]
			require.NotNil(t, waiting)
			require.False(t, waiting.ready)
			require.False(t, waiting.completed)
		})
	}
}

func TestEngineMetricPipelineBaselineLifecycle(t *testing.T) {
	for _, action := range []string{"reset", "batch_replay", "reconfigure_replay"} {
		t.Run(action, func(t *testing.T) {
			e, early, late := newTwoRouteBaselineEngine(t, observer.LINEAR, 120)
			e.Advance(100)
			switch action {
			case "reset":
				e.Reset()
			case "batch_replay":
				require.NoError(t, e.resetAnalysisState())
			case "reconfigure_replay":
				require.NoError(t, e.ResetForReplay(e.detectors, nil, nil, nil, DefaultStorageConfig(), DefaultBaselineConfig()))
			}
			require.Len(t, e.baseline.detectors, 2)
			for _, name := range []string{early.Name(), late.Name()} {
				state := e.baseline.detectors[name]
				require.NotNil(t, state)
				require.False(t, state.ready)
				require.False(t, state.completed)
				require.Empty(t, state.pendingHashes)
			}
		})
	}
}

func TestEngineMetricWorkflowReplayParity(t *testing.T) {
	for _, pipeline := range []bool{false, true} {
		for _, baseline := range []struct {
			name string
			cfg  BaselineConfig
		}{
			{"disabled", BaselineConfig{}},
			{"default", DefaultBaselineConfig()},
			{"enabled_without_muting", BaselineConfig{Enabled: true, DurationSec: 30}},
		} {
			t.Run(fmt.Sprintf("pipeline=%t/%s", pipeline, baseline.name), func(t *testing.T) {
				settings := ComponentSettings{
					UseMetricPipeline: pipeline,
					Enabled:           map[string]bool{"bocpd": false, "scanmw": true},
				}
				newWorkflow := func() *engine {
					detectors, _, _, _, _, err := defaultCatalog().Instantiate(settings)
					require.NoError(t, err)
					return mustNewEngine(engineConfig{
						storage:                    newDetectorTestStorage(),
						detectors:                  detectors,
						scorer:                     newAnomalyScorerBase(DefaultAnomalyScorerConfig()),
						baseline:                   baseline.cfg,
						trackAnomalyHistory:        true,
						trackDetectorOutputHistory: true,
					})
				}
				live, replay := newWorkflow(), newWorkflow()
				var advances []int64
				for ts := int64(1); ts <= 2000; ts++ {
					value := 100.0
					if ts > 1200 && ts <= 1600 {
						value = 1000
					}
					for _, e := range []*engine{live, replay} {
						e.storage.AddWithKeyAndHostComposite("work", "metric", "", value, ts,
							tagset.CompositeTags{}, 1, metrics.GaugeType)
					}
					if ts%20 == 0 {
						live.Advance(ts)
						advances = append(advances, ts)
					}
				}
				replay.ReplayWithLiveSchedule(advances)
				require.NotEmpty(t, live.DetectorOutputAnomalies(), "fixture must exercise real detector emissions")
				require.NotEmpty(t, live.StateView().Anomalies(), "fixture must pass baseline qualification")
				require.Equal(t, live.DetectorOutputAnomalies(), replay.DetectorOutputAnomalies())
				require.Equal(t, live.StateView().Anomalies(), replay.StateView().Anomalies())
				require.Equal(t, live.StateView().ScoreState(), replay.StateView().ScoreState())
				replay.resetAnalysisState()
				replay.ReplayWithLiveSchedule(advances)
				require.Equal(t, live.DetectorOutputAnomalies(), replay.DetectorOutputAnomalies())
				require.Equal(t, live.StateView().ScoreState(), replay.StateView().ScoreState())
			})
		}
	}
}

func TestEngineMetricWorkflowNoisyBaselineReset(t *testing.T) {
	for _, pipeline := range []bool{false, true} {
		t.Run(fmt.Sprintf("pipeline=%t", pipeline), func(t *testing.T) {
			s := newDetectorTestStorage()
			ref := addPipelinePoints(s, 1, 1, 3, metrics.GaugeType)
			e, p, detector := newPipelineEngine(t, s, observer.STABLE)
			detector.ref = ref
			if !pipeline {
				e.SetDetectors([]detectorRegistration{{detector: detector}})
			}
			cfg := DefaultBaselineConfig()
			cfg.DurationSec = 10
			e.baseline = newBaselineController(cfg, detectorNames(e.detectors))
			require.Empty(t, e.Advance(3).anomalies)
			require.Len(t, e.baseline.detectors["pipeline"].pendingHashes, 1)
			e.resetAnalysisState()
			require.Empty(t, e.baseline.detectors["pipeline"].pendingHashes)
			require.Equal(t, cfg, e.baseline.config)
			require.EqualValues(t, 3, s.PointCountUpTo(ref, 3))
			require.Empty(t, e.Advance(3).anomalies)
			e.Advance(13)
			require.Len(t, e.baseline.mutedHashes, 1)
			require.Zero(t, s.TotalSeriesCount())
			require.Empty(t, p.series)
			require.Contains(t, detector.removed, ref)
		})
	}
}

func TestEngineMetricPipelineEvictionAndReplacement(t *testing.T) {
	s := newDetectorTestStorage()
	s.cfg.InactiveSeriesTTLSeconds = 10
	s.cfg.InactiveSeriesCheckIntervalSeconds = 1
	ref := addPipelineValues(s, 1, 1, 40, 100)
	p := newScanMWPipeline(t, DefaultScanMWConfig())
	e := mustNewEngine(engineConfig{storage: s, detectors: []detectorRegistration{{detector: p}}})
	e.Advance(40)
	e.Advance(41)
	require.Contains(t, p.series, ref)
	require.NotEmpty(t, stablePipelineInnerScanMW(p).series)
	e.Advance(60)
	require.Zero(t, s.TotalSeriesCount())
	require.Empty(t, p.series)
	require.Empty(t, p.matcher.(*metricKindMatcher).series)
	require.Empty(t, stablePipelineInnerScanMW(p).series)
	require.Empty(t, e.DetectorOutputAnomalies(), "production must not retain detector history")

	ref = addPipelineValues(s, 1, 61, 100, 100)
	e.Advance(100)
	replacement := newScanMWPipeline(t, DefaultScanMWConfig())
	e.SetDetectors([]detectorRegistration{{detector: replacement}})
	e.Reset()
	kind, ok := s.SeriesKind(ref)
	require.True(t, ok)
	require.Equal(t, observer.UNSET, kind)
	require.EqualValues(t, 40, s.PointCountUpTo(ref, 100))
	e.Advance(100)
	e.Advance(101)
	require.Contains(t, replacement.series, ref)
	require.NotEmpty(t, stablePipelineInnerScanMW(replacement).series)
}

func BenchmarkDefaultMetricPipelineLinear(b *testing.B) {
	for _, numSeries := range []int{5, 200, 2000} {
		b.Run(fmt.Sprintf("series=%d", numSeries), func(b *testing.B) {
			s := newTimeSeriesStorage()
			p, err := newDefaultMetricPipeline(nil, enabledLinearPipelineConfig(), nil, true)
			require.NoError(b, err)
			add := func(ts int64) {
				for series := 1; series <= numSeries; series++ {
					s.AddWithKeyAndHostComposite("work", fmt.Sprintf("metric_%d", series), "",
						100+0.1*float64(ts), ts, tagset.CompositeTags{}, uint64(series), metrics.GaugeType)
				}
			}
			for ts := int64(1); ts <= 120; ts++ {
				add(ts)
				p.Detect(s, ts, observer.DetectionFilter{})
				p.advanceKinds(s, ts)
			}
			scanmw := linearPipelineInnerScanMW(p)
			require.Len(b, scanmw.series, numSeries)
			require.True(b, scanmw.Ready())
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				now := int64(121 + i)
				b.StopTimer()
				add(now)
				b.StartTimer()
				p.Detect(s, now, observer.DetectionFilter{})
				p.advanceKinds(s, now)
			}
		})
	}
}

func BenchmarkMetricPipeline(b *testing.B) {
	for _, numSeries := range []int{5, 200, 2000} {
		for _, mode := range []string{"fresh_data", "unchanged_data"} {
			b.Run(fmt.Sprintf("series=%d/%s", numSeries, mode), func(b *testing.B) {
				s := newDetectorTestStorage()
				for series := 1; series <= numSeries; series++ {
					addPipelineValues(s, uint64(series), 1, 30, 100)
				}
				p := newScanMWPipeline(b, DefaultScanMWConfig())
				p.advanceKinds(s, 30)
				now := int64(30)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if mode == "fresh_data" {
						b.StopTimer()
						now++
						for series := 1; series <= numSeries; series++ {
							addPipelineValues(s, uint64(series), now, now, 100)
						}
						b.StartTimer()
					}
					p.Detect(s, now, observer.DetectionFilter{})
					p.advanceKinds(s, now)
				}
				b.ReportMetric(float64(numSeries), "series/op")
			})
		}
	}
}
func stablePipelineInnerScanMW(p *MetricPipeline) *ScanMWDetector {
	return p.registrations[0].detector.(*StablePipeline).detector.(*ScanMWDetector)
}

func TestMetricPipelineReusesEmptySelections(t *testing.T) {
	p, err := newDefaultMetricPipeline(nil, nil, nil, true)
	require.NoError(t, err)
	s := &filterTestStorage{timeSeriesStorage: newDetectorTestStorage()}
	addPipelinePoints(s.timeSeriesStorage, 1, 1, 40, metrics.GaugeType)
	p.Detect(s, 40, observer.DetectionFilter{})
	calls := s.listCalls
	require.Equal(t, len(p.registrations), calls)

	p.Detect(s, 40, observer.DetectionFilter{})
	require.Equal(t, calls, s.listCalls, "empty stable selection must be cached")

	addPipelinePoints(s.timeSeriesStorage, 2, 1, 40, metrics.CountType)
	p.Detect(s, 40, observer.DetectionFilter{})
	require.Equal(t, calls+len(p.registrations), s.listCalls, "admission refreshes selections")
	calls = s.listCalls
	p.Detect(s, 40, observer.DetectionFilter{})
	require.Equal(t, calls, s.listCalls)
}

func TestMetricPipelineAutoTypeFilterAndSetDetectors(t *testing.T) {
	pipeline, err := newDefaultMetricPipeline(nil, nil, nil, true)
	require.NoError(t, err)
	filter, err := newDefaultMetricsFilterRules()
	require.NoError(t, err)
	storage := newTimeSeriesStorageWith(StorageConfig{MaxSeries: 1})

	eng, err := newEngine(engineConfig{
		storage: storage,
		detectors: []detectorRegistration{
			{detector: pipeline},
			{detector: NewLogFailureDetector()},
		},
		metricFilter: filter,
	})
	require.NoError(t, err)

	h := &handle{metricsCh: make(chan observation, 4), source: "dogstatsd", filter: filter}
	h.ObserveMetric(&metricObs{name: "cpu.user", value: 10, metricType: metrics.GaugeType, timestamp: 100}, 1)
	h.ObserveMetric(&metricObs{name: "req.latency", value: 99, metricType: metrics.HistogramType, timestamp: 100}, 2)
	require.Len(t, h.metricsCh, 1)

	eng.IngestMetric("dogstatsd", &metricObs{name: "cpu.user", value: 10, metricType: metrics.GaugeType, timestamp: 100, storageKey: 1})
	eng.IngestMetric("dogstatsd", &metricObs{name: "req.latency", value: 99, metricType: metrics.HistogramType, timestamp: 100, storageKey: 2})
	series := storage.ListSeries(observer.SeriesFilter{})
	require.Len(t, series, 1)
	require.Equal(t, "cpu.user", series[0].Name, "dropped metric types must not evict valid series")
	require.True(t, eng.isMetricTypeAllowed(metrics.CountType), "LogFailureDetector keeps CountType allowed")

	// Gauge-only pipeline plus LogFailureDetector exercises hasLogFailure adding CountType.
	gaugeReg, _ := newPipelineStub(observer.STABLE, "scanmw")
	gaugeReg.metricAggregations = map[metrics.MetricType]observer.Aggregate{metrics.GaugeType: observer.AggregateAverage}
	gaugePipeline, err := newMetricPipeline([]pipelineRegistration{gaugeReg}, NewMetricKindMatcher(DefaultMetricKindMatcherConfig()))
	require.NoError(t, err)
	eng.SetDetectors([]detectorRegistration{
		{detector: gaugePipeline},
		{detector: NewLogFailureDetector()},
	})
	require.True(t, eng.isMetricTypeAllowed(metrics.GaugeType))
	require.True(t, eng.isMetricTypeAllowed(metrics.CountType))
	require.False(t, eng.isMetricTypeAllowed(metrics.CounterType))
	require.False(t, eng.isMetricTypeAllowed(metrics.HistogramType))

	// Switching to a legacy detector clears the pipeline allowlist.
	eng.SetDetectors([]detectorRegistration{{detector: &pipelineStubDetector{name: "legacy"}}})
	require.True(t, eng.isMetricTypeAllowed(metrics.HistogramType))
	require.True(t, eng.isMetricTypeAllowed(observer.UnknownType))
	h.ObserveMetric(&metricObs{name: "req.latency", value: 99, metricType: metrics.HistogramType, timestamp: 101}, 2)
	require.Len(t, h.metricsCh, 2)

	// Verify concurrent SetDetectors and handle checks are race-free.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			if i%2 == 0 {
				eng.SetDetectors([]detectorRegistration{{detector: pipeline}})
			} else {
				eng.SetDetectors([]detectorRegistration{{detector: &pipelineStubDetector{name: "legacy"}}})
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			_ = filter.isMetricTypeAllowed(metrics.HistogramType)
			_ = eng.isMetricTypeAllowed(metrics.GaugeType)
		}
	}()
	wg.Wait()
}
