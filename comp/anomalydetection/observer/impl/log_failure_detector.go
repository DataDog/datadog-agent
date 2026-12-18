// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package observerimpl

import (
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/logging"
	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
)

// LogFailureDetectorName identifies the experimental history-free error rule.
const LogFailureDetectorName = "log_failure"

// LogFailureConfig holds the detector's scorer weight and repeated-error
// qualification thresholds: at least MinErrors errors across at least
// MinIntervals five-second intervals within WindowSeconds.
type LogFailureConfig struct {
	FailureWeight float64 `json:"failure_weight"`
	MinErrors     int     `json:"min_errors"`
	MinIntervals  int     `json:"min_intervals"`
	WindowSeconds int64   `json:"window_seconds"`
}

const (
	// defaultLogFailureWeight floors fresh evidence at Medium on its own
	// (1.5 × (1 − e^(−1/5)) ≈ 0.27, between Low 0.15 and High 0.40) while
	// combining with statistical anomalies to reach High.
	defaultLogFailureWeight        = 1.5
	maxLogFailureWeight            = 6.0
	defaultLogFailureMinErrors     = 10
	defaultLogFailureMinIntervals  = 3
	defaultLogFailureWindowSeconds = int64(30)
)

// DefaultLogFailureConfig returns the default repeated-error qualification rule.
func DefaultLogFailureConfig() LogFailureConfig {
	return LogFailureConfig{
		FailureWeight: defaultLogFailureWeight,
		MinErrors:     defaultLogFailureMinErrors,
		MinIntervals:  defaultLogFailureMinIntervals,
		WindowSeconds: defaultLogFailureWindowSeconds,
	}
}

func validLogFailureWeight(weight float64) bool {
	return !math.IsNaN(weight) && weight >= 0 && weight <= maxLogFailureWeight
}

func validLogFailureWindowSeconds(seconds int64) bool {
	return seconds >= defaultLogCountBucketSeconds &&
		seconds <= defaultLogCountRetentionSeconds &&
		seconds%defaultLogCountBucketSeconds == 0
}

func maxLogFailureIntervals(windowSeconds int64) int {
	return int(windowSeconds / defaultLogCountBucketSeconds)
}

// readLogFailureConfig reads the Agent's log_failure settings. Invalid values
// fall back to safe defaults with a warning rather than blocking Observer startup.
func readLogFailureConfig(reader ConfigReader, prefix string) any {
	cfg := DefaultLogFailureConfig()
	if key := prefix + "failure_weight"; reader.IsConfigured(key) {
		if weight := reader.GetFloat64(key); validLogFailureWeight(weight) {
			cfg.FailureWeight = weight
		} else {
			logging.Warnf("log_failure: %s must be in [0, %g], got %g — using default %g", key, maxLogFailureWeight, weight, defaultLogFailureWeight)
		}
	}
	if key := prefix + "min_errors"; reader.IsConfigured(key) {
		if minErrors := reader.GetInt(key); minErrors >= 1 {
			cfg.MinErrors = minErrors
		} else {
			logging.Warnf("log_failure: %s must be >= 1, got %d — using default %d", key, minErrors, defaultLogFailureMinErrors)
		}
	}
	if key := prefix + "window_seconds"; reader.IsConfigured(key) {
		if windowSecs := int64(reader.GetInt(key)); validLogFailureWindowSeconds(windowSecs) {
			cfg.WindowSeconds = windowSecs
		} else {
			logging.Warnf("log_failure: %s must be a multiple of %d in [%d, %d], got %d — using default %d",
				key, defaultLogCountBucketSeconds, defaultLogCountBucketSeconds, defaultLogCountRetentionSeconds, windowSecs, defaultLogFailureWindowSeconds)
		}
	}
	maxIntervals := maxLogFailureIntervals(cfg.WindowSeconds)
	if key := prefix + "min_intervals"; reader.IsConfigured(key) {
		if minIntervals := reader.GetInt(key); minIntervals >= 1 && minIntervals <= maxIntervals {
			cfg.MinIntervals = minIntervals
		} else {
			fallback := min(defaultLogFailureMinIntervals, maxIntervals)
			logging.Warnf("log_failure: %s must be in [1, %d] for window_seconds=%d, got %d — using %d",
				key, maxIntervals, cfg.WindowSeconds, minIntervals, fallback)
			cfg.MinIntervals = fallback
		}
	} else if cfg.MinIntervals > maxIntervals {
		logging.Warnf("log_failure: default min_intervals=%d exceeds max %d for window_seconds=%d — clamping to %d",
			cfg.MinIntervals, maxIntervals, cfg.WindowSeconds, maxIntervals)
		cfg.MinIntervals = maxIntervals
	}
	return cfg
}

func (cfg LogFailureConfig) validate() error {
	if !validLogFailureWeight(cfg.FailureWeight) {
		return errors.New("log_failure failure_weight must be between 0 and 6")
	}
	if cfg.MinErrors < 1 {
		return errors.New("log_failure min_errors must be at least 1")
	}
	if !validLogFailureWindowSeconds(cfg.WindowSeconds) {
		return fmt.Errorf("log_failure window_seconds must be a multiple of %d between %d and %d",
			defaultLogCountBucketSeconds, defaultLogCountBucketSeconds, defaultLogCountRetentionSeconds)
	}
	maxIntervals := maxLogFailureIntervals(cfg.WindowSeconds)
	if cfg.MinIntervals < 1 || cfg.MinIntervals > maxIntervals {
		return fmt.Errorf("log_failure min_intervals must be between 1 and %d for window_seconds=%d",
			maxIntervals, cfg.WindowSeconds)
	}
	return nil
}

// LogFailureDetector checks completed error-count intervals. It shares extraction,
// scope and classification with the statistical candidate, without model warmup.
// Runtime state is bounded by storage admission and removed on series eviction.
type LogFailureDetector struct {
	config       LogFailureConfig
	checkedUpTo  int64
	cachedSeries []observer.SeriesMeta
	cachedGen    uint64
	cacheValid   bool
	ready        bool
	points       []observer.Point
	lastRead     map[observer.SeriesRef]seriesStatus
}

// NewLogFailureDetector returns a detector configured with DefaultLogFailureConfig.
func NewLogFailureDetector() *LogFailureDetector {
	return newLogFailureDetector(DefaultLogFailureConfig())
}

// newLogFailureDetector receives configuration validated by the catalog.
func newLogFailureDetector(cfg LogFailureConfig) *LogFailureDetector {
	return &LogFailureDetector{config: cfg, lastRead: make(map[observer.SeriesRef]seriesStatus)}
}

func (d *LogFailureDetector) DetectorPointWindow() observer.DetectorPointWindow {
	return observer.DetectorPointWindow{MinPoints: d.config.MinIntervals, MaxPoints: maxLogFailureIntervals(d.config.WindowSeconds)}
}
func (*LogFailureDetector) Name() string  { return LogFailureDetectorName }
func (d *LogFailureDetector) Ready() bool { return d.ready }
func (d *LogFailureDetector) Reset()      { *d = *newLogFailureDetector(d.config) }
func (d *LogFailureDetector) RemoveSeries(refs []observer.SeriesRef) {
	for _, ref := range refs {
		delete(d.lastRead, ref)
	}
	// Clear references to evicted descriptors/tags while keeping the slice capacity.
	clear(d.cachedSeries)
	d.cachedSeries = d.cachedSeries[:0]
	d.cacheValid = false
}

type seriesMetaIntoLister interface {
	ListSeriesInto(filter observer.SeriesFilter, dst []observer.SeriesMeta) []observer.SeriesMeta
}

func (d *LogFailureDetector) Detect(storage observer.StorageReader, dataTime int64, filter observer.DetectionFilter) observer.DetectionResult {
	var out observer.DetectionResult
	for _, namespace := range filter.ExcludeNamespaces {
		if namespace == LogErrorCountExtractorName {
			return out
		}
	}
	aggs, n := detectorAggregations(filter.Aggregations)
	aggs, n = detectorTypeAggregations(metrics.CountType, filter, aggs, n)
	allowed := false
	for _, agg := range aggs[:n] {
		if agg == observer.AggregateAverage {
			allowed = true
		}
	}
	if !allowed {
		return out
	}
	// No model warmup: ready from the first check, so the baseline window
	// starts with the Observer rather than at the first failure.
	d.ready = true
	if !d.cacheValid || d.cachedGen != storage.SeriesGeneration() {
		selection := detectorSeriesFilter(filter)
		selection.Namespace = LogErrorCountExtractorName
		selection.NamePattern = logErrorCountMetric
		if lister, ok := storage.(seriesMetaIntoLister); ok {
			d.cachedSeries = lister.ListSeriesInto(selection, d.cachedSeries[:0])
		} else {
			d.cachedSeries = storage.ListSeries(selection)
		}
		d.cachedGen = storage.SeriesGeneration()
		d.cacheValid = true
	}
	// Completed buckets are flushed before detectors run, so buckets after the
	// previous check are exactly the newly visible ones. A first check has no
	// such boundary and judges only the latest bucket, so a reset does not
	// re-report retained history.
	newAfter := d.checkedUpTo
	if newAfter == 0 {
		newAfter = dataTime - defaultLogCountBucketSeconds
	}
	d.checkedUpTo = dataTime
	for _, meta := range d.cachedSeries {
		status := seriesStatus{pointCount: storage.PointCountUpTo(meta.Ref, dataTime), writeGeneration: storage.WriteGeneration(meta.Ref)}
		if previous, ok := d.lastRead[meta.Ref]; ok && status == previous {
			continue
		}
		d.lastRead[meta.Ref] = status
		// Analysis advances only when input arrives, so a bucket can become
		// visible long after it completed. Judge each new bucket by the window
		// ending at that bucket: late analysis neither drops nor re-reports it,
		// and zero counts or old buckets cannot renew evidence.
		d.points = readErrorCountWindow(storage, meta.Ref, newAfter-d.config.WindowSeconds, dataTime, observer.AggregateAverage, d.points)
		latest, total, ok := d.newestQualifiedBucket(d.points, newAfter)
		if !ok {
			continue
		}
		ref := observer.QueryHandle{Ref: meta.Ref, Aggregate: observer.AggregateAverage}
		out.Anomalies = append(out.Anomalies, observer.Anomaly{
			Type:      observer.AnomalyTypeLog,
			Source:    observer.SeriesDescriptor{Namespace: meta.Namespace, Name: meta.Name, Host: meta.Host, Tags: meta.Tags, Aggregate: observer.AggregateAverage},
			SourceRef: &ref, DetectorName: d.Name(), Timestamp: latest,
			Evidence: observer.EvidenceFailure, FailureWeight: d.config.FailureWeight,
			DebugInfo: &observer.AnomalyDebugInfo{
				CurrentValue: total, Threshold: float64(d.config.MinErrors),
				FailureRule: "repeated_application_errors", FailureWindowSeconds: d.config.WindowSeconds,
				FailureMinIntervals: d.config.MinIntervals,
			},
		})
	}
	return out
}

// newestQualifiedBucket returns the newest positive bucket after newAfter
// whose window, ending at that bucket, satisfies the rule. Points are ascending.
func (d *LogFailureDetector) newestQualifiedBucket(points []observer.Point, newAfter int64) (int64, float64, bool) {
	for i := len(points) - 1; i >= 0; i-- {
		candidate := points[i]
		if candidate.Timestamp <= newAfter {
			break
		}
		if !(candidate.Value > 0) {
			continue
		}
		windowStart := candidate.Timestamp - d.config.WindowSeconds
		first := sort.Search(i+1, func(j int) bool { return points[j].Timestamp > windowStart })
		total, occupied := countFailureWindow(points[first:i+1], defaultLogCountBucketSeconds)
		if total >= float64(d.config.MinErrors) && occupied >= d.config.MinIntervals {
			return candidate.Timestamp, total, true
		}
	}
	return 0, 0, false
}

func hasLogFailureDetector(registrations []detectorRegistration) bool {
	for _, registration := range registrations {
		if registration.detector.Name() == LogFailureDetectorName {
			return true
		}
	}
	return false
}

// readErrorCountWindow reads into detector-owned scratch space. Production
// storage's existing snapshot primitive avoids escaping one callback closure per
// scope. Instrumented readers and test doubles retain the ordinary reader contract.
func readErrorCountWindow(storage observer.StorageReader, ref observer.SeriesRef, start, end int64, agg observer.Aggregate, dst []observer.Point) []observer.Point {
	if reader, ok := storage.(interface {
		snapshotRange(observer.SeriesRef, int64, int64, observer.Aggregate, []observer.Point) (observer.Series, []observer.Point, bool)
	}); ok {
		_, points, ok := reader.snapshotRange(ref, start, end, agg, dst)
		if !ok {
			points = points[:0]
		}
		return points
	}
	dst = dst[:0]
	storage.ForEachPoint(ref, start, end, agg, func(_ *observer.Series, p observer.Point) {
		dst = append(dst, p)
	})
	return dst
}

// countFailureWindow counts distinct occupied intervals, rather than samples.
// Negative or zero values cannot create or renew failure evidence.
func countFailureWindow(points []observer.Point, interval int64) (total float64, occupied int) {
	lastInterval := int64(-1)
	for _, point := range points {
		if !(point.Value > 0) || math.IsInf(point.Value, 0) {
			continue
		}
		total += point.Value
		if math.IsInf(total, 1) {
			total = math.MaxFloat64
		}
		bucket := point.Timestamp / interval
		if bucket != lastInterval {
			occupied++
			lastInterval = bucket
		}
	}
	return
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
