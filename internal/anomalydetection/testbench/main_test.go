// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/fx"

	observerfx "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/fx"
	observerimpl "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/impl"
	recordernoop "github.com/DataDog/datadog-agent/comp/anomalydetection/recorder/fx-noop"
	reportertestbenchfx "github.com/DataDog/datadog-agent/comp/anomalydetection/reporter/fx-testbench"
	"github.com/DataDog/datadog-agent/comp/core"
	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	taggerdef "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	workloadfilterdef "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadmetadef "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/internal/anomalydetection/testbench/bench"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/version"
	"github.com/stretchr/testify/require"
)

func TestFxApp(t *testing.T) {
	testFxApp(t, CLIParams{})
	testFxApp(t, CLIParams{ComponentSettings: observerimpl.ComponentSettings{UseMetricPipeline: true}})
}

func testFxApp(t *testing.T, params CLIParams) {
	t.Helper()
	fxutil.TestOneShot(t, func() {
		err := fxutil.OneShot(run, testbenchFXOptions(params)...)
		require.NoError(t, err)
	})
}

func runFxApp(t *testing.T, params CLIParams) {
	t.Helper()
	require.NoError(t, fxutil.OneShot(run, testbenchFXOptions(params)...))
}

func testbenchFXOptions(params CLIParams) []fx.Option {
	return []fx.Option{
		recordernoop.Module(),
		observerfx.Module(),
		reportertestbenchfx.Module(),
		fx.Supply(option.None[workloadmetadef.Component]()),
		fx.Supply(option.None[workloadfilterdef.Component]()),
		fx.Supply(option.None[taggerdef.Component]()),
		core.Bundle(),
		// Mirror main(): force scorer dry-run on so NewComponent yields the full
		// observerImpl (with DebugView) instead of the disabled stub, and
		// keep the agent-internal log tap off so it never ingests scenario data.
		fx.Decorate(func(c config.Component) config.Component {
			c.Set("anomaly_detection.anomaly_scorer.dry_run.enabled", true, pkgconfigmodel.SourceAgentRuntime)
			c.Set("anomaly_detection.logs.internal.enabled", false, pkgconfigmodel.SourceAgentRuntime)
			c.Set("anomaly_detection.metric_pipeline.enabled", params.ComponentSettings.UseMetricPipeline, pkgconfigmodel.SourceAgentRuntime)
			if len(params.AllowedTypes) > 0 {
				c.Set("anomaly_detection.metrics.allowed_types", params.AllowedTypes, pkgconfigmodel.SourceAgentRuntime)
			}
			return c
		}),
		fx.Supply(core.BundleParams{
			ConfigParams: config.NewAgentParams(""),
			LogParams:    log.ForOneShot("", "off", true),
		}),
		fx.Supply(params),
	}
}

func TestValidateCLIParams(t *testing.T) {
	t.Run("retain override requires headless mode", func(t *testing.T) {
		err := validateCLIParams(CLIParams{RetainParquet: true})
		require.EqualError(t, err, "--retain-parquet requires --headless")
	})

	t.Run("retain override is accepted in headless mode", func(t *testing.T) {
		err := validateCLIParams(CLIParams{RetainParquet: true, Headless: "scenario"})
		require.NoError(t, err)
	})

	t.Run("detector output requires headless mode", func(t *testing.T) {
		err := validateCLIParams(CLIParams{IncludeDetectorAnomalies: true})
		require.EqualError(t, err, "--include-detector-anomalies requires --headless")
	})

	t.Run("detector output is accepted in headless mode", func(t *testing.T) {
		err := validateCLIParams(CLIParams{IncludeDetectorAnomalies: true, Headless: "scenario"})
		require.NoError(t, err)
	})

	t.Run("allowed_types flag parses valid comma-separated types", func(t *testing.T) {
		types, err := parseAllowedTypesFlag("Gauge, Count, Unknown")
		require.NoError(t, err)
		require.Equal(t, []string{"Gauge", "Count", "Unknown"}, types)
		require.NoError(t, validateCLIParams(CLIParams{
			AllowedTypes: types,
		}))
	})

	t.Run("allowed_types flag rejects invalid type and lists valid types", func(t *testing.T) {
		_, err := parseAllowedTypesFlag("Gauge,BadType")
		require.Error(t, err)
		require.Contains(t, err.Error(), `invalid metric type "BadType"`)
		require.Contains(t, err.Error(), "valid types: Unknown, Gauge, Rate, Count")
	})
}

func TestCLIWorkflowSelection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "params.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"components":{"scanmw":{"enabled":false,"min_points":42}}}`), 0600))
	for _, pipeline := range []bool{false, true} {
		for _, config := range []string{"", path} {
			settings, err := loadCLIComponentSettings(config, "scanmw", "", "", pipeline)
			require.NoError(t, err)
			require.Equal(t, pipeline, settings.UseMetricPipeline)
			require.Equal(t, config == "", settings.Enabled["scanmw"], "config retains precedence over component flags")
			if pipeline {
				require.Equal(t, "metric_pipeline", metricWorkflowName(pipeline))
			} else {
				require.Equal(t, "legacy", metricWorkflowName(pipeline))
			}
		}
	}
	_, err := loadCLIComponentSettings(filepath.Join(t.TempDir(), "missing"), "", "", "", true)
	require.Error(t, err)
}

func TestCLIWorkflowSelectionFromParamsFile(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		flag     bool
		pipeline bool
	}{
		{name: "file enables", body: `{"use_metric_pipeline":true,"components":{}}`, pipeline: true},
		{name: "file disables", body: `{"use_metric_pipeline":false,"components":{}}`},
		{name: "file omits key", body: `{"components":{}}`},
		{name: "flag enables when file omits key", body: `{"components":{}}`, flag: true, pipeline: true},
		{name: "flag enables when file disables", body: `{"use_metric_pipeline":false,"components":{}}`, flag: true, pipeline: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "params.json")
			require.NoError(t, os.WriteFile(path, []byte(tc.body), 0600))
			settings, err := loadCLIComponentSettings(path, "", "", "", tc.flag)
			require.NoError(t, err)
			require.Equal(t, tc.pipeline, settings.UseMetricPipeline)
		})
	}
}

func TestParseCLIParams_Precedence(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "effective.json")
	cfgBody := `{
		"use_metric_pipeline": true,
		"anomaly_cutoff": false,
		"components": {"passthrough": {"enabled": true}},
		"baseline": {"enabled": true, "duration_sec": 300, "mute_noisy_metrics": false},
		"storage": {"max_series": 4200, "point_retention_secs": 900},
		"replay": {
			"logs_only": true,
			"skip_dropped_metrics": false,
			"allowed_types": ["Count", "Gauge"],
			"parquet_format": "v1",
			"retain_parquet": true
		}
	}`
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfgBody), 0600))

	for _, src := range []struct {
		name  string
		spec  string
		stdin string
	}{
		{name: "file path", spec: cfgPath},
		{name: "inline json", spec: cfgBody},
		{name: "stdin", spec: "-", stdin: cfgBody},
	} {
		t.Run("config values apply when flags omitted ("+src.name+")", func(t *testing.T) {
			params, err := parseCLIParams([]string{"--config", src.spec, "--headless", "scenario"}, strings.NewReader(src.stdin))
			require.NoError(t, err)
			require.NoError(t, validateCLIParams(params))
			require.True(t, params.ComponentSettings.UseMetricPipeline)
			require.Equal(t, observerimpl.BaselineConfig{Enabled: true, DurationSec: 300, MuteNoisyMetrics: false}, params.ComponentSettings.Baseline)
			require.True(t, params.LogsOnly)
			require.False(t, params.SkipDroppedMetrics)
			require.True(t, params.RetainParquet)
			require.Equal(t, []string{"Count", "Gauge"}, params.AllowedTypes)
			require.Equal(t, bench.FormatV1, params.ParquetFormat)
			require.NotEmpty(t, params.StorageOverride)
			appliedStorage := observerimpl.DefaultStorageConfig()
			require.NoError(t, bench.ApplyStorageOverride(params.StorageOverride, &appliedStorage))
			require.Equal(t, 4200, appliedStorage.MaxSeries)
			require.Equal(t, int64(900), appliedStorage.PointRetentionSecs)
		})
	}

	t.Run("interactive mode accepts exported config with retain_parquet true", func(t *testing.T) {
		params, err := parseCLIParams([]string{"--config", cfgPath}, nil)
		require.NoError(t, err)
		require.False(t, params.RetainParquet)
		require.NoError(t, validateCLIParams(params))
	})

	t.Run("explicit CLI flags override config values", func(t *testing.T) {
		params, err := parseCLIParams([]string{
			"--config", cfgBody,
			"--headless", "scenario",
			"--use-metric-pipeline=false",
			"--baseline-duration=0",
			"--mute-noisy-metrics=true",
			"--skip-dropped=true",
			"--logs-only=false",
			"--retain-parquet=false",
			"--parquet-format=v2",
			"--allowed_types=",
		}, nil)
		require.NoError(t, err)
		require.False(t, params.ComponentSettings.UseMetricPipeline)
		require.False(t, params.ComponentSettings.Baseline.Enabled)
		require.True(t, params.SkipDroppedMetrics)
		require.False(t, params.LogsOnly)
		require.False(t, params.RetainParquet)
		require.Equal(t, bench.FormatV2, params.ParquetFormat)
		require.Nil(t, params.AllowedTypes)
	})
}

func TestHeadlessEffectiveConfigRoundTrip(t *testing.T) {
	origMainBase := bench.MainBaseCommit
	bench.MainBaseCommit = "0123456789abcdef0123456789abcdef01234567"
	t.Cleanup(func() { bench.MainBaseCommit = origMainBase })

	scenariosDir := t.TempDir()
	parquetDir := filepath.Join(scenariosDir, "scenario", "parquet")
	require.NoError(t, os.MkdirAll(parquetDir, 0o755))
	writeParityLogParquet(t, filepath.Join(parquetDir, "observer-logs-000000.parquet"))
	writeParityMetricParquet(t, filepath.Join(parquetDir, "observer-metrics-000000.parquet"))

	cases := []struct {
		name           string
		initialConfig  string
		extraArgs      []string
		verifyResolved func(*testing.T, *bench.EffectiveConfig)
	}{
		{
			name:      "legacy streaming defaults",
			extraArgs: []string{"--baseline-duration=60s"},
			verifyResolved: func(t *testing.T, eff *bench.EffectiveConfig) {
				require.False(t, eff.UseMetricPipeline)
				require.Nil(t, eff.AnomalyCutoff)
				require.Nil(t, eff.Stable)
				require.Nil(t, eff.Linear)
				require.False(t, eff.Replay.RetainParquet)
				require.Greater(t, eff.Storage.PointRetentionSecs, int64(0))
				require.Equal(t, int64(60), eff.Baseline.DurationSec)
			},
		},
		{
			name: "metric pipeline retained with full overrides",
			initialConfig: `{
				"use_metric_pipeline": true,
				"anomaly_cutoff": false,
				"stable": {"min_relative_change": 0.1, "bocpd": {"warmup_points": 30, "max_run_length": 120}},
				"linear": {"enabled": true, "holt_residual": {"warmup_points": 18, "residual_window": 48}},
				"components": {
					"log_failure": {"enabled": true},
					"passthrough": {"enabled": true},
					"anomaly_scorer": {"enabled": true, "high_threshold": 0.55, "detector_thresholds": {}}
				},
				"log_time_buckets": {"enabled": true, "bucket_seconds": 10, "idle_ttl_seconds": 60, "retention_seconds": 120},
				"baseline": {"enabled": false},
				"storage": {"max_series": 2048, "point_retention_secs": 0},
				"replay": {"logs_only": false, "skip_dropped_metrics": false, "allowed_types": ["Count", "Gauge"], "parquet_format": "v1", "retain_parquet": true}
			}`,
			verifyResolved: func(t *testing.T, eff *bench.EffectiveConfig) {
				require.True(t, eff.UseMetricPipeline)
				require.NotNil(t, eff.AnomalyCutoff)
				require.False(t, *eff.AnomalyCutoff)
				require.NotNil(t, eff.Stable)
				require.NotNil(t, eff.Stable.BOCPD)
				require.Equal(t, 30, eff.Stable.BOCPD.WarmupPoints)
				require.Equal(t, 120, eff.Stable.BOCPD.MaxRunLength)
				require.NotNil(t, eff.Linear)
				require.True(t, eff.Linear.Enabled)
				require.NotNil(t, eff.Linear.HoltResidual)
				require.Equal(t, 18, eff.Linear.HoltResidual.WarmupPoints)
				require.Equal(t, 48, eff.Linear.HoltResidual.ResidualWindow)
				require.Equal(t, true, eff.Components["log_failure"]["enabled"])
				require.Equal(t, true, eff.Components["log_error_count_extractor"]["enabled"])
				require.Equal(t, true, eff.Components["passthrough"]["enabled"])
				require.Equal(t, 0.55, eff.Components["anomaly_scorer"]["high_threshold"])
				require.Equal(t, map[string]any{}, eff.Components["anomaly_scorer"]["detector_thresholds"])
				require.True(t, eff.LogTimeBuckets.Enabled)
				require.Equal(t, int64(10), eff.LogTimeBuckets.BucketSeconds)
				require.False(t, eff.Baseline.Enabled)
				require.Equal(t, 2048, eff.Storage.MaxSeries)
				require.Zero(t, eff.Storage.PointRetentionSecs)
				require.False(t, eff.Replay.SkipDroppedMetrics)
				require.True(t, eff.Replay.RetainParquet)
				require.Equal(t, bench.FormatV1, eff.Replay.ParquetFormat)
				require.Equal(t, []string{"Gauge", "Count"}, eff.Replay.AllowedTypes)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out1Path := filepath.Join(t.TempDir(), "run1.json")
			args1 := []string{"--scenarios-dir", scenariosDir, "--headless", "scenario", "--output", out1Path}
			if tc.initialConfig != "" {
				args1 = append(args1, "--config", tc.initialConfig)
			}
			args1 = append(args1, tc.extraArgs...)

			params1, err := parseCLIParams(args1, nil)
			require.NoError(t, err)
			runFxApp(t, params1)

			out1 := readObserverOutput(t, out1Path)
			require.NotNil(t, out1.Metadata.EffectiveConfig)
			tc.verifyResolved(t, out1.Metadata.EffectiveConfig)

			exportedBytes, err := json.MarshalIndent(out1.Metadata.EffectiveConfig, "", "  ")
			require.NoError(t, err)
			exportedPath := filepath.Join(t.TempDir(), "exported_effective.json")
			require.NoError(t, os.WriteFile(exportedPath, exportedBytes, 0600))

			// Re-run with NO extra flags using file path, inline JSON, and stdin.
			for _, replay := range []struct {
				name  string
				spec  string
				stdin string
			}{
				{name: "file", spec: exportedPath},
				{name: "inline", spec: string(exportedBytes)},
				{name: "stdin", spec: "-", stdin: string(exportedBytes)},
			} {
				t.Run("roundtrip_"+replay.name, func(t *testing.T) {
					out2Path := filepath.Join(t.TempDir(), "run2.json")
					params2, err := parseCLIParams([]string{
						"--scenarios-dir", scenariosDir,
						"--config", replay.spec,
						"--headless", "scenario",
						"--output", out2Path,
					}, strings.NewReader(replay.stdin))
					require.NoError(t, err)
					runFxApp(t, params2)

					out2 := readObserverOutput(t, out2Path)
					require.Equal(t, out1.AnomalyPeriods, out2.AnomalyPeriods)
					require.Equal(t, version.FullCommit, out1.Metadata.GitCommit)
					require.Equal(t, out1.Metadata.GitCommit, out2.Metadata.GitCommit)
					require.Equal(t, bench.MainBaseCommit, out1.Metadata.MainBaseCommit)
					require.Equal(t, out1.Metadata.MainBaseCommit, out2.Metadata.MainBaseCommit)
					require.Equal(t, out1.Metadata.EffectiveConfig, out2.Metadata.EffectiveConfig)
				})
			}
		})
	}
}
