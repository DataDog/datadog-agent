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
	config    ScanMWConfig
	slopeMode bool
	ready     bool
	calmGate  *CalmSeriesGate

	series map[observer.SeriesRef]*scanmwSeriesState
	// Shared scratch avoids retaining a scan buffer per series.
	scanBuf   []observer.Point
	workspace stableDetectorWorkspace

	// Cache the discovered series list across Detect calls.
	selection       detectorSeriesSelection
	pendingRefs     []observer.SeriesRef
	pendingStatuses []seriesStatus
}

func (d *ScanMWDetector) effectiveConfig() any { return d.config }

// NewSlopeScanMWDetector constructs a ScanMWDetector that runs on per-second
// slopes (change per second) instead of raw values, for LINEAR-routed series.
func NewSlopeScanMWDetector(cfg ScanMWConfig) *ScanMWDetector {
	d := NewScanMWDetector(cfg)
	d.slopeMode = true
	return d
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
		series: make(map[observer.SeriesRef]*scanmwSeriesState),
	}
}

// Name returns the detector name.
func (d *ScanMWDetector) Name() string {
	return "scanmw"
}

func (d *ScanMWDetector) Ready() bool { return d.ready }

// DetectorPointWindow implements observer.DetectorPointWindowRequirement.
func (d *ScanMWDetector) DetectorPointWindow() observer.DetectorPointWindow {
	extra := 0
	if d.slopeMode {
		extra = 1
	}
	return observer.DetectorPointWindow{
		MinPoints: d.config.MinPoints + extra,
		MaxPoints: d.config.MaxPoints + extra,
	}
}

// Reset clears all per-series state for replay/reanalysis.
func (d *ScanMWDetector) Reset() {
	d.series = make(map[observer.SeriesRef]*scanmwSeriesState)
	d.selection = detectorSeriesSelection{}
	d.ready = false
	if d.calmGate != nil {
		d.calmGate.Reset()
	}
}

// RemoveSeries drops segment-tracking state for refs that storage has freed.
func (d *ScanMWDetector) RemoveSeries(refs []observer.SeriesRef) {
	if len(refs) == 0 {
		return
	}
	if d.calmGate != nil {
		d.calmGate.RemoveSeries(refs)
	}
	if len(d.series) == 0 {
		return
	}
	for _, ref := range refs {
		delete(d.series, ref)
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
	if d.calmGate != nil {
		d.calmGate.CheckSleeping(storage, dataTime)
	}
	d.selection.refresh(storage, filter)

	// Bulk-fetch visible point counts only for series not yet activated.
	d.pendingRefs = d.pendingRefs[:0]
	for _, ref := range d.selection.refs {
		if _, exists := d.series[ref]; !exists {
			d.pendingRefs = append(d.pendingRefs, ref)
		}
	}
	if len(d.pendingRefs) > 0 {
		d.pendingStatuses = bulkSeriesStatusInto(storage, d.pendingRefs, dataTime, d.pendingStatuses)
	}
	pendingIdx := 0

	var allAnomalies []observer.Anomaly

	for _, ref := range d.selection.refs {
		if d.calmGate != nil && d.calmGate.IsSleeping(ref) {
			continue
		}

		state, exists := d.series[ref]
		minRaw := d.config.MinPoints
		if d.slopeMode {
			minRaw++
		}
		if !exists {
			status := d.pendingStatuses[pendingIdx]
			pendingIdx++
			if status.pointCount < minRaw {
				continue
			}
		}
		activated := !exists
		if !exists {
			state = &scanmwSeriesState{}
			d.series[ref] = state
		}

		// Count newly visible completed buckets, not storage writes. Preloaded
		// replay has already written future points; streaming writes them as
		// time advances. Retained point counts also stop growing on eviction.
		storage.ForEachPoint(ref, state.lastObservedTime, dataTime, func(_ *observer.Series, p observer.Point) {
			state.observedPoints++
			state.lastObservedTime = p.Timestamp
		})
		if !activated && state.observedPoints < state.lastProcessedCount+d.config.MinSegment {
			continue
		}

		fetchMax := d.config.MaxPoints
		if d.slopeMode {
			fetchMax++
		}
		var seriesMeta *observer.Series
		seriesMeta, d.scanBuf = collectLastPoints(storage, ref, dataTime, fetchMax, d.scanBuf)
		if state.segmentStartTime > 0 {
			kept := d.scanBuf[:0]
			for _, p := range d.scanBuf {
				if p.Timestamp > state.segmentStartTime {
					kept = append(kept, p)
				}
			}
			d.scanBuf = kept
		}
		if d.slopeMode {
			d.scanBuf = computeSlopesInPlace(d.scanBuf)
		}

		if seriesMeta == nil || len(d.scanBuf) < d.config.MinPoints {
			state.lastProcessedCount = state.observedPoints
			continue
		}
		d.ready = true

		anomaly, changeIdx, bestZAbs, found := d.scanMW(d.scanBuf, seriesMeta)
		if found {
			seriesRef := ref
			anomaly.SourceRef = &seriesRef
			allAnomalies = append(allAnomalies, anomaly)
			state.segmentStartTime = d.scanBuf[changeIdx].Timestamp - 1
		} else if d.calmGate.IsEnabled() && d.config.MinSegment > 0 && d.config.MinSegment <= len(d.scanBuf)/2 {
			if bounds, ok := d.calmGate.computeBounds(d.workspace.indexed[:len(d.scanBuf)], d.workspace.values[:len(d.scanBuf)], bestZAbs); ok {
				d.calmGate.PutToSleep(ref, bounds, d.scanBuf[len(d.scanBuf)-1].Timestamp)
			}
		}

		if activated {
			state.lastProcessedCount = 1 + ((state.observedPoints-1)/d.config.MinSegment)*d.config.MinSegment
		} else {
			state.lastProcessedCount = state.observedPoints
		}
	}

	return observer.DetectionResult{Anomalies: allAnomalies}
}

// scanMW runs the scan algorithm on points within the current segment.
// Returns (anomaly, changeIndex, bestZAbs, found). Pure function over the input data.
func (d *ScanMWDetector) scanMW(points []observer.Point, series *observer.Series) (observer.Anomaly, int, float64, bool) {
	n := len(points)
	minSeg := d.config.MinSegment
	if minSeg <= 0 || minSeg > n/2 {
		return observer.Anomaly{}, 0, 0, false
	}

	values := d.workspace.valuesFromPoints(points)

	// Efficient O(n log n) scan: assign ranks once, then slide the split point.
	ranks, tieCorrection := d.workspace.assignRanks(values)

	var R1 float64
	for i := range minSeg {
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
		return observer.Anomaly{}, 0, 0, false
	}

	// Convert best z to p-value.
	bestPValue := 2 * normalCDFUpper(bestZAbs)
	if bestPValue > 1.0 {
		bestPValue = 1.0
	}

	if bestPValue >= d.config.SignificanceThreshold {
		return observer.Anomaly{}, 0, bestZAbs, false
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
		return observer.Anomaly{}, 0, bestZAbs, false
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
		return observer.Anomaly{}, 0, bestZAbs, false
	}

	// Refine the changepoint boundary with capped CUSUM.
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
		Source:              observer.SeriesDescriptor{Namespace: series.Namespace, Name: series.Name, Host: series.Host, Tags: series.Tags},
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
			IsSlope:        d.slopeMode,
		},
	}

	return anomaly, bestK, bestZAbs, true
}

// computeSlopesInPlace converts ordered raw points into per-second slopes
// (change per second), stamped at each step's end timestamp. Pairs with
// non-positive dt or non-finite slopes are skipped.
func computeSlopesInPlace(points []observer.Point) []observer.Point {
	if len(points) < 2 {
		return points[:0]
	}
	slopes := points[:0]
	prev := points[0]
	for i := 1; i < len(points); i++ {
		cur := points[i]
		dt := cur.Timestamp - prev.Timestamp
		if dt > 0 {
			slope := (cur.Value - prev.Value) / float64(dt)
			if !math.IsNaN(slope) && !math.IsInf(slope, 0) {
				slopes = append(slopes, observer.Point{
					Timestamp: cur.Timestamp,
					Value:     slope,
				})
			}
		}
		prev = cur
	}
	return slopes
}
