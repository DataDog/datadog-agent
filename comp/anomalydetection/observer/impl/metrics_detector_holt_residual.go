// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"math"
	"sort"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
)

// Holt's-method forecast-residual detector.
//
// Per (series, aggregation), maintain Holt's double exponential smoothing
// state (level + trend) plus a rolling window of one-step forecast residuals.
// Each new point is forecast as L_{t-1} + T_{t-1}; an anomaly fires when the
// MAD-standardised residual |z_t| crosses the threshold AND the same sign
// repeats for ConfirmM consecutive points AND the forecast-relative deviation
// |x_t - forecast| / |forecast| clears the MinRelativeChange gate. Confirmed
// anomalies are timestamped at the first breach of the confirmation streak. A
// short refractory period suppresses repeat fires while the smoother adapts to
// the new regime.
//
// This complements level-shift scans and the Bayesian changepoint detector:
// the HW residual gate operates on a forecast that adapts to drifting /
// trending baselines, so a slow ramp punctuated by a jump or slope shift
// produces a small forecast residual on the ramp itself and a large one on the
// change.
//
// Memory per (series, aggregation): scalar warmup accumulators, a 60-residual
// MAD window, plus scalars — ~600 B.
// Per-tick cost: O(1) smoother update + O(W log W) MAD recompute (W=60),
// dominated by the sort.Float64s calls inside medianMAD.

// Holt's tunable defaults. The gates are conservative: a residual must repeat
// with the same sign and clear a forecast-relative effect-size check before firing.
const (
	holtAlpha             = 0.2
	holtBeta              = 0.05
	holtWarmupPoints      = 24
	holtResidualWindow    = 60
	holtZThreshold        = 4.5
	holtConfirmM          = 2
	holtMinRelativeChange = 0.05
	holtRefractory        = 20
	// holtTimestampRing keeps the last N point timestamps for sampling-interval
	// estimation — sized to match the warmup buffer for cheap reuse.
	holtTimestampRing = 16
	// holtPostFireSampleN is the number of recent non-fire residuals whose
	// median is injected into the residual window in place of the fire's
	// own residual (Hampel rejection, applied only to the threshold).
	holtPostFireSampleN = 5
)

// holtStateKey identifies per-series state by ref and aggregation.
type holtStateKey struct {
	ref observer.SeriesRef
	agg observer.Aggregate
}

// holtSeriesState holds the streaming state for one (series, aggregation).
//
// The lifecycle is warmup → smoothing. During warmup, scalar half-window sums
// accumulate until WarmupPoints points have been seen; at that boundary the
// level and trend are seeded at the end of warmup and warmedUp flips to true.
// From then on the recurrences run on every ingested point and a rolling
// residual window feeds the MAD-standardised z gate.
type holtSeriesState struct {
	// Cursor over visible storage buckets plus in-place write generation.
	lastProcessedCount int
	lastWriteGen       int64
	lastProcessedTime  int64
	lastProcessedValue float64

	// Warmup aggregates retain only the values needed to seed the two-half
	// estimate; raw warmup points remain in storage rather than detector state.
	warmupCount      int
	warmupFirstValue float64
	warmupFirstSum   float64
	warmupLastSum    float64
	warmedUp         bool

	// Holt smoothed state. After warmup, level ≈ x_t and trend ≈ Δx_t.
	level float64
	trend float64

	// FIFO rolling window; cap = ResidualWindow. Holds the last W one-step
	// forecast residuals for the MAD-standardised z gate.
	resWin []float64

	// detection counters
	consecutivePos      int
	consecutiveNeg      int
	firstBreachTime     int64
	refractoryRemaining int

	// recentTimestamps is a small ring of the most recently ingested point
	// timestamps; used by medianTimestampInterval to estimate the sampling
	// cadence for downstream correlators. We don't need a full window —
	// 16 entries gives a robust median.
	recentTimestamps  []int64
	lastSeenTimestamp int64
}

// HoltResidualDetector detects confirmed, MAD-scaled forecast residuals.
type HoltResidualDetector struct {
	ready           bool
	config          HoltResidualConfig
	gatedRejections uint64

	// per-series state keyed by ref+agg
	series map[holtStateKey]*holtSeriesState

	// Cache refs without retaining series metadata.
	selection detectorSeriesSelection

	// scratch is reused by the single-threaded detection loop for median/MAD
	// calculations. It never aliases series state windows.
	scratch []float64
}

// HoltResidualConfig contains construction-time statistical parameters.
type HoltResidualConfig struct {
	// Alpha is the level smoothing factor (0..1). Higher = more reactive.
	Alpha float64 `json:"alpha"`
	// Beta is the trend smoothing factor (0..1). Lower = more stable.
	Beta float64 `json:"beta"`
	// WarmupPoints seeds level and trend from two half-window means.
	WarmupPoints int `json:"warmup_points"`
	// ResidualWindow is the rolling FIFO size for residual MAD.
	ResidualWindow int `json:"residual_window"`
	// ZThreshold is the standardised-residual gate.
	ZThreshold float64 `json:"z_threshold"`
	// ConfirmM is the required consecutive same-sign threshold breaches.
	ConfirmM int `json:"confirm_m"`
	// MinRelativeChange is the minimum |x_t - forecast| / |forecast|.
	MinRelativeChange float64 `json:"min_relative_change"`
	// Refractory suppresses this many points after a fire.
	Refractory int `json:"refractory"`
}

// DefaultHoltResidualConfig returns the production/testbench defaults.
func DefaultHoltResidualConfig() HoltResidualConfig {
	return HoltResidualConfig{
		Alpha:             holtAlpha,
		Beta:              holtBeta,
		WarmupPoints:      holtWarmupPoints,
		ResidualWindow:    holtResidualWindow,
		ZThreshold:        holtZThreshold,
		ConfirmM:          holtConfirmM,
		MinRelativeChange: holtMinRelativeChange,
		Refractory:        holtRefractory,
	}
}

// NewHoltResidualDetector normalizes and copies configuration once at construction.
func NewHoltResidualDetector(cfg HoltResidualConfig) *HoltResidualDetector {
	return newHoltResidualDetector(cfg, false)
}

func newHoltResidualDetector(cfg HoltResidualConfig, disableRelativeChangeGate bool) *HoltResidualDetector {
	defaults := DefaultHoltResidualConfig()
	if cfg.Alpha <= 0 {
		cfg.Alpha = defaults.Alpha
	}
	if cfg.Beta <= 0 {
		cfg.Beta = defaults.Beta
	}
	if cfg.WarmupPoints <= 0 {
		cfg.WarmupPoints = defaults.WarmupPoints
	}
	if cfg.ResidualWindow <= 0 {
		cfg.ResidualWindow = defaults.ResidualWindow
	}
	if cfg.ZThreshold <= 0 {
		cfg.ZThreshold = defaults.ZThreshold
	}
	if cfg.ConfirmM <= 0 {
		cfg.ConfirmM = defaults.ConfirmM
	}
	if disableRelativeChangeGate {
		cfg.MinRelativeChange = 0
	} else if cfg.MinRelativeChange <= 0 {
		cfg.MinRelativeChange = defaults.MinRelativeChange
	}
	if cfg.Refractory <= 0 {
		cfg.Refractory = defaults.Refractory
	}
	return &HoltResidualDetector{
		config: cfg,
		series: make(map[holtStateKey]*holtSeriesState),
	}
}

// Name implements observer.Detector.
func (d *HoltResidualDetector) Name() string { return "holt_residual" }

func (d *HoltResidualDetector) Ready() bool { return d.ready }

// DetectorPointWindow implements observer.DetectorPointWindowRequirement.
func (d *HoltResidualDetector) DetectorPointWindow() observer.DetectorPointWindow {
	return observer.DetectorPointWindow{
		MinPoints: d.config.WarmupPoints,
		MaxPoints: max(d.config.WarmupPoints, d.config.ResidualWindow),
	}
}

// Reset clears all per-series state for replay/reanalysis.
func (d *HoltResidualDetector) Reset() {
	d.series = make(map[holtStateKey]*holtSeriesState)
	d.selection = detectorSeriesSelection{}
	d.scratch = d.scratch[:0]
	d.ready = false
	d.gatedRejections = 0
}

// drainGatedRejections returns and clears candidates muted by the
// relative-change gate since the last drain.
func (d *HoltResidualDetector) drainGatedRejections() uint64 {
	count := d.gatedRejections
	d.gatedRejections = 0
	return count
}

// RemoveSeries drops per-series state for refs that storage has freed. Each
// entry holds rolling buffers, so without teardown the map grows unbounded with
// the cumulative series count even after storage shrinks.
func (d *HoltResidualDetector) RemoveSeries(refs []observer.SeriesRef) {
	if len(refs) == 0 || len(d.series) == 0 {
		return
	}
	for _, ref := range refs {
		for _, agg := range [...]observer.Aggregate{observer.AggregateAverage, observer.AggregateSum, observer.AggregateCount} {
			delete(d.series, holtStateKey{ref: ref, agg: agg})
		}
	}
	d.selection = detectorSeriesSelection{}
}

// Detect implements observer.Detector. Streams new points into per-series
// Holt state and emits anomalies when all three gates pass.
func (d *HoltResidualDetector) Detect(storage observer.StorageReader, dataTime int64, filter observer.DetectionFilter) observer.DetectionResult {
	aggregations, numAggregations := detectorAggregationCandidates(filter)
	d.selection.refresh(storage, filter)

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
			sk := holtStateKey{ref: ref, agg: agg}
			state, exists := d.series[sk]
			if !exists && status.pointCount < d.config.WarmupPoints {
				continue
			}
			if !exists {
				state = d.newState()
				d.series[sk] = state
			}

			// Replay-gate: skip when no new bucket or in-place merge is visible.
			if status.pointCount <= state.lastProcessedCount && status.writeGeneration == state.lastWriteGen {
				continue
			}
			startTime := state.lastProcessedTime
			countIncreased := status.pointCount > state.lastProcessedCount
			prefixCount := storage.PointCountUpTo(ref, state.lastProcessedTime)
			// A full point window can evict an old bucket while appending a new
			// one. That changes the generation without changing the total count;
			// the smaller prefix shows the lost bucket was before our cursor.
			mergeOccurred := status.pointCount == state.lastProcessedCount && status.writeGeneration != state.lastWriteGen &&
				prefixCount >= state.lastProcessedCount
			cursorBucketChangedWithAppend := countIncreased && status.writeGeneration != state.lastWriteGen &&
				prefixCount == state.lastProcessedCount && holtCursorPointChanged(storage, ref, agg, state)
			if mergeOccurred || prefixCount > state.lastProcessedCount || cursorBucketChangedWithAppend {
				state = d.newState()
				d.series[sk] = state
				startTime = 0
			}

			anomalies, pointsSeen := d.ingestNewPoints(storage, ref, agg, state, startTime, dataTime, status.pointCount >= d.config.WarmupPoints)
			for j := range anomalies {
				anomalies[j].SourceRef = &observer.QueryHandle{Ref: ref, Aggregate: agg}
			}
			allAnomalies = append(allAnomalies, anomalies...)

			if !pointsSeen && status.writeGeneration != state.lastWriteGen {
				state.lastProcessedCount = status.pointCount
				state.lastWriteGen = status.writeGeneration
				continue
			}
			if pointsSeen {
				state.lastProcessedCount = status.pointCount
				state.lastWriteGen = status.writeGeneration
			}
		}
	}

	return observer.DetectionResult{Anomalies: allAnomalies}
}

// newState allocates a per-series state with appropriately sized scratch
// buffers. Splitting allocation here keeps Detect's hot path branch-free.
func (d *HoltResidualDetector) newState() *holtSeriesState {
	return &holtSeriesState{
		resWin:           make([]float64, 0, d.config.ResidualWindow),
		recentTimestamps: make([]int64, 0, holtTimestampRing),
	}
}

// ingestNewPoints streams points in (startTime, dataTime] into the per-series
// Holt state. Returns any anomalies fired by the gate logic and whether any
// points were ingested.
//
// Lifecycle:
//   - During warmup, scalar half-window sums accumulate. When warmup completes
//     to WarmupPoints, we seed level and trend from its halves and flip
//     warmedUp.
//   - Post-warmup, each point produces a forecast and residual; the gate
//     decides whether to fire. The smoother always updates regardless of
//     whether the gate fires (so the model tracks new regimes).
func (d *HoltResidualDetector) ingestNewPoints(
	storage observer.StorageReader,
	ref observer.SeriesRef,
	agg observer.Aggregate,
	state *holtSeriesState,
	startTime int64,
	dataTime int64,
	allowFire bool,
) ([]observer.Anomaly, bool) {
	if dataTime <= startTime {
		return nil, false
	}

	var fired []observer.Anomaly
	pointsSeen := false

	storage.ForEachPoint(ref, startTime, dataTime, agg, func(s *observer.Series, p observer.Point) {
		pointsSeen = true
		state.lastSeenTimestamp = p.Timestamp
		state.lastProcessedTime = p.Timestamp
		state.lastProcessedValue = p.Value
		pushTimestamp(state, p.Timestamp)

		if !state.warmedUp {
			state.warmupCount++
			if state.warmupCount == 1 {
				state.warmupFirstValue = p.Value
			}
			half := d.config.WarmupPoints / 2
			if state.warmupCount <= half {
				state.warmupFirstSum += p.Value
			}
			if state.warmupCount > d.config.WarmupPoints-half {
				state.warmupLastSum += p.Value
			}
			if state.warmupCount >= d.config.WarmupPoints {
				seedLevelTrend(state, d.config.WarmupPoints)
				state.warmedUp = true
			}
			return
		}

		anomaly, hasFire := d.processPoint(state, s, p, agg, allowFire)
		if len(state.resWin) >= d.config.ResidualWindow {
			d.ready = true
		}

		if hasFire {
			fired = append(fired, anomaly)
		} else if state.refractoryRemaining > 0 {
			// Refractory countdown — decrement on every non-firing post-warmup
			// ingest. The point that arms refractory must not consume one of
			// the configured suppressed points.
			state.refractoryRemaining--
		}
	})

	return fired, pointsSeen
}

func holtCursorPointChanged(storage observer.StorageReader, ref observer.SeriesRef, agg observer.Aggregate, state *holtSeriesState) bool {
	if state.lastProcessedCount == 0 {
		return false
	}
	changed := false
	storage.ForEachPoint(ref, state.lastProcessedTime-1, state.lastProcessedTime, agg, func(_ *observer.Series, p observer.Point) {
		if p.Timestamp == state.lastProcessedTime && p.Value != state.lastProcessedValue {
			changed = true
		}
	})
	return changed
}

// processPoint runs one Holt step: forecast → residual → gate → smoother
// update. Returns the populated Anomaly when the gate fires (and refractory
// is clear); otherwise returns false. The smoother recurrences always
// advance so the level/trend track new regimes through and after fires.
func (d *HoltResidualDetector) processPoint(
	state *holtSeriesState,
	series *observer.Series,
	p observer.Point,
	agg observer.Aggregate,
	allowFire bool,
) (observer.Anomaly, bool) {
	// 1. One-step forecast and residual.
	forecast := state.level + state.trend
	residual := p.Value - forecast

	// 2. Standardise residual against the rolling-MAD baseline. We compute
	// the gate values BEFORE pushing the new residual into the window so
	// the standardisation uses the historical baseline, not a window that
	// already contains the candidate point.
	//
	// The MAD floor is range-based: when the window is bimodal (e.g. old
	// regime + new regime during a transition) the median collapses to
	// the larger mode and MAD evaluates to zero — without this floor, any
	// residual would standardise as |z| → ∞, producing spurious
	// post-refractory fires once the smoother is mid-adaptation. Using
	// 5% of the observed value range as a noise floor keeps the threshold
	// proportional to the data's natural scale.
	medianResidual, sigmaResidual := d.medianMAD(state.resWin)
	sigmaResidual = floorSigma(sigmaResidual, state.resWin)
	z := (residual - medianResidual) / sigmaResidual

	// 3. Update consecutive counters only after the residual baseline window is
	// representative. An under-filled window collapses sigma to the floor and
	// can otherwise pre-arm confirmation before the gate is meaningful.
	windowsReady := len(state.resWin) >= d.config.ResidualWindow
	zMagPasses := windowsReady && math.Abs(z) >= d.config.ZThreshold
	if zMagPasses {
		if z > 0 {
			state.consecutivePos++
			state.consecutiveNeg = 0
			if state.consecutivePos == 1 {
				state.firstBreachTime = p.Timestamp
			}
		} else {
			state.consecutiveNeg++
			state.consecutivePos = 0
			if state.consecutiveNeg == 1 {
				state.firstBreachTime = p.Timestamp
			}
		}
	} else {
		state.consecutivePos = 0
		state.consecutiveNeg = 0
		state.firstBreachTime = 0
	}

	confirmed := state.consecutivePos >= d.config.ConfirmM || state.consecutiveNeg >= d.config.ConfirmM
	relChangePasses := meetsRelativeChange(forecast, p.Value, d.config.MinRelativeChange)
	if windowsReady && zMagPasses && confirmed && !relChangePasses {
		if allowFire && state.refractoryRemaining == 0 {
			d.gatedRejections++
		}
		state.consecutivePos = 0
		state.consecutiveNeg = 0
		state.firstBreachTime = 0
	}
	gateOK := windowsReady && zMagPasses && confirmed && relChangePasses

	// 4. Smoother update — runs on every post-warmup ingest, regardless of
	// fire / refractory. This is what lets the model adapt through and
	// after a regime shift; the gate decides what to emit, never what to
	// learn.
	newLevel := d.config.Alpha*p.Value + (1-d.config.Alpha)*(state.level+state.trend)
	state.trend = d.config.Beta*(newLevel-state.level) + (1-d.config.Beta)*state.trend
	state.level = newLevel

	// 5. Decide whether to actually emit a fire.
	fire := allowFire && gateOK && state.refractoryRemaining == 0

	// 6. Push residual into the MAD window. On fire, replace it with the
	// median of the last N non-fire residuals (Hampel rejection — applied
	// only to the threshold, not the smoothing recurrence). This prevents
	// the very anomaly we just flagged from inflating σ_residual and
	// blinding us to subsequent shifts.
	residualForWindow := residual
	if fire {
		residualForWindow = d.medianOfTail(state.resWin, holtPostFireSampleN)
	}
	pushFIFO(&state.resWin, d.config.ResidualWindow, residualForWindow)

	if !fire {
		return observer.Anomaly{}, false
	}

	// 7. Build the anomaly using the common metric-detector anomaly shape.
	// Timestamp uses the first breach of the confirmation streak so onset aligns
	// with ScanMW changepoint semantics.
	timestamp := state.firstBreachTime
	if timestamp == 0 {
		timestamp = p.Timestamp
	}
	relChange := 0.0
	if forecast == 0 {
		if p.Value != 0 {
			relChange = math.Inf(1)
		}
	} else {
		relChange = math.Abs(p.Value-forecast) / math.Abs(forecast)
	}
	score := math.Abs(z)
	anomaly := observer.Anomaly{
		Type: observer.AnomalyTypeMetric,
		Source: observer.SeriesDescriptor{
			Namespace: series.Namespace,
			Name:      series.Name,
			Host:      series.Host,
			Tags:      series.Tags,
			Aggregate: agg,
		},
		DetectorName:        d.Name(),
		Timestamp:           timestamp,
		Score:               &score,
		SamplingIntervalSec: medianTimestampInterval(state.recentTimestamps),
		LevelChange: &observer.LevelChangeEvidence{
			BeforeMedian: forecast,
			AfterMedian:  p.Value,
		},
		DebugInfo: &observer.AnomalyDebugInfo{
			BaselineMedian: medianResidual,
			BaselineMAD:    sigmaResidual,
			CurrentValue:   p.Value,
			DeviationSigma: math.Abs(z),
			Threshold:      d.config.ZThreshold,
			Forecast:       forecast,
			Residual:       residual,
			HoltLevel:      state.level,
			HoltTrend:      state.trend,
			RelativeChange: relChange,
		},
	}

	// 8. Reset confirmation counters and arm refractory.
	state.consecutivePos = 0
	state.consecutiveNeg = 0
	state.firstBreachTime = 0
	state.refractoryRemaining = d.config.Refractory

	return anomaly, true
}

// medianMAD returns the median and normal-sigma-scaled MAD without allocating.
// Detect is single-writer, so one detector-owned scratch buffer is sufficient.
func (d *HoltResidualDetector) medianMAD(vals []float64) (float64, float64) {
	if len(vals) == 0 {
		return 0, 0
	}
	if cap(d.scratch) < len(vals) {
		d.scratch = make([]float64, len(vals))
	} else {
		d.scratch = d.scratch[:len(vals)]
	}
	copy(d.scratch, vals)
	sort.Float64s(d.scratch)
	n := len(d.scratch)
	median := d.scratch[n/2]
	if n%2 == 0 {
		median = (d.scratch[n/2-1] + median) / 2
	}
	for i, v := range vals {
		d.scratch[i] = math.Abs(v - median)
	}
	sort.Float64s(d.scratch)
	mad := d.scratch[n/2]
	if n%2 == 0 {
		mad = (d.scratch[n/2-1] + mad) / 2
	}
	return median, mad * 1.4826
}

func (d *HoltResidualDetector) medianOfTail(buf []float64, n int) float64 {
	if len(buf) == 0 {
		return 0
	}
	if n > len(buf) {
		n = len(buf)
	}
	tail := buf[len(buf)-n:]
	if cap(d.scratch) < n {
		d.scratch = make([]float64, n)
	} else {
		d.scratch = d.scratch[:n]
	}
	copy(d.scratch, tail)
	sort.Float64s(d.scratch)
	if n%2 == 0 {
		return (d.scratch[n/2-1] + d.scratch[n/2]) / 2
	}
	return d.scratch[n/2]
}

// seedLevelTrend bootstraps the smoother at the end of warmup from two
// half-window means (indices 1..half and (n-half+1)..n):
//
//	T_0 = (mean(last half) - mean(first half)) / (n - half)
//	L_n = mean(last half) + ((half - 1) / 2) * T_0
//
// For any exact linear series y_k = a + b*k (n >= 2, even or odd), this yields
// T_0 = b and L_n = y_n so the first post-warmup forecast L_n + T_0 = y_{n+1}
// has zero startup lag.
func seedLevelTrend(state *holtSeriesState, n int) {
	half := n / 2
	if half < 1 {
		// Degenerate config: fall back to single-point seed.
		if n == 1 {
			state.level = state.warmupFirstValue
			state.trend = 0
		}
		return
	}
	meanFirst := state.warmupFirstSum / float64(half)
	meanLast := state.warmupLastSum / float64(half)
	trend := (meanLast - meanFirst) / float64(n-half)
	state.trend = trend
	state.level = meanLast + 0.5*float64(half-1)*trend
}

// floorSigma returns sigma if it is already meaningful, or a range-based
// noise floor when sigma has collapsed (which happens when the rolling
// window is bimodal: a sample from a transitioning regime can have median
// equal to one mode and MAD equal to zero, since over half the values sit
// exactly on the median). The floor is 5% of the window's observed range,
// bounded by 1e-6 to avoid absolute zero. This keeps the standardised z
// proportional to the data's natural scale during regime transitions.
func floorSigma(sigma float64, win []float64) float64 {
	const minAbsoluteFloor = 1e-6
	const rangeFraction = 0.05
	if sigma >= minAbsoluteFloor && sigma > 0 {
		// Compute the range only when sigma has collapsed below the
		// fraction-of-range threshold; otherwise the MAD itself is the
		// stronger floor.
		if sigma >= rangeFraction*windowRange(win) {
			return sigma
		}
	}
	rangeFloor := rangeFraction * windowRange(win)
	if rangeFloor < minAbsoluteFloor {
		rangeFloor = minAbsoluteFloor
	}
	if sigma > rangeFloor {
		return sigma
	}
	return rangeFloor
}

// windowRange returns max-min over the window. Returns 0 for an empty
// window. O(N) but called inside a hot path that already does O(N log N)
// MAD computations on the same slice, so the cost is dominated.
func windowRange(win []float64) float64 {
	if len(win) == 0 {
		return 0
	}
	minV, maxV := win[0], win[0]
	for _, v := range win[1:] {
		if v < minV {
			minV = v
		}
		if v > maxV {
			maxV = v
		}
	}
	return maxV - minV
}

// pushFIFO appends v to buf, dropping the oldest entry once buf reaches
// maxLen.
func pushFIFO(buf *[]float64, maxLen int, v float64) {
	if len(*buf) < maxLen {
		*buf = append(*buf, v)
		return
	}
	// FIFO evict: shift left, place new value at tail.
	copy(*buf, (*buf)[1:])
	(*buf)[maxLen-1] = v
}

// pushTimestamp appends ts to the recent-timestamp ring, dropping the
// oldest if full. The ring is small (cap holtTimestampRing) so the
// shift-left cost is negligible.
func pushTimestamp(state *holtSeriesState, ts int64) {
	if cap(state.recentTimestamps) == 0 {
		state.recentTimestamps = make([]int64, 0, holtTimestampRing)
	}
	if len(state.recentTimestamps) < cap(state.recentTimestamps) {
		state.recentTimestamps = append(state.recentTimestamps, ts)
		return
	}
	copy(state.recentTimestamps, state.recentTimestamps[1:])
	state.recentTimestamps[len(state.recentTimestamps)-1] = ts
}
