// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package observerimpl

import (
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/logging"
	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
)

// LogFailureDetectorName identifies the error-rate changepoint detector.
const LogFailureDetectorName = "log_failure"

// LogFailureConfig configures the ScanMW error-rate detector and its anomaly
// scorer weight multiplier.
type LogFailureConfig struct {
	WeightMultiplier  float64 `json:"weight_multiplier"`
	MinPoints         int     `json:"min_points"`
	MaxPoints         int     `json:"max_points"`
	MinSegment        int     `json:"min_segment"`
	MinRelativeChange float64 `json:"min_relative_change"`
	MinDelta          float64 `json:"min_delta"`
}

const (
	// defaultLogFailureWeightMultiplier weights error-rate changepoints as 4x
	// an ordinary ScanMW series so they meaningfully amplify corroborating
	// anomalies while still staying below HighThreshold on a single one-shot
	// changepoint.
	defaultLogFailureWeightMultiplier  = 4.0
	maxLogFailureWeightMultiplier      = 6.0
	defaultLogFailureMinPoints         = 30
	defaultLogFailureMaxPoints         = scanMaxPoints
	maxLogFailureRetainedPoints        = int(defaultLogCountRetentionSeconds/defaultLogCountBucketSeconds) + 1
	defaultLogFailureMinSegment        = 12
	defaultLogFailureMinRelativeChange = defaultStableMinRelativeChange
	defaultLogFailureMinDelta          = 1.0
)

// DefaultLogFailureConfig returns the default error-rate ScanMW configuration.
func DefaultLogFailureConfig() LogFailureConfig {
	return LogFailureConfig{
		WeightMultiplier:  defaultLogFailureWeightMultiplier,
		MinPoints:         defaultLogFailureMinPoints,
		MaxPoints:         defaultLogFailureMaxPoints,
		MinSegment:        defaultLogFailureMinSegment,
		MinRelativeChange: defaultLogFailureMinRelativeChange,
		MinDelta:          defaultLogFailureMinDelta,
	}
}

func validLogFailureWeightMultiplier(multiplier float64) bool {
	return !math.IsNaN(multiplier) && !math.IsInf(multiplier, 0) && multiplier > 0 && multiplier <= maxLogFailureWeightMultiplier
}

func validNonNegativeFinite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0
}

// readLogFailureConfig reads the Agent's log_failure settings. Invalid values
// fall back to safe defaults with a warning rather than blocking Observer startup.
func readLogFailureConfig(reader ConfigReader, prefix string) any {
	cfg := DefaultLogFailureConfig()
	if key := prefix + "weight_multiplier"; reader.IsConfigured(key) {
		if multiplier := reader.GetFloat64(key); validLogFailureWeightMultiplier(multiplier) {
			cfg.WeightMultiplier = multiplier
		} else {
			logging.Warnf("log_failure: %s must be in (0, %g], got %g — using default %g", key, maxLogFailureWeightMultiplier, multiplier, defaultLogFailureWeightMultiplier)
		}
	}
	if key := prefix + "min_points"; reader.IsConfigured(key) {
		if value := reader.GetInt(key); value >= 1 && value <= maxLogFailureRetainedPoints {
			cfg.MinPoints = value
		} else {
			logging.Warnf("log_failure: %s must be in [1, %d], got %d — using default %d", key, maxLogFailureRetainedPoints, value, defaultLogFailureMinPoints)
		}
	}
	if key := prefix + "max_points"; reader.IsConfigured(key) {
		if value := reader.GetInt(key); value >= 1 && value <= maxLogFailureRetainedPoints {
			cfg.MaxPoints = value
		} else {
			logging.Warnf("log_failure: %s must be in [1, %d], got %d — using default %d", key, maxLogFailureRetainedPoints, value, defaultLogFailureMaxPoints)
		}
	}
	if cfg.MaxPoints < cfg.MinPoints {
		logging.Warnf("log_failure: max_points=%d is below min_points=%d — using %d", cfg.MaxPoints, cfg.MinPoints, cfg.MinPoints)
		cfg.MaxPoints = cfg.MinPoints
	}
	if key := prefix + "min_segment"; reader.IsConfigured(key) {
		if value := reader.GetInt(key); value >= 1 {
			cfg.MinSegment = value
		} else {
			logging.Warnf("log_failure: %s must be >= 1, got %d — using default %d", key, value, defaultLogFailureMinSegment)
		}
	}
	if cfg.MinSegment > cfg.MaxPoints/2 {
		fallback := max(1, cfg.MaxPoints/2)
		logging.Warnf("log_failure: min_segment=%d exceeds half of max_points=%d — using %d", cfg.MinSegment, cfg.MaxPoints, fallback)
		cfg.MinSegment = fallback
	}
	if key := prefix + "min_relative_change"; reader.IsConfigured(key) {
		if value := reader.GetFloat64(key); validNonNegativeFinite(value) {
			cfg.MinRelativeChange = value
		} else {
			logging.Warnf("log_failure: %s must be a non-negative finite number, got %g — using default %g", key, value, defaultLogFailureMinRelativeChange)
		}
	}
	if key := prefix + "min_delta"; reader.IsConfigured(key) {
		if value := reader.GetFloat64(key); validNonNegativeFinite(value) {
			cfg.MinDelta = value
		} else {
			logging.Warnf("log_failure: %s must be a non-negative finite number, got %g — using default %g", key, value, defaultLogFailureMinDelta)
		}
	}
	return cfg
}

func (cfg LogFailureConfig) validate() error {
	if !validLogFailureWeightMultiplier(cfg.WeightMultiplier) {
		return errors.New("log_failure weight_multiplier must be in (0, 6]")
	}
	if cfg.MinPoints < 1 || cfg.MinPoints > maxLogFailureRetainedPoints {
		return fmt.Errorf("log_failure min_points must be in [1, %d]", maxLogFailureRetainedPoints)
	}
	if cfg.MaxPoints < cfg.MinPoints || cfg.MaxPoints > maxLogFailureRetainedPoints {
		return fmt.Errorf("log_failure max_points must be in [min_points, %d]", maxLogFailureRetainedPoints)
	}
	if cfg.MinSegment < 1 || cfg.MinSegment > cfg.MaxPoints/2 {
		return errors.New("log_failure min_segment must be between 1 and max_points/2")
	}
	if !validNonNegativeFinite(cfg.MinRelativeChange) {
		return errors.New("log_failure min_relative_change must be a non-negative finite number")
	}
	if !validNonNegativeFinite(cfg.MinDelta) {
		return errors.New("log_failure min_delta must be a non-negative finite number")
	}
	return nil
}

// LogFailureDetector detects upward changepoints in per-service error-count
// series using a dedicated ScanMWDetector. It bypasses MetricKindMatcher so
// both all-zero healthy baselines and noisy chronic error baselines are tracked
// cleanly, while suppressing downward recovery transitions after ScanMW
// re-baselines on them.
type LogFailureDetector struct {
	config   LogFailureConfig
	detector *ScanMWDetector
}

// NewLogFailureDetector constructs a LogFailureDetector with default settings.
func NewLogFailureDetector() *LogFailureDetector {
	return newLogFailureDetector(DefaultLogFailureConfig())
}

// newLogFailureDetector receives configuration validated by the catalog.
func newLogFailureDetector(cfg LogFailureConfig) *LogFailureDetector {
	scan := NewScanMWDetector(ScanMWConfig{
		MinPoints:  cfg.MinPoints,
		MaxPoints:  cfg.MaxPoints,
		MinSegment: cfg.MinSegment,
	})
	// Mirror ScanMW's normalized window parameters so effectiveConfig reflects
	// the live detector even when callers construct LogFailureConfig directly.
	cfg.MinPoints = scan.config.MinPoints
	cfg.MaxPoints = scan.config.MaxPoints
	cfg.MinSegment = scan.config.MinSegment
	return &LogFailureDetector{
		config:   cfg,
		detector: scan,
	}
}

func (d *LogFailureDetector) effectiveConfig() any { return d.config }

func (d *LogFailureDetector) DetectorPointWindow() observer.DetectorPointWindow {
	return d.detector.DetectorPointWindow()
}

func (*LogFailureDetector) Name() string                             { return LogFailureDetectorName }
func (d *LogFailureDetector) Ready() bool                            { return d.detector.Ready() }
func (d *LogFailureDetector) Reset()                                 { d.detector.Reset() }
func (d *LogFailureDetector) RemoveSeries(refs []observer.SeriesRef) { d.detector.RemoveSeries(refs) }

func (d *LogFailureDetector) Detect(storage observer.StorageReader, dataTime int64, filter observer.DetectionFilter) observer.DetectionResult {
	var out observer.DetectionResult
	if slices.Contains(filter.ExcludeNamespaces, LogErrorCountExtractorName) {
		return out
	}
	if filter.Namespace != "" && filter.Namespace != LogErrorCountExtractorName {
		return out
	}
	if filter.MetricType != nil && *filter.MetricType != metrics.CountType {
		return out
	}
	aggs, n := detectorAggregations(filter.Aggregations)
	aggs, n = detectorTypeAggregations(metrics.CountType, filter, aggs, n)
	if !slices.Contains(aggs[:n], observer.AggregateAverage) {
		return out
	}

	innerFilter := observer.DetectionFilter{
		Namespace:         LogErrorCountExtractorName,
		MetricKind:        filter.MetricKind,
		MetricType:        filter.MetricType,
		ExcludeNamespaces: filter.ExcludeNamespaces,
		Aggregations:      []observer.Aggregate{observer.AggregateAverage},
	}
	result := d.detector.Detect(storage, dataTime, innerFilter)
	if len(result.Anomalies) == 0 {
		return out
	}

	out.Anomalies = make([]observer.Anomaly, 0, len(result.Anomalies))
	for _, anomaly := range result.Anomalies {
		if anomaly.Source.Name != logErrorCountMetric || anomaly.LevelChange == nil {
			continue
		}
		before := anomaly.LevelChange.BeforeMedian
		after := anomaly.LevelChange.AfterMedian
		delta := after - before
		if math.IsNaN(delta) || math.IsInf(delta, 0) || delta <= 0 || delta < d.config.MinDelta {
			continue
		}
		if d.config.MinRelativeChange > 0 && !meetsRelativeChange(before, after, d.config.MinRelativeChange) {
			continue
		}
		anomaly.Type = observer.AnomalyTypeLog
		anomaly.DetectorName = LogFailureDetectorName + ":" + d.detector.Name()
		anomaly.Evidence = observer.EvidenceFailure
		anomaly.WeightMultiplier = d.config.WeightMultiplier
		out.Anomalies = append(out.Anomalies, anomaly)
	}
	return out
}

func hasLogFailureDetector(registrations []detectorRegistration) bool {
	for _, registration := range registrations {
		if registration.detector.Name() == LogFailureDetectorName {
			return true
		}
	}
	return false
}

// withLogFailureFilters hides error-count series from every other detector.
// Apply exclusions before selection/model initialization, not after Detect has
// already paid for the statistical models. Registration filters are owned copies.
func withLogFailureFilters(detectors []detectorRegistration) []detectorRegistration {
	if !hasLogFailureDetector(detectors) {
		return detectors
	}
	out := append([]detectorRegistration(nil), detectors...)
	for i := range out {
		if out[i].detector.Name() == LogFailureDetectorName {
			continue
		}
		namespaces := append([]string(nil), out[i].filter.ExcludeNamespaces...)
		out[i].filter.ExcludeNamespaces = append(namespaces, LogErrorCountExtractorName)
	}
	return out
}
