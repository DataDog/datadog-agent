// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package observerimpl

import (
	"errors"
	"math"
	"slices"
	"sort"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/logging"
	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
)

// LogFailureDetectorName identifies the experimental history-free error rule.
const LogFailureDetectorName = "log_failure"

// The qualification rule is fixed: at least logFailureMinErrors errors across
// at least logFailureMinIntervals five-second intervals in the last
// logFailureWindowSeconds.
const (
	logFailureMinErrors           = 3
	logFailureMinIntervals        = 2
	logFailureWindowSeconds int64 = 30
)

// LogFailureConfig holds the detector's scorer weight.
type LogFailureConfig struct {
	FailureWeight float64 `json:"failure_weight"`
}

const (
	// defaultLogFailureWeight multiplies each log_failure detection's scorer
	// contribution (1.0 = ordinary weight, 4.0 = 4x series contribution).
	defaultLogFailureWeight = 4.0
	maxLogFailureWeight     = 6.0
)

// DefaultLogFailureConfig preserves the evaluated repeated-error rule.
func DefaultLogFailureConfig() LogFailureConfig {
	return LogFailureConfig{FailureWeight: defaultLogFailureWeight}
}

func validLogFailureWeight(weight float64) bool {
	return !math.IsNaN(weight) && weight > 0 && weight <= maxLogFailureWeight
}

// readLogFailureConfig reads the Agent's failure_weight. An invalid value falls
// back to the default with a warning rather than blocking Observer startup.
func readLogFailureConfig(reader ConfigReader, prefix string) any {
	cfg := DefaultLogFailureConfig()
	key := prefix + "failure_weight"
	if !reader.IsConfigured(key) {
		return cfg
	}
	if weight := reader.GetFloat64(key); validLogFailureWeight(weight) {
		cfg.FailureWeight = weight
	} else {
		logging.Warnf("log_failure: %s must be in (0, %g], got %g — using default %g", key, maxLogFailureWeight, weight, defaultLogFailureWeight)
	}
	return cfg
}

func (cfg LogFailureConfig) validate() error {
	if !validLogFailureWeight(cfg.FailureWeight) {
		return errors.New("log_failure failure_weight must be in (0, 6]")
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
	ready        bool
	points       []observer.Point
	lastRead     map[observer.SeriesRef]seriesStatus
}

// NewLogFailureDetector returns a detector requiring at least three errors in
// at least two occupied five-second intervals in the last thirty seconds.
func NewLogFailureDetector() *LogFailureDetector {
	return newLogFailureDetector(DefaultLogFailureConfig())
}

// newLogFailureDetector receives configuration validated by the catalog.
func newLogFailureDetector(cfg LogFailureConfig) *LogFailureDetector {
	return &LogFailureDetector{config: cfg, lastRead: make(map[observer.SeriesRef]seriesStatus)}
}

func (d *LogFailureDetector) effectiveConfig() any { return d.config }

func (d *LogFailureDetector) DetectorPointWindow() observer.DetectorPointWindow {
	return observer.DetectorPointWindow{MinPoints: logFailureMinIntervals, MaxPoints: int(logFailureWindowSeconds / defaultLogCountBucketSeconds)}
}
func (*LogFailureDetector) Name() string  { return LogFailureDetectorName }
func (d *LogFailureDetector) Ready() bool { return d.ready }
func (d *LogFailureDetector) Reset()      { *d = *newLogFailureDetector(d.config) }
func (d *LogFailureDetector) RemoveSeries(refs []observer.SeriesRef) {
	for _, ref := range refs {
		delete(d.lastRead, ref)
	}
	// Do not retain descriptors/tags for evicted scopes until the next Detect.
	d.cachedSeries = nil
}
func (d *LogFailureDetector) Detect(storage observer.StorageReader, dataTime int64, filter observer.DetectionFilter) observer.DetectionResult {
	var out observer.DetectionResult
	if slices.Contains(filter.ExcludeNamespaces, LogErrorCountExtractorName) {
		return out
	}
	if len(filter.MetricAggregations) > 0 {
		aggs, n := detectorTypeAggregations(metrics.CountType, filter, [3]observer.Aggregate{}, 0)
		if !slices.Contains(aggs[:n], observer.AggregateSum) {
			return out
		}
	} else if len(filter.Aggregations) > 0 && !slices.Contains(filter.Aggregations, observer.AggregateSum) {
		return out
	}
	// No model warmup: ready from the first check, so the baseline window
	// starts with the Observer rather than at the first failure.
	d.ready = true
	if d.cachedSeries == nil || d.cachedGen != storage.SeriesGeneration() {
		selection := detectorSeriesFilter(filter)
		selection.Namespace = LogErrorCountExtractorName
		selection.NamePattern = logErrorCountMetric
		d.cachedSeries = storage.ListSeries(selection)
		d.cachedGen = storage.SeriesGeneration()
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
		d.points = readErrorCountWindow(storage, meta.Ref, newAfter-logFailureWindowSeconds, dataTime, observer.AggregateSum, d.points)
		latest, total, ok := d.newestQualifiedBucket(d.points, newAfter)
		if !ok {
			continue
		}
		ref := observer.QueryHandle{Ref: meta.Ref, Aggregate: observer.AggregateSum}
		out.Anomalies = append(out.Anomalies, observer.Anomaly{
			Type:      observer.AnomalyTypeLog,
			Source:    observer.SeriesDescriptor{Namespace: meta.Namespace, Name: meta.Name, Host: meta.Host, Tags: meta.Tags, Aggregate: observer.AggregateSum},
			SourceRef: &ref, DetectorName: d.Name(), Timestamp: latest,
			Evidence: observer.EvidenceFailure, WeightMultiplier: d.config.FailureWeight,
			DebugInfo: &observer.AnomalyDebugInfo{
				CurrentValue: total, Threshold: logFailureMinErrors,
				FailureRule: "repeated_application_errors", FailureWindowSeconds: logFailureWindowSeconds,
				FailureMinIntervals: logFailureMinIntervals,
			},
		})
	}
	return out
}

// newestQualifiedBucket returns the newest positive bucket after newAfter
// whose window, ending at that bucket, satisfies the rule. Points are ascending.
func (d *LogFailureDetector) newestQualifiedBucket(points []observer.Point, newAfter int64) (int64, float64, bool) {
	for i, candidate := range slices.Backward(points) {

		if candidate.Timestamp <= newAfter {
			break
		}
		if !(candidate.Value > 0) {
			continue
		}
		windowStart := candidate.Timestamp - logFailureWindowSeconds
		first := sort.Search(i+1, func(j int) bool { return points[j].Timestamp > windowStart })
		total, occupied := countFailureWindow(points[first:i+1], defaultLogCountBucketSeconds)
		if total >= logFailureMinErrors && occupied >= logFailureMinIntervals {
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
