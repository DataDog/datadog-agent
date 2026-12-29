// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package observerimpl

import (
	"slices"
	"sync"
	"sync/atomic"

	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
)

const (
	// observerTelemetryMetricPrefix is the Agent metric prefix used when observer
	// telemetry is emitted through the metric pipeline. Keep this separate from
	// the Prometheus subsystem/name used below so the ingestion loop guard stays
	// correct if the emitted name changes.
	observerTelemetryMetricPrefix            = "datadog.agent.observer."
	telemetryObservationsAccepted            = "observer.observations.accepted"               // Observations accepted by the observer admission boundary.
	telemetryObservationsDropped             = "observer.observations.dropped"                // Observations dropped when a bounded observer admission queue is full.
	telemetryLogPatternExtractorPatternCount = "observer.log_pattern_extractor.pattern_count" // Current number of active log patterns.
	telemetryLogMetricsExtractorPatternCount = "observer.log_metrics_extractor.pattern_count" // Current number of active log metrics patterns.
	telemetryLogsAcceptedBytes               = "observer.logs.accepted_bytes"                 // Total bytes accepted into observer log ingestion.
	telemetryFilteredLogs                    = "observer.logs.filtered"                       // Number of logs filtered out by service filter or processing rules before/during admission.
	telemetryFilteredMetrics                 = "observer.metrics.filtered"                    // Number of metrics filtered out before enqueue/ingest.
	telemetrySeriesCount                     = "observer.series.count"                        // Number of active non-telemetry observer series.
	telemetrySeriesFresh                     = "observer.series.fresh"                        // Number of non-telemetry observer series with a bucket newly visible since the previous sampled advance.
	telemetryLogsInFlightCount               = "observer.logs.in_flight"                      // Number of logs currently queued/in flight.
	telemetryStorageSeriesEvicted            = "observer.storage.series_evicted"              // Number of storage series evicted to enforce bounds.
	telemetryErrorCountCapacityDropped       = "observer.log_error_count.capacity_dropped"    // Contributions dropped at the pending-state limit.
	telemetryStorageCapacityHit              = "observer.storage.capacity_hit"                // Number of times storage capacity eviction was triggered.
	telemetryAnomalyDedupEvicted             = "observer.anomaly_dedup.evicted"               // Number of anomaly dedup entries evicted to enforce bounds or remove stale refs.
	telemetryAdvanceSkipped                  = "observer.scheduler.advance_skipped"           // Number of advance requests skipped as already analyzed.
	telemetryLogsInputRateLimiterDropped     = "observer.logs.input_rate_limiter.dropped"     // Logs dropped by the observer ingress rate limiter.
	telemetryDetectorProcessingTimeNs        = "observer.detector.processing_time_ns"         // Per-detector processing time in nanoseconds.
	telemetryDetectorEmissions               = "observer.detections.detector_emissions"       // Deduplicated detector emissions by score severity before correlation.
	telemetryScorerEWMA                      = "observer.scorer.ewma"                         // Anomaly scorer smoothed EWMA signal, updated every second.
	telemetryScorerEWMAFinalized             = "observer.scorer.ewma_finalized"               // Anomaly scorer EWMA that is old enough not to be revised by replay.
	telemetryScorerSeverity                  = "observer.scorer.severity"                     // Current anomaly scorer severity level (0=Low,1=Medium,2=High).
	telemetryScopedScorerActiveScopes        = "observer.scoped_scorer.active_scopes"         // Number of active per-service child scorers.
	telemetryScopedScorerEvictedScopes       = "observer.scoped_scorer.evicted_scopes"        // Number of per-service child scorers evicted, tagged by reason.
	telemetryScopedScorerAnomalies           = "observer.scoped_scorer.anomalies"             // Anomalies processed by the scoped scorer, tagged by status (scoped/unscoped).
	telemetryScopedScorerEWMA                = "observer.scoped_scorer.ewma"                  // Scoped anomaly scorer EWMA signal per service, updated every second.
	telemetryScopedScorerEWMAFinalized       = "observer.scoped_scorer.ewma_finalized"        // Scoped anomaly scorer finalized EWMA per service after reordering window.
	telemetryScopedScorerSeverity            = "observer.scoped_scorer.severity"              // Current scoped anomaly scorer severity level per service (0=Low,1=Medium,2=High).
)

const (
	telemetryMetricKindTransitions  = "observer.metric_kind.transitions"
	telemetryMetricKindSeriesCount  = "observer.metric_kind.series_count"
	telemetryKindEmissions          = "observer.detections.kind_emissions"
	telemetryGatedDetections        = "observer.detections.gated"
	telemetryKindProcessingTimeNs   = "observer.detector.kind_processing_time_ns"
	telemetryKindProcessingCalls    = "observer.detector.kind_processing_calls"
	telemetryCalmGateSleepingSeries = "observer.calm_gate.sleeping_series"
	telemetryCalmGateSkippedUpdates = "observer.calm_gate.skipped_updates"
	telemetryCalmGateEntries        = "observer.calm_gate.entries"
	telemetryCalmGateWakeups        = "observer.calm_gate.wakeups"
)

type scorerGauges struct {
	ewma          telemetry.Gauge
	ewmaFinalized telemetry.Gauge
	severity      telemetry.Gauge
}

func newScorerGauges(
	telemetryComp telemetry.Component,
	ewmaName, ewmaFinalizedName, severityName, tagName string,
) scorerGauges {
	tags := []string{tagName}
	return scorerGauges{
		ewma: telemetryComp.NewGauge(
			"observer", ewmaName, tags,
			"Anomaly scorer EWMA signal, updated every second",
		),
		ewmaFinalized: telemetryComp.NewGauge(
			"observer", ewmaFinalizedName, tags,
			"Anomaly scorer EWMA after the configured reordering window has passed",
		),
		severity: telemetryComp.NewGauge(
			"observer", severityName, tags,
			"Current anomaly scorer severity level (0=Low, 1=Medium, 2=High)",
		),
	}
}

func (g scorerGauges) enabled() bool {
	return g.ewma != nil || g.ewmaFinalized != nil || g.severity != nil
}

func (g scorerGauges) record(tagValue string, ewma float64, level severityeventsdef.SeverityLevel, finalizedEWMA float64, hasFinalized bool) {
	if g.ewma != nil {
		g.ewma.Set(ewma, tagValue)
	}
	if g.ewmaFinalized != nil && hasFinalized {
		g.ewmaFinalized.Set(finalizedEWMA, tagValue)
	}
	if g.severity != nil {
		g.severity.Set(float64(level), tagValue)
	}
}

func (g scorerGauges) deleteAll(tagValue string) {
	if g.ewma != nil {
		g.ewma.Delete(tagValue)
	}
	if g.ewmaFinalized != nil {
		g.ewmaFinalized.Delete(tagValue)
	}
	if g.severity != nil {
		g.severity.Delete(tagValue)
	}
}

type observerTelemetry struct {
	batch       *telemetryBatcher
	engineBatch *telemetryBatcher

	metricKindTransitions  telemetry.Counter
	metricKindSeriesCount  telemetry.Gauge
	kindEmissions          telemetry.Counter
	gatedDetections        telemetry.Counter
	calmGateSleepingSeries telemetry.Gauge
	calmGateSkippedUpdates telemetry.Counter
	calmGateEntries        telemetry.Counter
	calmGateWakeups        telemetry.Counter
	kindProcessingTime     telemetry.Gauge
	kindProcessingCalls    telemetry.Counter
	observationsAccepted   telemetry.Counter
	observationsDropped    telemetry.Counter
	logPatternCount        telemetry.Gauge
	logMetricsPatternCount telemetry.Gauge

	logsAcceptedBytes         telemetry.Counter
	filteredLogs              telemetry.Counter
	filteredMetrics           telemetry.Counter
	seriesCount               telemetry.Gauge
	seriesFresh               telemetry.Counter
	logsInFlight              telemetry.Gauge
	storageEvicted            telemetry.Counter
	storageCapHit             telemetry.Counter
	errorCountCapacityDropped telemetry.Counter
	anomalyDedupEvicted       telemetry.Counter
	advanceSkipped            telemetry.Counter
	inputRateLimiterDrop      telemetry.Counter
	processingTime            telemetry.Gauge
	detectorEmissions         telemetry.Counter
	scorerGauges              scorerGauges
	scopedActiveScopes        telemetry.Gauge
	scopedEvictedScopes       telemetry.Counter
	scopedAnomalies           telemetry.Counter
	scopedScorerGauges        scorerGauges

	filteredLogsBatch         *batchedSimpleCounter
	inputRateLimiterDropBatch *batchedTaggedCounter[rateLimiterDropKey]
	metricsAcceptedBatch      pendingAcceptedMetrics
	logsAcceptedBatch         *batchedTaggedCounter[string]
	logsAcceptedBytesBatch    *batchedTaggedCounter[string]
	filteredMetricsBatch      *batchedTaggedCounter[string]
	storageEvictedBatch       *batchedTaggedCounter[string]
	storageCapHitBatch        *batchedSimpleCounter
	errorCountCapacityBatch   *batchedSimpleCounter

	filteredAgentSharded       *shardedAtomicCounter
	droppedMetricsAgentSharded *shardedAtomicCounter
	filteredLogsSharded        *shardedAtomicCounter
	droppedLogsInternal        *shardedAtomicCounter
	droppedLogsKubelet         *shardedAtomicCounter
	droppedLogsContainers      *shardedAtomicCounter

	inFlightInternal   paddedAtomicInt64
	inFlightKubelet    paddedAtomicInt64
	inFlightContainers paddedAtomicInt64
	logsInFlightOnce   sync.Once

	logPatternCountVal            atomic.Int64
	logPatternCountEnabled        atomic.Bool
	logMetricsPatternCountVal     atomic.Int64
	logMetricsPatternCountEnabled atomic.Bool
}

type paddedAtomicInt64 struct {
	value atomic.Int64
	_     [56]byte
}

type rateLimiterDropKey struct {
	source   string
	priority string
}

// pendingAcceptedMetrics accumulates accepted metric counts per source on the run() goroutine.
type pendingAcceptedMetrics struct {
	tel       *observerTelemetry
	dogstatsd uint64
	check     uint64
	agent     uint64
	other     map[string]uint64
}

func (p *pendingAcceptedMetrics) add(source string) {
	switch source {
	case "dogstatsd":
		p.dogstatsd++
	case "check":
		p.check++
	case observerdef.AgentNamespace:
		p.agent++
	default:
		if p.other == nil {
			p.other = make(map[string]uint64)
		}
		p.other[source]++
	}
}

func (p *pendingAcceptedMetrics) Flush() {
	p.flush(p.tel)
}

func (p *pendingAcceptedMetrics) flush(tel *observerTelemetry) {
	if tel == nil {
		p.dogstatsd = 0
		p.check = 0
		p.agent = 0
		clear(p.other)
		return
	}
	if p.dogstatsd != 0 {
		tel.recordMetricsAccepted("dogstatsd", p.dogstatsd)
		p.dogstatsd = 0
	}
	if p.check != 0 {
		tel.recordMetricsAccepted("check", p.check)
		p.check = 0
	}
	if p.agent != 0 {
		tel.recordMetricsAccepted(observerdef.AgentNamespace, p.agent)
		p.agent = 0
	}
	if len(p.other) > 0 {
		for source, count := range p.other {
			if count != 0 {
				tel.recordMetricsAccepted(source, count)
			}
		}
		clear(p.other)
	}
}

func newObserverTelemetry(telemetryComp telemetry.Component) *observerTelemetry {
	batch := &telemetryBatcher{}
	engineBatch := &telemetryBatcher{}
	filteredLogs := telemetryComp.NewCounter(
		"observer",
		telemetryFilteredLogs,
		nil,
		"Logs filtered out by service filter or processing rules before or during observer admission",
	)
	logsInFlight := telemetryComp.NewGauge(
		"observer",
		telemetryLogsInFlightCount,
		[]string{"log_source"},
		"Number of logs currently in flight in the observer queue",
	)
	inputRateLimiterDrop := telemetryComp.NewCounter(
		"observer",
		telemetryLogsInputRateLimiterDropped,
		[]string{"source", "priority"},
		"Logs dropped by the observer ingress rate limiter before reaching the observer",
	)
	logPatternCount := telemetryComp.NewGauge(
		"observer",
		telemetryLogPatternExtractorPatternCount,
		nil,
		"Current number of patterns held by the log pattern extractor",
	)
	logMetricsPatternCount := telemetryComp.NewGauge(
		"observer",
		telemetryLogMetricsExtractorPatternCount,
		nil,
		"Current number of patterns held by the log metrics extractor",
	)
	observationsAccepted := telemetryComp.NewCounter(
		"observer",
		telemetryObservationsAccepted,
		[]string{"kind", "source"},
		"Observations accepted into the observer admission boundary, tagged by kind and source",
	)
	logsAcceptedBytes := telemetryComp.NewCounter(
		"observer",
		telemetryLogsAcceptedBytes,
		[]string{"source"},
		"Log content bytes accepted into the observer admission boundary",
	)
	filteredMetrics := telemetryComp.NewCounter(
		"observer",
		telemetryFilteredMetrics,
		[]string{"source"},
		"Metrics filtered out before observer ingest, tagged by normalized source",
	)
	storageEvicted := telemetryComp.NewCounter(
		"observer",
		telemetryStorageSeriesEvicted,
		[]string{"reason"},
		"Number of storage series evicted by reason",
	)
	storageCapHit := telemetryComp.NewCounter(
		"observer",
		telemetryStorageCapacityHit,
		nil,
		"Number of times storage capacity eviction was triggered",
	)
	errorCountCapacityDropped := telemetryComp.NewCounter(
		"observer",
		telemetryErrorCountCapacityDropped,
		nil,
		"Error-count contributions dropped because pending series or buckets reached capacity",
	)

	tel := &observerTelemetry{
		batch:                  batch,
		engineBatch:            engineBatch,
		metricKindTransitions:  telemetryComp.NewCounter("observer", telemetryMetricKindTransitions, []string{"from", "to"}, "Confirmed metric kind transitions"),
		metricKindSeriesCount:  telemetryComp.NewGauge("observer", telemetryMetricKindSeriesCount, []string{"kind"}, "Non-telemetry routable series by committed kind"),
		kindEmissions:          telemetryComp.NewCounter("observer", telemetryKindEmissions, []string{"detector", "kind", "severity"}, "Accepted detector emissions by registration kind and severity"),
		gatedDetections:        telemetryComp.NewCounter("observer", telemetryGatedDetections, []string{"detector", "kind", "gate"}, "Detector candidates muted by output gates"),
		calmGateSleepingSeries: telemetryComp.NewGauge("observer", telemetryCalmGateSleepingSeries, nil, "Number of STABLE series currently hibernating in CalmSeriesGate"),
		calmGateSkippedUpdates: telemetryComp.NewCounter("observer", telemetryCalmGateSkippedUpdates, nil, "Number of ScanMW detector updates skipped by CalmSeriesGate"),
		calmGateEntries:        telemetryComp.NewCounter("observer", telemetryCalmGateEntries, []string{"mode"}, "Number of series hibernations entered by CalmSeriesGate mode"),
		calmGateWakeups:        telemetryComp.NewCounter("observer", telemetryCalmGateWakeups, []string{"reason"}, "Number of series wakeups from CalmSeriesGate by reason"),
		kindProcessingTime:     telemetryComp.NewGauge("observer", telemetryKindProcessingTimeNs, []string{"detector", "kind"}, "Mean detector call duration in nanoseconds over the publication interval"),
		kindProcessingCalls:    telemetryComp.NewCounter("observer", telemetryKindProcessingCalls, []string{"detector", "kind"}, "Detector calls by registration kind"),
		observationsAccepted:   observationsAccepted,
		observationsDropped: telemetryComp.NewCounter(
			"observer",
			telemetryObservationsDropped,
			[]string{"kind", "source"},
			"Observations dropped because a bounded observer admission queue was full, tagged by kind and source",
		),
		logPatternCount:        logPatternCount,
		logMetricsPatternCount: logMetricsPatternCount,
		logsAcceptedBytes:      logsAcceptedBytes,
		filteredLogs:           filteredLogs,
		filteredMetrics:        filteredMetrics,
		seriesCount: telemetryComp.NewGauge(
			"observer",
			telemetrySeriesCount,
			nil,
			"Number of non-telemetry series currently stored in observer storage",
		),
		seriesFresh: telemetryComp.NewCounter(
			"observer",
			telemetrySeriesFresh,
			nil,
			"Number of non-telemetry series whose latest bucket visible at the sampled cutoff is newer than the previous cutoff",
		),
		logsInFlight:              logsInFlight,
		storageEvicted:            storageEvicted,
		errorCountCapacityDropped: errorCountCapacityDropped,
		storageCapHit:             storageCapHit,
		anomalyDedupEvicted: telemetryComp.NewCounter(
			"observer",
			telemetryAnomalyDedupEvicted,
			[]string{"reason"},
			"Number of anomaly dedup entries evicted by reason",
		),
		advanceSkipped: telemetryComp.NewCounter(
			"observer",
			telemetryAdvanceSkipped,
			[]string{"reason"},
			"Number of skipped advance requests by trigger reason",
		),
		inputRateLimiterDrop: inputRateLimiterDrop,
		processingTime: telemetryComp.NewGauge(
			"observer",
			telemetryDetectorProcessingTimeNs,
			[]string{"detector"},
			"Per-detector processing time in nanoseconds",
		),
		detectorEmissions: telemetryComp.NewCounter(
			"observer",
			telemetryDetectorEmissions,
			[]string{"detector", "severity"},
			"Deduplicated detector emissions by score severity before correlation and reporting",
		),
		scorerGauges: newScorerGauges(
			telemetryComp, telemetryScorerEWMA, telemetryScorerEWMAFinalized, telemetryScorerSeverity, "scorer",
		),
		scopedActiveScopes: telemetryComp.NewGauge(
			"observer",
			telemetryScopedScorerActiveScopes,
			nil,
			"Number of active per-service child scorers",
		),
		scopedEvictedScopes: telemetryComp.NewCounter(
			"observer",
			telemetryScopedScorerEvictedScopes,
			[]string{"reason"},
			"Number of per-service child scorers evicted, tagged by reason",
		),
		scopedAnomalies: telemetryComp.NewCounter(
			"observer",
			telemetryScopedScorerAnomalies,
			[]string{"status"},
			"Anomalies processed by the scoped scorer, tagged by status",
		),
		scopedScorerGauges: newScorerGauges(
			telemetryComp,
			telemetryScopedScorerEWMA,
			telemetryScopedScorerEWMAFinalized,
			telemetryScopedScorerSeverity,
			"service",
		),
		filteredLogsBatch: newBatchedSimpleCounter(batch, func() telemetry.SimpleCounter {
			return filteredLogs.WithValues()
		}),
		inputRateLimiterDropBatch: newBatchedTaggedCounter(batch, inputRateLimiterDrop, func(key rateLimiterDropKey) []string {
			return []string{key.source, key.priority}
		}),
		logsAcceptedBatch: newBatchedTaggedCounter(batch, observationsAccepted, func(source string) []string {
			return []string{"logs", source}
		}),
		logsAcceptedBytesBatch: newBatchedTaggedCounter(batch, logsAcceptedBytes, func(source string) []string {
			return []string{source}
		}),
		filteredMetricsBatch: newBatchedTaggedCounter(batch, filteredMetrics, func(source string) []string {
			return []string{source}
		}),
		storageEvictedBatch: newBatchedTaggedCounter(engineBatch, storageEvicted, func(reason string) []string {
			return []string{reason}
		}),
		storageCapHitBatch: newBatchedSimpleCounter(engineBatch, func() telemetry.SimpleCounter {
			return storageCapHit.WithValues()
		}),
		errorCountCapacityBatch: newBatchedSimpleCounter(engineBatch, func() telemetry.SimpleCounter {
			return errorCountCapacityDropped.WithValues()
		}),
	}

	newConditionalPullGauge(
		batch,
		func() telemetry.SimpleGauge { return logPatternCount.WithValues() },
		tel.logPatternCountEnabled.Load,
		func() float64 { return float64(tel.logPatternCountVal.Load()) },
	)
	newConditionalPullGauge(
		batch,
		func() telemetry.SimpleGauge { return logMetricsPatternCount.WithValues() },
		tel.logMetricsPatternCountEnabled.Load,
		func() float64 { return float64(tel.logMetricsPatternCountVal.Load()) },
	)
	tel.metricsAcceptedBatch.tel = tel
	batch.Register(&tel.metricsAcceptedBatch)

	tel.filteredAgentSharded = newShardedAtomicCounter(batch, func() telemetry.SimpleCounter {
		return filteredMetrics.WithValues(observerdef.AgentNamespace)
	})
	tel.droppedMetricsAgentSharded = newShardedAtomicCounter(batch, func() telemetry.SimpleCounter {
		return tel.observationsDropped.WithValues("metrics", observerdef.AgentNamespace)
	})
	tel.filteredLogsSharded = newShardedAtomicCounter(batch, func() telemetry.SimpleCounter {
		return filteredLogs.WithValues()
	})
	tel.droppedLogsInternal = newShardedAtomicCounter(batch, func() telemetry.SimpleCounter {
		return tel.observationsDropped.WithValues("logs", "internal")
	})
	tel.droppedLogsKubelet = newShardedAtomicCounter(batch, func() telemetry.SimpleCounter {
		return tel.observationsDropped.WithValues("logs", "kubelet")
	})
	tel.droppedLogsContainers = newShardedAtomicCounter(batch, func() telemetry.SimpleCounter {
		return tel.observationsDropped.WithValues("logs", "containers")
	})

	return tel
}

func (t *observerTelemetry) flush() {
	if t == nil || t.batch == nil {
		return
	}
	t.batch.FlushAll()
}

func (t *observerTelemetry) flushEngine() {
	if t == nil || t.engineBatch == nil {
		return
	}
	t.engineBatch.FlushAll()
}

func (t *observerTelemetry) recordObservationAccepted(kind, source string) {
	t.observationsAccepted.Inc(kind, source)
}

func (t *observerTelemetry) recordObservationsAccepted(kind, source string, count uint64) {
	if count == 0 {
		return
	}
	if count == 1 {
		t.observationsAccepted.Inc(kind, source)
		return
	}
	t.observationsAccepted.Add(float64(count), kind, source)
}

func (t *observerTelemetry) recordObservationDropped(kind, source string) {
	t.recordObservationsDropped(kind, source, 1)
}

func (t *observerTelemetry) recordObservationsDropped(kind, source string, count uint64) {
	if count == 0 {
		return
	}
	t.observationsDropped.Add(float64(count), kind, source)
}

func (t *observerTelemetry) setLogPatternCount(count int) {
	t.logPatternCountVal.Store(int64(count))
	t.logPatternCountEnabled.Store(true)
}

func (t *observerTelemetry) setLogMetricsPatternCount(count int) {
	t.logMetricsPatternCountVal.Store(int64(count))
	t.logMetricsPatternCountEnabled.Store(true)
}

func (t *observerTelemetry) recordLogAccepted(source string, sizeBytes int) {
	t.logsAcceptedBatch.Add(source, 1)
	if sizeBytes > 0 {
		t.logsAcceptedBytesBatch.Add(source, uint64(sizeBytes))
	}
}

func (t *observerTelemetry) recordLogAcceptedDirect(source string, sizeBytes int) {
	t.recordObservationAccepted("logs", source)
	if sizeBytes > 0 {
		t.logsAcceptedBytes.Add(float64(sizeBytes), source)
	}
}

func (t *observerTelemetry) recordMetricAccepted(source string) {
	t.metricsAcceptedBatch.add(source)
}

func (t *observerTelemetry) recordMetricAcceptedDirect(source string) {
	t.recordObservationAccepted("metrics", source)
}

func (t *observerTelemetry) recordMetricsAccepted(source string, count uint64) {
	t.recordObservationsAccepted("metrics", source, count)
}

func (t *observerTelemetry) recordFilteredLog() {
	t.filteredLogsBatch.Add(1)
}

func (t *observerTelemetry) recordFilteredLogDirect() {
	t.filteredLogs.WithValues().Inc()
}

func (t *observerTelemetry) recordFilteredMetric(source string) {
	t.filteredMetricsBatch.Add(source, 1)
}

func (t *observerTelemetry) recordFilteredMetricDirect(source string) {
	t.filteredMetrics.Add(1, source)
}

func (t *observerTelemetry) incrementLogsInFlight(logSource string) {
	t.inFlightCounter(logSource).Add(1)
}

func (t *observerTelemetry) decrementLogsInFlight(logSource string) {
	counter := t.inFlightCounter(logSource)
	inFlight := counter.Add(-1)
	if inFlight < 0 {
		counter.Store(0)
	}
}

func (t *observerTelemetry) initLogsInFlight() {
	t.logsInFlightOnce.Do(func() {
		t.logsInFlight.Set(0, "internal")
		t.logsInFlight.Set(0, "kubelet")
		t.logsInFlight.Set(0, "containers")
		if t.batch == nil {
			return
		}
		newPullGauge(t.batch, t.logsInFlight.WithValues("internal"), func() float64 {
			return float64(max(t.inFlightInternal.value.Load(), 0))
		})
		newPullGauge(t.batch, t.logsInFlight.WithValues("kubelet"), func() float64 {
			return float64(max(t.inFlightKubelet.value.Load(), 0))
		})
		newPullGauge(t.batch, t.logsInFlight.WithValues("containers"), func() float64 {
			return float64(max(t.inFlightContainers.value.Load(), 0))
		})
	})
}

func (t *observerTelemetry) setSeriesCount(count int) {
	t.seriesCount.Set(float64(count))
}

func (t *observerTelemetry) recordFreshSeries(count int) {
	if count <= 0 {
		return
	}
	t.seriesFresh.Add(float64(count))
}

func (t *observerTelemetry) recordStorageSeriesEvicted(reason string, count int) {
	if count <= 0 {
		return
	}
	t.storageEvictedBatch.Add(reason, uint64(count))
}

func (t *observerTelemetry) recordStorageCapacityHit() {
	t.storageCapHitBatch.Add(1)
}

func (t *observerTelemetry) recordAnomalyDedupEvicted(reason string, count int) {
	if count <= 0 {
		return
	}
	t.anomalyDedupEvicted.Add(float64(count), reason)
}

func (t *observerTelemetry) recordAdvanceSkipped(reason string) {
	t.advanceSkipped.Add(1, reason)
}

func (t *observerTelemetry) recordInputRateLimiterDropped(source, priority string) {
	t.inputRateLimiterDropBatch.Add(rateLimiterDropKey{source: source, priority: priority}, 1)
}

func (t *observerTelemetry) recordDetectorEmission(detector, kind, severity string, count uint64) {
	t.detectorEmissions.Add(float64(count), detector, severity)
	t.kindEmissions.Add(float64(count), detector, kind, severity)
}

func (t *observerTelemetry) recordGatedDetections(detector, kind, gate string, count uint64) {
	if count == 0 {
		return
	}
	t.gatedDetections.Add(float64(count), detector, kind, gate)
}

func (t *observerTelemetry) recordCalmGateTelemetry(snap calmGateTelemetrySnapshot) {
	t.calmGateSleepingSeries.Set(float64(snap.sleepingSeries))
	if snap.skippedUpdates > 0 {
		t.calmGateSkippedUpdates.Add(float64(snap.skippedUpdates))
	}
	if snap.entriesConst > 0 {
		t.calmGateEntries.Add(float64(snap.entriesConst), "const")
	}
	if snap.entriesRelBox > 0 {
		t.calmGateEntries.Add(float64(snap.entriesRelBox), "rel_box")
	}
	if snap.entriesMAD > 0 {
		t.calmGateEntries.Add(float64(snap.entriesMAD), "mad_z")
	}
	if snap.wakeupsBound > 0 {
		t.calmGateWakeups.Add(float64(snap.wakeupsBound), "bound")
	}
	if snap.wakeupsTTL > 0 {
		t.calmGateWakeups.Add(float64(snap.wakeupsTTL), "ttl")
	}
}

func (t *observerTelemetry) inFlightCounter(logSource string) *atomic.Int64 {
	switch logSource {
	case "internal":
		return &t.inFlightInternal.value
	case "kubelet":
		return &t.inFlightKubelet.value
	default:
		return &t.inFlightContainers.value
	}
}

func classifyLogSource(source string, tags []string) string {
	if source == "agent_logs" {
		return "internal"
	}
	if slices.Contains(tags, "source:kubelet") {
		return "kubelet"
	}
	return "containers"
}

// classifyLogSourceByOrigin resolves the log source category without inspecting
// tags when either the handle source or the log's origin source is known.
func classifyLogSourceByOrigin(handleSource, rawSource string) string {
	if handleSource == "agent_logs" || rawSource == agentLogSource {
		return "internal"
	}
	if rawSource == "kubelet" {
		return "kubelet"
	}
	if rawSource != "" {
		return "containers"
	}
	return ""
}

func (t *observerTelemetry) recordDetectorTiming(detector, kind string, meanNs float64, calls uint64) {
	t.processingTime.Set(meanNs, detector)
	t.kindProcessingTime.Set(meanNs, detector, kind)
	t.kindProcessingCalls.Add(float64(calls), detector, kind)
}

func (t *observerTelemetry) recordMetricKindTransitions(from, to string, count uint64) {
	t.metricKindTransitions.Add(float64(count), from, to)
}

func (t *observerTelemetry) setScopedScorerActiveScopes(count int) {
	t.scopedActiveScopes.Set(float64(count))
}

func (t *observerTelemetry) recordScopedScorerEvicted(reason string) {
	if reason == "" {
		return
	}
	t.scopedEvictedScopes.Add(1, reason)
}

func (t *observerTelemetry) recordScopedScorerAnomalies(status string, count uint64) {
	if count == 0 {
		return
	}
	t.scopedAnomalies.Add(float64(count), status)
}

func (t *observerTelemetry) recordErrorCountCapacityHit() {
	if t != nil {
		t.errorCountCapacityBatch.Add(1)
	}
}

type flushable interface {
	Flush()
}

// telemetryBatcher owns all periodic telemetry flush targets.
type telemetryBatcher struct {
	mu        sync.Mutex
	itemsList []flushable
	items     atomic.Pointer[[]flushable]
}

func (batch *telemetryBatcher) Register(item flushable) {
	batch.mu.Lock()
	batch.itemsList = append(batch.itemsList, item)
	snapshot := make([]flushable, len(batch.itemsList))
	copy(snapshot, batch.itemsList)
	batch.items.Store(&snapshot)
	batch.mu.Unlock()
}

// FlushAll publishes all registered items; callers must serialize FlushAll calls with each other and with single-goroutine writers.
func (batch *telemetryBatcher) FlushAll() {
	ptr := batch.items.Load()
	if ptr == nil {
		return
	}
	for _, item := range *ptr {
		item.Flush()
	}
}

// batchedSimpleCounter batches a tagless counter on a single goroutine.
type batchedSimpleCounter struct {
	resolve func() telemetry.SimpleCounter
	counter telemetry.SimpleCounter
	pending uint64
}

func newBatchedSimpleCounter(batch *telemetryBatcher, resolve func() telemetry.SimpleCounter) *batchedSimpleCounter {
	item := &batchedSimpleCounter{resolve: resolve}
	batch.Register(item)
	return item
}

func (item *batchedSimpleCounter) Add(delta uint64) {
	item.pending += delta
}

func (item *batchedSimpleCounter) Flush() {
	if item.pending == 0 {
		return
	}
	if item.counter == nil {
		item.counter = item.resolve()
	}
	item.counter.Add(float64(item.pending))
	item.pending = 0
}

// batchedTaggedCounter batches a bounded-tag counter on a single goroutine.
type batchedTaggedCounter[K comparable] struct {
	counter  telemetry.Counter
	toTags   func(K) []string
	pending  map[K]uint64
	resolved map[K]telemetry.SimpleCounter
}

func newBatchedTaggedCounter[K comparable](
	batch *telemetryBatcher,
	counter telemetry.Counter,
	toTags func(K) []string,
) *batchedTaggedCounter[K] {
	item := &batchedTaggedCounter[K]{
		counter:  counter,
		toTags:   toTags,
		pending:  make(map[K]uint64),
		resolved: make(map[K]telemetry.SimpleCounter),
	}
	batch.Register(item)
	return item
}

func (item *batchedTaggedCounter[K]) Add(key K, delta uint64) {
	item.pending[key] += delta
}

func (item *batchedTaggedCounter[K]) Flush() {
	for key, delta := range item.pending {
		if delta == 0 {
			continue
		}
		simple, ok := item.resolved[key]
		if !ok {
			simple = item.counter.WithValues(item.toTags(key)...)
			item.resolved[key] = simple
		}
		simple.Add(float64(delta))
		item.pending[key] = 0
	}
}

const counterShards = 16

type paddedUint64 struct {
	value atomic.Uint64
	_     [56]byte
}

// shardedAtomicCounter batches concurrent producer updates without locks or time checks.
type shardedAtomicCounter struct {
	resolve func() telemetry.SimpleCounter
	counter telemetry.SimpleCounter
	shards  [counterShards]paddedUint64
}

func newShardedAtomicCounter(batch *telemetryBatcher, resolve func() telemetry.SimpleCounter) *shardedAtomicCounter {
	item := &shardedAtomicCounter{resolve: resolve}
	batch.Register(item)
	return item
}

func (item *shardedAtomicCounter) Add(shardKey uint64, delta uint64) {
	idx := ((shardKey ^ (shardKey >> 32)) * 0x9e3779b97f4a7c15) >> 60
	item.shards[idx].value.Add(delta)
}

func (item *shardedAtomicCounter) Flush() {
	var total uint64
	for idx := range item.shards {
		total += item.shards[idx].value.Swap(0)
	}
	if total == 0 {
		return
	}
	if item.counter == nil {
		item.counter = item.resolve()
	}
	item.counter.Add(float64(total))
}

// pullGauge publishes a gauge value on each flush tick.
type pullGauge struct {
	resolve func() telemetry.SimpleGauge
	gauge   telemetry.SimpleGauge
	read    func() float64
	enabled func() bool
}

func newPullGauge(batch *telemetryBatcher, gauge telemetry.SimpleGauge, read func() float64) *pullGauge {
	item := &pullGauge{gauge: gauge, read: read}
	batch.Register(item)
	return item
}

func newConditionalPullGauge(batch *telemetryBatcher, resolve func() telemetry.SimpleGauge, enabled func() bool, read func() float64) *pullGauge {
	item := &pullGauge{resolve: resolve, enabled: enabled, read: read}
	batch.Register(item)
	return item
}

func (item *pullGauge) Flush() {
	if item.enabled != nil && !item.enabled() {
		return
	}
	if item.gauge == nil {
		item.gauge = item.resolve()
	}
	item.gauge.Set(item.read())
}
