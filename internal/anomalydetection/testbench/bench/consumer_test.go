// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package bench

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	observerimpl "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/impl"
	recorderdef "github.com/DataDog/datadog-agent/comp/anomalydetection/recorder/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/stretchr/testify/require"
)

func TestPassthroughCorrelations(t *testing.T) {
	anomalies := []observerdef.Anomaly{
		{DetectorName: "scanmw", Timestamp: 30, Source: observerdef.SeriesDescriptor{Name: "late"}},
		{DetectorName: "bocpd", Timestamp: 20, Source: observerdef.SeriesDescriptor{Name: "first"}},
		{DetectorName: "scanmw", Timestamp: 10, Source: observerdef.SeriesDescriptor{Name: "early"}},
	}

	correlations := passthroughCorrelations(anomalies)
	require.Len(t, correlations, 3)
	require.Equal(t, "passthrough_bocpd_0", correlations[0].Pattern)
	require.Equal(t, int64(20), correlations[0].FirstSeen)
	require.Equal(t, "passthrough_scanmw_0", correlations[1].Pattern)
	require.Equal(t, int64(10), correlations[1].FirstSeen)
	require.Equal(t, "passthrough_scanmw_1", correlations[2].Pattern)
	require.Equal(t, int64(30), correlations[2].FirstSeen)
	for _, correlation := range correlations {
		require.Len(t, correlation.Anomalies, 1)
		require.Equal(t, correlation.FirstSeen, correlation.LastUpdated)
	}
}

func TestStreamingStorageUsesProductionPolicies(t *testing.T) {
	stable := observerimpl.DefaultStablePipelineConfig()
	stable.BOCPD = &observerimpl.StableBOCPDConfig{WarmupPoints: 80, MaxRunLength: 240}
	settings := observerimpl.ComponentSettings{UseMetricPipeline: true, StablePipeline: &stable}
	cfg, err := streamingStorageCfg(settings, false)
	require.NoError(t, err)
	require.Equal(t, 240, cfg.MaxPointsPerSeries)
	production, err := observerimpl.StorageConfigForComponents(settings)
	require.NoError(t, err)
	// These flags capture already-emitted results; they do not change inputs
	// or detector-facing storage. Every other policy must match production.
	cfg.MaxCorrelations = production.MaxCorrelations
	cfg.TrackCorrelationHistory = production.TrackCorrelationHistory
	cfg.TrackAnomalyHistory = production.TrackAnomalyHistory
	cfg.TrackDetectorOutputHistory = production.TrackDetectorOutputHistory
	require.Equal(t, production, cfg)
	require.Equal(t, int64(240*15+16), cfg.PointRetentionSecs)
	require.Positive(t, cfg.InactiveSeriesTTLSeconds)
	require.Positive(t, cfg.InactiveSeriesCheckIntervalSeconds)

}

func TestStreamingStorageWithoutDetectorsRemainsBounded(t *testing.T) {
	settings := observerimpl.ComponentSettings{Enabled: make(map[string]bool)}
	for _, entry := range observerimpl.TestbenchCatalogEntries() {
		settings.Enabled[entry.Name] = false
	}
	cfg, err := streamingStorageCfg(settings, false)
	require.NoError(t, err)
	require.Positive(t, cfg.PointRetentionSecs)
	require.Positive(t, cfg.MaxSeries)
}

func TestInteractiveStorageOptsIntoScorerHistory(t *testing.T) {
	require.True(t, unboundedStorageCfg(false, true).TrackScorerHistory)
	require.False(t, unboundedStorageCfg(false, false).TrackScorerHistory)
	require.False(t, observerimpl.DefaultStorageConfig().TrackScorerHistory)
}

// Embedding the interface makes unexpected preload/reset calls fail this test.
type orderedReplayRecorder struct {
	observerimpl.DebugView
	events []string
}

func (r *orderedReplayRecorder) IngestMetricSync(_ string, m observerdef.MetricView, _ uint64) {
	r.events = append(r.events, fmt.Sprintf("metric:%d", m.GetTimestampUnix()))
}
func (r *orderedReplayRecorder) IngestLogAndAdvance(_ string, l observerdef.LogView) {
	r.events = append(r.events, fmt.Sprintf("log:%d", l.GetTimestampUnixMilli()))
}
func (*orderedReplayRecorder) AddTelemetry(string, float64, int64, []string, metrics.MetricType) {}

func TestRetainedReplayInterleavesRawObservations(t *testing.T) {
	recorder := &orderedReplayRecorder{}
	bench := &Bench{debug: recorder, replayKeyGenerator: observerimpl.NewSliceKeyGenerator()}
	for _, ts := range []int64{30, 10, 20} {
		view := newParquetMetricView("requests", 1, nil, ts, "gauge", 1)
		bench.rawMetrics = append(bench.rawMetrics, &view)
	}
	for _, ts := range []int64{20002, 5000, 20001, 40000} {
		bench.rawLogs = append(bench.rawLogs, &logDataView{data: &recorderdef.LogData{TimestampMs: ts}})
	}
	bench.feedRawObservations()
	want := []string{"log:5000", "metric:10", "metric:20", "log:20001", "log:20002", "metric:30", "log:40000"}
	require.Equal(t, want, recorder.events)
	// Component toggles must replay the same observations from the beginning.
	recorder.events = nil
	bench.feedRawObservations()
	require.Equal(t, want, recorder.events)
}

func TestLoadTestbenchParamsInheritsReplayDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "params.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"components":{"log_failure":{"enabled":true}}}`), 0o600))
	settings, err := LoadTestbenchParams(path)
	require.NoError(t, err)
	// An enabled-only JSON entry must inherit the replay defaults for log_failure
	// and the metric pipeline, including the replay warmup configuration.
	settings = observerimpl.ApplyTestbenchDefaults(settings)
	require.True(t, settings.UseMetricPipeline)
	require.True(t, settings.Enabled["log_failure"])
	require.True(t, settings.Enabled["anomaly_scorer"])
	require.NotNil(t, settings.StablePipeline)
	require.NotNil(t, settings.LinearPipeline)
}

func TestLoadTestbenchParamsAnomalyCutoff(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want *bool
	}{
		{"default", `{"components":{}}`, nil},
		{"enabled", `{"anomaly_cutoff":true,"components":{}}`, ptrBool(true)},
		{"disabled", `{"anomaly_cutoff":false,"components":{}}`, ptrBool(false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "params.json")
			require.NoError(t, os.WriteFile(path, []byte(tc.body), 0o600))
			settings, err := LoadTestbenchParams(path)
			require.NoError(t, err)
			require.Equal(t, tc.want, settings.MetricPipelineAnomalyCutoff)
			settings = observerimpl.ApplyTestbenchDefaults(settings)
			require.NotNil(t, settings.MetricPipelineAnomalyCutoff)
			require.True(t, *settings.MetricPipelineAnomalyCutoff || tc.want != nil && !*tc.want)
		})
	}
}

func ptrBool(v bool) *bool { return &v }

type workflowResetRecorder struct {
	observerimpl.DebugView
	settings []observerimpl.ComponentSettings
}

func (r *workflowResetRecorder) Reset(settings observerimpl.ComponentSettings, _ observerimpl.StorageConfig) error {
	r.settings = append(r.settings, settings)
	return nil
}

func (*workflowResetRecorder) GetEffectiveConfig() (observerimpl.EffectiveObserverConfig, error) {
	return observerimpl.EffectiveObserverConfig{}, nil
}

func TestWorkflowSurvivesTestbenchReset(t *testing.T) {
	{
		recorder := &workflowResetRecorder{}
		tb := &Bench{
			debug:    recorder,
			settings: observerimpl.ComponentSettings{UseMetricPipeline: true, Enabled: map[string]bool{}},
		}
		for _, streaming := range []bool{false, true} {
			tb.config.StreamParquet = streaming
			require.NoError(t, tb.resetAllState())
			tb.settings.Enabled["log_pattern_extractor"] = false
			require.NoError(t, tb.resetAllState())
		}
		require.Len(t, recorder.settings, 4)
		for _, settings := range recorder.settings {
			require.True(t, settings.UseMetricPipeline)
		}
		sawLogFailure := false
		for _, entry := range tb.catalogEntries() {
			if entry.Kind == "detector" {
				require.Equal(t, observerimpl.LogFailureDetectorName, entry.Name,
					"only log_failure is a UI-visible detector in metric pipeline mode")
				sawLogFailure = true
			}
		}
		require.True(t, sawLogFailure, "log_failure stays visible as a control in metric pipeline mode")
	}
}

func TestBaselineWindowActive(t *testing.T) {
	cases := []struct {
		name   string
		status observerimpl.BaselineDebugStatus
		frozen bool
		want   bool
	}{
		{
			name:   "not started",
			status: observerimpl.BaselineDebugStatus{},
			want:   false,
		},
		{
			name:   "started without detector breakdown",
			status: observerimpl.BaselineDebugStatus{Started: true},
			want:   true,
		},
		{
			name:   "started without detector breakdown frozen",
			status: observerimpl.BaselineDebugStatus{Started: true},
			frozen: true,
			want:   false,
		},
		{
			name: "warming up before any route is ready",
			status: observerimpl.BaselineDebugStatus{
				Started: true,
				Detectors: []observerimpl.BaselineDetectorDebugStatus{
					{Name: "stable_pipeline:scanmw"},
					{Name: "holt_residual"},
				},
			},
			want: true,
		},
		{
			name: "stable qualifying while holt dormant",
			status: observerimpl.BaselineDebugStatus{
				Started: true,
				Detectors: []observerimpl.BaselineDetectorDebugStatus{
					{Name: "stable_pipeline:scanmw", Ready: true},
					{Name: "holt_residual"},
				},
			},
			want: true,
		},
		{
			name: "stable complete while holt dormant",
			status: observerimpl.BaselineDebugStatus{
				Started: true,
				Detectors: []observerimpl.BaselineDetectorDebugStatus{
					{Name: "stable_pipeline:scanmw", Ready: true, Completed: true},
					{Name: "holt_residual"},
				},
			},
			frozen: true,
			want:   false,
		},
		{
			name: "holt begins qualifying after stable completed",
			status: observerimpl.BaselineDebugStatus{
				Started: true,
				Detectors: []observerimpl.BaselineDetectorDebugStatus{
					{Name: "stable_pipeline:scanmw", Ready: true, Completed: true},
					{Name: "holt_residual", Ready: true},
				},
			},
			frozen: true,
			want:   true,
		},
		{
			name: "all routes complete",
			status: observerimpl.BaselineDebugStatus{
				Started:     true,
				AllComplete: true,
				Detectors: []observerimpl.BaselineDetectorDebugStatus{
					{Name: "stable_pipeline:scanmw", Ready: true, Completed: true},
					{Name: "holt_residual", Ready: true, Completed: true},
				},
			},
			frozen: true,
			want:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, baselineWindowActive(tc.status, tc.frozen))
		})
	}
}
