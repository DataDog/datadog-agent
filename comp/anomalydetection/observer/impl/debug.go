// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
)

// DebugView is a read-only introspection surface implemented by observerImpl.
// It is defined in observer/impl (not observer/def) so production code is never
// coupled to the debug surface. The testbench obtains it via type assertion:
//
//	debug := obs.(observerimpl.DebugView)
type DebugView interface {
	StateView() StateView
	CatalogEntries() []CatalogEntry
	// Flush blocks until all observations queued in the dispatch channel have
	// been processed by the engine. The testbench calls this after feeding
	// parquet data to ensure StateView reflects all ingested observations.
	Flush()
	// Reset clears all engine state, resets storage, and reconfigures components.
	// storageCfg is forwarded to the engine so callers control retention policy
	// (e.g. testbench passes StorageConfig{PointRetentionSecs: 0} for unbounded replay storage).
	// It returns an error if the new component set is invalid.
	Reset(settings ComponentSettings, storageCfg StorageConfig) error
	// GetReplayProgress returns lock-free replay progress counters.
	GetReplayProgress() ReplayProgress
	// GetEffectiveConfig builds the resolved, post-normalization observer
	// configuration currently active in the engine.
	GetEffectiveConfig() (EffectiveObserverConfig, error)
	// SetReplayPhase updates the replay phase string for progress reporting.
	SetReplayPhase(phase string)
	// ExtractorCount returns the number of extractors active in the engine.
	ExtractorCount() int
	// AddTelemetry writes a data point into the engine's telemetry namespace.
	// Used by the testbench to store per-detector timing stats for UI display.
	AddTelemetry(name string, value float64, timestamp int64, tags []string, metricType metrics.MetricType)
	// ReplayStoredData resets analysis state (preserving extractor context)
	// then replays all data currently in storage through the scheduler in
	// chronological order. Call after Flush(). It returns an error if the
	// analysis state cannot be reset.
	ReplayStoredData() error
	// StorageReader returns a read-only view of the engine's time-series storage.
	// Used by the testbench to compute windowed log rates in change messages.
	StorageReader() observerdef.StorageReader
	// IngestMetricSync feeds a metric directly into the engine, bypassing
	// the dispatch channel. Synchronous: returns after IngestMetric and any
	// scheduler-triggered advances complete. contextKey must be non-zero.
	// Testbench-only.
	IngestMetricSync(source string, sample observerdef.MetricView, contextKey uint64)
	// IngestLogAndAdvance feeds a log directly into the engine and synchronously
	// executes scheduler-triggered advances. Used by one-shot headless streams.
	IngestLogAndAdvance(source string, msg observerdef.LogView)
	// FinishReplayStream flushes the scheduler at end-of-input without resetting
	// analysis state or replaying retained storage.
	FinishReplayStream()
	// IngestLogForReplay feeds a log directly into the engine without driving
	// any scheduler-triggered advances. Used while pre-loading retained data so
	// that extractor state is built up and log
	// metrics are written to storage, but detector/correlator advances are
	// deferred to the subsequent ReplayStoredData call.
	IngestLogForReplay(source string, msg observerdef.LogView)
}

// StateView is a read-only window into engine state.
// All methods correspond to existing methods on the unexported stateView struct
// in stateview.go — they are being promoted to a public interface.
type StateView interface {
	// Storage
	ListSeries(filter observerdef.SeriesFilter) []observerdef.SeriesMeta
	GetSeriesRange(ref observerdef.SeriesRef, start, end int64, agg observerdef.Aggregate) *observerdef.Series
	PointCountUpTo(ref observerdef.SeriesRef, endTime int64) int
	ScenarioBounds() (start, end int64, ok bool)

	// Anomalies (full history is available only when replay/debug tracking is enabled)
	Anomalies() []observerdef.Anomaly
	// DetectorOutputAnomalies returns every detector result before downstream
	// filtering when replay tracking is enabled.
	DetectorOutputAnomalies() []observerdef.Anomaly
	TotalAnomalyCount() int

	// Scoring
	ScoreState() observerdef.AnomalyScoreState
	// ScorerHistory returns the original replay's scorer timeline when history
	// tracking is enabled.
	ScorerHistory() ScorerHistory
	UniqueAnomalySourceCount() int
	DetectorAnomalies(name string) []observerdef.Anomaly
	AnomaliesByDetector() map[string][]observerdef.Anomaly
	AnomaliesForSource(sd observerdef.SeriesDescriptor) []observerdef.Anomaly

	// Correlations
	ActiveCorrelations() []observerdef.ActiveCorrelation
	CorrelationHistory() []observerdef.ActiveCorrelation

	// Detector / correlator metadata
	ListDetectors() []ComponentStateInfo
	ListCorrelators() []ComponentStateInfo

	// Timing
	LastAnalyzedTime() int64
	LatestDataTime() int64
	MaxTimestamp() int64

	// Storage stats
	TotalSeriesCount() int
	TotalSampleCount(excludeNamespace string) int64

	// GetSeriesAll returns all points for a series.
	GetSeriesAll(ref observerdef.SeriesRef, agg observerdef.Aggregate) *observerdef.Series
}

// ComponentStateInfo describes a component currently active in the engine.
type ComponentStateInfo struct {
	Name    string
	Enabled bool
}

// ScorerHistory is the replay-only record of one scorer run.
type ScorerHistory struct {
	Available    bool                              `json:"available"`
	Buckets      []observerdef.AnomalyScoreBucket  `json:"buckets"`
	Events       []severityeventsdef.SeverityEvent `json:"events"`
	Reports      []ScorerHistoryReport             `json:"reports"`
	Inputs       []ScorerHistoryInput              `json:"inputs"`
	Arrivals     []observerdef.Anomaly             `json:"arrivals"`
	Advances     []ScorerHistoryAdvance            `json:"advances"`
	Config       observerdef.AnomalyScorerConfig   `json:"config"`
	CooldownSecs int64                             `json:"cooldown_secs"`
}

// ScorerHistoryReport is the contributor snapshot captured when an episode
// starts.
type ScorerHistoryReport struct {
	Timestamp    int64                           `json:"timestamp"`
	Contributors []observerdef.ScorerContributor `json:"contributors"`
}

// ScorerHistoryInput records when the scorer actually consumed an anomaly.
type ScorerHistoryInput struct {
	ScoringSecond int64               `json:"scoring_second"`
	Anomaly       observerdef.Anomaly `json:"anomaly"`
}

// ScorerHistoryAdvance records one Advance call boundary so a replay can
// reproduce the exact arrival batching.
type ScorerHistoryAdvance struct {
	DataTime   int64 `json:"data_time"`
	ArrivalEnd int   `json:"arrival_end"`
}

// Ensure observerImpl satisfies DebugView at compile time.
var _ DebugView = (*observerImpl)(nil)
