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

	parsed, err = ParseLinearPipelineConfigJSON([]byte(`{"enabled":true,"holt_residual":{"warmup_points":15,"residual_window":25}}`))
	require.NoError(t, err)
	require.NotNil(t, parsed)
	assert.True(t, parsed.Enabled)

	det, err := newLinearDetector(*parsed)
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

func TestLinearPipeline_ForwardsLifecycle(t *testing.T) {
	cfg := DefaultLinearPipelineConfig()
	cfg.Enabled = true
	det, err := newLinearDetector(cfg)
	require.NoError(t, err)
	lp, err := newLinearPipeline(det, cfg)
	require.NoError(t, err)

	assert.Equal(t, "linear_pipeline:holt_residual", lp.Name())
	assert.False(t, lp.Ready())
	assert.Equal(t, observer.DetectorPointWindow{MinPoints: 24, MaxPoints: 60}, lp.DetectorPointWindow())

	holt := det.(*HoltResidualDetector)
	holt.series[holtStateKey{ref: 1, agg: observer.AggregateAverage}] = &holtSeriesState{}
	lp.RemoveSeries([]observer.SeriesRef{1})
	assert.Empty(t, holt.series)

	holt.ready = true
	lp.Reset()
	assert.False(t, lp.Ready())
}
