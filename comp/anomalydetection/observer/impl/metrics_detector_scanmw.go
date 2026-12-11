// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"math"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/logging"
	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
)

// scanmwStateKey identifies per-series state by ref and aggregation.
type scanmwStateKey struct {
	ref observer.SeriesRef
	agg observer.Aggregate
}

// scanmwSeriesState holds per-series streaming state for the ScanMW detector.
// NOTE: This per-series state struct follows the same pattern used by BOCPD
// (metrics_detector_bocpd.go). If more scan-based detectors are added,
// consider extracting a shared scanSeriesState base.
type scanmwSeriesState struct {
	lastObservedTime   int64
	observedPoints     int // cumulative completed points, independent of storage eviction
	lastProcessedCount int // cumulative point count at the last scan

	// Segment tracking: only scan [segmentStartTime, dataTime].
	// 0 initially (scan full history), advances to changepoint timestamp on fire.
	segmentStartTime int64
}

// ScanMWConfig contains construction-time statistical parameters.
// Only MinPoints and MaxPoints are exposed through Agent/testbench settings.
type ScanMWConfig struct {
	MinSegment            int     `json:"-"` // minimum points on each side of a split
	MinPoints             int     `json:"min_points"`
	MaxPoints             int     `json:"max_points"`
	SignificanceThreshold float64 `json:"-"` // maximum accepted p-value
	MinEffectSize         float64 `json:"-"` // minimum absolute rank-biserial correlation
	MinDeviationMAD       float64 `json:"-"` // median separation in pre-segment MADs
}

// DefaultScanMWConfig preserves unrestricted detection on averages and counts.
func DefaultScanMWConfig() ScanMWConfig {
	return ScanMWConfig{
		MinSegment:            12,
		MinPoints:             30,
		MaxPoints:             scanMaxPoints,
		SignificanceThreshold: 1e-8,
		MinEffectSize:         0.85,
		MinDeviationMAD:       3.0,
	}
}

// ScanMWDetector scans candidate splits with a Mann-Whitney U test using ranks
// assigned once per scan (O(n log n)). After a changepoint, only the new segment
// is scanned. Configuration is immutable; state is single-writer.
type ScanMWDetector struct {
	config ScanMWConfig
	ready  bool

	series map[scanmwStateKey]*scanmwSeriesState
	// Shared scratch avoids retaining a scan buffer per series and aggregation.
	scanBuf   []observer.Point
	workspace stableDetectorWorkspace

	// Cache the discovered series list across Detect calls.
	selection detectorSeriesSelection
}

// NewScanMWDetector normalizes and copies configuration once at construction.
func NewScanMWDetector(cfg ScanMWConfig) *ScanMWDetector {
	defaults := DefaultScanMWConfig()
	if cfg.MinSegment <= 0 {
		cfg.MinSegment = defaults.MinSegment
	}
	if cfg.MinPoints <= 0 {
		cfg.MinPoints = defaults.MinPoints
	}
	if cfg.MaxPoints <= 0 {
		cfg.MaxPoints = defaults.MaxPoints
	}
	if cfg.MaxPoints < cfg.MinPoints {
		logging.Warnf("ScanMW max_points=%d is below min_points=%d; using %d", cfg.MaxPoints, cfg.MinPoints, cfg.MinPoints)
		cfg.MaxPoints = cfg.MinPoints
	}
	if cfg.MinSegment > cfg.MaxPoints/2 {
		fallback := defaults.MinSegment
		if fallback > cfg.MaxPoints/2 {
			fallback = max(1, cfg.MaxPoints/2)
		}
		logging.Warnf("ScanMW min_segment=%d exceeds half of max_points=%d; using %d", cfg.MinSegment, cfg.MaxPoints, fallback)
		cfg.MinSegment = fallback
	}
	if cfg.SignificanceThreshold <= 0 {
		cfg.SignificanceThreshold = defaults.SignificanceThreshold
	}
	if cfg.MinEffectSize <= 0 {
		cfg.MinEffectSize = defaults.MinEffectSize
	}
	if cfg.MinDeviationMAD <= 0 {
		cfg.MinDeviationMAD = defaults.MinDeviationMAD
	}
	return &ScanMWDetector{
		config: cfg,
		series: make(map[scanmwStateKey]*scanmwSeriesState),
	}
}

// Name returns the detector name.
func (d *ScanMWDetector) Name() string {
	return "scanmw"
}

func (d *ScanMWDetector) Ready() bool { return d.ready }

// DetectorPointWindow implements observer.DetectorPointWindowRequirement.
func (d *ScanMWDetector) DetectorPointWindow() observer.DetectorPointWindow {
	return observer.DetectorPointWindow{MinPoints: d.config.MinPoints, MaxPoints: d.config.MaxPoints}
}

// Reset clears all per-series state for replay/reanalysis.
func (d *ScanMWDetector) Reset() {
	d.series = make(map[scanmwStateKey]*scanmwSeriesState)
	d.selection = detectorSeriesSelection{}
	d.ready = false
}

// RemoveSeries drops segment-tracking state for refs that storage has freed.
func (d *ScanMWDetector) RemoveSeries(refs []observer.SeriesRef) {
	if len(refs) == 0 || len(d.series) == 0 {
		return
	}
	for _, ref := range refs {
		for _, agg := range [...]observer.Aggregate{observer.AggregateAverage, observer.AggregateSum, observer.AggregateCount} {
			delete(d.series, scanmwStateKey{ref: ref, agg: agg})
		}
	}
	d.selection = detectorSeriesSelection{}
}

// Detect implements Detector. It discovers series, reads segment data,
// and scans for changepoints. After finding one, the segment start advances
// so subsequent calls only examine post-change data.
//
// Iteration pattern is the same as BOCPD (metrics_detector_bocpd.go Detect loop)
// and ScanWelch — consider dedup if more scan-based detectors are added.
func (d *ScanMWDetector) Detect(storage observer.StorageReader, dataTime int64, filter observer.DetectionFilter) observer.DetectionResult {
	aggregations, numAggregations := detectorAggregationCandidates(filter)
	d.selection.refresh(storage, filter)

	// Bulk-fetch visible point counts for series activation.
	bulkStatus := bulkSeriesStatus(storage, d.selection.refs, dataTime)

	var allAnomalies []observer.Anomaly

	for i, ref := range d.selection.refs {
		status := bulkStatus[i]

		for _, agg := range aggregations[:numAggregations] {
			if !d.selection.allows(i, agg) {
				continue
			}
			if !supportsSeriesAggregate(storage, ref, agg) {
				continue
			}
			sk := scanmwStateKey{ref: ref, agg: agg}

			state, exists := d.series[sk]
			if !exists && status.pointCount < d.config.MinPoints {
				continue
			}
			activated := !exists
			if !exists {
				state = &scanmwSeriesState{}
				d.series[sk] = state
			}

			// Count newly visible completed buckets, not storage writes. Preloaded
			// replay has already written future points; streaming writes them as
			// time advances. Retained point counts also stop growing on eviction.
			storage.ForEachPoint(ref, state.lastObservedTime, dataTime, agg, func(_ *observer.Series, p observer.Point) {
				state.observedPoints++
				state.lastObservedTime = p.Timestamp
			})
			if !activated && state.observedPoints < state.lastProcessedCount+d.config.MinSegment {
				continue
			}

			var seriesMeta *observer.Series
			seriesMeta, d.scanBuf = collectLastPoints(storage, ref, dataTime, d.config.MaxPoints, agg, d.scanBuf)
			if state.segmentStartTime > 0 {
				kept := d.scanBuf[:0]
				for _, p := range d.scanBuf {
					if p.Timestamp > state.segmentStartTime {
						kept = append(kept, p)
					}
				}
				d.scanBuf = kept
			}

			if seriesMeta == nil || len(d.scanBuf) < d.config.MinPoints {
				state.lastProcessedCount = state.observedPoints
				continue
			}
			d.ready = true

			anomaly, changeIdx, found := d.scanMW(d.scanBuf, seriesMeta, agg)
			if found {
				anomaly.SourceRef = &observer.QueryHandle{Ref: ref, Aggregate: agg}
				allAnomalies = append(allAnomalies, anomaly)
				state.segmentStartTime = d.scanBuf[changeIdx].Timestamp - 1
			}

			if activated {
				state.lastProcessedCount = 1 + ((state.observedPoints-1)/d.config.MinSegment)*d.config.MinSegment
			} else {
				state.lastProcessedCount = state.observedPoints
			}
		}
	}

	return observer.DetectionResult{Anomalies: allAnomalies}
}

// scanMW runs the scan algorithm on points within the current segment.
// Returns (anomaly, changeIndex, found). Pure function over the input data.
func (d *ScanMWDetector) scanMW(points []observer.Point, series *observer.Series, agg observer.Aggregate) (observer.Anomaly, int, bool) {
	n := len(points)
	minSeg := d.config.MinSegment
	if minSeg <= 0 || minSeg > n/2 {
		return observer.Anomaly{}, 0, false
	}

	values := d.workspace.valuesFromPoints(points)

	// Efficient O(n log n) scan: assign ranks once, then slide the split point.
	ranks, tieCorrection := d.workspace.assignRanks(values)

	var R1 float64
	for i := 0; i < minSeg; i++ {
		R1 += ranks[i]
	}

	bestZAbs := 0.0
	bestK := -1
	fN := float64(n)

	for k := minSeg; k <= n-minSeg; k++ {
		if k > minSeg {
			R1 += ranks[k-1]
		}

		fk := float64(k)
		fnK := float64(n - k)

		U1 := R1 - fk*(fk+1)/2
		U := math.Min(U1, fk*fnK-U1)

		meanU := fk * fnK / 2
		varU := (fk * fnK / 12) * (fN + 1 - tieCorrection/(fN*(fN-1)))
		if varU <= 0 {
			continue
		}
		stdU := math.Sqrt(varU)

		z := (math.Abs(U-meanU) - 0.5) / stdU
		if z < 0 {
			z = 0
		}

		if z > bestZAbs {
			bestZAbs = z
			bestK = k
		}
	}

	if bestK < 0 {
		return observer.Anomaly{}, 0, false
	}

	// Convert best z to p-value.
	bestPValue := 2 * normalCDFUpper(bestZAbs)
	if bestPValue > 1.0 {
		bestPValue = 1.0
	}

	if bestPValue >= d.config.SignificanceThreshold {
		return observer.Anomaly{}, 0, false
	}

	// Recompute U at bestK for effect size.
	var bestR1 float64
	for i := 0; i < bestK; i++ {
		bestR1 += ranks[i]
	}
	bestU1 := bestR1 - float64(bestK)*float64(bestK+1)/2
	bestU := math.Min(bestU1, float64(bestK)*float64(n-bestK)-bestU1)

	effectSize := rankBiserialCorrelation(bestU, bestK, n-bestK)
	if math.Abs(effectSize) < d.config.MinEffectSize {
		return observer.Anomaly{}, 0, false
	}

	// Check robust deviation at best split.
	preVals := values[:bestK]
	postVals := values[bestK:]
	preMedian := d.workspace.median(preVals)
	postMedian := d.workspace.median(postVals)
	preMAD := d.workspace.mad(preVals, preMedian)

	denom := preMAD
	if denom < 1e-10 {
		denom = math.Max(math.Abs(preMedian)*0.01, 1e-6)
	}
	deviation := math.Abs(postMedian-preMedian) / denom
	if deviation < d.config.MinDeviationMAD {
		return observer.Anomaly{}, 0, false
	}

	// Localize the changepoint boundary using capped CUSUM over
	// [minSeg, n-minPost] around the baseline departure threshold. Mann-Whitney z
	// is kept for detection (bestPValue and effectSize remain from the detection
	// scan), while Timestamp, LevelChange, and segmentStartTime reflect the
	// localized boundary.
	departureThresh := math.Min(d.config.MinDeviationMAD*denom, 0.5*math.Abs(postMedian-preMedian))
	minPost := min(3, minSeg)
	if refinedK := localizeChangepointCUSUM(values, minSeg, minPost, preMedian, postMedian, departureThresh); refinedK != bestK {
		bestK = refinedK
		preVals = values[:bestK]
		postVals = values[bestK:]
		preMedian = d.workspace.median(preVals)
		postMedian = d.workspace.median(postVals)
		preMAD = d.workspace.mad(preVals, preMedian)

		denom = preMAD
		if denom < 1e-10 {
			denom = math.Max(math.Abs(preMedian)*0.01, 1e-6)
		}
		deviation = math.Abs(postMedian-preMedian) / denom
	}

	changePtTime := points[bestK].Timestamp
	score := -math.Log10(bestPValue)
	if math.IsInf(score, 1) {
		score = 300.0
	}

	anomaly := observer.Anomaly{
		Type:                observer.AnomalyTypeMetric,
		Source:              observer.SeriesDescriptor{Namespace: series.Namespace, Name: series.Name, Host: series.Host, Tags: series.Tags, Aggregate: agg},
		DetectorName:        d.Name(),
		Timestamp:           changePtTime,
		Score:               &score,
		SamplingIntervalSec: d.workspace.medianPointInterval(points),
		LevelChange: &observer.LevelChangeEvidence{
			BeforeMedian: preMedian,
			AfterMedian:  postMedian,
		},
		DebugInfo: &observer.AnomalyDebugInfo{
			BaselineMedian: preMedian,
			BaselineMAD:    preMAD,
			CurrentValue:   postMedian,
			DeviationSigma: deviation,
			PValue:         bestPValue,
			EffectSize:     effectSize,
		},
	}

	return anomaly, bestK, true
}

// localizeChangepointCUSUM finds the split index k in [minPre, len(values)-minPost]
// that minimizes the cumulative clamped departure score relative to the baseline
// band boundary tau = preMedian + dir*departureThresh:
//
//	argmin_k sum_{i<k} clamp((values[i] - tau)*dir, -departureThresh, +departureThresh)
//
// Points inside the baseline band vote negative (pulling k forward) and points
// beyond tau vote positive (pulling k backward). Unlike Mann-Whitney z, this
// has no sqrt(k*(n-k)) balance bias and is not capped at n-MinSegment; unlike a
// greedy single-point walk, it ignores isolated single-bucket spikes and works
// bidirectionally while still catching the start of gradual ramps.
func localizeChangepointCUSUM(values []float64, minPre, minPost int, preMedian, postMedian, departureThresh float64) int {
	if departureThresh <= 0 {
		return minPre
	}
	dir := 1.0
	if postMedian < preMedian {
		dir = -1.0
	}
	tau := preMedian + dir*departureThresh
	maxK := len(values) - minPost
	if minPre < 1 {
		minPre = 1
	}
	if maxK <= minPre {
		return minPre
	}

	score := func(v float64) float64 {
		d := (v - tau) * dir
		if d > departureThresh {
			return departureThresh
		}
		if d < -departureThresh {
			return -departureThresh
		}
		return d
	}

	var prefix float64
	for i := 0; i < minPre; i++ {
		prefix += score(values[i])
	}
	bestSum := prefix
	bestIdx := minPre
	for k := minPre + 1; k <= maxK; k++ {
		prefix += score(values[k-1])
		if prefix <= bestSum {
			bestSum = prefix
			bestIdx = k
		}
	}
	return bestIdx
}
