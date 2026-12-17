// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
)

// stateView provides read-only access to engine state.
// This is the primary introspection surface for consumers like the testbench UI.
// It computes views over existing engine state rather than maintaining a separate copy.
type stateView struct {
	engine *engine
}

// StateView returns a stateView backed by this engine's current state.
func (e *engine) StateView() *stateView {
	return &stateView{engine: e}
}

// --- Storage access ---

// ListSeries returns metadata for all series matching the filter.
func (sv *stateView) ListSeries(filter observerdef.SeriesFilter) []observerdef.SeriesMeta {
	return sv.engine.storage.ListSeries(filter)
}

// GetSeriesRange returns points within a time range for a series.
func (sv *stateView) GetSeriesRange(ref observerdef.SeriesRef, start, end int64, agg observerdef.Aggregate) *observerdef.Series {
	return sv.engine.storage.GetSeriesRange(ref, start, end, agg)
}

// ScenarioBounds returns the time bounds of stored data.
func (sv *stateView) ScenarioBounds() (start int64, end int64, ok bool) {
	return sv.engine.storage.TimeBounds()
}

// --- Anomaly access ---

// Anomalies returns a copy of raw anomalies when replay/debug history is enabled.
// Live production mode deliberately returns an empty slice.
func (sv *stateView) Anomalies() []observerdef.Anomaly {
	return sv.engine.RawAnomalies()
}

// DetectorOutputAnomalies returns every detector result before downstream
// filtering when replay tracking is enabled.
func (sv *stateView) DetectorOutputAnomalies() []observerdef.Anomaly {
	return sv.engine.DetectorOutputAnomalies()
}

// ScoreState returns a snapshot of the scorer's accumulated state.
// Returns an empty AnomalyScoreState if no scorer is configured.
func (sv *stateView) ScoreState() observerdef.AnomalyScoreState {
	sv.engine.mu.RLock()
	defer sv.engine.mu.RUnlock()
	if sv.engine.scorer == nil {
		return observerdef.AnomalyScoreState{}
	}
	return sv.engine.scorer.ScoreState()
}

// ScorerHistory returns the original replay's scorer timeline.
func (sv *stateView) ScorerHistory() ScorerHistory {
	sv.engine.mu.RLock()
	scorer := sv.engine.scorer
	sv.engine.mu.RUnlock()
	if scorer == nil {
		return ScorerHistory{}
	}
	return scorer.historyState()
}

// TotalAnomalyCount returns the total number of anomalies ever detected.
func (sv *stateView) TotalAnomalyCount() int {
	return sv.engine.TotalAnomalyCount()
}

// ChronicMuteStats returns a snapshot of chronic mute state, or nil when disabled.
func (sv *stateView) ChronicMuteStats() *ChronicMuteStats {
	sv.engine.mu.RLock()
	cm := sv.engine.chronicMute
	sv.engine.mu.RUnlock()
	if cm == nil {
		return nil
	}
	stats := cm.stats()
	return &stats
}

// UniqueAnomalySourceCount returns the number of unique metric sources that had anomalies.
func (sv *stateView) UniqueAnomalySourceCount() int {
	return sv.engine.UniqueAnomalySourceCount()
}

// --- Detector info ---

// ListDetectors returns info about all detectors currently in the engine.
func (sv *stateView) ListDetectors() []ComponentStateInfo {
	sv.engine.mu.RLock()
	defer sv.engine.mu.RUnlock()

	result := make([]ComponentStateInfo, len(sv.engine.detectors))
	for i, d := range sv.engine.detectors {
		result[i] = ComponentStateInfo{
			Name:    d.detector.Name(),
			Enabled: true, // detectors in the engine are always enabled
		}
	}
	return result
}

// DetectorAnomalies returns anomalies from a specific detector, filtered from the
// raw anomaly set. Computes on read rather than maintaining a per-detector index.
func (sv *stateView) DetectorAnomalies(name string) []observerdef.Anomaly {
	all := sv.engine.RawAnomalies()
	var result []observerdef.Anomaly
	for _, a := range all {
		if a.DetectorName == name {
			result = append(result, a)
		}
	}
	return result
}

// AnomaliesByDetector returns all anomalies grouped by detector name.
// Computes on read from the raw anomaly set.
func (sv *stateView) AnomaliesByDetector() map[string][]observerdef.Anomaly {
	all := sv.engine.RawAnomalies()
	result := make(map[string][]observerdef.Anomaly)
	for _, a := range all {
		result[a.DetectorName] = append(result[a.DetectorName], a)
	}
	return result
}

// AnomaliesForSource returns anomalies matching a specific SeriesDescriptor.
// Computes on read from the raw anomaly set.
func (sv *stateView) AnomaliesForSource(sd observerdef.SeriesDescriptor) []observerdef.Anomaly {
	targetKey := sd.Key()
	all := sv.engine.RawAnomalies()
	var result []observerdef.Anomaly
	for _, a := range all {
		if a.Source.Key() == targetKey {
			result = append(result, a)
		}
	}
	return result
}

// --- Correlator info ---

// ListCorrelators returns info about all correlators currently in the engine.
func (sv *stateView) ListCorrelators() []ComponentStateInfo {
	sv.engine.mu.RLock()
	defer sv.engine.mu.RUnlock()

	result := make([]ComponentStateInfo, len(sv.engine.correlators))
	for i, c := range sv.engine.correlators {
		result[i] = ComponentStateInfo{
			Name:    c.Name(),
			Enabled: true, // correlators in the engine are always enabled
		}
	}
	return result
}

// ActiveCorrelations returns current sliding-window correlations from all correlators.
func (sv *stateView) ActiveCorrelations() []observerdef.ActiveCorrelation {
	sv.engine.mu.RLock()
	defer sv.engine.mu.RUnlock()

	var result []observerdef.ActiveCorrelation
	for _, c := range sv.engine.correlators {
		result = append(result, c.ActiveCorrelations()...)
	}
	return result
}

// CorrelationHistory returns all correlations ever detected across the full run.
// Unlike ActiveCorrelations, this preserves correlations that correlators have
// evicted from their sliding windows, making it suitable for replay/testbench/headless use.
// It merges the accumulated history with current correlator state so that
// correlations injected outside the normal Advance flow are also visible.
func (sv *stateView) CorrelationHistory() []observerdef.ActiveCorrelation {
	sv.engine.mu.RLock()
	defer sv.engine.mu.RUnlock()

	accumulated := sv.engine.AccumulatedCorrelations()
	seen := make(map[string]bool, len(accumulated))
	for _, ac := range accumulated {
		seen[ac.Pattern] = true
	}

	// Include any current correlator state not yet in the accumulated set.
	for _, c := range sv.engine.correlators {
		for _, ac := range c.ActiveCorrelations() {
			if !seen[ac.Pattern] {
				accumulated = append(accumulated, ac)
				seen[ac.Pattern] = true
			}
		}
	}

	return accumulated
}

// --- Scheduling state ---

// LastAnalyzedTime returns the data timestamp up to which detection has run.
func (sv *stateView) LastAnalyzedTime() int64 {
	sv.engine.mu.RLock()
	defer sv.engine.mu.RUnlock()
	return sv.engine.lastAnalyzedDataTime
}

// LatestDataTime returns the latest data timestamp seen across all ingested observations.
func (sv *stateView) LatestDataTime() int64 {
	sv.engine.mu.RLock()
	defer sv.engine.mu.RUnlock()
	return sv.engine.latestDataTime
}

// TotalSeriesCount returns the number of unique non-telemetry metric series.
func (sv *stateView) TotalSeriesCount() int {
	return sv.engine.storage.TotalSeriesCount()
}

// TotalSampleCount returns the total number of stored data points, excluding the given namespace.
func (sv *stateView) TotalSampleCount(excludeNamespace string) int64 {
	return sv.engine.storage.TotalSampleCount(excludeNamespace)
}

// MaxTimestamp returns the latest timestamp across all stored series.
func (sv *stateView) MaxTimestamp() int64 {
	return sv.engine.storage.MaxTimestamp()
}

// GetSeriesAll returns all points for a series from the beginning.
// Equivalent to GetSeriesRange(ref, 0, MaxTimestamp, agg) but without needing the max.
func (sv *stateView) GetSeriesAll(ref observerdef.SeriesRef, agg observerdef.Aggregate) *observerdef.Series {
	return sv.engine.storage.GetSeriesRange(ref, 0, sv.engine.storage.MaxTimestamp(), agg)
}
