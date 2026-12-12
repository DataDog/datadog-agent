// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package bench

import (
	"os"
	"path/filepath"
	"testing"

	observerimpl "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/impl"
	"github.com/stretchr/testify/require"
)

func TestLoadTestbenchLogTimeBuckets(t *testing.T) {
	for _, test := range []struct {
		name string
		json string
		want *observerimpl.LogCountBucketConfig
	}{
		{"omitted", `{}`, nil},
		{"null", `{"log_time_buckets":null}`, nil},
		{"enabled defaults", `{"log_time_buckets":{"enabled":true}}`, &observerimpl.LogCountBucketConfig{Enabled: true, BucketSeconds: 5, IdleTTLSeconds: 300, RetentionSeconds: 600}},
		{"explicit zero ttl", `{"log_time_buckets":{"enabled":true,"bucket_seconds":10,"idle_ttl_seconds":0,"retention_seconds":30}}`, &observerimpl.LogCountBucketConfig{Enabled: true, BucketSeconds: 10, IdleTTLSeconds: 0, RetentionSeconds: 30}},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			require.NoError(t, os.WriteFile(path, []byte(test.json), 0600))
			settings, err := LoadTestbenchParams(path)
			require.NoError(t, err)
			require.Equal(t, test.want, settings.LogCountBuckets)
		})
	}
}

func TestLoadTestbenchLogTimeBucketsWithMetricPipeline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	config := `{"use_metric_pipeline":true,"anomaly_cutoff":false,"log_time_buckets":{"enabled":true},"components":{}}`
	require.NoError(t, os.WriteFile(path, []byte(config), 0600))
	settings, err := LoadTestbenchParams(path)
	require.NoError(t, err)
	require.True(t, settings.UseMetricPipeline)
	require.NotNil(t, settings.MetricPipelineAnomalyCutoff)
	require.False(t, *settings.MetricPipelineAnomalyCutoff)
	require.Equal(t, &observerimpl.LogCountBucketConfig{
		Enabled: true, BucketSeconds: 5, IdleTTLSeconds: 300, RetentionSeconds: 600,
	}, settings.LogCountBuckets)
}

func TestLoadTestbenchStablePipeline(t *testing.T) {
	tests := []struct {
		name        string
		config      string
		wantError   string
		wantName    string
		wantWarmup  int
		wantDefault bool
	}{
		{name: "omitted", config: `{"use_metric_pipeline":true,"components":{}}`, wantDefault: true},
		{name: "scanmw", config: `{"use_metric_pipeline":true,"stable":{"scanmw":{"min_points":42,"max_points":84}},"components":{}}`, wantName: "stable_pipeline:scanmw"},
		{name: "scanwelch", config: `{"use_metric_pipeline":true,"stable":{"scanwelch":{}},"components":{}}`, wantName: "stable_pipeline:scanwelch"},
		{name: "bocpd", config: `{"use_metric_pipeline":true,"stable":{"bocpd":{"warmup_points":42,"max_run_length":84}},"components":{}}`, wantName: "stable_pipeline:bocpd", wantWarmup: 42},
		{name: "multiple", config: `{"use_metric_pipeline":true,"stable":{"scanmw":{},"bocpd":{}},"components":{}}`, wantError: "stable pipeline accepts at most one detector block"},
		{name: "unknown field", config: `{"use_metric_pipeline":true,"stable":{"scanmw":{"enabled":true}},"components":{}}`, wantError: "parse stable pipeline config: json: unknown field \"enabled\""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			require.NoError(t, os.WriteFile(path, []byte(test.config), 0600))
			settings, err := LoadTestbenchParams(path)
			if test.wantError != "" {
				require.EqualError(t, err, test.wantError)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, settings.StablePipeline)
			if test.wantDefault {
				require.InDelta(t, 0.05, settings.StablePipeline.MinRelativeChange, 1e-12)
				require.Nil(t, settings.StablePipeline.ScanMW)
				require.Nil(t, settings.StablePipeline.ScanWelch)
				require.Nil(t, settings.StablePipeline.BOCPD)
				return
			}
			switch test.wantName {
			case "stable_pipeline:scanmw":
				require.NotNil(t, settings.StablePipeline.ScanMW)
			case "stable_pipeline:scanwelch":
				require.NotNil(t, settings.StablePipeline.ScanWelch)
			case "stable_pipeline:bocpd":
				require.NotNil(t, settings.StablePipeline.BOCPD)
				require.Equal(t, test.wantWarmup, settings.StablePipeline.BOCPD.WarmupPoints)
			}
		})
	}
}

func TestLoadTestbenchLinearPipeline(t *testing.T) {
	omittedPath := filepath.Join(t.TempDir(), "omitted.json")
	require.NoError(t, os.WriteFile(omittedPath, []byte(`{"use_metric_pipeline":true,"components":{}}`), 0600))
	settings, err := LoadTestbenchParams(omittedPath)
	require.NoError(t, err)
	require.NotNil(t, settings.LinearPipeline)
	require.False(t, settings.LinearPipeline.Enabled)
	require.InDelta(t, 0.25, settings.LinearPipeline.MinRelativeChange, 1e-12)
	require.Nil(t, settings.LinearPipeline.ScanMW)
	require.Nil(t, settings.LinearPipeline.HoltResidual)

	scanmwPath := filepath.Join(t.TempDir(), "scanmw.json")
	require.NoError(t, os.WriteFile(scanmwPath, []byte(`{"use_metric_pipeline":true,"linear":{"enabled":true,"min_relative_change":0.1,"scanmw":{"min_points":24,"max_points":90,"min_segment":10}},"components":{}}`), 0600))
	settings, err = LoadTestbenchParams(scanmwPath)
	require.NoError(t, err)
	require.NotNil(t, settings.LinearPipeline)
	require.True(t, settings.LinearPipeline.Enabled)
	require.InDelta(t, 0.1, settings.LinearPipeline.MinRelativeChange, 1e-12)
	require.NotNil(t, settings.LinearPipeline.ScanMW)
	require.Equal(t, 24, settings.LinearPipeline.ScanMW.MinPoints)
	require.Equal(t, 90, settings.LinearPipeline.ScanMW.MaxPoints)
	require.Equal(t, 10, settings.LinearPipeline.ScanMW.MinSegment)

	tunedPath := filepath.Join(t.TempDir(), "tuned.json")
	require.NoError(t, os.WriteFile(tunedPath, []byte(`{"use_metric_pipeline":true,"linear":{"enabled":true,"holt_residual":{"warmup_points":15,"residual_window":25}},"components":{}}`), 0600))
	settings, err = LoadTestbenchParams(tunedPath)
	require.NoError(t, err)
	require.NotNil(t, settings.LinearPipeline)
	require.True(t, settings.LinearPipeline.Enabled)
	require.NotNil(t, settings.LinearPipeline.HoltResidual)
	require.Equal(t, 15, settings.LinearPipeline.HoltResidual.WarmupPoints)
	require.Equal(t, 25, settings.LinearPipeline.HoltResidual.ResidualWindow)

	bothPath := filepath.Join(t.TempDir(), "both.json")
	require.NoError(t, os.WriteFile(bothPath, []byte(`{"use_metric_pipeline":true,"linear":{"enabled":true,"scanmw":{},"holt_residual":{}},"components":{}}`), 0600))
	_, err = LoadTestbenchParams(bothPath)
	require.EqualError(t, err, "linear pipeline accepts at most one detector block")
}
