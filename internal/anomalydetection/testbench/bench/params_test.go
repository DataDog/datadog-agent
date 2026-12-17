// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package bench

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	observerimpl "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/impl"
	"github.com/DataDog/datadog-agent/pkg/version"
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

func TestParseTestbenchParamsBytes_BaselineStorageReplay(t *testing.T) {
	raw := `{
		"use_metric_pipeline": true,
		"anomaly_cutoff": false,
		"components": {"passthrough": {"enabled": true}},
		"baseline": {"enabled": true, "duration_sec": 300, "mute_noisy_metrics": false},
		"storage": {"max_series": 5000, "point_retention_secs": 900, "max_points_per_series": 60},
		"replay": {"logs_only": true, "skip_dropped_metrics": false, "allowed_types": ["Count", "Gauge", "Count"], "parquet_format": "v1", "retain_parquet": true}
	}`
	loaded, err := ParseTestbenchParamsBytes([]byte(raw))
	require.NoError(t, err)
	require.True(t, loaded.ComponentSettings.UseMetricPipeline)
	require.NotNil(t, loaded.ComponentSettings.MetricPipelineAnomalyCutoff)
	require.False(t, *loaded.ComponentSettings.MetricPipelineAnomalyCutoff)
	require.True(t, loaded.ComponentSettings.Enabled[observerimpl.TestbenchPassthroughComponentName])

	require.True(t, loaded.HasBaseline)
	require.Equal(t, observerimpl.BaselineConfig{
		Enabled:          true,
		DurationSec:      300,
		MuteNoisyMetrics: false,
	}, loaded.ComponentSettings.Baseline)

	require.NotEmpty(t, loaded.Storage)
	appliedStorage := observerimpl.DefaultStorageConfig()
	require.NoError(t, ApplyStorageOverride(loaded.Storage, &appliedStorage))
	require.Equal(t, 5000, appliedStorage.MaxSeries)
	require.Equal(t, int64(900), appliedStorage.PointRetentionSecs)
	require.Equal(t, 60, appliedStorage.MaxPointsPerSeries)
	require.InDelta(t, observerimpl.DefaultStorageConfig().EvictionFloorRatio, appliedStorage.EvictionFloorRatio, 1e-12)

	require.NotNil(t, loaded.Replay)
	require.NotNil(t, loaded.Replay.LogsOnly)
	require.True(t, *loaded.Replay.LogsOnly)
	require.NotNil(t, loaded.Replay.SkipDroppedMetrics)
	require.False(t, *loaded.Replay.SkipDroppedMetrics)
	require.NotNil(t, loaded.Replay.RetainParquet)
	require.True(t, *loaded.Replay.RetainParquet)
	require.NotNil(t, loaded.Replay.AllowedTypes)
	require.Equal(t, []string{"Count", "Gauge", "Count"}, *loaded.Replay.AllowedTypes)
	require.NotNil(t, loaded.Replay.ParquetFormat)
	require.Equal(t, FormatV1, *loaded.Replay.ParquetFormat)
}

func TestParseTestbenchParamsBytes_RejectsUnknownFields(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{name: "top-level unknown", raw: `{"use_metric_pipline":true}`},
		{name: "trailing json data", raw: `{"baseline":{"enabled":false}} {}`},
		{name: "log_time_buckets unknown", raw: `{"log_time_buckets":{"enabled":true,"bogus":1}}`},
		{name: "baseline unknown", raw: `{"baseline":{"enabled":true,"bogus":1}}`},
		{name: "storage unknown", raw: `{"storage":{"max_series":10,"bogus":1}}`},
		{name: "storage harness-only snake_case", raw: `{"storage":{"track_scorer_history":true}}`},
		{name: "storage harness-only PascalCase", raw: `{"storage":{"TrackScorerHistory":true}}`},
		{name: "replay unknown", raw: `{"replay":{"logs_only":true,"bogus":1}}`},
		{name: "replay invalid metric type", raw: `{"replay":{"allowed_types":["Gauge","Nope"]}}`},
		{name: "replay invalid parquet format", raw: `{"replay":{"parquet_format":"v99"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseTestbenchParamsBytes([]byte(tc.raw))
			require.Error(t, err)
		})
	}
}

func TestApplyStorageOverride(t *testing.T) {
	cfg := observerimpl.StorageConfig{
		MaxSeries:                10000,
		EvictionFloorRatio:       0.75,
		PointRetentionSecs:       3600,
		MaxPointsPerSeries:       120,
		InactiveSeriesTTLSeconds: 1800,
		TrackScorerHistory:       true,
	}
	require.NoError(t, ApplyStorageOverride([]byte(`{"max_series":2500,"point_retention_secs":0}`), &cfg))
	require.Equal(t, 2500, cfg.MaxSeries)
	require.Equal(t, int64(0), cfg.PointRetentionSecs)
	require.InDelta(t, 0.75, cfg.EvictionFloorRatio, 1e-12)
	require.Equal(t, 120, cfg.MaxPointsPerSeries)
	require.Equal(t, int64(1800), cfg.InactiveSeriesTTLSeconds)
	require.True(t, cfg.TrackScorerHistory)
}

func TestLoadTestbenchParamsSpec_FileInlineAndStdin(t *testing.T) {
	payload := `{"use_metric_pipeline":true,"baseline":{"enabled":false},"replay":{"logs_only":true}}`
	filePath := filepath.Join(t.TempDir(), "params.json")
	require.NoError(t, os.WriteFile(filePath, []byte(payload), 0600))

	t.Run("file path", func(t *testing.T) {
		loaded, err := LoadTestbenchParamsSpec(filePath, nil)
		require.NoError(t, err)
		require.True(t, loaded.ComponentSettings.UseMetricPipeline)
		require.False(t, loaded.ComponentSettings.Baseline.Enabled)
		require.NotNil(t, loaded.Replay)
		require.True(t, *loaded.Replay.LogsOnly)
	})

	t.Run("inline json with surrounding whitespace", func(t *testing.T) {
		loaded, err := LoadTestbenchParamsSpec("\n  "+payload+" \n", nil)
		require.NoError(t, err)
		require.True(t, loaded.ComponentSettings.UseMetricPipeline)
		require.False(t, loaded.ComponentSettings.Baseline.Enabled)
		require.NotNil(t, loaded.Replay)
		require.True(t, *loaded.Replay.LogsOnly)
	})

	t.Run("stdin dash", func(t *testing.T) {
		loaded, err := LoadTestbenchParamsSpec("-", strings.NewReader(payload))
		require.NoError(t, err)
		require.True(t, loaded.ComponentSettings.UseMetricPipeline)
		require.False(t, loaded.ComponentSettings.Baseline.Enabled)
		require.NotNil(t, loaded.Replay)
		require.True(t, *loaded.Replay.LogsOnly)
	})

	t.Run("malformed inline json returns parse error", func(t *testing.T) {
		_, err := LoadTestbenchParamsSpec("{not-valid-json", nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "parsing params file")
	})

	t.Run("missing file returns read error", func(t *testing.T) {
		_, err := LoadTestbenchParamsSpec(filepath.Join(t.TempDir(), "does-not-exist.json"), nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "reading params file")
	})

	t.Run("nil stdin reader returns error", func(t *testing.T) {
		_, err := LoadTestbenchParamsSpec("-", nil)
		require.Error(t, err)
	})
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

func TestEffectiveConfig_ObserverSchemaParity(t *testing.T) {
	obsFields := jsonFieldNames(reflect.TypeFor[observerimpl.EffectiveObserverConfig]())
	effFields := jsonFieldNames(reflect.TypeFor[EffectiveConfig]())
	paramsFields := jsonFieldNames(reflect.TypeFor[TestbenchParamsFile]())

	// allowed_types lives under replay.allowed_types in testbench configs.
	delete(obsFields, "allowed_types")
	for name := range obsFields {
		require.True(t, effFields[name], "EffectiveConfig missing EffectiveObserverConfig JSON field %q", name)
		require.True(t, paramsFields[name], "TestbenchParamsFile missing EffectiveObserverConfig JSON field %q", name)
	}
	require.Equal(t, effFields, paramsFields, "EffectiveConfig and TestbenchParamsFile JSON fields must match")
	require.Equal(
		t,
		jsonFieldNames(reflect.TypeFor[EffectiveReplayConfig]()),
		jsonFieldNames(reflect.TypeFor[ReplayParams]()),
		"EffectiveReplayConfig and ReplayParams JSON fields must match",
	)
}

func jsonFieldNames(rt reflect.Type) map[string]bool {
	names := make(map[string]bool, rt.NumField())
	for i := 0; i < rt.NumField(); i++ {
		field := rt.Field(i)
		if !field.IsExported() {
			continue
		}
		tag := field.Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name != "" {
			names[name] = true
		}
	}
	return names
}

func TestResolvedGitCommit(t *testing.T) {
	origFull, origShort := version.FullCommit, version.Commit
	t.Cleanup(func() {
		version.FullCommit, version.Commit = origFull, origShort
	})

	version.FullCommit, version.Commit = "0123456789abcdef0123456789abcdef01234567", "01234567"
	require.Equal(t, "0123456789abcdef0123456789abcdef01234567", resolvedGitCommit())

	version.FullCommit, version.Commit = "", "01234567"
	require.Equal(t, "01234567", resolvedGitCommit())

	version.FullCommit, version.Commit = "", ""
	require.Empty(t, resolvedGitCommit())
}
