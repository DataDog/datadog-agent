// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package observerimpl

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	noopsimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl/noops"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestObserverTelemetry_NoopsDoNotPanic(_ *testing.T) {
	tel := newObserverTelemetry(noopsimpl.NewComponent())
	tel.recordObservationAccepted("logs", "containers")
	tel.recordObservationDropped("logs", "containers")
	tel.setLogPatternCount(1)
	tel.setLogMetricsPatternCount(2)
	tel.recordLogAccepted("internal", 256)
	tel.recordFilteredLog()
	tel.recordMetricAccepted("dogstatsd")
	tel.recordMetricsAccepted("dogstatsd", 0)
	tel.recordMetricsAccepted("dogstatsd", 1)
	tel.recordMetricsAccepted("dogstatsd", 3)
	tel.recordFilteredMetric("dogstatsd")
	tel.incrementLogsInFlight("internal")
	tel.decrementLogsInFlight("internal")
	tel.initLogsInFlight()
	tel.setSeriesCount(42)
	tel.recordStorageSeriesEvicted("capacity", 3)
	tel.recordStorageCapacityHit()
	tel.recordAnomalyDedupEvicted(anomalyDedupEvictionReasonCapacity, 2)
	tel.recordAnomalyDedupEvicted(anomalyDedupEvictionReasonRetention, 1)
	tel.recordAdvanceSkipped("input")
	tel.recordInputRateLimiterDropped("internal", "high")
	tel.recordFreshSeries(3)
	tel.recordDetectorEmission("bocpd", "unset", "medium", 1)
	tel.scorerGauges.record("anomaly_scorer", 0, severityeventsdef.SeverityHigh, 1, true)
	tel.setScopedScorerActiveScopes(2)
	tel.recordScopedScorerEvicted("idle")
	tel.recordScopedScorerAnomalies("scoped", 1)
	tel.scopedScorerGauges.record("checkout", 0.5, severityeventsdef.SeverityHigh, 0.4, true)
	tel.scopedScorerGauges.deleteAll("checkout")
}

func TestObserverTelemetry_EmitsNewMetrics(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)

	tel := newObserverTelemetry(telComp)
	tel.recordLogAccepted("kubelet", 128)
	tel.recordFilteredLog()
	tel.recordMetricAccepted("dogstatsd")
	tel.recordObservationDropped("logs", "containers")
	tel.recordInputRateLimiterDropped("internal", "high")
	tel.recordDetectorEmission("bocpd", "unset", "medium", 1)
	tel.recordDetectorEmission("bocpd", "unset", "medium", 1)
	tel.recordGatedDetections("stable_pipeline:scanmw", "stable", "relative_change", 2)
	tel.recordAnomalyDedupEvicted(anomalyDedupEvictionReasonCapacity, 3)
	tel.recordAnomalyDedupEvicted(anomalyDedupEvictionReasonSeries, 4)
	tel.recordAnomalyDedupEvicted(anomalyDedupEvictionReasonRetention, 5)
	tel.setLogPatternCount(3)
	tel.setLogMetricsPatternCount(7)
	tel.recordFreshSeries(2)
	tel.scorerGauges.record("anomaly_scorer", 0, severityeventsdef.SeverityHigh, 3, true)
	tel.flush()

	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryObservationsAccepted, map[string]string{"kind": "logs", "source": "kubelet"}).GetCounter().GetValue())
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryObservationsAccepted, map[string]string{"kind": "metrics", "source": "dogstatsd"}).GetCounter().GetValue())
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryObservationsDropped, map[string]string{"kind": "logs", "source": "containers"}).GetCounter().GetValue())
	assert.Equal(t, 128.0, observerMetric(t, telComp, telemetryLogsAcceptedBytes, map[string]string{"source": "kubelet"}).GetCounter().GetValue())
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryFilteredLogs, nil).GetCounter().GetValue())
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryLogsInputRateLimiterDropped, map[string]string{"source": "internal", "priority": "high"}).GetCounter().GetValue())
	assert.Equal(t, 2.0, observerMetric(t, telComp, telemetryKindEmissions, map[string]string{"detector": "bocpd", "kind": "unset", "severity": "medium"}).GetCounter().GetValue())
	assert.Equal(t, 2.0, observerMetric(t, telComp, telemetryGatedDetections,
		map[string]string{"detector": "stable_pipeline:scanmw", "kind": "stable", "gate": "relative_change"}).GetCounter().GetValue())
	assert.Equal(t, 2.0, observerMetric(t, telComp, telemetryDetectorEmissions, map[string]string{"detector": "bocpd", "severity": "medium"}).GetCounter().GetValue())
	assert.Equal(t, 3.0, observerMetric(t, telComp, telemetryAnomalyDedupEvicted, map[string]string{"reason": anomalyDedupEvictionReasonCapacity}).GetCounter().GetValue())
	assert.Equal(t, 4.0, observerMetric(t, telComp, telemetryAnomalyDedupEvicted, map[string]string{"reason": anomalyDedupEvictionReasonSeries}).GetCounter().GetValue())
	assert.Equal(t, 5.0, observerMetric(t, telComp, telemetryAnomalyDedupEvicted, map[string]string{"reason": anomalyDedupEvictionReasonRetention}).GetCounter().GetValue())
	assert.Equal(t, 3.0, observerMetric(t, telComp, telemetryLogPatternExtractorPatternCount, nil).GetGauge().GetValue())
	assert.Equal(t, 7.0, observerMetric(t, telComp, telemetryLogMetricsExtractorPatternCount, nil).GetGauge().GetValue())
	assert.Equal(t, 2.0, observerMetric(t, telComp, telemetrySeriesFresh, nil).GetCounter().GetValue())
	assert.Equal(t, 2.0, observerMetric(t, telComp, telemetryScorerSeverity, map[string]string{"scorer": "anomaly_scorer"}).GetGauge().GetValue())
	assert.Equal(t, 3.0, observerMetric(t, telComp, telemetryScorerEWMAFinalized, map[string]string{"scorer": "anomaly_scorer"}).GetGauge().GetValue())
}

func TestObserverTelemetry_DirectReplayAndBatchedStorage(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)

	tel.recordMetricAcceptedDirect("dogstatsd")
	tel.recordLogAcceptedDirect("kubelet", 64)
	tel.recordFilteredMetricDirect("check")

	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryObservationsAccepted, map[string]string{"kind": "metrics", "source": "dogstatsd"}).GetCounter().GetValue())
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryObservationsAccepted, map[string]string{"kind": "logs", "source": "kubelet"}).GetCounter().GetValue())
	assert.Equal(t, 64.0, observerMetric(t, telComp, telemetryLogsAcceptedBytes, map[string]string{"source": "kubelet"}).GetCounter().GetValue())
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryFilteredMetrics, map[string]string{"source": "check"}).GetCounter().GetValue())

	tel.recordStorageCapacityHit()
	tel.recordStorageSeriesEvicted("capacity", 3)
	tel.recordErrorCountCapacityHit()
	tel.flushEngine()

	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryStorageCapacityHit, nil).GetCounter().GetValue())
	assert.Equal(t, 3.0, observerMetric(t, telComp, telemetryStorageSeriesEvicted, map[string]string{"reason": "capacity"}).GetCounter().GetValue())
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryErrorCountCapacityDropped, nil).GetCounter().GetValue())
}

func TestObserver_FinishReplayStreamConcurrentWithRunNoRace(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)
	eng, err := newEngine(engineConfig{
		storage: newTimeSeriesStorageWith(StorageConfig{}),
	})
	require.NoError(t, err)
	eng.onStorageCapacityHit = tel.recordStorageCapacityHit
	eng.onStorageSeriesEvicted = tel.recordStorageSeriesEvicted
	eng.onErrorCountCapacityHit = tel.recordErrorCountCapacityHit

	obs := &observerImpl{
		engine:       eng,
		metricsCh:    make(chan observation, 1024),
		logsCh:       make(chan observation, 1024),
		telemetry:    tel,
		metricFilter: &metricsFilterRules{},
		logFilter:    &logAdmissionFilter{containers: newLogSourceRateState("info", -1, -1, -1)},
	}

	done := make(chan struct{})
	go func() {
		obs.run()
		close(done)
	}()
	defer func() {
		close(obs.metricsCh)
		close(obs.logsCh)
		<-done
	}()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for idx := range 200 {
			obs.logsCh <- observation{
				source: "logs",
				log: &logObs{
					source:      "containerd",
					logSource:   "containers",
					content:     "error line",
					status:      "error",
					timestampMs: int64(1_000_000 + idx*1000),
				},
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 50 {
			obs.FinishReplayStream()
		}
	}()
	wg.Wait()
	obs.Flush()
}

func TestObserverTelemetry_LazySeriesNotCreatedBeforeUse(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)
	tel.flush()
	tel.flushEngine()

	families, err := telComp.Gather(telemetry.NoFilter)
	require.NoError(t, err)

	lazyNames := map[string]bool{
		"observer__" + telemetryFilteredLogs:                    true,
		"observer__" + telemetryStorageCapacityHit:              true,
		"observer__" + telemetryErrorCountCapacityDropped:       true,
		"observer__" + telemetryLogPatternExtractorPatternCount: true,
		"observer__" + telemetryLogMetricsExtractorPatternCount: true,
		"observer__" + telemetryLogsInFlightCount:               true,
	}
	for _, family := range families {
		if lazyNames[family.GetName()] {
			assert.Empty(t, family.GetMetric(), "expected no eager series for %s", family.GetName())
		}
	}
}

func TestTelemetryBatcher_SimpleCounter(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	batch := &telemetryBatcher{}
	raw := telComp.NewCounter("observer", "test_batch_simple", nil, "test")
	var resolved int
	batched := newBatchedSimpleCounter(batch, func() telemetry.SimpleCounter {
		resolved++
		return raw.WithValues()
	})

	batch.FlushAll()
	assert.Equal(t, 0, resolved)

	batched.Add(3)
	batched.Add(4)
	assert.Equal(t, 0, resolved)

	batch.FlushAll()
	assert.Equal(t, 1, resolved)
	assert.Equal(t, 7.0, raw.WithValues().Get())

	batch.FlushAll()
	assert.Equal(t, 1, resolved)
	assert.Equal(t, 7.0, raw.WithValues().Get())
}

func TestTelemetryBatcher_TaggedCounterCachesSimpleHandle(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	batch := &telemetryBatcher{}
	raw := telComp.NewCounter("observer", "test_batch_tagged", []string{"source"}, "test")

	var tagCalls int
	batched := newBatchedTaggedCounter(batch, raw, func(source string) []string {
		tagCalls++
		return []string{source}
	})

	batched.Add("dogstatsd", 2)
	batched.Add("dogstatsd", 5)
	batched.Add("check", 1)
	assert.Equal(t, 0, tagCalls)

	batch.FlushAll()
	assert.Equal(t, 2, tagCalls)
	assert.Equal(t, 7.0, raw.WithValues("dogstatsd").Get())
	assert.Equal(t, 1.0, raw.WithValues("check").Get())

	batched.Add("dogstatsd", 3)
	batch.FlushAll()
	assert.Equal(t, 2, tagCalls)
	assert.Equal(t, 10.0, raw.WithValues("dogstatsd").Get())
}

func TestTelemetryBatcher_ShardedAtomicCounterLazyAndConcurrent(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	batch := &telemetryBatcher{}
	raw := telComp.NewCounter("observer", "test_batch_sharded", []string{"source"}, "test")

	var resolved atomic.Int32
	sharded := newShardedAtomicCounter(batch, func() telemetry.SimpleCounter {
		resolved.Add(1)
		return raw.WithValues("dogstatsd")
	})

	batch.FlushAll()
	assert.Equal(t, int32(0), resolved.Load())

	const workers = 8
	const perWorker = 500
	stopFlush := make(chan struct{})
	var flushWg sync.WaitGroup
	flushWg.Go(func() {
		for {
			select {
			case <-stopFlush:
				return
			default:
				batch.FlushAll()
			}
		}
	})

	var wg sync.WaitGroup
	wg.Add(workers)
	for worker := range workers {
		go func(id int) {
			defer wg.Done()
			for iter := range perWorker {
				sharded.Add(uint64(id*13+iter), 1)
			}
		}(worker)
	}
	wg.Wait()
	close(stopFlush)
	flushWg.Wait()
	batch.FlushAll()

	assert.Equal(t, int32(1), resolved.Load())
	require.Equal(t, float64(workers*perWorker), raw.WithValues("dogstatsd").Get())
}

func TestTelemetryBatcher_PullGauge(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	batch := &telemetryBatcher{}
	raw := telComp.NewSimpleGauge("observer", "test_batch_gauge", "test")

	var value atomic.Int64
	value.Store(12)
	newPullGauge(batch, raw, func() float64 {
		return float64(value.Load())
	})

	batch.FlushAll()
	assert.Equal(t, 12.0, raw.Get())

	value.Store(5)
	batch.FlushAll()
	assert.Equal(t, 5.0, raw.Get())
}

func TestObserverTelemetry_ScopedScorerMetrics(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)

	tel.setScopedScorerActiveScopes(3)
	tel.recordScopedScorerEvicted("idle")
	tel.recordScopedScorerEvicted("capacity")
	tel.recordScopedScorerEvicted("")
	tel.recordScopedScorerAnomalies("scoped", 0)
	tel.recordScopedScorerAnomalies("scoped", 4)
	tel.recordScopedScorerAnomalies("host", 3)
	tel.recordScopedScorerAnomalies("workload", 1)
	tel.recordScopedScorerAnomalies("ignored", 5)
	tel.recordScopedScorerAnomalies("unscoped", 2)

	assert.Equal(t, 3.0, observerMetric(t, telComp, telemetryScopedScorerActiveScopes, nil).GetGauge().GetValue())
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryScopedScorerEvictedScopes, map[string]string{"reason": "idle"}).GetCounter().GetValue())
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryScopedScorerEvictedScopes, map[string]string{"reason": "capacity"}).GetCounter().GetValue())
	assert.Equal(t, 4.0, observerMetric(t, telComp, telemetryScopedScorerAnomalies, map[string]string{"status": "scoped"}).GetCounter().GetValue())
	assert.Equal(t, 3.0, observerMetric(t, telComp, telemetryScopedScorerAnomalies, map[string]string{"status": "host"}).GetCounter().GetValue())
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryScopedScorerAnomalies, map[string]string{"status": "workload"}).GetCounter().GetValue())
	assert.Equal(t, 5.0, observerMetric(t, telComp, telemetryScopedScorerAnomalies, map[string]string{"status": "ignored"}).GetCounter().GetValue())
	assert.Equal(t, 2.0, observerMetric(t, telComp, telemetryScopedScorerAnomalies, map[string]string{"status": "unscoped"}).GetCounter().GetValue())

	tel.scopedScorerGauges.record("checkout", 0.42, severityeventsdef.SeverityHigh, 0.31, true)
	assert.Equal(t, 0.42, observerMetric(t, telComp, telemetryScopedScorerEWMA, map[string]string{"service": "checkout"}).GetGauge().GetValue())
	assert.Equal(t, 0.31, observerMetric(t, telComp, telemetryScopedScorerEWMAFinalized, map[string]string{"service": "checkout"}).GetGauge().GetValue())
	assert.Equal(t, 2.0, observerMetric(t, telComp, telemetryScopedScorerSeverity, map[string]string{"service": "checkout"}).GetGauge().GetValue())

	tel.scopedScorerGauges.deleteAll("checkout")
	metrics, err := telComp.Gather(telemetry.NoFilter)
	require.NoError(t, err)
	for _, family := range metrics {
		if family.GetName() == "observer__"+telemetryScopedScorerEWMA ||
			family.GetName() == "observer__"+telemetryScopedScorerEWMAFinalized ||
			family.GetName() == "observer__"+telemetryScopedScorerSeverity {
			assert.Empty(t, family.GetMetric(), "expected %s series to be deleted", family.GetName())
		}
	}
}

func TestEnginePublishScopedScorerTelemetry(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)

	// No-op when scopedScorer or telemetry is nil.
	plainEngine := mustNewEngine(engineConfig{storage: newDetectorTestStorage()})
	plainEngine.publishScopedScorerTelemetry(nil)
	plainEngine.publishScopedScorerTelemetry(tel)
	before, err := telComp.Gather(telemetry.NoFilter)
	require.NoError(t, err)
	for _, family := range before {
		assert.NotEqual(t, "observer__"+telemetryScopedScorerActiveScopes, family.GetName())
		assert.NotEqual(t, "observer__"+telemetryScopedScorerAnomalies, family.GetName())
	}

	cfg := fastScopedScorerConfig()
	cfg.MaxScopes = 1
	cfg.IdleEvictionSec = 1
	cfg.Scorer.WindowSecs = 1
	cfg.Scorer.ReorderingWindowSecs = 0
	cfg.OnScopeEvicted = tel.recordScopedScorerEvicted
	router := newScopedAnomalyScorer(cfg)

	eng := mustNewEngine(engineConfig{
		storage:      newDetectorTestStorage(),
		scopedScorer: router,
	})

	router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 100, "service:checkout"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 100))
	eng.publishScopedScorerTelemetry(tel)

	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryScopedScorerActiveScopes, nil).GetGauge().GetValue())
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryScopedScorerAnomalies, map[string]string{"status": "scoped"}).GetCounter().GetValue())
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryScopedScorerAnomalies, map[string]string{"status": "unscoped"}).GetCounter().GetValue())

	// Idle drain must not emit extra anomaly samples.
	afterFirst, err := telComp.Gather(telemetry.NoFilter)
	require.NoError(t, err)
	eng.publishScopedScorerTelemetry(tel)
	afterIdle, err := telComp.Gather(telemetry.NoFilter)
	require.NoError(t, err)
	require.Len(t, afterIdle, len(afterFirst))

	// Trigger capacity eviction and idle eviction via OnScopeEvicted.
	router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 101, "service:billing"))
	for sec := int64(101); sec <= 125; sec++ {
		router.Advance(sec)
	}
	eng.publishScopedScorerTelemetry(tel)
	assert.Equal(t, 0.0, observerMetric(t, telComp, telemetryScopedScorerActiveScopes, nil).GetGauge().GetValue())
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryScopedScorerEvictedScopes, map[string]string{"reason": "capacity"}).GetCounter().GetValue())
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryScopedScorerEvictedScopes, map[string]string{"reason": "idle"}).GetCounter().GetValue())
}

func TestLogExtractorsPublishIndependentPatternCounts(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)
	legacy := NewLogPatternExtractor(DefaultLogPatternExtractorConfig())
	modern := NewLogMetricsExtractor(DefaultLogMetricsExtractorConfig())
	legacy.SetObserverTelemetry(tel)
	modern.SetObserverTelemetry(tel)

	first := &logObs{content: "WARN alpha", timestampMs: 1000}
	legacy.ProcessLog(first)
	legacy.ProcessLog(&logObs{content: "ERROR beta gamma", timestampMs: 2000})
	modern.ProcessLog(first)
	tel.flush()
	require.Equal(t, 2.0, observerMetric(t, telComp, telemetryLogPatternExtractorPatternCount, nil).GetGauge().GetValue())
	require.Equal(t, 1.0, observerMetric(t, telComp, telemetryLogMetricsExtractorPatternCount, nil).GetGauge().GetValue())

	modern.Reset()
	tel.flush()
	require.Equal(t, 2.0, observerMetric(t, telComp, telemetryLogPatternExtractorPatternCount, nil).GetGauge().GetValue())
	require.Equal(t, 0.0, observerMetric(t, telComp, telemetryLogMetricsExtractorPatternCount, nil).GetGauge().GetValue())
}

func observerMetric(t *testing.T, telemetryComp telemetry.Component, metricName string, wantLabels map[string]string) *dto.Metric {
	t.Helper()

	metricFamilies, err := telemetryComp.Gather(telemetry.NoFilter)
	require.NoError(t, err)

	fullMetricName := "observer__" + metricName
	for _, family := range metricFamilies {
		if family.GetName() != fullMetricName {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := make(map[string]string, len(metric.GetLabel()))
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if len(labels) != len(wantLabels) {
				continue
			}
			matches := true
			for name, value := range wantLabels {
				if labels[name] != value {
					matches = false
					break
				}
			}
			if matches {
				return metric
			}
		}
	}

	t.Fatalf("metric %q with labels %v not found", fullMetricName, wantLabels)
	return nil
}

func TestEngineEmissionTelemetryBatching(t *testing.T) {
	comp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(comp)
	e, _ := makeEngine([]observer.Anomaly{
		makeTestAnomaly("metric_a", 100),
		makeTestAnomaly("metric_b", 100),
	})

	e.Advance(310)
	e.publishMetricKindTelemetry(tel)
	labels := map[string]string{"detector": "scanmw", "kind": "unset", "severity": "xlow"}
	require.Equal(t, 2.0, observerMetric(t, comp, telemetryKindEmissions, labels).GetCounter().GetValue())
	require.Equal(t, 2.0, observerMetric(t, comp, telemetryDetectorEmissions,
		map[string]string{"detector": "scanmw", "severity": "xlow"}).GetCounter().GetValue())
	require.Empty(t, e.emissionCounts, "emissions must be cleared after a drain")

	before, err := comp.Gather(telemetry.NoFilter)
	require.NoError(t, err)
	e.publishMetricKindTelemetry(tel)
	after, err := comp.Gather(telemetry.NoFilter)
	require.NoError(t, err)
	require.Empty(t, e.emissionCounts)
	require.Len(t, before, len(after), "an idle drain must not publish new emission samples")
}

func TestEngineEmissionTelemetryLifecycle(t *testing.T) {
	e, _ := makeEngine([]observer.Anomaly{makeTestAnomaly("metric_a", 100)})

	e.Advance(310)
	require.Len(t, e.emissionCounts, 1)
	e.Reset()
	require.Empty(t, e.emissionCounts, "reset must clear pending emissions")

	e, _ = makeEngine([]observer.Anomaly{makeTestAnomaly("metric_a", 100)})
	e.Advance(310)
	require.Len(t, e.emissionCounts, 1)
	e.SetDetectors(nil)
	require.Empty(t, e.emissionCounts, "component replacement must clear pending emissions")
}

func TestClassifyLogSource(t *testing.T) {
	require.Equal(t, "internal", classifyLogSource("agent_logs", nil))
	require.Equal(t, "kubelet", classifyLogSource("logs", []string{"source:kubelet", "service:kubelet"}))
	require.Equal(t, "containers", classifyLogSource("logs", []string{"source:docker"}))
}

func TestMetricKindTelemetryPublication(t *testing.T) {
	comp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(comp)
	s := newDetectorTestStorage()
	ref := addPipelinePoints(s, 1, 1, 3, metrics.GaugeType)
	e, p, _ := newPipelineEngine(t, s, observer.STABLE, observer.UNKNOWN)
	e.publishMetricKindTelemetry(tel)
	for kind := observer.UNSET; kind <= observer.LINEAR; kind++ {
		want := 0.0
		if kind == observer.UNSET {
			want = 1
		}
		require.Equal(t, want, observerMetric(t, comp, telemetryMetricKindSeriesCount,
			map[string]string{"kind": kind.String()}).GetGauge().GetValue())
	}
	p.advanceKinds(s, 3)
	p.advanceKinds(s, 3)
	p.registrations[0].timing.record(10 * time.Nanosecond)
	p.registrations[0].timing.record(30 * time.Nanosecond)
	e.publishMetricKindTelemetry(tel)
	transitions := map[string]string{"from": "unset", "to": "stable"}
	require.Equal(t, 1.0, observerMetric(t, comp, telemetryMetricKindTransitions, transitions).GetCounter().GetValue())
	labels := map[string]string{"detector": "pipeline", "kind": "stable"}
	require.Equal(t, 20.0, observerMetric(t, comp, telemetryKindProcessingTimeNs, labels).GetGauge().GetValue())
	require.Equal(t, 2.0, observerMetric(t, comp, telemetryKindProcessingCalls, labels).GetCounter().GetValue())
	e.publishMetricKindTelemetry(tel)
	require.Equal(t, 1.0, observerMetric(t, comp, telemetryMetricKindTransitions, transitions).GetCounter().GetValue())
	require.Equal(t, 2.0, observerMetric(t, comp, telemetryKindProcessingCalls, labels).GetCounter().GetValue())

	addPipelinePoints(s, 1, 4, 4, metrics.GaugeType)
	p.Detect(s, 4, observer.DetectionFilter{})
	p.advanceKinds(s, 4)
	e.publishMetricKindTelemetry(tel)
	require.Equal(t, 1.0, observerMetric(t, comp, telemetryMetricKindTransitions,
		map[string]string{"from": "stable", "to": "unknown"}).GetCounter().GetValue())
	require.Equal(t, 0.0, observerMetric(t, comp, telemetryMetricKindSeriesCount,
		map[string]string{"kind": "stable"}).GetGauge().GetValue())
	s.RemoveSeriesByRefs([]observer.SeriesRef{ref})
	e.fanOutSeriesRemoval([]observer.SeriesRef{ref})
	e.publishMetricKindTelemetry(tel)
	require.Equal(t, 0.0, observerMetric(t, comp, telemetryMetricKindSeriesCount,
		map[string]string{"kind": "unknown"}).GetGauge().GetValue())
}

func TestMetricPipelineTelemetryResetAndReplacement(t *testing.T) {
	s := newDetectorTestStorage()
	addPipelinePoints(s, 1, 1, 3, metrics.GaugeType)
	e, p, _ := newPipelineEngine(t, s, observer.STABLE)
	p.advanceKinds(s, 3)
	require.Equal(t, uint64(1), p.kindTransitions[observer.UNSET][observer.STABLE])
	p.Detect(s, 3, observer.DetectionFilter{})
	require.Equal(t, uint64(1), p.registrations[0].timing.calls)
	e.Reset()
	require.Equal(t, metricKindTransitionCounts{}, p.drainKindTransitionCounts())
	require.Zero(t, p.registrations[0].timing.calls)
	require.Equal(t, [metricKindCount]uint64{1, 0, 0, 0}, s.SeriesCountByKind())
	p.advanceKinds(s, 3)
	e.resetAnalysisState()
	require.Equal(t, metricKindTransitionCounts{}, p.drainKindTransitionCounts())
	p.recordKindTransition(observer.UNKNOWN, observer.STABLE)
	replacement := newScanMWPipeline(t, DefaultScanMWConfig())
	e.SetDetectors([]detectorRegistration{{detector: replacement}})
	comp := telemetryimpl.NewMock(t)
	e.publishMetricKindTelemetry(newObserverTelemetry(comp))
	require.Equal(t, uint64(1), p.kindTransitions[observer.UNKNOWN][observer.STABLE],
		"flush must only drain current registrations")
	replacement.recordKindTransition(observer.UNSET, observer.STABLE)
	replacement.registrations[0].timing.record(time.Nanosecond)
	e.ResetForReplay(e.detectors, nil, nil, nil, s.cfg, BaselineConfig{})
	require.Equal(t, metricKindTransitionCounts{}, replacement.drainKindTransitionCounts())
	require.Zero(t, replacement.registrations[0].timing.calls)
	require.Equal(t, [metricKindCount]uint64{}, e.storage.SeriesCountByKind())
}

func TestMetricPipelineEmissionTelemetry(t *testing.T) {
	comp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(comp)
	s := newDetectorTestStorage()
	ref := addPipelinePoints(s, 1, 1, 3, metrics.GaugeType)
	e, p, d := newPipelineEngine(t, s, observer.STABLE)
	d.ref = ref
	result := e.Advance(3)
	require.Len(t, result.anomalies, 1)
	require.Equal(t, observer.STABLE, result.anomalies[0].MetricKind)
	require.Equal(t, d.Name(), result.anomalies[0].DetectorName)
	e.Advance(4)
	p.series[ref].reactivated = true
	p.series[ref].outputAfter = 4
	require.Empty(t, e.Advance(5).anomalies)
	meanNs := float64(p.registrations[0].timing.duration.Nanoseconds()) / 3
	e.publishMetricKindTelemetry(tel)
	require.Equal(t, 1.0, observerMetric(t, comp, telemetryKindEmissions,
		map[string]string{"detector": d.Name(), "kind": "stable", "severity": "medium"}).GetCounter().GetValue())
	require.Empty(t, e.drainEmissionCounts(), "emissions must be cleared after a drain")
	require.Equal(t, 3.0, observerMetric(t, comp, telemetryKindProcessingCalls,
		map[string]string{"detector": d.Name(), "kind": "stable"}).GetCounter().GetValue())
	require.Equal(t, meanNs, observerMetric(t, comp, telemetryKindProcessingTimeNs,
		map[string]string{"detector": d.Name(), "kind": "stable"}).GetGauge().GetValue())
}

func TestMetricWorkflowTimingAndBaselineTelemetry(t *testing.T) {
	for _, pipeline := range []bool{false, true} {
		t.Run(fmt.Sprintf("pipeline=%t", pipeline), func(t *testing.T) {
			comp := telemetryimpl.NewMock(t)
			tel := newObserverTelemetry(comp)
			s := newDetectorTestStorage()
			ref := addPipelinePoints(s, 1, 1, 3, metrics.GaugeType)
			e, p, d := newPipelineEngine(t, s, observer.STABLE)
			d.ref = ref
			kind := "stable"
			if !pipeline {
				kind = "unset"
				e.SetDetectors([]detectorRegistration{{detector: d}})
			}
			e.baseline = newBaselineController(BaselineConfig{
				Enabled: true, DurationSec: 10, MuteNoisyMetrics: true,
			}, detectorNames(e.detectors))
			require.Empty(t, e.Advance(3).anomalies)
			e.Advance(4)
			require.Empty(t, e.drainEmissionCounts(), "baseline emissions must not be counted")
			timing := p.registrations[0].timing
			if !pipeline {
				timing = *e.detectors[0].timing
			}
			e.publishMetricKindTelemetry(tel)
			labels := map[string]string{"detector": d.Name(), "kind": kind}
			require.Equal(t, 2.0, observerMetric(t, comp, telemetryKindProcessingCalls, labels).GetCounter().GetValue())
			require.Equal(t, float64(timing.duration.Nanoseconds())/2,
				observerMetric(t, comp, telemetryKindProcessingTimeNs, labels).GetGauge().GetValue())
			e.Reset()
			e.publishMetricKindTelemetry(tel)
			require.Equal(t, 2.0, observerMetric(t, comp, telemetryKindProcessingCalls, labels).GetCounter().GetValue())
		})
	}
}

func TestMetricPipelineInnerDetectorTimings(t *testing.T) {
	comp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(comp)
	stable, _ := newPipelineStub(observer.STABLE, "scanmw")
	linear, _ := newPipelineStub(observer.LINEAR, "linear_detector")
	p, err := newMetricPipeline([]pipelineRegistration{stable, linear}, NewMetricKindMatcher(DefaultMetricKindMatcherConfig()))
	require.NoError(t, err)
	e := mustNewEngine(engineConfig{
		storage:   newDetectorTestStorage(),
		detectors: []detectorRegistration{{detector: p}},
	})
	e.Advance(1)
	timings := []detectorTiming{p.registrations[0].timing, p.registrations[1].timing}
	e.publishMetricKindTelemetry(tel)
	for i, registration := range p.registrations {
		labels := map[string]string{"detector": registration.detector.Name(), "kind": registration.kind.String()}
		require.Equal(t, 1.0, observerMetric(t, comp, telemetryKindProcessingCalls, labels).GetCounter().GetValue())
		require.Equal(t, float64(timings[i].duration.Nanoseconds()),
			observerMetric(t, comp, telemetryKindProcessingTimeNs, labels).GetGauge().GetValue())
	}
	require.Zero(t, e.detectors[0].timing.calls, "the wrapper must not be timed again")
	e.publishMetricKindTelemetry(tel)
	require.Zero(t, observerMetric(t, comp, telemetryKindProcessingTimeNs,
		map[string]string{"detector": "scanmw", "kind": "stable"}).GetGauge().GetValue(), "idle intervals publish zero")
}

func TestDetectorTimingZeroDuration(t *testing.T) {
	comp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(comp)
	var timing detectorTiming
	timing.record(0) // Sub-clock-resolution calls still count.
	timing.publish(tel, "scanmw", "stable")
	labels := map[string]string{"detector": "scanmw", "kind": "stable"}
	require.Zero(t, observerMetric(t, comp, telemetryKindProcessingTimeNs, labels).GetGauge().GetValue())
	require.Equal(t, 1.0, observerMetric(t, comp, telemetryKindProcessingCalls, labels).GetCounter().GetValue())
	require.Equal(t, detectorTiming{}, timing)
}

func TestMetricPipelineTransitionCounts(t *testing.T) {
	p := newScanMWPipeline(t, DefaultScanMWConfig())
	p.recordKindTransition(observer.UNSET, observer.STABLE)
	p.recordKindTransition(observer.UNSET, observer.STABLE)
	p.recordKindTransition(observer.STABLE, observer.UNKNOWN)
	p.recordKindTransition(observer.STABLE, observer.STABLE)
	p.recordKindTransition(observer.MetricKind(255), observer.STABLE)
	counts := p.drainKindTransitionCounts()
	require.Equal(t, uint64(2), counts[observer.UNSET][observer.STABLE])
	require.Equal(t, uint64(1), counts[observer.STABLE][observer.UNKNOWN])
	require.Zero(t, counts[observer.STABLE][observer.STABLE])
	require.Equal(t, metricKindTransitionCounts{}, p.drainKindTransitionCounts())
}

func TestMetricWorkflowMutedEmissionTelemetry(t *testing.T) {
	for _, pipeline := range []bool{false, true} {
		t.Run(fmt.Sprintf("pipeline=%t", pipeline), func(t *testing.T) {
			s := newDetectorTestStorage()
			addPipelineValues(s, 1, 1, 40, 10)
			var detector observer.Detector = NewScanMWDetector(testScanMWPipelineConfig())
			if pipeline {
				detector = newScanMWPipeline(t, testScanMWPipelineConfig())
			}
			e := mustNewEngine(engineConfig{
				storage:                    s,
				detectors:                  []detectorRegistration{{detector: detector}},
				baseline:                   BaselineConfig{Enabled: true, DurationSec: 100, MuteNoisyMetrics: true},
				trackDetectorOutputHistory: true,
			})
			e.Advance(40)
			addPipelineValues(s, 1, 41, 60, 100)
			e.Advance(60)
			require.NotEmpty(t, e.DetectorOutputAnomalies(), "the baseline must see real detector outputs")
			e.Advance(200)
			require.NotEmpty(t, e.baseline.mutedHashes)
			require.Zero(t, s.TotalSeriesCount())
			require.Empty(t, e.drainEmissionCounts(), "baseline qualification and noisy-metric muting must suppress telemetry")
		})
	}
}
func TestMetricPipelineGatedTelemetry(t *testing.T) {
	comp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(comp)
	inner := &stableStubDetector{name: "scanmw", ready: true, anomalies: []observer.Anomaly{
		stableEvidenceAnomaly(100, 103), // below threshold
		stableEvidenceAnomaly(100, 110), // accepted
	}}
	stable, err := newStablePipeline(inner, DefaultStablePipelineConfig())
	require.NoError(t, err)
	registration := pipelineRegistration{
		kind:        observer.STABLE,
		metricTypes: []metrics.MetricType{metrics.GaugeType},
		detector:    stable,
	}
	p, err := newMetricPipeline([]pipelineRegistration{registration}, NewMetricKindMatcher(DefaultMetricKindMatcherConfig()))
	require.NoError(t, err)
	e := mustNewEngine(engineConfig{
		storage:                    newDetectorTestStorage(),
		detectors:                  []detectorRegistration{{detector: p}},
		trackDetectorOutputHistory: true,
	})

	result := p.Detect(nil, 1, observer.DetectionFilter{})
	require.Len(t, result.Anomalies, 1)

	e.publishMetricKindTelemetry(tel)
	labels := map[string]string{"detector": "stable_pipeline:scanmw", "kind": "stable", "gate": "relative_change"}
	require.Equal(t, 1.0, observerMetric(t, comp, telemetryGatedDetections, labels).GetCounter().GetValue())

	before, err := comp.Gather(telemetry.NoFilter)
	require.NoError(t, err)
	e.publishMetricKindTelemetry(tel)
	after, err := comp.Gather(telemetry.NoFilter)
	require.NoError(t, err)
	require.Empty(t, stable.drainGatedRejections(), "drain must clear pending rejections")
	require.Len(t, before, len(after), "an idle drain must not publish new gated samples")

	// LinearPipeline gate rejections also publish under the linear kind.
	linearInner := &stableStubDetector{name: "scanmw", ready: true, anomalies: []observer.Anomaly{
		stableEvidenceAnomaly(10, 11), // 10% < default 25% linear gate
		stableEvidenceAnomaly(10, 15), // 50% >= 25% accepted
	}}
	linear, err := newLinearPipeline(linearInner, DefaultLinearPipelineConfig())
	require.NoError(t, err)
	linearReg := pipelineRegistration{
		kind:        observer.LINEAR,
		metricTypes: []metrics.MetricType{metrics.GaugeType},
		detector:    linear,
	}
	lp, err := newMetricPipeline([]pipelineRegistration{linearReg}, NewMetricKindMatcher(DefaultMetricKindMatcherConfig()))
	require.NoError(t, err)
	le := mustNewEngine(engineConfig{
		storage:                    newDetectorTestStorage(),
		detectors:                  []detectorRegistration{{detector: lp}},
		trackDetectorOutputHistory: true,
	})
	linearResult := lp.Detect(nil, 1, observer.DetectionFilter{})
	require.Len(t, linearResult.Anomalies, 1)
	le.publishMetricKindTelemetry(tel)
	linearLabels := map[string]string{"detector": "linear_pipeline:scanmw", "kind": "linear", "gate": "relative_change"}
	require.Equal(t, 1.0, observerMetric(t, comp, telemetryGatedDetections, linearLabels).GetCounter().GetValue())
	require.Zero(t, linear.drainGatedRejections())
}

func TestObserverTelemetry_RecordMetricsAccepted(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)

	tel.recordMetricsAccepted("dogstatsd", 0)
	families, err := telComp.Gather(telemetry.NoFilter)
	require.NoError(t, err)
	for _, family := range families {
		assert.NotEqual(t, "observer__"+telemetryObservationsAccepted, family.GetName())
	}

	tel.recordMetricsAccepted("dogstatsd", 1)
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryObservationsAccepted, map[string]string{"kind": "metrics", "source": "dogstatsd"}).GetCounter().GetValue())

	tel.recordMetricsAccepted("dogstatsd", 4)
	assert.Equal(t, 5.0, observerMetric(t, telComp, telemetryObservationsAccepted, map[string]string{"kind": "metrics", "source": "dogstatsd"}).GetCounter().GetValue())
}

func TestPendingAcceptedMetrics(t *testing.T) {
	t.Run("flushes known and custom sources then resets", func(t *testing.T) {
		telComp := telemetryimpl.NewMock(t)
		tel := newObserverTelemetry(telComp)

		var pending pendingAcceptedMetrics
		pending.add("dogstatsd")
		pending.add("dogstatsd")
		pending.add("check")
		pending.add(observer.AgentNamespace)
		pending.add("custom")
		pending.add("custom")
		pending.add("custom")
		pending.flush(tel)

		assert.Equal(t, 2.0, observerMetric(t, telComp, telemetryObservationsAccepted, map[string]string{"kind": "metrics", "source": "dogstatsd"}).GetCounter().GetValue())
		assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryObservationsAccepted, map[string]string{"kind": "metrics", "source": "check"}).GetCounter().GetValue())
		assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryObservationsAccepted, map[string]string{"kind": "metrics", "source": observer.AgentNamespace}).GetCounter().GetValue())
		assert.Equal(t, 3.0, observerMetric(t, telComp, telemetryObservationsAccepted, map[string]string{"kind": "metrics", "source": "custom"}).GetCounter().GetValue())

		pending.flush(tel)
		assert.Equal(t, 2.0, observerMetric(t, telComp, telemetryObservationsAccepted, map[string]string{"kind": "metrics", "source": "dogstatsd"}).GetCounter().GetValue())
		assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryObservationsAccepted, map[string]string{"kind": "metrics", "source": "check"}).GetCounter().GetValue())
		assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryObservationsAccepted, map[string]string{"kind": "metrics", "source": observer.AgentNamespace}).GetCounter().GetValue())
		assert.Equal(t, 3.0, observerMetric(t, telComp, telemetryObservationsAccepted, map[string]string{"kind": "metrics", "source": "custom"}).GetCounter().GetValue())
	})

	t.Run("unused sources do not emit zero series and nil telemetry resets", func(t *testing.T) {
		telComp := telemetryimpl.NewMock(t)
		tel := newObserverTelemetry(telComp)

		var pending pendingAcceptedMetrics
		pending.add("dogstatsd")
		pending.flush(nil)
		pending.flush(tel)

		families, err := telComp.Gather(telemetry.NoFilter)
		require.NoError(t, err)
		for _, family := range families {
			assert.NotEqual(t, "observer__"+telemetryObservationsAccepted, family.GetName())
		}

		pending.add("dogstatsd")
		pending.flush(tel)
		families, err = telComp.Gather(telemetry.NoFilter)
		require.NoError(t, err)
		var metricSeries int
		for _, family := range families {
			if family.GetName() == "observer__"+telemetryObservationsAccepted {
				metricSeries = len(family.GetMetric())
			}
		}
		assert.Equal(t, 1, metricSeries)
	})
}

func TestPendingAcceptedMetrics_ObserverRunFlushAndDrain(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	obs := &observerImpl{
		engine:               mustNewEngine(engineConfig{storage: newTimeSeriesStorage()}),
		metricsCh:            make(chan observation, 8),
		logsCh:               make(chan observation, 1),
		telemetry:            newObserverTelemetry(telComp),
		ingestMetricsEnabled: true,
		metricFilter:         &metricsFilterRules{},
	}
	obs.handleFunc = obs.innerHandle

	done := make(chan struct{})
	go func() {
		obs.run()
		close(done)
	}()

	h := obs.GetHandle("dogstatsd")
	h.ObserveMetric(&metricObs{name: "system.cpu.user", value: 1, timestamp: 1000}, 1)
	h.ObserveMetric(&metricObs{name: "system.cpu.user", value: 2, timestamp: 1001}, 1)
	obs.Flush()

	assert.Equal(t, 2.0, observerMetric(t, telComp, telemetryObservationsAccepted, map[string]string{"kind": "metrics", "source": "dogstatsd"}).GetCounter().GetValue())

	h.ObserveMetric(&metricObs{name: "system.cpu.user", value: 3, timestamp: 1002}, 1)
	close(obs.metricsCh)
	close(obs.logsCh)
	<-done

	assert.Equal(t, 3.0, observerMetric(t, telComp, telemetryObservationsAccepted, map[string]string{"kind": "metrics", "source": "dogstatsd"}).GetCounter().GetValue())
}

func TestObserverTelemetry_CalmGate(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)
	storage := newTimeSeriesStorage()

	stableCfg := DefaultStablePipelineConfig()
	stableCfg.CalmSeriesGate = &CalmSeriesGateConfig{TTL: 2}
	stableDet, err := newStableDetector(stableCfg)
	require.NoError(t, err)
	stablePipeline, err := newStablePipeline(stableDet, stableCfg)
	require.NoError(t, err)

	metricPipeline, err := newMetricPipeline(
		[]pipelineRegistration{{kind: observer.STABLE, detector: stablePipeline}},
		newScriptedPipelineMatcher(3, 3, 1, observer.STABLE),
	)
	require.NoError(t, err)
	eng := mustNewEngine(engineConfig{
		storage:   storage,
		detectors: []detectorRegistration{{detector: metricPipeline}},
	})

	// Feed constant series (enters calmConst) and oscillating series (enters calmMAD with TTL=2).
	for ts := int64(1); ts <= 35; ts++ {
		storage.Add("ns", "calm.const", 50.0, ts, nil)
		valMAD := 100.0
		if ts%2 == 0 {
			valMAD = 120.0
		}
		storage.Add("ns", "calm.mad", valMAD, ts, nil)
		if ts >= 2 {
			eng.Advance(ts - 1)
		}
	}

	// Wake calm.const via bound breach at ts=35 (finalized by ts=36).
	storage.Add("ns", "calm.const", 90.0, 35, nil)
	storage.Add("ns", "calm.const", 90.0, 36, nil)
	eng.Advance(35)

	eng.publishMetricKindTelemetry(tel)

	assert.GreaterOrEqual(t, observerMetric(t, telComp, telemetryCalmGateSkippedUpdates, nil).GetCounter().GetValue(), 1.0)
	assert.GreaterOrEqual(t, observerMetric(t, telComp, telemetryCalmGateEntries, map[string]string{"mode": "const"}).GetCounter().GetValue(), 1.0)
	assert.GreaterOrEqual(t, observerMetric(t, telComp, telemetryCalmGateEntries, map[string]string{"mode": "mad_z"}).GetCounter().GetValue(), 1.0)
	assert.GreaterOrEqual(t, observerMetric(t, telComp, telemetryCalmGateWakeups, map[string]string{"reason": "bound"}).GetCounter().GetValue(), 1.0)
	assert.GreaterOrEqual(t, observerMetric(t, telComp, telemetryCalmGateWakeups, map[string]string{"reason": "ttl"}).GetCounter().GetValue(), 1.0)
	assert.GreaterOrEqual(t, observerMetric(t, telComp, telemetryCalmGateSleepingSeries, nil).GetGauge().GetValue(), 0.0)
}

func TestObserverTelemetry_CalmGateConcurrent(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)
	storage := newTimeSeriesStorage()

	stableCfg := DefaultStablePipelineConfig()
	stableDet, err := newStableDetector(stableCfg)
	require.NoError(t, err)
	stablePipeline, err := newStablePipeline(stableDet, stableCfg)
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for iter := 0; iter < 50; iter++ {
			tel.recordCalmGateTelemetry(stablePipeline.drainCalmGateTelemetry())
		}
	}()

	for ts := int64(1); ts <= 60; ts++ {
		storage.Add("ns", "concurrent.const", 42.0, ts, nil)
		if ts >= 2 {
			stablePipeline.Detect(storage, ts-1, observer.DetectionFilter{})
		}
	}
	<-done
}
