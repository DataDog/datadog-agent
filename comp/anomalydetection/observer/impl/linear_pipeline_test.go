// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"testing"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLinearPipelineConfigJSONAndSelection(t *testing.T) {
	parsed, err := ParseLinearPipelineConfigJSON(nil)
	require.NoError(t, err)
	assert.Nil(t, parsed)

	// Default when enabled with no detector block selects DiffScanMW and 25% slope gate.
	parsed, err = ParseLinearPipelineConfigJSON([]byte(`{"enabled":true}`))
	require.NoError(t, err)
	require.NotNil(t, parsed)
	assert.True(t, parsed.Enabled)
	assert.InDelta(t, 0.25, parsed.MinRelativeChange, 1e-12)

	det, err := newLinearDetector(*parsed)
	require.NoError(t, err)
	scanmw, ok := det.(*ScanMWDetector)
	require.True(t, ok)
	assert.True(t, scanmw.differentiate)
	assert.Equal(t, DefaultScanMWConfig(), scanmw.config)

	// Explicit scanmw overrides.
	parsed, err = ParseLinearPipelineConfigJSON([]byte(`{"enabled":true,"min_relative_change":0.15,"scanmw":{"min_points":24,"max_points":90,"min_segment":10}}`))
	require.NoError(t, err)
	assert.InDelta(t, 0.15, parsed.MinRelativeChange, 1e-12)
	det, err = newLinearDetector(*parsed)
	require.NoError(t, err)
	scanmw, ok = det.(*ScanMWDetector)
	require.True(t, ok)
	assert.True(t, scanmw.differentiate)
	assert.Equal(t, 24, scanmw.config.MinPoints)
	assert.Equal(t, 90, scanmw.config.MaxPoints)
	assert.Equal(t, 10, scanmw.config.MinSegment)

	// Explicit holt_residual opt-in.
	parsed, err = ParseLinearPipelineConfigJSON([]byte(`{"enabled":true,"holt_residual":{"warmup_points":15,"residual_window":25}}`))
	require.NoError(t, err)
	require.NotNil(t, parsed)
	assert.True(t, parsed.Enabled)

	det, err = newLinearDetector(*parsed)
	require.NoError(t, err)
	holt, ok := det.(*HoltResidualDetector)
	require.True(t, ok)
	assert.Equal(t, 15, holt.config.WarmupPoints)
	assert.Equal(t, 25, holt.config.ResidualWindow)

	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{name: "unknown field", raw: `{"holt_residual":{"alpha":0.1}}`, want: `parse linear pipeline config: json: unknown field "alpha"`},
		{name: "both detectors", raw: `{"scanmw":{},"holt_residual":{}}`, want: "linear pipeline accepts at most one detector block"},
		{name: "negative relative change", raw: `{"min_relative_change":-0.1}`, want: "linear pipeline min_relative_change must be a non-negative finite number, got -0.1"},
		{name: "negative scanmw min_points", raw: `{"scanmw":{"min_points":-1}}`, want: "linear scanmw min_points must be > 0, got -1"},
		{name: "negative scanmw max_points", raw: `{"scanmw":{"max_points":-1}}`, want: "linear scanmw max_points must be > 0, got -1"},
		{name: "negative scanmw min_segment", raw: `{"scanmw":{"min_segment":-1}}`, want: "linear scanmw min_segment must be > 0, got -1"},
		{name: "negative warmup", raw: `{"holt_residual":{"warmup_points":-1}}`, want: "linear holt_residual warmup_points must be > 0, got -1"},
		{name: "negative residual window", raw: `{"holt_residual":{"residual_window":-1}}`, want: "linear holt_residual residual_window must be > 0, got -1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseLinearPipelineConfigJSON([]byte(tc.raw))
			require.EqualError(t, err, tc.want)
		})
	}

	_, err = newLinearPipeline(nil, DefaultLinearPipelineConfig())
	require.Error(t, err)
	_, err = newLinearDetector(LinearPipelineConfig{HoltResidual: &LinearHoltResidualConfig{WarmupPoints: -1}})
	require.Error(t, err)
}

func TestLinearPipeline_ForwardsLifecycleAndGate(t *testing.T) {
	cfg := DefaultLinearPipelineConfig()
	cfg.Enabled = true
	det, err := newLinearDetector(cfg)
	require.NoError(t, err)
	lp, err := newLinearPipeline(det, cfg)
	require.NoError(t, err)

	assert.Equal(t, "linear_pipeline:scanmw", lp.Name())
	assert.False(t, lp.Ready())
	assert.Equal(t, observer.DetectorPointWindow{MinPoints: 31, MaxPoints: 121}, lp.DetectorPointWindow())
	require.NotNil(t, lp.gate)
	assert.InDelta(t, 0.25, lp.gate.minChange, 1e-12)

	scanmw := det.(*ScanMWDetector)
	scanmw.series[scanmwStateKey{ref: 1, agg: observer.AggregateAverage}] = &scanmwSeriesState{}
	lp.RemoveSeries([]observer.SeriesRef{1})
	assert.Empty(t, scanmw.series)

	scanmw.ready = true
	lp.Reset()
	assert.False(t, lp.Ready())

	// Relative slope gate filters sub-threshold slope changes and counts rejections.
	stub := &stableStubDetector{
		name:  "scanmw",
		ready: true,
		anomalies: []observer.Anomaly{
			{Timestamp: 10, LevelChange: &observer.LevelChangeEvidence{BeforeMedian: 10.0, AfterMedian: 11.0}}, // 10% < 25% -> gated
			{Timestamp: 20, LevelChange: &observer.LevelChangeEvidence{BeforeMedian: 10.0, AfterMedian: 15.0}}, // 50% >= 25% -> kept
			{Timestamp: 30}, // missing evidence -> gated
		},
	}
	gatedLP, err := newLinearPipeline(stub, cfg)
	require.NoError(t, err)
	res := gatedLP.Detect(nil, 100, observer.DetectionFilter{})
	require.Len(t, res.Anomalies, 1)
	assert.Equal(t, int64(20), res.Anomalies[0].Timestamp)
	assert.Equal(t, uint64(2), gatedLP.drainGatedRejections())
	assert.Zero(t, gatedLP.drainGatedRejections(), "drain must clear counts")

	// Zero min_relative_change disables the gate.
	ungatedCfg := cfg
	ungatedCfg.MinRelativeChange = 0
	ungatedLP, err := newLinearPipeline(stub, ungatedCfg)
	require.NoError(t, err)
	assert.Nil(t, ungatedLP.gate)
	assert.Len(t, ungatedLP.Detect(nil, 100, observer.DetectionFilter{}).Anomalies, 3)

	// Explicit holt_residual keeps Holt's internal gates (no pipeline relativeChangeGate).
	holtCfg := DefaultLinearPipelineConfig()
	holtCfg.Enabled = true
	holtCfg.HoltResidual = &LinearHoltResidualConfig{}
	holtDet, err := newLinearDetector(holtCfg)
	require.NoError(t, err)
	holtLP, err := newLinearPipeline(holtDet, holtCfg)
	require.NoError(t, err)
	assert.Equal(t, "linear_pipeline:holt_residual", holtLP.Name())
	assert.Nil(t, holtLP.gate)
	assert.Equal(t, observer.DetectorPointWindow{MinPoints: 24, MaxPoints: 60}, holtLP.DetectorPointWindow())
}
