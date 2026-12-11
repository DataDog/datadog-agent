// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"fmt"
	"math"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	reporterdef "github.com/DataDog/datadog-agent/comp/anomalydetection/reporter/def"
)

// collectingSink collects all events for test assertions.
type collectingSink struct {
	mu     sync.Mutex
	events []engineEvent
}

func (s *collectingSink) onEngineEvent(evt engineEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, evt)
}

func (s *collectingSink) getEvents() []engineEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make([]engineEvent, len(s.events))
	copy(result, s.events)
	return result
}

func (s *collectingSink) eventsOfKind(kind engineEventKind) []engineEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []engineEvent
	for _, evt := range s.events {
		if evt.kind == kind {
			result = append(result, evt)
		}
	}
	return result
}

func TestSubscribeAndUnsubscribe(t *testing.T) {
	e := mustNewEngine(engineConfig{storage: newTimeSeriesStorage()})

	sink := &collectingSink{}
	unsub := e.Subscribe(sink)

	// Emit an event manually to verify delivery.
	e.emit(engineEvent{kind: eventAdvanceCompleted, timestamp: 100})

	events := sink.getEvents()
	assert.Len(t, events, 1)
	assert.Equal(t, eventAdvanceCompleted, events[0].kind)

	// Unsubscribe and verify no more delivery.
	unsub()
	e.emit(engineEvent{kind: eventAdvanceCompleted, timestamp: 200})

	events = sink.getEvents()
	assert.Len(t, events, 1, "should not receive events after unsubscribe")
}

func TestMultipleSinksReceiveEvents(t *testing.T) {
	e := mustNewEngine(engineConfig{storage: newTimeSeriesStorage()})

	sink1 := &collectingSink{}
	sink2 := &collectingSink{}
	e.Subscribe(sink1)
	e.Subscribe(sink2)

	e.emit(engineEvent{kind: eventAnomalyCreated, timestamp: 50})

	assert.Len(t, sink1.getEvents(), 1)
	assert.Len(t, sink2.getEvents(), 1)
}

func TestUnsubscribeOnlyAffectsTargetSink(t *testing.T) {
	e := mustNewEngine(engineConfig{storage: newTimeSeriesStorage()})

	sink1 := &collectingSink{}
	sink2 := &collectingSink{}
	unsub1 := e.Subscribe(sink1)
	e.Subscribe(sink2)

	// Unsubscribe sink1 only.
	unsub1()

	e.emit(engineEvent{kind: eventAdvanceCompleted, timestamp: 100})

	assert.Len(t, sink1.getEvents(), 0, "sink1 should not receive events after unsubscribe")
	assert.Len(t, sink2.getEvents(), 1, "sink2 should still receive events")
}

// anomalyDetector produces anomalies on Detect for testing event emission.
type anomalyDetector struct {
	name      string
	anomalies []observerdef.Anomaly
}

func (d *anomalyDetector) Name() string { return d.name }
func (*anomalyDetector) Ready() bool    { return true }
func (d *anomalyDetector) Detect(_ observerdef.StorageReader, _ int64, _ observerdef.DetectionFilter) observerdef.DetectionResult {
	return observerdef.DetectionResult{
		Anomalies: d.anomalies,
	}
}

type stubExtractor struct {
	name       string
	resetCount int
}

func (e *stubExtractor) Name() string { return e.name }

func (e *stubExtractor) ProcessLog(_ observerdef.LogView) observerdef.LogMetricsExtractorOutput {
	return observerdef.LogMetricsExtractorOutput{}
}

func (e *stubExtractor) Reset() {
	e.resetCount++
}

type resettableDetector struct {
	name       string
	resetCount int
}

func (d *resettableDetector) Name() string { return d.name }
func (*resettableDetector) Ready() bool    { return true }
func (d *resettableDetector) Detect(_ observerdef.StorageReader, _ int64, _ observerdef.DetectionFilter) observerdef.DetectionResult {
	return observerdef.DetectionResult{}
}
func (d *resettableDetector) Reset() { d.resetCount++ }

type resettableCorrelator struct {
	name       string
	resetCount int
}

func (c *resettableCorrelator) Name() string                                 { return c.name }
func (c *resettableCorrelator) ProcessAnomaly(_ observerdef.Anomaly)         {}
func (c *resettableCorrelator) Advance(_ int64)                              {}
func (c *resettableCorrelator) PendingEvents() []observerdef.CorrelatorEvent { return nil }
func (c *resettableCorrelator) ActiveCorrelations() []observerdef.ActiveCorrelation {
	return nil
}
func (c *resettableCorrelator) Reset() { c.resetCount++ }

type emitOnSeriesDetector struct {
	name string
}

func (d *emitOnSeriesDetector) Name() string { return d.name }
func (*emitOnSeriesDetector) Ready() bool    { return true }

func (d *emitOnSeriesDetector) Detect(series observerdef.Series) observerdef.DetectionResult {
	if len(series.Points) == 0 {
		return observerdef.DetectionResult{}
	}
	return observerdef.DetectionResult{
		Anomalies: []observerdef.Anomaly{{
			Timestamp: series.Points[len(series.Points)-1].Timestamp,
		}},
	}
}

func TestAdvanceEmitsAdvanceCompletedEvent(t *testing.T) {
	e := mustNewEngine(engineConfig{
		storage:   newTimeSeriesStorage(),
		detectors: []detectorRegistration{{detector: &mockDetector{name: "noop"}}},
	})

	sink := &collectingSink{}
	e.Subscribe(sink)

	e.Advance(100)

	advances := sink.eventsOfKind(eventAdvanceCompleted)
	require.Len(t, advances, 1)
	assert.Equal(t, int64(100), advances[0].timestamp)
	assert.NotNil(t, advances[0].advanceCompleted)
	assert.Equal(t, int64(100), advances[0].advanceCompleted.advancedToSec)
	assert.Equal(t, 0, advances[0].advanceCompleted.anomalyCount)
}

func TestAdvanceEmitsAnomalyCreatedEvents(t *testing.T) {
	anomalies := []observerdef.Anomaly{
		{Source: observerdef.SeriesDescriptor{Name: "cpu", Aggregate: observerdef.AggregateAverage}, SourceRef: &observerdef.QueryHandle{Ref: 1, Aggregate: observerdef.AggregateAverage}, DetectorName: "test", Timestamp: 99},
		{Source: observerdef.SeriesDescriptor{Name: "mem", Aggregate: observerdef.AggregateAverage}, SourceRef: &observerdef.QueryHandle{Ref: 2, Aggregate: observerdef.AggregateAverage}, DetectorName: "test", Timestamp: 99},
	}

	e := mustNewEngine(engineConfig{
		storage:   newTimeSeriesStorage(),
		detectors: []detectorRegistration{{detector: &anomalyDetector{name: "test", anomalies: anomalies}}},
	})

	sink := &collectingSink{}
	e.Subscribe(sink)

	e.Advance(100)

	anomalyEvents := sink.eventsOfKind(eventAnomalyCreated)
	assert.Len(t, anomalyEvents, 2)
	assert.Equal(t, "cpu:avg", anomalyEvents[0].anomalyCreated.anomaly.Source.String())
	assert.Equal(t, "mem:avg", anomalyEvents[1].anomalyCreated.anomaly.Source.String())
}

func TestAdvanceEnrichesAnomalyContextWithoutOverwritingEvidence(t *testing.T) {
	ctx := &observerdef.MetricContext{
		Pattern: "error <*> timeout",
		Example: "very long example line that should still be attached as context",
		Source:  "log_metrics_extractor",
	}
	storage := newTimeSeriesStorage()
	// Add a series and store context on it via SetContext.
	addRes := storage.Add("log_metrics_extractor", "log.pattern.abc.count", 1.0, 1, []string{"observer_source:source-a", "service:api"})
	storage.SetContext(addRes.Ref, *ctx)

	anomalies := []observerdef.Anomaly{{
		Source: observerdef.SeriesDescriptor{
			Namespace: "log_metrics_extractor",
			Name:      "log.pattern.abc.count",
			Tags:      testCompositeTags([]string{"observer_source:source-a", "service:api"}),
			Aggregate: observerdef.AggregateCount,
		},
		SourceRef:    &observerdef.QueryHandle{Ref: addRes.Ref, Aggregate: observerdef.AggregateCount},
		DetectorName: "test",
		DebugInfo:    &observerdef.AnomalyDebugInfo{CurrentValue: 7},
		Timestamp:    99,
	}}
	e := mustNewEngine(engineConfig{
		storage:   storage,
		detectors: []detectorRegistration{{detector: &anomalyDetector{name: "test", anomalies: anomalies}}},
	})

	sink := &collectingSink{}
	e.Subscribe(sink)
	e.Advance(100)

	anomalyEvents := sink.eventsOfKind(eventAnomalyCreated)
	require.Len(t, anomalyEvents, 1)
	got := anomalyEvents[0].anomalyCreated.anomaly
	require.NotNil(t, got.DebugInfo)
	assert.Equal(t, float64(7), got.DebugInfo.CurrentValue)
	require.NotNil(t, got.Context)
	assert.Equal(t, "error <*> timeout", got.Context.Pattern)
	assert.Equal(t, "log_metrics_extractor", got.Context.Source)
	assert.Contains(t, got.Context.Example, "very long example line")

	storage.SetContext(addRes.Ref, observerdef.MetricContext{Pattern: "later", Example: "later log"})
	assert.Equal(t, "error <*> timeout", got.Context.Pattern, "an emitted anomaly must keep its context snapshot")
	assert.Contains(t, got.Context.Example, "very long example line")
}

func TestSetExtractorsDoesNotClearStoredContext(t *testing.T) {
	first := &stubExtractor{name: "first"}
	second := &stubExtractor{name: "second"}
	storage := newTimeSeriesStorage()
	addRes := storage.Add("second", "metric", 1.0, 1, []string{"service:api"})
	// Store context directly on the series.
	storage.SetContext(addRes.Ref, observerdef.MetricContext{Pattern: "p2", Example: "e2", Source: "second"})

	anomaly := observerdef.Anomaly{
		Source:    observerdef.SeriesDescriptor{Namespace: "second", Name: "metric", Tags: testCompositeTags([]string{"service:api"})},
		SourceRef: &observerdef.QueryHandle{Ref: addRes.Ref, Aggregate: observerdef.AggregateAverage},
		Timestamp: 1,
	}
	e := mustNewEngine(engineConfig{
		storage:    storage,
		extractors: []observerdef.LogMetricsExtractor{first},
		detectors:  []detectorRegistration{{detector: &anomalyDetector{name: "test", anomalies: []observerdef.Anomaly{anomaly}}}},
	})

	// Switching extractors must not clear stored series context.
	require.NoError(t, e.SetExtractors([]observerdef.LogMetricsExtractor{second}))
	result := e.Advance(2)
	require.Len(t, result.anomalies, 1)
	require.NotNil(t, result.anomalies[0].Context)
	assert.Equal(t, "second", result.anomalies[0].Context.Source)
}

func TestEnrichAnomalyWithRealLogPatternExtractorUsesStoredSeriesTags(t *testing.T) {
	extractor := NewLogPatternExtractor(DefaultLogPatternExtractorConfig())
	extractor.config.MinClusterSizeBeforeEmit = 1
	e := mustNewEngine(engineConfig{
		storage:    newTimeSeriesStorage(),
		extractors: []observerdef.LogMetricsExtractor{extractor},
	})

	_ = e.IngestLog("source-a", &logObs{
		content:     "GET /users/123 returned 500",
		status:      "warn",
		tags:        []string{"service:api"},
		timestampMs: 1_000,
	})
	// Second log in the same sub-clusterer so patterns merge and produce a wildcard.
	_ = e.IngestLog("source-a", &logObs{
		content:     "GET /users/456 returned 500",
		status:      "warn",
		tags:        []string{"service:api"},
		timestampMs: 1_500,
	})
	_ = e.IngestLog("source-b", &logObs{
		content:     "GET /users/456 returned 500",
		status:      "warn",
		tags:        []string{"service:worker"},
		timestampMs: 2_000,
	})

	var anomaly observerdef.Anomaly
	for _, meta := range e.storage.ListSeries(observerdef.SeriesFilter{Namespace: extractor.Name()}) {
		if meta.Tags.Len() == 2 && meta.Tags.Find(func(tag string) bool { return tag == "observer_source:source-a" }) && meta.Tags.Find(func(tag string) bool { return tag == "service:api" }) {
			anomaly = observerdef.Anomaly{
				Source: observerdef.SeriesDescriptor{
					Namespace: extractor.Name(),
					Name:      meta.Name,
					Tags:      meta.Tags,
				},
				SourceRef: &observerdef.QueryHandle{Ref: meta.Ref, Aggregate: observerdef.AggregateCount},
			}
			break
		}
	}
	require.NotEmpty(t, anomaly.Source.Name)

	e.enrichAnomaly(&anomaly)
	require.NotNil(t, anomaly.Context)
	assert.Equal(t, "log_pattern_extractor", anomaly.Context.Source)
	// Context carries the most-recently-emitted example for the series (SetContext overwrites).
	// After two source-a logs merge into a wildcard cluster, the example is from the second log.
	assert.NotEmpty(t, anomaly.Context.Example)
	assert.Contains(t, anomaly.Context.Pattern, "*")
}

func TestAdvance_LogMetricAnomalyIsEnrichedViaMatchingSeriesIdentity(t *testing.T) {
	extractor := NewLogMetricsExtractor(LogMetricsExtractorConfig{MinClusterSizeBeforeEmit: 1})
	detector := newSeriesDetectorAdapter(&emitOnSeriesDetector{name: "test_series_detector"})
	e := mustNewEngine(engineConfig{
		storage:    newTimeSeriesStorage(),
		extractors: []observerdef.LogMetricsExtractor{extractor},
		detectors:  []detectorRegistration{{detector: detector, filter: observerdef.DetectionFilter{Aggregations: []observerdef.Aggregate{observerdef.AggregateCount}}}},
	})

	e.IngestLog("source-a", &logObs{
		content:     "GET /users/123 returned 500",
		tags:        []string{"service:api"},
		timestampMs: 1_000,
	})

	result := e.Advance(1)
	require.Len(t, result.anomalies, 1)

	anomaly := result.anomalies[0]
	assert.Equal(t, "log_metrics_extractor", anomaly.Source.Namespace)
	assert.Equal(t, observerdef.AggregateCount, anomaly.Source.Aggregate)
	assert.Contains(t, anomaly.Source.Name, "log.pattern.")
	assert.True(t, anomaly.Source.Tags.Find(func(tag string) bool { return tag == "observer_source:source-a" }))
	assert.True(t, anomaly.Source.Tags.Find(func(tag string) bool { return tag == "service:api" }))
	require.NotNil(t, anomaly.SourceRef)
	assert.Equal(t, observerdef.AggregateCount, anomaly.SourceRef.Aggregate)

	require.NotNil(t, anomaly.Context)
	assert.Equal(t, "log_metrics_extractor", anomaly.Context.Source)
	assert.Equal(t, "GET /users/123 returned 500", anomaly.Context.Example)
	assert.NotEmpty(t, anomaly.Context.Pattern)
}

func TestNewEngineRejectsDuplicateExtractorNames(t *testing.T) {
	first := &stubExtractor{name: "dup"}
	second := &stubExtractor{name: "dup"}

	_, err := newEngine(engineConfig{
		storage:    newTimeSeriesStorage(),
		extractors: []observerdef.LogMetricsExtractor{first, second},
	})
	require.EqualError(t, err, `duplicate log extractor name: "dup"`)
}

func TestSetExtractorsRejectsDuplicateExtractorNames(t *testing.T) {
	e := mustNewEngine(engineConfig{storage: newTimeSeriesStorage()})
	first := &stubExtractor{name: "dup"}
	second := &stubExtractor{name: "dup"}

	err := e.SetExtractors([]observerdef.LogMetricsExtractor{first, second})
	require.EqualError(t, err, `duplicate log extractor name: "dup"`)
}

func TestTruncatePreservesUTF8RuneBoundaries(t *testing.T) {
	got := truncate("hello世界", 6)
	assert.Equal(t, "hello世...", got)
	assert.True(t, utf8.ValidString(got))
}

func TestAdvanceEmitsCorrelationUpdatedEvents(t *testing.T) {
	e := mustNewEngine(engineConfig{
		storage:     newTimeSeriesStorage(),
		correlators: []observerdef.Correlator{&mockCorrelator{name: "time_cluster"}},
	})

	sink := &collectingSink{}
	e.Subscribe(sink)

	e.Advance(100)

	corrEvents := sink.eventsOfKind(eventCorrelationUpdated)
	require.Len(t, corrEvents, 1)
	assert.Equal(t, "time_cluster", corrEvents[0].correlationUpdated.correlatorName)
}

func TestAdvanceWithReasonPreservesReason(t *testing.T) {
	e := mustNewEngine(engineConfig{storage: newTimeSeriesStorage()})

	sink := &collectingSink{}
	e.Subscribe(sink)

	e.advanceWithReason(100, advanceReasonInputDriven)

	advances := sink.eventsOfKind(eventAdvanceCompleted)
	require.Len(t, advances, 1)
	assert.Equal(t, advanceReasonInputDriven, advances[0].advanceCompleted.reason)
}

func TestNoEventOnSkippedAdvance(t *testing.T) {
	e := mustNewEngine(engineConfig{storage: newTimeSeriesStorage()})
	e.Advance(100) // advance first without sink

	sink := &collectingSink{}
	e.Subscribe(sink)

	// Advancing to same or earlier time should be a no-op.
	e.Advance(100)
	e.Advance(50)

	assert.Len(t, sink.getEvents(), 0, "no events should be emitted for skipped advances")
}

func TestAdvanceSamplesFreshSeries(t *testing.T) {
	e := mustNewEngine(engineConfig{storage: newTimeSeriesStorage()})
	e.storage.Add("check", "updated", 1, 10, nil)
	e.storage.Add("check", "other", 1, 10, nil)
	e.storage.Add(observerdef.TelemetryNamespace, "internal", 1, 10, nil)

	e.advanceWithReason(10, advanceReasonInputDriven)

	require.Equal(t, uint64(2), e.pendingFreshSeries.Load())
	require.Equal(t, int64(10), e.lastFreshnessSampleCutoff)

	// A skipped advance contributes no additional sample.
	e.advanceWithReason(10, advanceReasonInputDriven)
	require.Equal(t, uint64(2), e.pendingFreshSeries.Load())

	e.Reset()
	require.Equal(t, uint64(0), e.pendingFreshSeries.Load())
	require.Equal(t, int64(math.MinInt64), e.lastFreshnessSampleCutoff)
}

func TestAdvanceFreshnessIgnoresBucketsBeyondCutoff(t *testing.T) {
	e := mustNewEngine(engineConfig{storage: newTimeSeriesStorage()})
	e.storage.Add("check", "ahead", 1, 100, nil)

	// The bucket is stored but not yet visible at the analysis cutoff.
	e.advanceWithReason(50, advanceReasonInputDriven)
	require.Zero(t, e.pendingFreshSeries.Load())

	// It counts exactly once, on the advance that reaches it.
	e.advanceWithReason(100, advanceReasonInputDriven)
	require.Equal(t, uint64(1), e.pendingFreshSeries.Load())

	e.advanceWithReason(150, advanceReasonInputDriven)
	require.Equal(t, uint64(1), e.pendingFreshSeries.Load())
}

func TestFreshnessTracksSchedulerDrivenAdvances(t *testing.T) {
	e := mustNewEngine(engineConfig{storage: newTimeSeriesStorage()})
	ingest := func(name string, ts int64) {
		reqs := e.IngestMetric("workload", &metricObs{
			name: name, value: 1, timestamp: ts,
			storageKey: storageKeyForCompositeIdentity("workload", name, "", testCompositeTags(nil)),
		})
		for _, req := range reqs {
			e.advanceWithReason(req.upToSec, req.reason)
		}
	}

	// The point at second 10 advances analysis to 9 and is not yet visible.
	ingest("a", 10)
	require.Zero(t, e.pendingFreshSeries.Load())

	// A second series at second 11 advances to 10, making a's point fresh once.
	ingest("b", 11)
	require.Equal(t, uint64(1), e.pendingFreshSeries.Load())
}

func TestReplayStoredDataEmitsEventsViaScheduler(t *testing.T) {
	storage := newTimeSeriesStorage()
	// Add data at timestamps 10, 11, 12, 13.
	for sec := int64(10); sec <= 13; sec++ {
		storage.Add("ns", "cpu", 1.0, sec, nil)
	}

	e := mustNewEngine(engineConfig{storage: storage})

	sink := &collectingSink{}
	e.Subscribe(sink)

	e.ReplayStoredData()

	advances := sink.eventsOfKind(eventAdvanceCompleted)
	// currentBehaviorPolicy: observation at ts=10 -> advance to 9,
	// ts=11 -> advance to 10, ts=12 -> advance to 11, ts=13 -> advance to 12
	// onReplayEnd -> advance to 13 (latestDataTime)
	require.Len(t, advances, 5)
	assert.Equal(t, int64(9), advances[0].advanceCompleted.advancedToSec)
	assert.Equal(t, advanceReasonInputDriven, advances[0].advanceCompleted.reason)
	assert.Equal(t, int64(10), advances[1].advanceCompleted.advancedToSec)
	assert.Equal(t, int64(11), advances[2].advanceCompleted.advancedToSec)
	assert.Equal(t, int64(12), advances[3].advanceCompleted.advancedToSec)
	assert.Equal(t, int64(13), advances[4].advanceCompleted.advancedToSec)
	assert.Equal(t, advanceReasonReplayEnd, advances[4].advanceCompleted.reason)
}

func TestReplayWithLiveScheduleOnlyAdvancesAtLiveTimestamps(t *testing.T) {
	storage := newTimeSeriesStorage()
	// Add data at timestamps 10, 11, 12, 13, 14, 15.
	for sec := int64(10); sec <= 15; sec++ {
		storage.Add("ns", "cpu", 1.0, sec, nil)
	}

	e := mustNewEngine(engineConfig{storage: storage})

	sink := &collectingSink{}
	e.Subscribe(sink)

	// Live advanced only at timestamps 11 and 14.
	liveAdvanceTimes := []int64{11, 14}
	e.ReplayWithLiveSchedule(liveAdvanceTimes)

	advances := sink.eventsOfKind(eventAdvanceCompleted)
	// Should advance at 11, 14, then onReplayEnd flushes at 15 (latestDataTime).
	require.Len(t, advances, 3)
	assert.Equal(t, int64(11), advances[0].advanceCompleted.advancedToSec)
	assert.Equal(t, advanceReasonInputDriven, advances[0].advanceCompleted.reason)
	assert.Equal(t, int64(14), advances[1].advanceCompleted.advancedToSec)
	assert.Equal(t, advanceReasonInputDriven, advances[1].advanceCompleted.reason)
	assert.Equal(t, int64(15), advances[2].advanceCompleted.advancedToSec)
	assert.Equal(t, advanceReasonReplayEnd, advances[2].advanceCompleted.reason)
}

func TestReplayWithLiveScheduleSparseData(t *testing.T) {
	storage := newTimeSeriesStorage()
	// Sparse data: timestamps 100 and 105 only.
	storage.Add("ns", "cpu", 1.0, 100, nil)
	storage.Add("ns", "cpu", 2.0, 105, nil)

	e := mustNewEngine(engineConfig{storage: storage})

	sink := &collectingSink{}
	e.Subscribe(sink)

	// Live scheduler uses analyzeUpTo = dataTimeSec - 1, so live advance times
	// are 99 and 104 — neither exists in DataTimestamps().
	liveAdvanceTimes := []int64{99, 104}
	e.ReplayWithLiveSchedule(liveAdvanceTimes)

	advances := sink.eventsOfKind(eventAdvanceCompleted)
	// 99 triggers when data reaches ts=100 (100 >= 99).
	// 104 triggers when data reaches ts=105 (105 >= 104).
	// onReplayEnd flushes at 105.
	require.Len(t, advances, 3)
	assert.Equal(t, int64(99), advances[0].advanceCompleted.advancedToSec)
	assert.Equal(t, int64(104), advances[1].advanceCompleted.advancedToSec)
	assert.Equal(t, int64(105), advances[2].advanceCompleted.advancedToSec)
	assert.Equal(t, advanceReasonReplayEnd, advances[2].advanceCompleted.reason)
}

func TestReplayWithLiveScheduleNoMatchingTimestamps(t *testing.T) {
	storage := newTimeSeriesStorage()
	for sec := int64(10); sec <= 13; sec++ {
		storage.Add("ns", "cpu", 1.0, sec, nil)
	}

	e := mustNewEngine(engineConfig{storage: storage})

	sink := &collectingSink{}
	e.Subscribe(sink)

	// Live advanced at timestamps beyond all stored data.
	liveAdvanceTimes := []int64{99, 100}
	e.ReplayWithLiveSchedule(liveAdvanceTimes)

	advances := sink.eventsOfKind(eventAdvanceCompleted)
	// No live timestamps are reached by the data (max data ts=13 < 99).
	// onReplayEnd still flushes at latestDataTime (13).
	require.Len(t, advances, 1)
	assert.Equal(t, int64(13), advances[0].advanceCompleted.advancedToSec)
	assert.Equal(t, advanceReasonReplayEnd, advances[0].advanceCompleted.reason)
}

func TestEngineResetResetsDetectorsAndCorrelators(t *testing.T) {
	detector := &resettableDetector{name: "detector"}
	correlator := &resettableCorrelator{name: "correlator"}
	extractor := &stubExtractor{name: "extractor"}
	e := mustNewEngine(engineConfig{
		storage:     newTimeSeriesStorage(),
		detectors:   []detectorRegistration{{detector: detector}},
		correlators: []observerdef.Correlator{correlator},
		extractors:  []observerdef.LogMetricsExtractor{extractor},
	})

	e.Reset()

	assert.Equal(t, 1, detector.resetCount)
	assert.Equal(t, 1, correlator.resetCount)
	assert.Equal(t, 1, extractor.resetCount)
}

func TestReporterEventSink(t *testing.T) {
	reported := 0
	reporter := &countingReporter{count: &reported}

	sink := &reporterEventSink{
		reporters: []reporterdef.Reporter{reporter},
	}

	// advanceCompleted should trigger Report.
	sink.onEngineEvent(engineEvent{
		kind:             eventAdvanceCompleted,
		timestamp:        100,
		advanceCompleted: &advanceCompletedEvent{advancedToSec: 100},
	})
	assert.Equal(t, 1, reported)

	// anomalyCreated should NOT trigger Report.
	sink.onEngineEvent(engineEvent{
		kind:      eventAnomalyCreated,
		timestamp: 100,
		anomalyCreated: &anomalyCreatedEvent{
			anomaly: observerdef.Anomaly{Source: observerdef.SeriesDescriptor{Name: "cpu"}},
		},
	})
	assert.Equal(t, 1, reported, "anomaly events should not trigger reporter")
}

// countingReporter counts how many times Report is called.
type countingReporter struct {
	count *int
}

func (r *countingReporter) Name() string { return "counting" }
func (r *countingReporter) Report(_ reporterdef.ReportOutput) bool {
	*r.count++
	return true
}

func TestAdvanceRejectsAnomaliesWithoutSourceRef(t *testing.T) {
	storage := newTimeSeriesStorage()
	ref := storage.Add("ns", "cpu", 1, 100, nil).Ref
	valid := observerdef.Anomaly{
		Source:       observerdef.SeriesDescriptor{Namespace: "ns", Name: "cpu", Aggregate: observerdef.AggregateAverage},
		SourceRef:    &observerdef.QueryHandle{Ref: ref, Aggregate: observerdef.AggregateAverage},
		DetectorName: "test",
		Timestamp:    100,
	}
	invalid := valid
	invalid.SourceRef = nil
	invalid.Source.Name = "not.stored"
	correlator := &recordingCorrelator{}
	e := mustNewEngine(engineConfig{
		storage:             storage,
		detectors:           []detectorRegistration{{detector: &anomalyDetector{name: "test", anomalies: []observerdef.Anomaly{invalid, valid}}}},
		correlators:         []observerdef.Correlator{correlator},
		trackAnomalyHistory: true,
		baseline:            BaselineConfig{Enabled: true, DurationSec: 10},
	})
	sink := &collectingSink{}
	e.Subscribe(sink)

	e.Advance(100)
	assert.Equal(t, 1, e.baseline.detectors["test"].windowAnomalyCount)
	assert.Len(t, e.baseline.detectors["test"].pendingHashes, 1)
	e.Advance(110)

	assert.Equal(t, []observerdef.Anomaly{valid}, e.RawAnomalies())
	assert.Equal(t, []observerdef.Anomaly{valid}, correlator.received)
	assert.Len(t, sink.eventsOfKind(eventAnomalyCreated), 1)
}

func TestAnomalyDedupUsesSeriesRefAndAggregate(t *testing.T) {
	storage := newTimeSeriesStorage()
	first := storage.AddWithKeyAndHost("ns", "cpu", "host-a", 1, 100, nil, testStorageKeyForIdentity("ns", "cpu", "host-a", nil)).Ref
	second := storage.AddWithKeyAndHost("ns", "cpu", "host-b", 1, 100, nil, testStorageKeyForIdentity("ns", "cpu", "host-b", nil)).Ref
	e := mustNewEngine(engineConfig{storage: storage})
	anomaly := observerdef.Anomaly{
		Source:       observerdef.SeriesDescriptor{Namespace: "ns", Name: "cpu"},
		SourceRef:    &observerdef.QueryHandle{Ref: first, Aggregate: observerdef.AggregateAverage},
		DetectorName: "test",
		Timestamp:    100,
	}
	require.True(t, e.acceptAnomaly(anomaly))
	assert.False(t, e.acceptAnomaly(anomaly))

	// Display fields do not change the identity of an existing storage handle.
	anomaly.Source.Name = "display alias"
	assert.False(t, e.acceptAnomaly(anomaly))
	anomaly.SourceRef = &observerdef.QueryHandle{Ref: first, Aggregate: observerdef.AggregateSum}
	assert.True(t, e.acceptAnomaly(anomaly), "aggregates of one series must not collide")
	anomaly.SourceRef = &observerdef.QueryHandle{Ref: second, Aggregate: observerdef.AggregateAverage}
	assert.True(t, e.acceptAnomaly(anomaly), "different series must not collide")

	e.removeAnomalyDedupSourceRefs([]observerdef.SeriesRef{first})
	assert.Equal(t, 1, e.anomalyDeduper.live.Len(), "eviction must remove every aggregate of a series, including ref zero")
	assert.False(t, e.acceptAnomaly(anomaly), "evicting another series must retain this series' dedup state")
}

func TestAnomalyDedupKeyDistinguishesDetectors(t *testing.T) {
	anomalies := []observerdef.Anomaly{
		{Source: observerdef.SeriesDescriptor{Name: "cpu", Aggregate: observerdef.AggregateAverage}, SourceRef: &observerdef.QueryHandle{Ref: 1, Aggregate: observerdef.AggregateAverage}, DetectorName: "scanmw", Timestamp: 100},
		{Source: observerdef.SeriesDescriptor{Name: "cpu", Aggregate: observerdef.AggregateAverage}, SourceRef: &observerdef.QueryHandle{Ref: 1, Aggregate: observerdef.AggregateAverage}, DetectorName: "scanwelch", Timestamp: 100},
	}
	e := mustNewEngine(engineConfig{
		storage: newTimeSeriesStorage(), trackAnomalyHistory: true,
		detectors: []detectorRegistration{{detector: &anomalyDetector{name: "test_detector", anomalies: anomalies}}},
	})
	e.Advance(100)
	assert.Len(t, e.StateView().Anomalies(), 2, "different detectors on one source and timestamp must survive dedup")
}

func TestAnomalyFingerprintUsesSourceAndTime(t *testing.T) {
	base := observerdef.Anomaly{
		Source:       observerdef.SeriesDescriptor{Namespace: "ns", Name: "cpu", Aggregate: observerdef.AggregateAverage},
		DetectorName: "scanmw", Timestamp: 100,
	}
	assert.Equal(t, base.Source.Key()+"|100", anomalyFingerprint(base))
	otherAggregate := base
	otherAggregate.Source.Aggregate = observerdef.AggregateCount
	assert.NotEqual(t, anomalyFingerprint(base), anomalyFingerprint(otherAggregate))
	otherTime := base
	otherTime.Timestamp++
	assert.NotEqual(t, anomalyFingerprint(base), anomalyFingerprint(otherTime))
}

func TestLogDerivedAnomaliesWithDifferentSourcesDoNotCollide(t *testing.T) {
	anomalies := []observerdef.Anomaly{
		{Source: observerdef.SeriesDescriptor{Namespace: "log_pattern_extractor", Name: "pattern.a.count", Aggregate: observerdef.AggregateCount}, SourceRef: &observerdef.QueryHandle{Ref: 1, Aggregate: observerdef.AggregateCount}, DetectorName: "log_detector", Timestamp: 100},
		{Source: observerdef.SeriesDescriptor{Namespace: "log_pattern_extractor", Name: "pattern.b.count", Aggregate: observerdef.AggregateCount}, SourceRef: &observerdef.QueryHandle{Ref: 2, Aggregate: observerdef.AggregateCount}, DetectorName: "log_detector", Timestamp: 100},
	}
	e := mustNewEngine(engineConfig{
		storage: newTimeSeriesStorage(), trackAnomalyHistory: true,
		detectors: []detectorRegistration{{detector: &anomalyDetector{name: "log_detector", anomalies: anomalies}}},
	})
	e.Advance(100)
	assert.Len(t, e.StateView().Anomalies(), 2, "different log-derived sources must survive dedup")
}

func TestAnomalyDedupIsConsistentAcrossHistoryAndEvents(t *testing.T) {
	// Two identical anomalies share one dedup key, so history and event consumers
	// should each observe exactly one accepted anomaly.
	anomalies := []observerdef.Anomaly{
		{
			Source:       observerdef.SeriesDescriptor{Name: "cpu", Aggregate: observerdef.AggregateAverage},
			SourceRef:    &observerdef.QueryHandle{Ref: 1, Aggregate: observerdef.AggregateAverage},
			DetectorName: "test_detector",
			Timestamp:    100,
		},
		{
			Source:       observerdef.SeriesDescriptor{Name: "cpu", Aggregate: observerdef.AggregateAverage},
			SourceRef:    &observerdef.QueryHandle{Ref: 1, Aggregate: observerdef.AggregateAverage},
			DetectorName: "test_detector",
			Timestamp:    100,
		},
	}

	e := mustNewEngine(engineConfig{
		storage:             newTimeSeriesStorage(),
		trackAnomalyHistory: true,
		detectors:           []detectorRegistration{{detector: &anomalyDetector{name: "test_detector", anomalies: anomalies}}},
	})

	sink := &collectingSink{}
	e.Subscribe(sink)

	e.Advance(100)

	sv := e.StateView()
	rawCount := len(sv.Anomalies())
	eventCount := len(sink.eventsOfKind(eventAnomalyCreated))

	assert.Equal(t, rawCount, eventCount,
		"anomalyCreated event count (%d) should match rawAnomalies count (%d); "+
			"mismatch means events/reporters see duplicates that rawAnomalies filtered out",
		eventCount, rawCount)
}

func TestReplayUniqueAnomalySourcesAreBounded(t *testing.T) {
	storage := newTimeSeriesStorage()

	// Use a custom detector that generates a unique source on each Detect call.
	det := &dynamicAnomalyDetector{prefix: "metric_"}

	e := mustNewEngine(engineConfig{
		storage:             storage,
		detectors:           []detectorRegistration{{detector: det}},
		trackAnomalyHistory: true,
	})

	// Generate 1000 unique anomaly sources across many advance cycles.
	for i := 0; i < 1000; i++ {
		det.currentIndex = i
		e.Advance(int64(i + 1))
	}

	sourceCount := e.UniqueAnomalySourceCount()
	t.Logf("uniqueAnomalySources size after 1000 unique anomalies: %d", sourceCount)

	assert.LessOrEqual(t, sourceCount, 500,
		"uniqueAnomalySources has %d entries after 1000 anomalies; "+
			"expected bounded growth but map grows without eviction", sourceCount)
}

func TestFindingM4_UnboundedGrowthOfAccumulatedCorrelations(t *testing.T) {
	storage := newTimeSeriesStorage()

	// A correlator that produces unique patterns on each Advance.
	corr := &dynamicCorrelator{prefix: "pattern_"}

	e := mustNewEngine(engineConfig{
		storage:     storage,
		correlators: []observerdef.Correlator{corr},
	})

	for i := 0; i < 1000; i++ {
		corr.currentIndex = i
		e.Advance(int64(i + 1))
	}

	corrCount := len(e.AccumulatedCorrelations())
	t.Logf("accumulatedCorrelations size after 1000 unique patterns: %d", corrCount)

	assert.LessOrEqual(t, corrCount, 500,
		"accumulatedCorrelations has %d entries after 1000 unique patterns; "+
			"expected bounded growth but map grows without eviction", corrCount)
}

func TestFindingM9_SetDetectorsRace(_ *testing.T) {
	// SetDetectors replaces engine slices without a lock.
	// Running concurrently with Advance should trigger the race detector.

	storage := newTimeSeriesStorage()
	storage.Add("ns", "cpu", 1.0, 1, nil)

	e := mustNewEngine(engineConfig{
		storage:   storage,
		detectors: []detectorRegistration{{detector: &mockDetector{name: "initial"}}},
	})

	var wg sync.WaitGroup
	wg.Add(2)

	// Goroutine A: Advance in a loop
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			e.Advance(int64(i + 2))
		}
	}()

	// Goroutine B: SetDetectors in a loop
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			e.SetDetectors([]detectorRegistration{{detector: &mockDetector{name: fmt.Sprintf("det_%d", i)}}})
		}
	}()

	wg.Wait()
}

func TestFindingM9_SetCorrelatorsRace(_ *testing.T) {
	storage := newTimeSeriesStorage()
	storage.Add("ns", "cpu", 1.0, 1, nil)

	e := mustNewEngine(engineConfig{
		storage:     storage,
		correlators: []observerdef.Correlator{&mockCorrelator{name: "initial"}},
	})

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			e.Advance(int64(i + 2))
		}
	}()

	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			e.SetCorrelators([]observerdef.Correlator{
				&mockCorrelator{name: fmt.Sprintf("corr_%d", i)},
			})
		}
	}()

	wg.Wait()
}

func TestFindingM10_ResetRace(_ *testing.T) {
	storage := newTimeSeriesStorage()
	storage.Add("ns", "cpu", 1.0, 1, nil)

	det := &resettableDetector{name: "det"}
	corr := &resettableCorrelator{name: "corr"}

	e := mustNewEngine(engineConfig{
		storage:     storage,
		detectors:   []detectorRegistration{{detector: det}},
		correlators: []observerdef.Correlator{corr},
	})

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			e.Advance(int64(i + 2))
		}
	}()

	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			e.Reset()
		}
	}()

	wg.Wait()
}

func TestIngestLogCopiesMetricTagsBeforeInjectingObserverSource(t *testing.T) {
	storage := newTimeSeriesStorage()
	e := mustNewEngine(engineConfig{
		storage:    storage,
		extractors: []observerdef.LogMetricsExtractor{&sharedTagsExtractor{}},
	})

	_ = e.IngestLog("source-a", &logObs{
		content:     "hello",
		tags:        []string{"env:test"},
		timestampMs: 1000,
	})

	seriesA := storage.GetSeries("shared_tags_extractor", "metric.a", []string{"env:test", "observer_source:source-a"}, AggregateAverage)
	require.NotNil(t, seriesA)

	seriesB := storage.GetSeries("shared_tags_extractor", "metric.b", []string{"env:test", "observer_source:source-a"}, AggregateAverage)
	require.NotNil(t, seriesB)

}

// Same names deliberately guard against name-based filter lookup.
type filterRecordingDetector struct{ filters []observerdef.DetectionFilter }

func (*filterRecordingDetector) Name() string { return "shared_name" }
func (*filterRecordingDetector) Ready() bool  { return false }
func (d *filterRecordingDetector) Detect(_ observerdef.StorageReader, _ int64, filter observerdef.DetectionFilter) observerdef.DetectionResult {
	d.filters = append(d.filters, filter)
	return observerdef.DetectionResult{}
}

func TestEngineDetectorRegistrationFilters(t *testing.T) {
	first, second := &filterRecordingDetector{}, &filterRecordingDetector{}
	firstFilter := observerdef.DetectionFilter{Aggregations: []observerdef.Aggregate{observerdef.AggregateAverage}}
	secondFilter := observerdef.DetectionFilter{Aggregations: []observerdef.Aggregate{observerdef.AggregateCount}}
	detectors := []detectorRegistration{
		{detector: first, filter: firstFilter},
		{detector: second, filter: secondFilter},
	}
	e := mustNewEngine(engineConfig{storage: newTimeSeriesStorage(), detectors: detectors})
	e.Advance(1)
	require.Equal(t, []observerdef.DetectionFilter{firstFilter}, first.filters)
	require.Equal(t, []observerdef.DetectionFilter{secondFilter}, second.filters)
	e.SetDetectors(detectors[1:])
	e.Advance(2)
	require.Len(t, first.filters, 1)
	require.Equal(t, []observerdef.DetectionFilter{secondFilter, secondFilter}, second.filters)
}

type firstSeriesAnomalyDetector struct {
	emitted bool
}

func (*firstSeriesAnomalyDetector) Name() string { return "first_series_anomaly" }
func (*firstSeriesAnomalyDetector) Ready() bool  { return true }
func (d *firstSeriesAnomalyDetector) Detect(storage observerdef.StorageReader, dataTime int64, _ observerdef.DetectionFilter) observerdef.DetectionResult {
	if d.emitted {
		return observerdef.DetectionResult{}
	}
	seriesList := storage.ListSeries(observerdef.WorkloadSeriesFilter())
	if len(seriesList) == 0 {
		return observerdef.DetectionResult{}
	}
	d.emitted = true
	meta := seriesList[0]
	return observerdef.DetectionResult{
		Anomalies: []observerdef.Anomaly{{
			Source: observerdef.SeriesDescriptor{
				Namespace: meta.Namespace,
				Name:      meta.Name,
				Host:      meta.Host,
				Tags:      meta.Tags,
				Aggregate: observerdef.AggregateAverage,
			},
			SourceRef:    &observerdef.QueryHandle{Ref: meta.Ref, Aggregate: observerdef.AggregateAverage},
			DetectorName: d.Name(),
			Timestamp:    dataTime,
		}},
	}
}

func TestIngestLogPreservesServiceOnEmittedAnomalyContext(t *testing.T) {
	cfg := DefaultLogMetricsExtractorConfig()
	cfg.MinClusterSizeBeforeEmit = 1
	e := mustNewEngine(engineConfig{
		storage:    newTimeSeriesStorage(),
		extractors: []observerdef.LogMetricsExtractor{NewLogMetricsExtractor(cfg)},
		detectors:  []detectorRegistration{{detector: &firstSeriesAnomalyDetector{}}},
	})

	e.IngestLog("logs", &logObs{
		source:      "containerd",
		service:     "checkout",
		content:     "request failed with 500",
		timestampMs: 1_000,
	})
	result := e.Advance(5)
	require.Len(t, result.anomalies, 1)
	require.NotNil(t, result.anomalies[0].Context)
	assert.Equal(t, "checkout", result.anomalies[0].Context.Service)
}

func TestIngestLogSeparatesFixedNameMetricsAcrossOriginServices(t *testing.T) {
	for _, useBuckets := range []bool{false, true} {
		name := "direct_storage"
		bucketCfg := LogCountBucketConfig{}
		if useBuckets {
			name = "log_count_bucketizer"
			bucketCfg = LogCountBucketConfig{Enabled: true, BucketSeconds: 5, IdleTTLSeconds: 60}
		}
		t.Run(name, func(t *testing.T) {
			storage := newTimeSeriesStorage()
			lmeCfg := DefaultLogMetricsExtractorConfig()
			lmeCfg.MinClusterSizeBeforeEmit = 1
			e := mustNewEngine(engineConfig{
				storage: storage,
				extractors: []observerdef.LogMetricsExtractor{
					NewLogMetricsExtractor(lmeCfg),
					&ConnectionErrorExtractor{},
				},
				logCountBuckets: bucketCfg,
			})

			e.IngestLog("logs", &logObs{
				source:      "containerd",
				service:     "checkout",
				content:     `{"latency_ms":10,"msg":"connection refused"}`,
				timestampMs: 1_000,
			})
			e.IngestLog("logs", &logObs{
				source:      "containerd",
				service:     "payments",
				content:     `{"latency_ms":20,"msg":"connection refused"}`,
				timestampMs: 2_000,
			})
			e.Advance(6)

			jsonFields := storage.ListSeries(observerdef.SeriesFilter{
				Namespace:   LogMetricsExtractorName,
				NamePattern: "log.field.latency_ms",
			})
			require.Len(t, jsonFields, 2)

			connErrors := storage.ListSeries(observerdef.SeriesFilter{
				Namespace:   "connection_error_extractor",
				NamePattern: "connection.errors",
			})
			require.Len(t, connErrors, 2)

			for _, group := range [][]observerdef.SeriesMeta{jsonFields, connErrors} {
				services := make(map[string]bool, 2)
				for _, meta := range group {
					ctx, ok := storage.GetContext(meta.Ref)
					require.True(t, ok)
					services[ctx.Service] = true
				}
				assert.Equal(t, map[string]bool{"checkout": true, "payments": true}, services)
			}
		})
	}

	t.Run("origin_overrides_shared_tag_service_key", func(t *testing.T) {
		storage := newTimeSeriesStorage()
		lmeCfg := DefaultLogMetricsExtractorConfig()
		lmeCfg.MinClusterSizeBeforeEmit = 1
		e := mustNewEngine(engineConfig{
			storage: storage,
			extractors: []observerdef.LogMetricsExtractor{
				NewLogMetricsExtractor(lmeCfg),
				&ConnectionErrorExtractor{},
			},
		})

		e.IngestLog("logs", &logObs{
			source:      "containerd",
			service:     "checkout",
			tags:        []string{"service:shared"},
			content:     `{"latency_ms":10,"msg":"connection refused"}`,
			timestampMs: 1_000,
		})
		e.IngestLog("logs", &logObs{
			source:      "containerd",
			service:     "payments",
			tags:        []string{"service:shared"},
			content:     `{"latency_ms":20,"msg":"connection refused"}`,
			timestampMs: 2_000,
		})
		e.Advance(3)

		require.Len(t, storage.ListSeries(observerdef.SeriesFilter{
			Namespace:   LogMetricsExtractorName,
			NamePattern: "log.field.latency_ms",
		}), 2)
		require.Len(t, storage.ListSeries(observerdef.SeriesFilter{
			Namespace:   "connection_error_extractor",
			NamePattern: "connection.errors",
		}), 2)
	})

	t.Run("matching_tag_and_origin_merge", func(t *testing.T) {
		storage := newTimeSeriesStorage()
		lmeCfg := DefaultLogMetricsExtractorConfig()
		lmeCfg.MinClusterSizeBeforeEmit = 1
		e := mustNewEngine(engineConfig{
			storage: storage,
			extractors: []observerdef.LogMetricsExtractor{
				NewLogMetricsExtractor(lmeCfg),
				&ConnectionErrorExtractor{},
			},
		})

		e.IngestLog("logs", &logObs{
			source:      "containerd",
			service:     "api",
			tags:        []string{"service:api"},
			content:     `{"latency_ms":10,"msg":"connection refused"}`,
			timestampMs: 1_000,
		})
		e.IngestLog("logs", &logObs{
			source:      "containerd",
			tags:        []string{"service:api"},
			content:     `{"latency_ms":20,"msg":"connection refused"}`,
			timestampMs: 2_000,
		})
		e.Advance(3)

		require.Len(t, storage.ListSeries(observerdef.SeriesFilter{
			Namespace:   LogMetricsExtractorName,
			NamePattern: "log.field.latency_ms",
		}), 1)
		require.Len(t, storage.ListSeries(observerdef.SeriesFilter{
			Namespace:   "connection_error_extractor",
			NamePattern: "connection.errors",
		}), 1)
	})
}
