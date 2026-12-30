// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"math"
	"testing"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testScanMWDetector() *ScanMWDetector {
	return NewScanMWDetector(DefaultScanMWConfig())
}

func TestScanMW_Config(t *testing.T) {
	defaults := ScanMWConfig{
		MinSegment: 12, MinPoints: 30, MaxPoints: 120,
		SignificanceThreshold: 1e-8, MinEffectSize: 0.85, MinDeviationMAD: 3,
	}
	require.Equal(t, defaults, DefaultScanMWConfig())
	explicit := ScanMWConfig{
		MinSegment: 6, MinPoints: 20, MaxPoints: 40,
		SignificanceThreshold: 1e-6, MinEffectSize: 0.7, MinDeviationMAD: 2,
	}
	raisedMax := defaults
	raisedMax.MinPoints, raisedMax.MaxPoints = 130, 130
	for _, tc := range []struct {
		name string
		cfg  ScanMWConfig
		want ScanMWConfig
	}{
		{"zero", ScanMWConfig{}, defaults},
		{"negative", ScanMWConfig{
			MinSegment: -1, MinPoints: -1, MaxPoints: -1,
			SignificanceThreshold: -1, MinEffectSize: -1, MinDeviationMAD: -1,
		}, defaults},
		{"explicit", explicit, explicit},
		{"max below min", ScanMWConfig{MinPoints: 130, MaxPoints: 60}, raisedMax},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewScanMWDetector(tc.cfg)
			require.Equal(t, tc.want, d.config)
			require.Equal(t, observer.DetectorPointWindow{
				MinPoints: tc.want.MinPoints, MaxPoints: tc.want.MaxPoints,
			}, d.DetectorPointWindow())
		})
	}
}

func TestScanMW_ConfigOwnership(t *testing.T) {
	cfg := DefaultScanMWConfig()

	d := NewScanMWDetector(cfg)
	want := DefaultScanMWConfig()

	cfg.MinPoints, cfg.MaxPoints = 1, 2
	require.Equal(t, want, d.config)
	d.Reset()
	require.Equal(t, want, d.config, "reset must preserve constructor configuration")
}

func TestScanMW_DefaultFilter(t *testing.T) {
	s := newTimeSeriesStorage()
	add := func(key uint64, namespace string, metricType metrics.MetricType, kind observer.MetricKind) observer.SeriesRef {
		var ref observer.SeriesRef
		for i := 1; i <= 40; i++ {
			value := 50.0
			if i > 20 {
				value = 200
			}
			ref = s.AddWithKeyAndHostComposite(namespace, "metric", "", value, int64(i),
				tagset.CompositeTags{}, key, metricType).Ref
		}
		s.SetSeriesKind(ref, kind)
		return ref
	}
	stable := add(1, "work", metrics.GaugeType, observer.STABLE)
	linear := add(2, "work", metrics.GaugeType, observer.LINEAR)
	count := add(3, "work", metrics.CountType, observer.STABLE)
	untyped := add(4, "work", observer.UnknownType, observer.STABLE)
	add(5, observer.TelemetryNamespace, metrics.GaugeType, observer.STABLE)
	add(6, "work", metrics.GaugeType, observer.UNKNOWN)
	add(7, "work", metrics.GaugeType, observer.UNSET)

	unrestricted := NewScanMWDetector(DefaultScanMWConfig())
	result := unrestricted.Detect(s, 40, observer.DetectionFilter{})
	require.Len(t, result.Anomalies, 6, "unscoped ScanMW retains all workload kinds and types")
	require.Len(t, unrestricted.series, 6, "each workload series has average state")
	for _, anomaly := range result.Anomalies {
		require.NotNil(t, anomaly.SourceRef)
	}
	for _, ref := range []observer.SeriesRef{stable, linear, count, untyped} {
		require.Contains(t, unrestricted.series, ref)
	}
}

func TestScanMW_NotEnoughPoints(t *testing.T) {
	d := testScanMWDetector()
	storage := newTimeSeriesStorage()

	for i := range 10 {
		storage.Add("ns", "metric", 100, int64(i+1), nil)
	}

	result := d.Detect(storage, 10, observer.DetectionFilter{})
	assert.Empty(t, result.Anomalies, "should not fire with fewer than MinPoints")
}

func TestScanMW_DetectsStepChange(t *testing.T) {
	d := testScanMWDetector()
	storage := newTimeSeriesStorage()

	for i := range 20 {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	for i := 20; i < 40; i++ {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}

	result := d.Detect(storage, 40, observer.DetectionFilter{})

	require.NotEmpty(t, result.Anomalies, "should detect step change")
	title, description := observer.FormatAnomaly(result.Anomalies[0])
	assert.Equal(t, "ScanMW changepoint: metric", title)
	assert.Contains(t, description, "increased")
	require.NotNil(t, result.Anomalies[0].DebugInfo)
	assert.Positive(t, result.Anomalies[0].DebugInfo.PValue)
	assert.NotZero(t, result.Anomalies[0].DebugInfo.EffectSize)
	require.NotNil(t, result.Anomalies[0].LevelChange)
	assert.InDelta(t, 50, result.Anomalies[0].LevelChange.BeforeMedian, 1)
	assert.InDelta(t, 200, result.Anomalies[0].LevelChange.AfterMedian, 1)
	assert.Equal(t, result.Anomalies[0].DebugInfo.BaselineMedian, result.Anomalies[0].LevelChange.BeforeMedian)
	assert.Equal(t, result.Anomalies[0].DebugInfo.CurrentValue, result.Anomalies[0].LevelChange.AfterMedian)
	// Changepoint should be near the transition at index 20.
	assert.InDelta(t, 21, result.Anomalies[0].Timestamp, 3)
}

func TestScanMW_DetectsDownwardStepChange(t *testing.T) {
	d := testScanMWDetector()
	storage := newTimeSeriesStorage()
	for i := range 20 {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}
	for i := 20; i < 40; i++ {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	result := d.Detect(storage, 40, observer.DetectionFilter{})
	require.NotEmpty(t, result.Anomalies)
	title, description := observer.FormatAnomaly(result.Anomalies[0])
	assert.Equal(t, "ScanMW changepoint: metric", title)
	assert.Contains(t, description, "decreased")
	require.NotNil(t, result.Anomalies[0].LevelChange)
	assert.InDelta(t, 200, result.Anomalies[0].LevelChange.BeforeMedian, 1)
	assert.InDelta(t, 50, result.Anomalies[0].LevelChange.AfterMedian, 1)
}

func TestScanMW_IncrementalAdvance(t *testing.T) {
	d := testScanMWDetector()
	storage := newTimeSeriesStorage()

	// First advance: stable data, not enough to fire.
	for i := range 20 {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	r1 := d.Detect(storage, 20, observer.DetectionFilter{})
	assert.Empty(t, r1.Anomalies, "no anomaly in stable data")

	// Second advance: add shifted data — now has 40 points total.
	for i := 20; i < 40; i++ {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}
	r2 := d.Detect(storage, 40, observer.DetectionFilter{})
	require.NotEmpty(t, r2.Anomalies, "should detect step change on second advance")

	// Third advance: no new data — should emit nothing.
	r3 := d.Detect(storage, 40, observer.DetectionFilter{})
	assert.Empty(t, r3.Anomalies, "no new data should produce no anomalies")
}

func TestScanMW_SegmentAdvancement(t *testing.T) {
	d := testScanMWDetector()
	storage := newTimeSeriesStorage()

	// Phase 1: baseline at 50, shift to 200.
	for i := range 20 {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	for i := 20; i < 50; i++ {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}

	r1 := d.Detect(storage, 50, observer.DetectionFilter{})
	require.NotEmpty(t, r1.Anomalies, "should detect first changepoint")

	// After fire, the segment start should have advanced.
	// Adding more data at 200 (same as post-change) should not re-fire
	// because the post-change segment is stable.
	for i := 50; i < 90; i++ {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}
	r2 := d.Detect(storage, 90, observer.DetectionFilter{})
	assert.Empty(t, r2.Anomalies, "stable post-change data should not re-fire")
}

func TestScanMW_TwoSequentialChanges(t *testing.T) {
	d := testScanMWDetector()
	storage := newTimeSeriesStorage()

	// Phase 1: 50 → 200
	for i := range 20 {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	for i := 20; i < 50; i++ {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}

	r1 := d.Detect(storage, 50, observer.DetectionFilter{})
	require.NotEmpty(t, r1.Anomalies, "should detect first changepoint")

	// Phase 2: 200 → 500
	for i := 50; i < 80; i++ {
		storage.Add("ns", "metric", 500, int64(i+1), nil)
	}

	r2 := d.Detect(storage, 80, observer.DetectionFilter{})
	require.NotEmpty(t, r2.Anomalies, "should detect second changepoint after segment advancement")
}

func TestScanMW_DeterministicReplay(t *testing.T) {
	makeDetector := func() *ScanMWDetector { return testScanMWDetector() }

	storage := newTimeSeriesStorage()
	for i := range 20 {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	for i := 20; i < 40; i++ {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}

	d1 := makeDetector()
	r1 := d1.Detect(storage, 40, observer.DetectionFilter{})

	d2 := makeDetector()
	r2 := d2.Detect(storage, 40, observer.DetectionFilter{})

	require.Equal(t, len(r1.Anomalies), len(r2.Anomalies), "replay should produce same anomaly count")
	for i := range r1.Anomalies {
		assert.Equal(t, r1.Anomalies[i].Timestamp, r2.Anomalies[i].Timestamp, "anomaly timestamps should match")
		assert.Equal(t, r1.Anomalies[i].Source, r2.Anomalies[i].Source, "anomaly sources should match")
	}
}

func TestScanMW_Reset(t *testing.T) {
	d := testScanMWDetector()
	storage := newTimeSeriesStorage()

	for i := range 40 {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	d.Detect(storage, 40, observer.DetectionFilter{})
	assert.NotEmpty(t, d.series, "should have state after detection")

	d.Reset()
	assert.Empty(t, d.series, "reset should clear all state")
	assert.Nil(t, d.selection.refs, "reset should clear cached refs")
}

// TestScanMW_PreloadedReplayFiresAsDataTimeAdvances reproduces the testbench
// replay path: all points are written to storage up front (so WriteGeneration
// reaches its final value immediately), then Detect is called repeatedly with
// an advancing dataTime that gradually exposes the history. A WriteGeneration-
// only skip gate suppresses every scan after the first call here and detects
// nothing; gating on visible point count keeps the detector scanning as the
// data becomes visible. This is distinct from TestScanMW_IncrementalAdvance,
// where each new point bumps WriteGeneration between Detect calls (the live
// path).
func TestScanMW_PreloadedReplayFiresAsDataTimeAdvances(t *testing.T) {
	d := testScanMWDetector()
	storage := newTimeSeriesStorage()

	// Preload the entire series before any Detect call.
	for i := range 20 {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	for i := 20; i < 40; i++ {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}

	// Replay: advance dataTime one bucket at a time over preloaded storage.
	var fired bool
	for dataTime := int64(1); dataTime <= 40; dataTime++ {
		if len(d.Detect(storage, dataTime, observer.DetectionFilter{}).Anomalies) > 0 {
			fired = true
		}
	}

	assert.True(t, fired, "preloaded replay should detect the step change as dataTime advances")
}

func TestScanMW_MinSegmentLargerThanHalfWindowDoesNotPanic(t *testing.T) {
	for _, minSegment := range []int{12, 40, math.MaxInt} {
		dCfg := DefaultScanMWConfig()
		dCfg.MinPoints = 4
		dCfg.MinSegment = minSegment
		dCfg.MaxPoints = 24
		d := NewScanMWDetector(dCfg)
		d.config.MinSegment = minSegment
		storage := newTimeSeriesStorage()

		for timestamp := int64(1); timestamp <= 12; timestamp++ {
			storage.Add("ns", "metric", 100, timestamp, nil)
		}

		require.NotPanics(t, func() {
			result := d.Detect(storage, 12, observer.DetectionFilter{})
			assert.Empty(t, result.Anomalies)
		})
	}
}

func TestSlopeScanMW_WindowAndSlopeDetection(t *testing.T) {
	d := NewSlopeScanMWDetector(DefaultScanMWConfig())
	require.Equal(t, "scanmw", d.Name())
	require.True(t, d.slopeMode)
	require.Equal(t, observer.DetectorPointWindow{MinPoints: 31, MaxPoints: 121}, d.DetectorPointWindow())

	filter := observer.DetectionFilter{}

	t.Run("steady ramp with single-tick jump does not fire", func(t *testing.T) {
		det := NewSlopeScanMWDetector(DefaultScanMWConfig())
		s := newDetectorTestStorage()
		val := 1e6
		for i := int64(1); i <= 45; i++ {
			step := 10.0
			if i == 22 {
				// Single-tick jump permanently raises the value without changing the ongoing slope.
				step = 5000.0
			}
			val += step * 15.0
			s.Add("ns", "counter.gauge", val, i*15, nil)
		}
		res := det.Detect(s, 45*15, filter)
		require.True(t, det.Ready())
		assert.Empty(t, res.Anomalies, "single-tick jump should be ignored when scanning slopes")
	})

	t.Run("variable interval with constant slope does not fire", func(t *testing.T) {
		det := NewSlopeScanMWDetector(DefaultScanMWConfig())
		s := newDetectorTestStorage()
		var ts int64 = 100
		val := 500.0
		for i := range 45 {
			dt := int64(15)
			if i%3 == 0 {
				dt = 30
			}
			ts += dt
			val += 2.5 * float64(dt)
			s.Add("ns", "counter.var_dt", val, ts, nil)
		}
		res := det.Detect(s, ts, filter)
		require.True(t, det.Ready())
		assert.Empty(t, res.Anomalies)
	})

	t.Run("sustained slope drop on growing metric fires with slope evidence", func(t *testing.T) {
		det := NewSlopeScanMWDetector(DefaultScanMWConfig())
		s := newDetectorTestStorage()
		val := 1e8
		const changeIdx = int64(25)
		for i := int64(1); i <= 45; i++ {
			slope := 10.0 + 0.1*float64(i%3)
			if i >= changeIdx {
				slope = 0.0
			}
			val += slope * 15.0
			s.Add("ns", "redis.aof.size", val, i*15, nil)
		}
		res := det.Detect(s, 45*15, filter)
		require.Len(t, res.Anomalies, 1)
		a := res.Anomalies[0]
		require.NotNil(t, a.LevelChange)
		assert.InDelta(t, 10.1, a.LevelChange.BeforeMedian, 0.2)
		assert.InDelta(t, 0.0, a.LevelChange.AfterMedian, 1e-9)
		assert.Equal(t, changeIdx*15, a.Timestamp)
		require.NotNil(t, a.DebugInfo)
		assert.True(t, a.DebugInfo.IsSlope)
		title, desc := observer.FormatAnomaly(a)
		assert.Equal(t, "ScanMW slope changepoint: redis.aof.size", title)
		assert.Contains(t, desc, "slope decreased")
		assert.Contains(t, desc, "/s")

		// Continued unchanged zero slope must not re-fire.
		for i := int64(46); i <= 80; i++ {
			s.Add("ns", "redis.aof.size", val, i*15, nil)
		}
		assert.Empty(t, det.Detect(s, 80*15, filter).Anomalies)

		// Subsequent slope surge (0 -> 25/s) fires cleanly on the new segment.
		for i := int64(81); i <= 125; i++ {
			slope := 0.0
			if i >= 100 {
				slope = 25.0
			}
			val += slope * 15.0
			s.Add("ns", "redis.aof.size", val, i*15, nil)
		}
		res2 := det.Detect(s, 125*15, filter)
		require.Len(t, res2.Anomalies, 1)
		require.NotNil(t, res2.Anomalies[0].LevelChange)
		assert.InDelta(t, 0.0, res2.Anomalies[0].LevelChange.BeforeMedian, 1e-9)
		assert.InDelta(t, 25.0, res2.Anomalies[0].LevelChange.AfterMedian, 1e-9)
	})
}

func TestScanMW_OnsetLocalization_RightEdgeStep(t *testing.T) {
	// 49 baseline points (timestamps 1..49) followed by 11 post-change points
	// (timestamps 50..60), which is fewer than MinSegment (12). Without onset
	// refinement, the scan cap k <= n-MinSegment forces bestK=48 (timestamp 49).
	d := testScanMWDetector()
	storage := newTimeSeriesStorage()

	for i := range 49 {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	for i := 49; i < 60; i++ {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}

	result := d.Detect(storage, 60, observer.DetectionFilter{})
	require.Len(t, result.Anomalies, 1, "should detect late step change")
	assert.Equal(t, int64(50), result.Anomalies[0].Timestamp, "timestamp should land on first post-change point, not n-MinSegment")
	require.NotNil(t, result.Anomalies[0].LevelChange)
	assert.InDelta(t, 50, result.Anomalies[0].LevelChange.BeforeMedian, 1e-9)
	assert.InDelta(t, 200, result.Anomalies[0].LevelChange.AfterMedian, 1e-9)
}

func TestScanMW_OnsetLocalization_SlightBaselineDriftBeforeStep(t *testing.T) {
	// 30 flat baseline points (10.0) followed by 10 points with slight upward
	// drift (10.01..10.10, within the baseline band) and then 20 fault points
	// at 100.0 (timestamps 41..60). Because ranks strictly increase at index 30,
	// Mann-Whitney z maximizes at k=n/2=30 (timestamp 31); onset refinement
	// should advance to the actual step at index 40 (timestamp 41).
	d := testScanMWDetector()
	storage := newTimeSeriesStorage()

	for i := range 30 {
		storage.Add("ns", "metric", 10.0, int64(i+1), nil)
	}
	for i := 30; i < 40; i++ {
		storage.Add("ns", "metric", 10.0+0.01*float64(i-29), int64(i+1), nil)
	}
	for i := 40; i < 60; i++ {
		storage.Add("ns", "metric", 100.0, int64(i+1), nil)
	}

	result := d.Detect(storage, 60, observer.DetectionFilter{})
	require.Len(t, result.Anomalies, 1, "should detect step after slight baseline drift")
	assert.Equal(t, int64(41), result.Anomalies[0].Timestamp, "timestamp should land on the step rather than n/2")
	require.NotNil(t, result.Anomalies[0].LevelChange)
	require.NotNil(t, result.Anomalies[0].DebugInfo)
	assert.InDelta(t, 10.0, result.Anomalies[0].LevelChange.BeforeMedian, 1e-9)
	assert.InDelta(t, 100.0, result.Anomalies[0].LevelChange.AfterMedian, 1e-9)
	assert.Equal(t, result.Anomalies[0].LevelChange.BeforeMedian, result.Anomalies[0].DebugInfo.BaselineMedian)
	assert.Equal(t, result.Anomalies[0].LevelChange.AfterMedian, result.Anomalies[0].DebugInfo.CurrentValue)
}

func TestScanMW_OnsetLocalization_GradualRampStopsAtFirstDeparture(t *testing.T) {
	// Baseline alternating 9.5/10.5 (median 10.0, MAD 0.5, 3*MAD = 1.5),
	// followed by 5 points slightly above 10.5 but still within 3*MAD of median
	// (10.6..11.0, timestamps 31..35), then a gradual ramp starting with a
	// partial first fault bucket at 15.0 (timestamp 36) up to 100.0.
	// Refinement must skip 31..35 and stop at 36 (first departure), not the
	// ramp midpoint (~55).
	d := testScanMWDetector()
	storage := newTimeSeriesStorage()

	for i := range 30 {
		val := 9.5
		if i%2 == 1 {
			val = 10.5
		}
		storage.Add("ns", "metric", val, int64(i+1), nil)
	}
	for i := 30; i < 35; i++ {
		storage.Add("ns", "metric", 10.6+0.1*float64(i-30), int64(i+1), nil)
	}
	ramp := []float64{15, 25, 35, 45, 55, 65, 75, 85, 95, 100}
	for i, val := range ramp {
		storage.Add("ns", "metric", val, int64(36+i), nil)
	}
	for i := 45; i < 60; i++ {
		storage.Add("ns", "metric", 100.0, int64(i+1), nil)
	}

	result := d.Detect(storage, 60, observer.DetectionFilter{})
	require.Len(t, result.Anomalies, 1, "should detect gradual ramp")
	assert.Equal(t, int64(36), result.Anomalies[0].Timestamp, "timestamp should stop at first bucket departing baseline, not ramp midpoint")
}

func TestScanMW_OnsetLocalization_DownwardStepFreeze(t *testing.T) {
	// Symmetric downward shift / freeze (10 -> 0):
	// 30 baseline points at 10.0, 10 points with slight downward drift
	// (9.99..9.90, within the baseline band), then 20 frozen points at 0.0
	// (timestamps 41..60).
	d := testScanMWDetector()
	storage := newTimeSeriesStorage()

	for i := range 30 {
		storage.Add("ns", "metric", 10.0, int64(i+1), nil)
	}
	for i := 30; i < 40; i++ {
		storage.Add("ns", "metric", 10.0-0.01*float64(i-29), int64(i+1), nil)
	}
	for i := 40; i < 60; i++ {
		storage.Add("ns", "metric", 0.0, int64(i+1), nil)
	}

	result := d.Detect(storage, 60, observer.DetectionFilter{})
	require.Len(t, result.Anomalies, 1, "should detect downward step / freeze")
	assert.Equal(t, int64(41), result.Anomalies[0].Timestamp, "timestamp should land on first frozen point for downward shift")
	require.NotNil(t, result.Anomalies[0].LevelChange)
	assert.InDelta(t, 10.0, result.Anomalies[0].LevelChange.BeforeMedian, 1e-9)
	assert.InDelta(t, 0.0, result.Anomalies[0].LevelChange.AfterMedian, 1e-9)
}

func TestScanMW_OnsetLocalization_IgnoresIsolatedPreFaultSpike(t *testing.T) {
	// Baseline at 10.0 with a single isolated spike at timestamp 33 followed by
	// a return to baseline (34..40) and then the sustained fault at 100.0
	// (timestamps 41..60). A greedy first-departure walk would stop early on
	// timestamp 33; capped CUSUM must ignore the transient spike and land on 41.
	d := testScanMWDetector()
	storage := newTimeSeriesStorage()

	for i := range 30 {
		storage.Add("ns", "metric", 10.0, int64(i+1), nil)
	}
	for i := 30; i < 40; i++ {
		val := 10.0 + 0.01*float64(i-29)
		if i == 32 { // timestamp 33: isolated pre-fault spike
			val = 100.0
		}
		storage.Add("ns", "metric", val, int64(i+1), nil)
	}
	for i := 40; i < 60; i++ {
		storage.Add("ns", "metric", 100.0, int64(i+1), nil)
	}

	result := d.Detect(storage, 60, observer.DetectionFilter{})
	require.Len(t, result.Anomalies, 1, "should detect sustained step despite pre-fault spike")
	assert.Equal(t, int64(41), result.Anomalies[0].Timestamp, "timestamp should ignore isolated pre-fault spike and land on sustained onset")
}

func TestScanMWDetector_CalmGate_ConstantAndNoisyAndLifecycle(t *testing.T) {
	// 1. Constant series hibernates, skips updates, wakes on step, and matches ungated anomaly.
	gated := NewScanMWDetector(DefaultScanMWConfig())
	gated.calmGate = NewCalmSeriesGate(DefaultCalmSeriesGateConfig(), 0.05, gated.config.MinSegment)
	ungated := NewScanMWDetector(DefaultScanMWConfig())

	storage := newTimeSeriesStorage()
	var ref observer.SeriesRef
	var gatedAnomalies, ungatedAnomalies []observer.Anomaly
	for ts := int64(1); ts <= 70; ts++ {
		val := 40.0
		if ts > 50 {
			val = 80.0
		}
		ref = storage.Add("ns", "const.metric", val, ts, nil).Ref
		if ts >= 2 {
			gatedRes := gated.Detect(storage, ts-1, observer.DetectionFilter{})
			ungatedRes := ungated.Detect(storage, ts-1, observer.DetectionFilter{})
			gatedAnomalies = append(gatedAnomalies, gatedRes.Anomalies...)
			ungatedAnomalies = append(ungatedAnomalies, ungatedRes.Anomalies...)
		}
	}
	require.Len(t, gatedAnomalies, 1)
	require.Len(t, ungatedAnomalies, 1)
	assert.Equal(t, ungatedAnomalies[0].Timestamp, gatedAnomalies[0].Timestamp)
	snap := gated.calmGate.drainTelemetry()
	assert.Greater(t, snap.skippedUpdates, uint64(0))

	// RemoveSeries and Reset clear sleeping state.
	gated.RemoveSeries([]observer.SeriesRef{ref})
	assert.False(t, gated.calmGate.IsSleeping(ref))
	gated.Reset()
	assert.Equal(t, int64(0), gated.calmGate.drainTelemetry().sleepingSeries)

	// 2. Noisy series (40, 42, 41, 40...) hibernates, wakes on 50, stays awake, and fires.
	gatedNoisy := NewScanMWDetector(DefaultScanMWConfig())
	gatedNoisy.calmGate = NewCalmSeriesGate(DefaultCalmSeriesGateConfig(), 0.05, gatedNoisy.config.MinSegment)
	noisyStorage := newTimeSeriesStorage()
	pattern := []float64{40, 42, 41, 40}
	var noisyAnomalies []observer.Anomaly
	for ts := int64(1); ts <= 80; ts++ {
		val := pattern[(ts-1)%int64(len(pattern))]
		if ts > 55 {
			val = 50.0
		}
		noisyStorage.Add("ns", "noisy.metric", val, ts, nil)
		if ts >= 2 {
			res := gatedNoisy.Detect(noisyStorage, ts-1, observer.DetectionFilter{})
			noisyAnomalies = append(noisyAnomalies, res.Anomalies...)
		}
	}
	require.Len(t, noisyAnomalies, 1)
	assert.Equal(t, int64(56), noisyAnomalies[0].Timestamp)

	// 3. Streaming vs ReplayStoredData parity.
	replayDet := NewScanMWDetector(DefaultScanMWConfig())
	replayDet.calmGate = NewCalmSeriesGate(DefaultCalmSeriesGateConfig(), 0.05, replayDet.config.MinSegment)
	var replayAnomalies []observer.Anomaly
	for ts := int64(1); ts <= 79; ts++ {
		res := replayDet.Detect(noisyStorage, ts, observer.DetectionFilter{})
		replayAnomalies = append(replayAnomalies, res.Anomalies...)
	}
	require.Len(t, replayAnomalies, 1)
	assert.Equal(t, noisyAnomalies[0].Timestamp, replayAnomalies[0].Timestamp)
}

func TestScanMWDetector_CalmGate_MinPointsBelowDoubleMinSegment(t *testing.T) {
	// MinPoints=20 < 2*MinSegment=24 must not panic or read stale workspace bounds.
	cfg := DefaultScanMWConfig()
	cfg.MinPoints = 20
	cfg.MinSegment = 12

	for _, enabled := range []bool{true, false} {
		det := NewScanMWDetector(cfg)
		gateCfg := DefaultCalmSeriesGateConfig()
		gateCfg.Enabled = &enabled
		det.calmGate = NewCalmSeriesGate(gateCfg, 0.05, det.config.MinSegment)

		storage := newTimeSeriesStorage()
		var smallRef observer.SeriesRef
		for ts := int64(1); ts <= 30; ts++ {
			storage.Add("ns", "large.series", 100.0, ts, nil)
		}
		for ts := int64(1); ts <= 21; ts++ {
			smallRef = storage.Add("ns", "small.series", 50.0, ts, nil).Ref
		}
		require.NotPanics(t, func() {
			det.Detect(storage, 20, observer.DetectionFilter{})
		})
		assert.False(t, det.calmGate.IsSleeping(smallRef))
	}
}
