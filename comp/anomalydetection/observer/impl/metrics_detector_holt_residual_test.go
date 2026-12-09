// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"math"
	"math/rand"
	"testing"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testHoltResidualDetector constructs the default detector.
func testHoltResidualDetector() *HoltResidualDetector {
	return NewHoltResidualDetector(DefaultHoltResidualConfig())
}

func newDetectorTestStorage() *timeSeriesStorage {
	cfg := DefaultStorageConfig()
	cfg.PointRetentionSecs = 0
	return newTimeSeriesStorageWith(cfg)
}

// addConstant feeds n points of the same value at consecutive 1-second
// timestamps starting at startTs.
func addConstant(t *testing.T, storage *timeSeriesStorage, name string, count int, startTs int64, value float64) {
	t.Helper()
	for i := 0; i < count; i++ {
		storage.Add("ns", name, value, startTs+int64(i), nil)
	}
}

// addRamp feeds n points of a linear ramp starting at startTs. The first
// point has value baseValue + slope, the second baseValue + 2*slope, etc.
// (1-indexed within the call).
func addRamp(t *testing.T, storage *timeSeriesStorage, name string, count int, startTs int64, baseValue, slope float64) {
	t.Helper()
	for i := 0; i < count; i++ {
		storage.Add("ns", name, baseValue+slope*float64(i+1), startTs+int64(i), nil)
	}
}

// TestHoltResidual_Constant_NoFire feeds 500 identical values. The smoother
// converges instantly (level=value, trend=0) and every residual is zero —
// no anomaly should be emitted.
func TestHoltResidual_Constant_NoFire(t *testing.T) {
	d := testHoltResidualDetector()
	storage := newDetectorTestStorage()

	addConstant(t, storage, "metric", 500, 1, 7.0)

	result := d.Detect(storage, 500, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	assert.Empty(t, result.Anomalies, "constant input must not trigger Holt residual")
}

// TestHoltResidual_PureRamp_NoFire feeds 500 points of a noise-free linear
// ramp. The Holt smoother locks onto the trend after warmup so steady-state
// residuals collapse to zero and the σ_value gate (which sees a wide raw
// MAD over the rolling 60-point window) blocks any residual standardisation
// noise from firing. This test pins the contract that drift alone is not
// an anomaly — only a forecast deviation is.
func TestHoltResidual_PureRamp_NoFire(t *testing.T) {
	d := testHoltResidualDetector()
	storage := newDetectorTestStorage()

	addRamp(t, storage, "metric", 500, 1, 0.0, 0.05)

	result := d.Detect(storage, 500, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	assert.Empty(t, result.Anomalies, "noise-free ramp must not fire — Holt should track the trend")
}

// TestHoltResidual_RampWithSpike_FiresOnce feeds a clean linear ramp
// punctuated by a 2-point spike. The first spike point arms the
// consecutive counter; the second confirms it and fires. The σ_value gate
// passes because the spike magnitude (20) dwarfs the ramp's MAD (~0.5
// over 60 points). The detector must emit exactly one anomaly.
func TestHoltResidual_RampWithSpike_FiresOnce(t *testing.T) {
	d := testHoltResidualDetector()
	storage := newDetectorTestStorage()

	const spikeStart int64 = 300
	const spikeLen = 2
	const spikeBoost = 20.0

	for ts := int64(1); ts <= 500; ts++ {
		v := 0.05 * float64(ts)
		if ts >= spikeStart && ts < spikeStart+spikeLen {
			v += spikeBoost
		}
		storage.Add("ns", "metric", v, ts, nil)
	}

	result := d.Detect(storage, 500, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.Len(t, result.Anomalies, 1, "exactly one fire expected for a 2-point spike on a clean ramp")

	a := result.Anomalies[0]
	assert.Equal(t, "holt_residual", a.DetectorName)
	title, description := observer.FormatAnomaly(a)
	assert.Equal(t, "Holt residual: metric:avg", title)
	assert.Contains(t, description, "deviated from forecast")
	require.NotNil(t, a.Score)
	assert.Greater(t, *a.Score, 4.5, "score should clear the |z| threshold")
	assert.NotNil(t, a.SourceRef, "SourceRef must be populated for downstream correlators")
	require.NotNil(t, a.DebugInfo, "DebugInfo must be populated")
	assert.Equal(t, 4.5, a.DebugInfo.Threshold)
	assert.NotZero(t, a.DebugInfo.Forecast)
	assert.NotZero(t, a.DebugInfo.Residual)
	assert.NotZero(t, a.DebugInfo.HoltLevel)
	assert.Greater(t, a.DebugInfo.RelativeChange, 0.05)
	require.NotNil(t, a.LevelChange, "LevelChange must be populated for scorer calibration")
	assert.InDelta(t, a.DebugInfo.Forecast, a.LevelChange.BeforeMedian, 1e-12)
	assert.InDelta(t, a.DebugInfo.CurrentValue, a.LevelChange.AfterMedian, 1e-12)
	// Fire timestamp is backdated to the first breach of the confirmation streak.
	assert.Equal(t, spikeStart, a.Timestamp)
}

// TestHoltResidual_RampWithGaussianNoise_AtMostOne feeds a noisy linear
// ramp (σ=1) for 500 points. ConfirmM=2 plus the σ_value effect-size gate
// suppress the random tails: at the chosen seed we expect zero anomalies,
// but the contract is "at most one" — any more would point to a recall
// regression (the family of bugs exp-0008/0009 hit).
func TestHoltResidual_RampWithGaussianNoise_AtMostOne(t *testing.T) {
	d := testHoltResidualDetector()
	storage := newDetectorTestStorage()

	rng := rand.New(rand.NewSource(42))
	for ts := int64(1); ts <= 500; ts++ {
		v := 0.05*float64(ts) + rng.NormFloat64()
		storage.Add("ns", "metric", v, ts, nil)
	}

	result := d.Detect(storage, 500, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	assert.LessOrEqual(t, len(result.Anomalies), 1, "Gaussian noise must not produce more than one false fire")
}

// TestHoltResidual_StepChange_FiresAndAdapts feeds 200 baseline points
// followed by 100 post-step points. The fire must happen within ConfirmM
// points of the step (i.e. by the second post-step point) and the smoothed
// level must converge to the new regime — the smoother continues running
// through the fire and the refractory.
func TestHoltResidual_StepChange_FiresAndAdapts(t *testing.T) {
	d := testHoltResidualDetector()
	storage := newDetectorTestStorage()

	const stepStart int64 = 200
	const stepValue = 5.0

	addConstant(t, storage, "metric", 199, 1, 0.0)
	addConstant(t, storage, "metric", 100, stepStart, stepValue)

	result := d.Detect(storage, 299, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.NotEmpty(t, result.Anomalies, "step change must fire at least once")
	require.Len(t, result.Anomalies, 1, "refractory should suppress the second fire on a single step")

	a := result.Anomalies[0]
	// Fire must land within ConfirmM points of the step.
	assert.GreaterOrEqual(t, a.Timestamp, stepStart, "fire must come on or after the step")
	assert.LessOrEqual(t, a.Timestamp, stepStart+int64(d.config.ConfirmM-1), "fire must come within ConfirmM points of the step")

	// After running the full advance, the smoother must have tracked the
	// new regime — well past 1/α points the level should be close to the
	// new baseline. The strict "within 1/α" claim is asymptotic; we use a
	// generous post-refractory bound so the test isn't fragile.
	state := d.series[holtStateKey{ref: a.SourceRef.Ref, agg: observer.AggregateAverage}]
	require.NotNil(t, state)
	assert.Greater(t, state.level, 4.0, "smoothed level should converge toward the new regime (5.0)")
}

// TestHoltResidual_Refractory_BlocksNearbySpike confirms the refractory
// contract: a second spike starting fewer than Refractory points after the
// first fire is suppressed, while a spike past the refractory window fires
// again. Both halves run on a single fresh detector to avoid coupling.
func TestHoltResidual_Refractory_BlocksNearbySpike(t *testing.T) {
	t.Run("configured_window_is_not_consumed_by_firing_point", func(t *testing.T) {
		d := newHoltResidualDetector(HoltResidualConfig{
			Alpha:          0.01,
			Beta:           0.01,
			ResidualWindow: 4,
			ZThreshold:     0.5,
			ConfirmM:       1,
			Refractory:     1,
		}, true)
		storage := newDetectorTestStorage()
		addConstant(t, storage, "metric", 28, 1, 0)
		addConstant(t, storage, "metric", 2, 29, 100)

		result := d.Detect(storage, 30, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
		require.Len(t, result.Anomalies, 1, "Refractory=1 must suppress the point immediately after a fire")
		assert.Equal(t, int64(29), result.Anomalies[0].Timestamp)
	})

	t.Run("nearby_spike_suppressed", func(t *testing.T) {
		d := testHoltResidualDetector()
		storage := newDetectorTestStorage()

		// 99 baseline points (to give resWin time to fill).
		addConstant(t, storage, "metric", 99, 1, 0.0)
		// Spike A: 2 points at ts 100,101 — confirms at 101, stamped at onset 100.
		addConstant(t, storage, "metric", 2, 100, 20.0)
		// Gap of 4 baseline points.
		addConstant(t, storage, "metric", 4, 102, 0.0)
		// Spike B: 2 points at ts 106,107 — well within refractory.
		addConstant(t, storage, "metric", 2, 106, 20.0)
		// Trailing baseline so the cursor reaches the spike.
		addConstant(t, storage, "metric", 50, 108, 0.0)

		result := d.Detect(storage, 158, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
		require.Len(t, result.Anomalies, 1, "refractory must suppress the second spike when 5 points apart")
		assert.Equal(t, int64(100), result.Anomalies[0].Timestamp)
	})

	t.Run("distant_spike_fires_again", func(t *testing.T) {
		d := testHoltResidualDetector()
		storage := newDetectorTestStorage()

		addConstant(t, storage, "metric", 99, 1, 0.0)
		addConstant(t, storage, "metric", 2, 100, 20.0)
		// Gap of 24 baseline points puts the second spike's confirmation at
		// t=127 (onset t=126) — well past the 20-point refractory armed at t=101.
		addConstant(t, storage, "metric", 24, 102, 0.0)
		addConstant(t, storage, "metric", 2, 126, 20.0)
		addConstant(t, storage, "metric", 50, 128, 0.0)

		result := d.Detect(storage, 178, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
		require.Len(t, result.Anomalies, 2, "two spikes 25 points apart must both fire")
		assert.Equal(t, int64(100), result.Anomalies[0].Timestamp)
		assert.Equal(t, int64(126), result.Anomalies[1].Timestamp)
	})
}

// TestHoltResidual_RemoveSeries verifies the SeriesRemover contract:
// after Detect populates per-series state, RemoveSeries must drop it so
// the detector's memory tracks storage's series cardinality.
func TestHoltResidual_RemoveSeries(t *testing.T) {
	d := testHoltResidualDetector()
	storage := newDetectorTestStorage()

	addConstant(t, storage, "metric", 100, 1, 1.0)
	d.Detect(storage, 100, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.NotEmpty(t, d.series, "Detect should have populated per-series state")

	metas := storage.ListSeries(observer.WorkloadSeriesFilter())
	require.Len(t, metas, 1)
	ref := metas[0].Ref

	d.RemoveSeries([]observer.SeriesRef{ref})
	assert.Empty(t, d.series, "RemoveSeries must drop per-series state for freed refs")
	assert.Nil(t, d.selection.refs, "RemoveSeries should invalidate the series cache")
}

// TestHoltResidual_Reset confirms that Reset wipes per-series state.
func TestHoltResidual_Reset(t *testing.T) {
	d := testHoltResidualDetector()
	storage := newDetectorTestStorage()

	addConstant(t, storage, "metric", 100, 1, 1.0)
	d.Detect(storage, 100, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	assert.NotEmpty(t, d.series, "should have state after detection")

	d.Reset()
	assert.Empty(t, d.series, "Reset must clear per-series state")
	assert.Nil(t, d.selection.refs, "Reset must clear cached series")
}

// TestHoltResidual_DefaultsApplied verifies constructor normalization.
func TestHoltResidual_DefaultsApplied(t *testing.T) {
	d := NewHoltResidualDetector(HoltResidualConfig{})
	storage := newDetectorTestStorage()

	_ = d.Detect(storage, 1, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})

	assert.Equal(t, 0.2, d.config.Alpha)
	assert.Equal(t, 0.05, d.config.Beta)
	assert.Equal(t, 24, d.config.WarmupPoints)
	assert.Equal(t, 60, d.config.ResidualWindow)
	assert.Equal(t, 4.5, d.config.ZThreshold)
	assert.Equal(t, 2, d.config.ConfirmM)
	assert.InDelta(t, 0.05, d.config.MinRelativeChange, 1e-12)
	assert.Equal(t, 20, d.config.Refractory)
	assert.NotNil(t, d.series)
}

// TestHoltResidual_Name pins the catalog identifier so the catalog test
// stays in sync with the detector identifier.
func TestHoltResidual_Name(t *testing.T) {
	assert.Equal(t, "holt_residual", NewHoltResidualDetector(DefaultHoltResidualConfig()).Name())
}

// TestHoltResidual_InterfaceContracts checks the structural promises that
// the catalog and engine both rely on: HoltResidualDetector must satisfy
// observer.Detector AND observer.SeriesRemover so eviction frees its state.
func TestHoltResidual_InterfaceContracts(_ *testing.T) {
	d := NewHoltResidualDetector(DefaultHoltResidualConfig())
	var _ observer.Detector = d
	var _ observer.SeriesRemover = d
}

// TestHoltResidual_IncrementalMatchesBatch verifies that streaming advances
// emit the same anomaly timestamps as a single batch replay over the same
// points. This guards the per-series cursor and rolling-window state.
func TestHoltResidual_IncrementalMatchesBatch(t *testing.T) {
	batch := testHoltResidualDetector()
	incremental := testHoltResidualDetector()
	batchStorage := newDetectorTestStorage()
	incrementalStorage := newDetectorTestStorage()

	const end int64 = 500
	values := make([]float64, end)
	for ts := int64(1); ts <= end; ts++ {
		v := 0.05 * float64(ts)
		if ts >= 300 && ts < 302 {
			v += 20.0
		}
		values[ts-1] = v
		batchStorage.Add("ns", "metric", v, ts, nil)
	}
	batchResult := batch.Detect(batchStorage, end, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})

	var incrementalAnomalies []observer.Anomaly
	for i, v := range values {
		ts := int64(i + 1)
		incrementalStorage.Add("ns", "metric", v, ts, nil)
		result := incremental.Detect(incrementalStorage, ts, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
		incrementalAnomalies = append(incrementalAnomalies, result.Anomalies...)
	}

	assert.Equal(t, anomalyTimestamps(batchResult.Anomalies), anomalyTimestamps(incrementalAnomalies))
}

// TestHoltResidual_ReprocessesSameBucketMergeAndDoesNotSkipLatePoints pins two
// cursor invariants: same-timestamp storage merges must be replayed via
// WriteGeneration without retaining stale aggregate state, and a replay that
// sees no strictly-new bucket must not move lastProcessedTime past late points
// that still fall inside the dataTime range.
func TestHoltResidual_ReprocessesSameBucketMergeAndDoesNotSkipLatePoints(t *testing.T) {
	dCfg := DefaultHoltResidualConfig()
	dCfg.WarmupPoints = 1
	dCfg.ResidualWindow = 4
	d := NewHoltResidualDetector(dCfg)
	storage := newDetectorTestStorage()

	storage.Add("ns", "metric", 10.0, 10, nil)
	d.Detect(storage, 10, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})

	metas := storage.ListSeries(observer.WorkloadSeriesFilter())
	require.Len(t, metas, 1)
	ref := metas[0].Ref
	key := holtStateKey{ref: ref, agg: observer.AggregateAverage}
	state := d.series[key]
	require.NotNil(t, state)
	require.True(t, state.warmedUp)
	require.Equal(t, int64(10), state.lastProcessedTime)

	storage.Add("ns", "metric", 30.0, 10, nil)
	series := storage.GetSeriesRange(ref, 0, 10, observer.AggregateAverage)
	require.NotNil(t, series)
	require.Len(t, series.Points, 1)
	require.Equal(t, 20.0, series.Points[0].Value, "storage should expose the merged average")

	d.Detect(storage, 20, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	state = d.series[key]
	require.True(t, state.warmedUp)
	require.Equal(t, int64(10), state.lastProcessedTime, "merge replay must not advance to dataTime")

	storage.Add("ns", "metric", 50.0, 15, nil)
	d.Detect(storage, 20, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	state = d.series[key]
	require.Len(t, state.resWin, 1)
	assert.Equal(t, int64(15), state.lastProcessedTime)
	assert.Equal(t, storage.WriteGeneration(ref), state.lastWriteGen)
}

func TestHoltResidual_RebuildsOnOutOfOrderBackfillBeforeCursor(t *testing.T) {
	dCfg := DefaultHoltResidualConfig()
	dCfg.WarmupPoints = 1
	dCfg.ResidualWindow = 4
	d := NewHoltResidualDetector(dCfg)
	storage := newDetectorTestStorage()

	storage.Add("ns", "metric", 10.0, 10, nil)
	d.Detect(storage, 10, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})

	metas := storage.ListSeries(observer.WorkloadSeriesFilter())
	require.Len(t, metas, 1)
	ref := metas[0].Ref
	key := holtStateKey{ref: ref, agg: observer.AggregateAverage}
	state := d.series[key]
	require.NotNil(t, state)
	require.True(t, state.warmedUp)
	require.Equal(t, int64(10), state.lastProcessedTime)

	storage.Add("ns", "metric", 5.0, 5, nil)
	d.Detect(storage, 10, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})

	state = d.series[key]
	require.NotNil(t, state)
	assert.True(t, state.warmedUp)
	assert.Len(t, state.resWin, 1)
	assert.Equal(t, 2, state.lastProcessedCount)
	assert.Equal(t, int64(10), state.lastProcessedTime)
}

func TestHoltResidual_RebuildsOnCursorMergeWithLaterAppend(t *testing.T) {
	dCfg := DefaultHoltResidualConfig()
	dCfg.WarmupPoints = 1
	dCfg.ResidualWindow = 4
	d := NewHoltResidualDetector(dCfg)
	storage := newDetectorTestStorage()

	storage.Add("ns", "metric", 10.0, 10, nil)
	d.Detect(storage, 10, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})

	metas := storage.ListSeries(observer.WorkloadSeriesFilter())
	require.Len(t, metas, 1)
	ref := metas[0].Ref
	key := holtStateKey{ref: ref, agg: observer.AggregateAverage}
	state := d.series[key]
	require.NotNil(t, state)
	require.True(t, state.warmedUp)
	require.Equal(t, int64(10), state.lastProcessedTime)

	storage.Add("ns", "metric", 30.0, 10, nil)
	storage.Add("ns", "metric", 40.0, 11, nil)
	d.Detect(storage, 11, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})

	state = d.series[key]
	require.NotNil(t, state)
	assert.True(t, state.warmedUp)
	assert.Len(t, state.resWin, 1)
	assert.Equal(t, 2, state.lastProcessedCount)
	assert.Equal(t, int64(11), state.lastProcessedTime)
}

func TestHoltResidual_PreservesStateWhenPointCapEvictsOldestBucket(t *testing.T) {
	dCfg := DefaultHoltResidualConfig()
	dCfg.WarmupPoints = 1
	dCfg.ResidualWindow = 4
	d := NewHoltResidualDetector(dCfg)
	storage := newTimeSeriesStorageWith(StorageConfig{MaxPointsPerSeries: 2})

	for timestamp := int64(1); timestamp <= 3; timestamp++ {
		storage.Add("ns", "metric", float64(timestamp), timestamp, nil)
	}
	d.Detect(storage, 3, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})

	ref := storage.ListSeries(observer.WorkloadSeriesFilter())[0].Ref
	key := holtStateKey{ref: ref, agg: observer.AggregateAverage}
	state := d.series[key]
	require.NotNil(t, state)
	require.Equal(t, 3, state.lastProcessedCount)

	storage.Add("ns", "metric", 4, 4, nil)
	d.Detect(storage, 4, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})

	require.Same(t, state, d.series[key])
	assert.Equal(t, int64(4), state.lastProcessedTime)
	assert.Equal(t, 3, state.lastProcessedCount)
}

func TestHoltResidual_ContinuesAfterRetentionDropsBelowWarmup(t *testing.T) {
	dCfg := DefaultHoltResidualConfig()
	dCfg.WarmupPoints = 3
	dCfg.ResidualWindow = 4
	d := NewHoltResidualDetector(dCfg)
	storage := newDetectorTestStorage()

	for timestamp := int64(1); timestamp <= 3; timestamp++ {
		storage.Add("ns", "metric", float64(timestamp), timestamp, nil)
	}
	d.Detect(storage, 3, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	key := holtStateKey{ref: 0, agg: observer.AggregateAverage}
	state := d.series[key]
	require.NotNil(t, state)

	storage.cfg.PointRetentionSecs = 1
	storage.Add("ns", "metric", 4, 4, nil)
	d.Detect(storage, 4, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.Same(t, state, d.series[key])
	require.Equal(t, int64(4), state.lastProcessedTime)
}

// TestHoltResidual_ConfirmationStartsAfterWindowsReady verifies that
// under-filled MAD windows cannot pre-arm confirmation counters. The first
// point has a huge residual but is observed before both windows are full; the
// next ready-window breach should only set the first confirmation count, not
// fire immediately.
func TestHoltResidual_ConfirmationStartsAfterWindowsReady(t *testing.T) {
	// Isolate confirmation from the effect-size and refractory gates.
	d := &HoltResidualDetector{config: HoltResidualConfig{
		Alpha:             0.01,
		Beta:              0.01,
		ResidualWindow:    4,
		ZThreshold:        0.5,
		ConfirmM:          2,
		MinRelativeChange: 0,
		Refractory:        0,
	}}
	state := &holtSeriesState{
		warmedUp: true,
		resWin:   []float64{0, 0, 0},
	}

	series := &observer.Series{Name: "metric"}
	_, fired := d.processPoint(state, series, observer.Point{Timestamp: 1, Value: 100}, observer.AggregateAverage, true)
	require.False(t, fired)
	assert.Zero(t, state.consecutivePos, "under-filled windows must not pre-arm confirmation")
	assert.Zero(t, state.consecutiveNeg)

	_, fired = d.processPoint(state, series, observer.Point{Timestamp: 2, Value: 100}, observer.AggregateAverage, true)
	require.False(t, fired, "first ready-window breach should only arm confirmation")
	assert.Equal(t, 1, state.consecutivePos)
	assert.Zero(t, state.consecutiveNeg)

	anomaly, fired := d.processPoint(state, series, observer.Point{Timestamp: 3, Value: 100}, observer.AggregateAverage, true)
	require.True(t, fired, "second ready-window breach should satisfy ConfirmM")
	assert.Equal(t, int64(2), anomaly.Timestamp, "confirmed anomaly must stamp first breach timestamp")
}

func anomalyTimestamps(anomalies []observer.Anomaly) []int64 {
	timestamps := make([]int64, len(anomalies))
	for i, anomaly := range anomalies {
		timestamps[i] = anomaly.Timestamp
	}
	return timestamps
}

func TestHoltResidualConfig(t *testing.T) {
	require.Equal(t, DefaultHoltResidualConfig(), NewHoltResidualDetector(HoltResidualConfig{}).config)
	cfg := DefaultHoltResidualConfig()
	cfg.WarmupPoints, cfg.ResidualWindow = 5, 10
	d := NewHoltResidualDetector(cfg)
	want := cfg
	cfg.WarmupPoints = 100
	require.Equal(t, want, d.config, "constructor owns its configuration")
	d.Reset()
	require.Equal(t, want, d.config, "reset preserves configuration")
}

func TestHoltResidual_SeedLevelTrend_ExactLinearEvenAndOdd(t *testing.T) {
	for _, warmup := range []int{2, 3, 15, 24} {
		t.Run(
			func() string {
				if warmup%2 == 0 {
					return "even"
				}
				return "odd"
			}()+"_"+string(rune('0'+warmup/10))+string(rune('0'+warmup%10)),
			func(t *testing.T) {
				cfg := DefaultHoltResidualConfig()
				cfg.WarmupPoints = warmup
				cfg.ResidualWindow = 5
				d := NewHoltResidualDetector(cfg)
				storage := newDetectorTestStorage()
				const intercept = 10.0
				const slope = 2.5
				for k := 1; k <= warmup; k++ {
					storage.Add("ns", "metric", intercept+slope*float64(k), int64(k), nil)
				}
				d.Detect(storage, int64(warmup), observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
				ref := storage.ListSeries(observer.WorkloadSeriesFilter())[0].Ref
				state := d.series[holtStateKey{ref: ref, agg: observer.AggregateAverage}]
				require.NotNil(t, state)
				require.True(t, state.warmedUp)
				assert.InDelta(t, slope, state.trend, 1e-12, "seeded trend must match true slope")
				assert.InDelta(t, intercept+slope*float64(warmup), state.level, 1e-12, "seeded level must land at end of warmup")

				// Next point must have zero forecast residual (no startup lag).
				storage.Add("ns", "metric", intercept+slope*float64(warmup+1), int64(warmup+1), nil)
				d.Detect(storage, int64(warmup+1), observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
				require.Len(t, state.resWin, 1)
				assert.InDelta(t, 0.0, state.resWin[0], 1e-12)
			},
		)
	}
}

func TestHoltResidual_FirstBreachTimestampAndSignFlip(t *testing.T) {
	cfg := DefaultHoltResidualConfig()
	cfg.ConfirmM = 3
	d := NewHoltResidualDetector(cfg)
	storage := newDetectorTestStorage()

	// Warmup + residual window of clean ramp.
	for ts := int64(1); ts <= 100; ts++ {
		storage.Add("ns", "metric", 100.0+0.5*float64(ts), ts, nil)
	}
	// Single positive spike at 101, then sign flip to 3 negative spikes at 102..104.
	storage.Add("ns", "metric", 250.0, 101, nil)
	storage.Add("ns", "metric", 50.0, 102, nil)
	storage.Add("ns", "metric", 50.0, 103, nil)
	storage.Add("ns", "metric", 50.0, 104, nil)

	res := d.Detect(storage, 104, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.Len(t, res.Anomalies, 1)
	assert.Equal(t, int64(102), res.Anomalies[0].Timestamp, "sign flip must reset firstBreachTime to the negative streak start")
}

func TestHoltResidual_RelativeChangeGate_SuppressesTinyBumpWithoutArmingRefractory(t *testing.T) {
	d := testHoltResidualDetector()
	storage := newDetectorTestStorage()

	// Tight linear gauge around 10,000.
	for ts := int64(1); ts <= 100; ts++ {
		storage.Add("ns", "metric", 10000.0+1.0*float64(ts), ts, nil)
	}
	// Tiny 0.5% bump (+50) at ts=101..102: huge |z|, below 5% MinRelativeChange.
	storage.Add("ns", "metric", 10151.0, 101, nil)
	storage.Add("ns", "metric", 10152.0, 102, nil)
	for ts := int64(103); ts <= 106; ts++ {
		storage.Add("ns", "metric", 10000.0+1.0*float64(ts), ts, nil)
	}
	res := d.Detect(storage, 106, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	assert.Empty(t, res.Anomalies, "0.5% bump must be suppressed by relative-change gate")
	assert.Positive(t, d.drainGatedRejections())

	ref := storage.ListSeries(observer.WorkloadSeriesFilter())[0].Ref
	state := d.series[holtStateKey{ref: ref, agg: observer.AggregateAverage}]
	require.NotNil(t, state)
	assert.Zero(t, state.refractoryRemaining, "muted candidate must not arm refractory")

	// Real 10% jump 5 ticks later must fire immediately without being blocked by refractory.
	storage.Add("ns", "metric", 11107.0, 107, nil)
	storage.Add("ns", "metric", 11108.0, 108, nil)
	res = d.Detect(storage, 108, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.Len(t, res.Anomalies, 1)
	assert.Equal(t, int64(107), res.Anomalies[0].Timestamp)
}

func TestHoltResidual_RelativeChangeGate_ResetsStaleOnset(t *testing.T) {
	d := testHoltResidualDetector()
	storage := newDetectorTestStorage()

	for ts := int64(1); ts <= 100; ts++ {
		storage.Add("ns", "metric", 10000.0+100.0*float64(ts), ts, nil)
	}
	// Prolonged sub-threshold drift (<5% relative change) with huge |z| from ts=101..179.
	for ts := int64(101); ts < 180; ts++ {
		v := 10000.0 + 100.0*float64(ts) + 0.001*math.Exp(0.1*float64(ts-100))
		storage.Add("ns", "metric", v, ts, nil)
	}
	// Fresh large jump at ts=180..181 must not be backdated to ts=101.
	storage.Add("ns", "metric", 20000.0+100.0*180.0, 180, nil)
	storage.Add("ns", "metric", 20000.0+100.0*181.0, 181, nil)

	res := d.Detect(storage, 181, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.Len(t, res.Anomalies, 1)
	assert.GreaterOrEqual(t, res.Anomalies[0].Timestamp, int64(179), "rejected sub-threshold streak must not backdate a later real jump")
	assert.Positive(t, d.drainGatedRejections())
}

func TestHoltResidual_SlopeChange_DetectsAccelerationDecoupledFromWindow(t *testing.T) {
	// With the old raw-value MAD(valWin) gate, a 60-point window required ~67 steps
	// of drift before firing. The forecast-relative gate detects a 10x slope jump
	// regardless of ResidualWindow length.
	for _, resWin := range []int{25, 60} {
		cfg := DefaultHoltResidualConfig()
		cfg.ResidualWindow = resWin
		d := NewHoltResidualDetector(cfg)
		storage := newDetectorTestStorage()
		changeTs := int64(cfg.WarmupPoints + resWin + 10)
		for ts := int64(1); ts <= changeTs+20; ts++ {
			var v float64
			if ts < changeTs {
				v = 10.0 + 1.0*float64(ts)
			} else {
				base := 10.0 + 1.0*float64(changeTs-1)
				v = base + 10.0*float64(ts-changeTs+1)
			}
			storage.Add("ns", "metric", v, ts, nil)
		}
		res := d.Detect(storage, changeTs+20, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
		require.NotEmpty(t, res.Anomalies, "slope acceleration must fire for ResidualWindow=%d", resWin)
		assert.Equal(t, changeTs, res.Anomalies[0].Timestamp)
	}
}

func TestHoltResidual_LevelChangeAndScorerCalibration(t *testing.T) {
	scorerCfg := DefaultAnomalyScorerConfig().AnomalyScorerConfig

	// Tiny 1% bump (with gate disabled) has huge |z| but must NOT reach XHigh.
	ungated := newHoltResidualDetector(DefaultHoltResidualConfig(), true)
	storage := newDetectorTestStorage()
	for ts := int64(1); ts <= 100; ts++ {
		storage.Add("ns", "metric", 10000.0+1.0*float64(ts), ts, nil)
	}
	storage.Add("ns", "metric", 10201.0, 101, nil) // +1%
	storage.Add("ns", "metric", 10202.0, 102, nil)
	res := ungated.Detect(storage, 102, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.Len(t, res.Anomalies, 1)
	tiny := res.Anomalies[0]
	require.NotNil(t, tiny.LevelChange)
	assert.LessOrEqual(t, anomalyLevel(tiny, scorerCfg), 1, "1% bump must not get XHigh weight despite huge |z|")

	// Large >50% deviation at confirmation gets XHigh weight.
	gated := testHoltResidualDetector()
	bigStorage := newDetectorTestStorage()
	for ts := int64(1); ts <= 100; ts++ {
		bigStorage.Add("ns", "metric", 100.0+1.0*float64(ts), ts, nil)
	}
	bigStorage.Add("ns", "metric", 400.0, 101, nil)
	bigStorage.Add("ns", "metric", 401.0, 102, nil)
	bigRes := gated.Detect(bigStorage, 102, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.Len(t, bigRes.Anomalies, 1)
	big := bigRes.Anomalies[0]
	require.NotNil(t, big.LevelChange)
	assert.Equal(t, 4, anomalyLevel(big, scorerCfg))
	assert.Equal(t, levelWeights[4], contributorWeight(big, scorerCfg))
	assert.False(t, math.IsNaN(big.DebugInfo.RelativeChange))
}
