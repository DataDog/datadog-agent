// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"math"
	"testing"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testScanWelchDetector() *ScanWelchDetector {
	return NewScanWelchDetector(DefaultScanWelchConfig())
}

func TestScanWelch_NotEnoughPoints(t *testing.T) {
	d := testScanWelchDetector()
	storage := newTimeSeriesStorage()

	for i := 0; i < 10; i++ {
		storage.Add("ns", "metric", 100, int64(i+1), nil)
	}

	result := d.Detect(storage, 10, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	assert.Empty(t, result.Anomalies, "should not fire with fewer than MinPoints")
}

func TestScanWelch_MinPointsBelowMinSegmentDoesNotPanic(t *testing.T) {
	for _, minSegment := range []int{12, 40, math.MaxInt} {
		dCfg := DefaultScanWelchConfig()
		dCfg.MinPoints = 4
		dCfg.MinSegment = minSegment
		dCfg.MaxPoints = 24
		d := NewScanWelchDetector(dCfg)
		d.config.MinSegment = minSegment
		storage := newTimeSeriesStorage()

		for timestamp := int64(1); timestamp <= 12; timestamp++ {
			storage.Add("ns", "metric", 100, timestamp, nil)
		}

		require.NotPanics(t, func() {
			result := d.Detect(storage, 12, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
			assert.Empty(t, result.Anomalies)
		})
	}
}

func TestScanWelch_DetectsStepChange(t *testing.T) {
	d := testScanWelchDetector()
	storage := newTimeSeriesStorage()

	for i := 0; i < 20; i++ {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	for i := 20; i < 40; i++ {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}

	result := d.Detect(storage, 40, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})

	require.NotEmpty(t, result.Anomalies, "should detect step change")
	require.NotNil(t, result.Anomalies[0].LevelChange)
	assert.InDelta(t, 50, result.Anomalies[0].LevelChange.BeforeMedian, 1)
	assert.InDelta(t, 200, result.Anomalies[0].LevelChange.AfterMedian, 1)
	title, description := observer.FormatAnomaly(result.Anomalies[0])
	assert.Equal(t, "ScanWelch changepoint: metric:avg", title)
	assert.Contains(t, description, "increased")
	require.NotNil(t, result.Anomalies[0].DebugInfo)
	assert.Positive(t, result.Anomalies[0].DebugInfo.PValue)
	assert.NotZero(t, result.Anomalies[0].DebugInfo.EffectSize)
	assert.Positive(t, result.Anomalies[0].DebugInfo.TestStatistic)
	assert.InDelta(t, 21, result.Anomalies[0].Timestamp, 3)
}

func TestScanWelch_DetectsDownwardStepChange(t *testing.T) {
	d := testScanWelchDetector()
	storage := newTimeSeriesStorage()
	for i := 0; i < 20; i++ {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}
	for i := 20; i < 40; i++ {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	result := d.Detect(storage, 40, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.NotEmpty(t, result.Anomalies)
	title, description := observer.FormatAnomaly(result.Anomalies[0])
	assert.Equal(t, "ScanWelch changepoint: metric:avg", title)
	assert.Contains(t, description, "decreased")
}

func TestScanWelch_IncrementalAdvance(t *testing.T) {
	d := testScanWelchDetector()
	storage := newTimeSeriesStorage()

	for i := 0; i < 20; i++ {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	r1 := d.Detect(storage, 20, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	assert.Empty(t, r1.Anomalies, "no anomaly in stable data")

	for i := 20; i < 40; i++ {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}
	r2 := d.Detect(storage, 40, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.NotEmpty(t, r2.Anomalies, "should detect step change on second advance")

	r3 := d.Detect(storage, 40, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	assert.Empty(t, r3.Anomalies, "no new data should produce no anomalies")
}

func TestScanWelch_SegmentAdvancement(t *testing.T) {
	d := testScanWelchDetector()
	storage := newTimeSeriesStorage()

	for i := 0; i < 20; i++ {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	for i := 20; i < 50; i++ {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}

	r1 := d.Detect(storage, 50, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.NotEmpty(t, r1.Anomalies, "should detect first changepoint")

	for i := 50; i < 90; i++ {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}
	r2 := d.Detect(storage, 90, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	assert.Empty(t, r2.Anomalies, "stable post-change data should not re-fire")
}

func TestScanWelch_TwoSequentialChanges(t *testing.T) {
	d := testScanWelchDetector()
	storage := newTimeSeriesStorage()

	for i := 0; i < 20; i++ {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	for i := 20; i < 50; i++ {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}

	r1 := d.Detect(storage, 50, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.NotEmpty(t, r1.Anomalies, "should detect first changepoint")

	for i := 50; i < 80; i++ {
		storage.Add("ns", "metric", 500, int64(i+1), nil)
	}

	r2 := d.Detect(storage, 80, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.NotEmpty(t, r2.Anomalies, "should detect second changepoint after segment advancement")
}

func TestScanWelch_DeterministicReplay(t *testing.T) {
	makeDetector := func() *ScanWelchDetector { return testScanWelchDetector() }

	storage := newTimeSeriesStorage()
	for i := 0; i < 20; i++ {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	for i := 20; i < 40; i++ {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}

	d1 := makeDetector()
	r1 := d1.Detect(storage, 40, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})

	d2 := makeDetector()
	r2 := d2.Detect(storage, 40, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})

	require.Equal(t, len(r1.Anomalies), len(r2.Anomalies), "replay should produce same anomaly count")
	for i := range r1.Anomalies {
		assert.Equal(t, r1.Anomalies[i].Timestamp, r2.Anomalies[i].Timestamp)
		assert.Equal(t, r1.Anomalies[i].Source, r2.Anomalies[i].Source)
	}
}

func TestScanWelch_Reset(t *testing.T) {
	d := testScanWelchDetector()
	storage := newTimeSeriesStorage()

	for i := 0; i < 40; i++ {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	d.Detect(storage, 40, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	assert.NotEmpty(t, d.series, "should have state after detection")

	d.Reset()
	assert.Empty(t, d.series, "reset should clear all state")
	assert.Nil(t, d.selection.refs, "reset should clear cached refs")
}

// TestScanWelch_PreloadedReplayFiresAsDataTimeAdvances reproduces the testbench
// replay path: all points are written to storage up front (so WriteGeneration
// reaches its final value immediately), then Detect is called repeatedly with
// an advancing dataTime that gradually exposes the history. A WriteGeneration-
// only skip gate suppresses every scan after the first call here and detects
// nothing; gating on visible point count keeps the detector scanning as the
// data becomes visible. This is distinct from TestScanWelch_IncrementalAdvance,
// where each new point bumps WriteGeneration between Detect calls (the live
// path).
func TestScanWelch_PreloadedReplayFiresAsDataTimeAdvances(t *testing.T) {
	d := testScanWelchDetector()
	storage := newTimeSeriesStorage()

	// Preload the entire series before any Detect call.
	for i := 0; i < 20; i++ {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	for i := 20; i < 40; i++ {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}

	// Replay: advance dataTime one bucket at a time over preloaded storage.
	var fired bool
	for dataTime := int64(1); dataTime <= 40; dataTime++ {
		if len(d.Detect(storage, dataTime, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}}).Anomalies) > 0 {
			fired = true
		}
	}

	assert.True(t, fired, "preloaded replay should detect the step change as dataTime advances")
}

func TestScanWelchConfig(t *testing.T) {
	require.Equal(t, DefaultScanWelchConfig(), NewScanWelchDetector(ScanWelchConfig{}).config)
	cfg := DefaultScanWelchConfig()
	cfg.MinPoints, cfg.MaxPoints = 40, 20
	d := NewScanWelchDetector(cfg)
	want := cfg
	want.MaxPoints = 40

	cfg.MinPoints = 100
	require.Equal(t, want, d.config, "constructor owns its configuration")
	d.Reset()
	require.Equal(t, want, d.config, "reset preserves configuration")
}

func TestScanWelch_OnsetLocalization_RightEdgeStep(t *testing.T) {
	d := testScanWelchDetector()
	storage := newTimeSeriesStorage()

	for i := 0; i < 49; i++ {
		storage.Add("ns", "metric", 50, int64(i+1), nil)
	}
	for i := 49; i < 60; i++ {
		storage.Add("ns", "metric", 200, int64(i+1), nil)
	}

	result := d.Detect(storage, 60, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.Len(t, result.Anomalies, 1, "should detect late step change")
	assert.Equal(t, int64(50), result.Anomalies[0].Timestamp, "timestamp should land on first post-change point, not n-MinSegment")
	require.NotNil(t, result.Anomalies[0].LevelChange)
	assert.InDelta(t, 50, result.Anomalies[0].LevelChange.BeforeMedian, 1e-9)
	assert.InDelta(t, 200, result.Anomalies[0].LevelChange.AfterMedian, 1e-9)
}

func TestScanWelch_OnsetLocalization_SlightBaselineDriftBeforeStep(t *testing.T) {
	d := testScanWelchDetector()
	storage := newTimeSeriesStorage()

	for i := 0; i < 30; i++ {
		storage.Add("ns", "metric", 10.0, int64(i+1), nil)
	}
	for i := 30; i < 40; i++ {
		storage.Add("ns", "metric", 10.0+0.01*float64(i-29), int64(i+1), nil)
	}
	for i := 40; i < 60; i++ {
		storage.Add("ns", "metric", 100.0, int64(i+1), nil)
	}

	result := d.Detect(storage, 60, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.Len(t, result.Anomalies, 1, "should detect step after slight baseline drift")
	assert.Equal(t, int64(41), result.Anomalies[0].Timestamp, "timestamp should land on the step")
	require.NotNil(t, result.Anomalies[0].LevelChange)
	require.NotNil(t, result.Anomalies[0].DebugInfo)
	assert.InDelta(t, 10.0, result.Anomalies[0].LevelChange.BeforeMedian, 1e-9)
	assert.InDelta(t, 100.0, result.Anomalies[0].LevelChange.AfterMedian, 1e-9)
	assert.Equal(t, result.Anomalies[0].LevelChange.BeforeMedian, result.Anomalies[0].DebugInfo.BaselineMedian)
	assert.Equal(t, result.Anomalies[0].LevelChange.AfterMedian, result.Anomalies[0].DebugInfo.CurrentValue)
}

func TestScanWelch_OnsetLocalization_GradualRampStopsAtFirstDeparture(t *testing.T) {
	d := testScanWelchDetector()
	storage := newTimeSeriesStorage()

	for i := 0; i < 30; i++ {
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

	result := d.Detect(storage, 60, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.Len(t, result.Anomalies, 1, "should detect gradual ramp")
	assert.Equal(t, int64(36), result.Anomalies[0].Timestamp, "timestamp should stop at first bucket departing baseline, not ramp midpoint")
}

func TestScanWelch_OnsetLocalization_DownwardStepFreeze(t *testing.T) {
	d := testScanWelchDetector()
	storage := newTimeSeriesStorage()

	for i := 0; i < 30; i++ {
		storage.Add("ns", "metric", 10.0, int64(i+1), nil)
	}
	for i := 30; i < 40; i++ {
		storage.Add("ns", "metric", 10.0-0.01*float64(i-29), int64(i+1), nil)
	}
	for i := 40; i < 60; i++ {
		storage.Add("ns", "metric", 0.0, int64(i+1), nil)
	}

	result := d.Detect(storage, 60, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.Len(t, result.Anomalies, 1, "should detect downward step / freeze")
	assert.Equal(t, int64(41), result.Anomalies[0].Timestamp, "timestamp should land on first frozen point for downward shift")
	require.NotNil(t, result.Anomalies[0].LevelChange)
	assert.InDelta(t, 10.0, result.Anomalies[0].LevelChange.BeforeMedian, 1e-9)
	assert.InDelta(t, 0.0, result.Anomalies[0].LevelChange.AfterMedian, 1e-9)
}

func TestScanWelch_OnsetLocalization_IgnoresIsolatedPreFaultSpike(t *testing.T) {
	d := testScanWelchDetector()
	storage := newTimeSeriesStorage()

	for i := 0; i < 30; i++ {
		storage.Add("ns", "metric", 10.0, int64(i+1), nil)
	}
	for i := 30; i < 40; i++ {
		val := 10.0 + 0.01*float64(i-29)
		if i == 32 {
			val = 100.0
		}
		storage.Add("ns", "metric", val, int64(i+1), nil)
	}
	for i := 40; i < 60; i++ {
		storage.Add("ns", "metric", 100.0, int64(i+1), nil)
	}

	result := d.Detect(storage, 60, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateAverage}})
	require.Len(t, result.Anomalies, 1, "should detect sustained step despite pre-fault spike")
	assert.Equal(t, int64(41), result.Anomalies[0].Timestamp, "timestamp should ignore isolated pre-fault spike and land on sustained onset")
}
