// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package observerimpl

import (
	"encoding/json"
	"fmt"
	"testing"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	"github.com/stretchr/testify/require"
)

func TestApplicationSeverityIsNotTransportSeverity(t *testing.T) {
	for _, tc := range []struct {
		content, status, want string
		known                 bool
	}{
		{`{"level":"INFO","message":"error count is zero"}`, "error", "info", true},
		{`{"levelname":"ERROR","message":"write failed"}`, "info", "error", true},
		{`{"severity":"fatal"}`, "info", "fatal", true},
		{`2026-11-12 ERROR: write failed`, "info", "error", true},
		{`{"message":"ERROR: fake level inside message"}`, "error", "", false},
		{`routine unlevelled stderr`, "error", "", false},
		{`invalid json {`, "error", "", false},
		{`{"Level":"Error","msg":"write failed"}`, "info", "error", true},
		{`{"lvl":"warn"}`, "error", "warn", true},
		{`{"level":50,"msg":"pino error"}`, "info", "error", true},
		{`{"level":30,"msg":"pino info"}`, "error", "info", true},
		{`{"level":3,"msg":"unknown numeric scale"}`, "error", "", false},
		{`2026-11-16 10:00:00.123 ERROR [main] c.e.OrderService - write failed`, "info", "error", true},
		{`2026-11-16T10:00:00.000Z  INFO 1 --- [main] o.s.b.Application : Started`, "error", "info", true},
		{`time=2026-11-16T10:00:00Z level=error msg="write failed"`, "info", "error", true},
		{`ts=1 lvl=INFO msg=ok`, "error", "info", true},
		{`level=unknown msg="no recognized level"`, "error", "", false},
		{`[ERROR] 2026-11-16 write failed`, "info", "error", true},
		{`2026/11/16 10:00:00 [error] 12#12: upstream timed out`, "info", "error", true},
		{`E1116 10:00:00.123456       1 controller.go:42] sync failed`, "info", "error", true},
		{`I1116 10:00:00.123456       1 controller.go:42] synced`, "error", "info", true},
		{`retrying after error in upstream call`, "error", "", false},
		{`INFO: received ERROR response from upstream`, "error", "info", true},
		{`ERROR: retrying at INFO level`, "info", "error", true},
		{`{"severity":50,"msg":"write failed"}`, "info", "error", true},
		// A level word counts only in the leading position, not in message text.
		{`health check completed, previous response was ERROR: timeout`, "info", "", false},
		{`request failed with ERROR code 500`, "info", "", false},
		{`user saw error: bad password`, "info", "", false},
		{`myworker ERROR job failed`, "info", "error", true},
		{`ERROR:root:connection refused`, "info", "error", true},
		{`2026-11-23 10:00:00.123 UTC [123] FATAL:  too many connections`, "info", "fatal", true},
		{`2026-11-23 10:00:00.123 UTC [123] LOG:  checkpoint starting`, "error", "info", true},
		{`2026-11-16 10:00:00,123 - payments - ERROR - charge failed`, "info", "error", true},
		{`E, [2026-11-23T10:00:00.123456 #1] ERROR -- : charge failed`, "info", "error", true},
	} {
		t.Run(tc.content, func(t *testing.T) {
			got, known := applicationLogSeverity(&logObs{content: tc.content, status: tc.status})
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.known, known)
		})
	}
}

func ingestServiceErrors(e *engine, sec int64, service string, errors int) {
	if errors == 0 {
		e.IngestMetric("dogstatsd", &metricObs{
			name:       "app.requests",
			value:      10,
			timestamp:  sec,
			tags:       tagset.CompositeTagsFromSlice([]string{"service:" + service}),
			metricType: metrics.GaugeType,
		})
		return
	}
	for range errors {
		e.IngestLog("logs", &logObs{
			timestampMs: sec * 1000,
			content:     `{"level":"error","msg":"failed"}`,
			tags:        []string{"service:" + service},
		})
	}
}

func ingestErrorCountBucket(e *engine, sec int64, service string, errors int) []observer.Anomaly {
	ingestServiceErrors(e, sec, service, errors)
	return e.Advance(sec + 4).anomalies
}

func TestLogFailureHealthyZeroBaselineToBurstFiresOnce(t *testing.T) {
	d := NewLogFailureDetector()
	e := newErrorCountTestEngine(d)

	// 35 healthy zero buckets (metric heartbeats only).
	for i := range 35 {
		anomalies := ingestErrorCountBucket(e, int64(100+i*5), "api", 0)
		require.Empty(t, anomalies)
	}
	require.True(t, d.Ready(), "ready once MinPoints buckets are observed")

	// Sustained outage (5 errors per 5s bucket for 25 buckets) must emit a single
	// one-shot changepoint rather than re-emitting every 5s.
	var emitted []observer.Anomaly
	for i := range 25 {
		emitted = append(emitted, ingestErrorCountBucket(e, int64(275+i*5), "api", 5)...)
	}
	require.Len(t, emitted, 1)
	a := emitted[0]
	require.Equal(t, observer.AnomalyTypeLog, a.Type)
	require.Equal(t, "log_failure:scanmw", a.DetectorName)
	require.Equal(t, "scanmw", a.DetectorAlgorithm())
	require.Equal(t, observer.EvidenceFailure, a.Evidence)
	require.Equal(t, defaultLogFailureWeightMultiplier, a.WeightMultiplier)
	require.NotNil(t, a.SourceRef)
	require.NotNil(t, a.LevelChange)
	require.Equal(t, 0.0, a.LevelChange.BeforeMedian)
	require.Equal(t, 5.0, a.LevelChange.AfterMedian)
	require.NotNil(t, a.Score)
	require.GreaterOrEqual(t, *a.Score, 8.0)
}

func TestLogFailureChronicFlatBaselineStaysSilent(t *testing.T) {
	d := NewLogFailureDetector()
	e := newErrorCountTestEngine(d)

	// Steady chronic errors (nicky / shard-orchestrator pattern: ~10 errors/5s)
	// must never fire a changepoint.
	pattern := []int{9, 10, 11, 10, 9, 11, 10, 10}
	for i := range 100 {
		anomalies := ingestErrorCountBucket(e, int64(100+i*5), "chronic-svc", pattern[i%len(pattern)])
		require.Empty(t, anomalies, "steady chronic error baseline must stay silent at step %d", i)
	}
	require.True(t, d.Ready())
}

func TestLogFailureChronicNoisyBaselineSurgeFiresWithMetricPipeline(t *testing.T) {
	pipeline, err := newDefaultMetricPipeline(nil, nil, true)
	require.NoError(t, err)
	logFailure := NewLogFailureDetector()
	e := newErrorCountTestEngine(pipeline, logFailure)

	// Chronic noisy Poisson-like error baseline (streaming-admin pattern: median ~2,
	// relSpread ~50% which MetricKindMatcher would classify as UNKNOWN).
	baselinePattern := []int{1, 3, 2, 0, 4, 2, 1, 3, 2, 2}
	for i := range 40 {
		anomalies := ingestErrorCountBucket(e, int64(100+i*5), "streaming-admin", baselinePattern[i%len(baselinePattern)])
		require.Empty(t, anomalies)
	}

	// Surge ~8x to 14..18 errors/5s.
	surgePattern := []int{14, 16, 15, 18, 15, 17}
	var emitted []observer.Anomaly
	for i := range 24 {
		emitted = append(emitted, ingestErrorCountBucket(e, int64(300+i*5), "streaming-admin", surgePattern[i%len(surgePattern)])...)
	}

	var logFailureAnomalies []observer.Anomaly
	for _, a := range emitted {
		if a.Source.Namespace == LogErrorCountExtractorName {
			require.Equal(t, "log_failure:scanmw", a.DetectorName, "MetricPipeline must never emit for log_error_count_extractor")
			logFailureAnomalies = append(logFailureAnomalies, a)
		}
	}
	require.Len(t, logFailureAnomalies, 1)
	require.InDelta(t, 2.0, logFailureAnomalies[0].LevelChange.BeforeMedian, 1.0)
	require.GreaterOrEqual(t, logFailureAnomalies[0].LevelChange.AfterMedian, 14.0)
}

func TestLogFailureRecoverySilentAndRearmsForSecondOutage(t *testing.T) {
	d := NewLogFailureDetector()
	e := newErrorCountTestEngine(d)
	sec := int64(100)

	// 1. Healthy zero baseline (35 buckets).
	for range 35 {
		require.Empty(t, ingestErrorCountBucket(e, sec, "api", 0))
		sec += 5
	}
	// 2. First outage (20 buckets at 20 errors/5s) -> fires once.
	var firstOutage []observer.Anomaly
	for range 20 {
		firstOutage = append(firstOutage, ingestErrorCountBucket(e, sec, "api", 20)...)
		sec += 5
	}
	require.Len(t, firstOutage, 1)

	// 3. Recovery back to 0 errors/5s (45 buckets) -> ScanMW re-baselines silently.
	for range 45 {
		require.Empty(t, ingestErrorCountBucket(e, sec, "api", 0), "downward recovery must not emit an anomaly")
		sec += 5
	}

	// 4. Second outage (25 buckets at 20 errors/5s) -> fires again cleanly.
	var secondOutage []observer.Anomaly
	for range 25 {
		secondOutage = append(secondOutage, ingestErrorCountBucket(e, sec, "api", 20)...)
		sec += 5
	}
	require.Len(t, secondOutage, 1)
	require.Equal(t, 0.0, secondOutage[0].LevelChange.BeforeMedian)
	require.Equal(t, 20.0, secondOutage[0].LevelChange.AfterMedian)

	refs := []observer.SeriesRef{firstOutage[0].SourceRef.Ref}
	d.RemoveSeries(refs)
	require.Empty(t, d.detector.series)
	d.Reset()
	require.False(t, d.Ready())
}

func TestLogFailureIgnoresStrayErrorsAndSubThresholdIncreases(t *testing.T) {
	t.Run("stray isolated errors stay silent", func(t *testing.T) {
		e := newErrorCountTestEngine(NewLogFailureDetector())
		for i := range 50 {
			errs := 0
			if i == 35 || i == 42 {
				errs = 1
			}
			require.Empty(t, ingestErrorCountBucket(e, int64(100+i*5), "api", errs))
		}
	})

	t.Run("increase below min_delta is gated", func(t *testing.T) {
		cfg := DefaultLogFailureConfig()
		cfg.MinDelta = 3.0
		e := newErrorCountTestEngine(newLogFailureDetector(cfg))
		for i := range 35 {
			require.Empty(t, ingestErrorCountBucket(e, int64(100+i*5), "api", 0))
		}
		for i := range 20 {
			require.Empty(t, ingestErrorCountBucket(e, int64(275+i*5), "api", 2))
		}
	})

	t.Run("increase below min_relative_change is gated", func(t *testing.T) {
		cfg := DefaultLogFailureConfig()
		cfg.MinRelativeChange = 0.20
		e := newErrorCountTestEngine(newLogFailureDetector(cfg))
		for i := range 35 {
			require.Empty(t, ingestErrorCountBucket(e, int64(100+i*5), "api", 100))
		}
		for i := range 20 {
			require.Empty(t, ingestErrorCountBucket(e, int64(275+i*5), "api", 110))
		}
	})
}

func TestLogFailureScorerDoesNotSoloEscalateToHighAndSupportsWeightMultiplier(t *testing.T) {
	d := NewLogFailureDetector()
	e := newErrorCountTestEngine(d)
	for i := range 35 {
		ingestErrorCountBucket(e, int64(100+i*5), "api", 0)
	}
	var emitted []observer.Anomaly
	for i := range 20 {
		emitted = append(emitted, ingestErrorCountBucket(e, int64(275+i*5), "api", 10)...)
	}
	require.Len(t, emitted, 1)

	// Default weight_multiplier=4.0: a single changepoint reaches Medium without
	// solo-escalating to HighThreshold.
	scorerCfg := DefaultAnomalyScorerConfig()
	scorer := NewAnomalyScorer(scorerCfg)
	ts := emitted[0].Timestamp
	scorer.ProcessAnomaly(emitted[0])
	maxEWMA := 0.0
	for sec := ts; sec <= ts+20; sec++ {
		scorer.Advance(sec)
		if score := scorer.LastScore(); score > maxEWMA {
			maxEWMA = score
		}
	}
	require.Equal(t, severityeventsdef.SeverityMedium, rawSeverityLevel(maxEWMA, scorerCfg.LowThreshold, scorerCfg.HighThreshold),
		"one log_failure:scanmw changepoint at default 4x must reach Medium without solo-escalating to High (maxEWMA=%f)", maxEWMA)

	// With corroborating metric anomalies in the same window, it escalates to High.
	corroborated := NewAnomalyScorer(scorerCfg)
	corroborated.ProcessAnomaly(emitted[0])
	for idx := range 3 {
		ref := observer.QueryHandle{Ref: observer.SeriesRef(100 + idx), Aggregate: observer.AggregateAverage}
		score := 25.0
		corroborated.ProcessAnomaly(observer.Anomaly{
			Type:         observer.AnomalyTypeMetric,
			Source:       observer.SeriesDescriptor{Namespace: "app", Name: fmt.Sprintf("latency_%d", idx), Aggregate: observer.AggregateAverage},
			SourceRef:    &ref,
			DetectorName: "stable_pipeline:scanmw",
			Timestamp:    ts,
			Score:        &score,
			LevelChange:  &observer.LevelChangeEvidence{BeforeMedian: 10, AfterMedian: 30},
		})
	}
	maxEWMA = 0.0
	for sec := ts; sec <= ts+20; sec++ {
		corroborated.Advance(sec)
		if score := corroborated.LastScore(); score > maxEWMA {
			maxEWMA = score
		}
	}
	require.Equal(t, severityeventsdef.SeverityHigh, rawSeverityLevel(maxEWMA, scorerCfg.LowThreshold, scorerCfg.HighThreshold),
		"default 4x log_failure plus corroborating metric anomalies must escalate to High (maxEWMA=%f)", maxEWMA)

	// Explicit weight_multiplier=1.0 scores like a single ordinary ScanMW series
	// and stays below LowThreshold on its own.
	unitCfg := DefaultLogFailureConfig()
	unitCfg.WeightMultiplier = 1.0
	unit := newErrorCountTestEngine(newLogFailureDetector(unitCfg))
	for i := range 35 {
		ingestErrorCountBucket(unit, int64(100+i*5), "api", 0)
	}
	var unitAnomalies []observer.Anomaly
	for i := range 20 {
		unitAnomalies = append(unitAnomalies, ingestErrorCountBucket(unit, int64(275+i*5), "api", 10)...)
	}
	require.Len(t, unitAnomalies, 1)
	require.Equal(t, observer.EvidenceFailure, unitAnomalies[0].Evidence)
	require.Equal(t, 1.0, unitAnomalies[0].WeightMultiplier)

	unitScorer := NewAnomalyScorer(scorerCfg)
	unitTS := unitAnomalies[0].Timestamp
	unitScorer.ProcessAnomaly(unitAnomalies[0])
	maxEWMA = 0.0
	for sec := unitTS; sec <= unitTS+20; sec++ {
		unitScorer.Advance(sec)
		if score := unitScorer.LastScore(); score > maxEWMA {
			maxEWMA = score
		}
	}
	require.Equal(t, severityeventsdef.SeverityLow, rawSeverityLevel(maxEWMA, scorerCfg.LowThreshold, scorerCfg.HighThreshold),
		"1x single changepoint must stay below LowThreshold on its own (maxEWMA=%f)", maxEWMA)
}

func TestLogFailureBaselineMutesFlappingServiceAtStartup(t *testing.T) {
	d := NewLogFailureDetector()
	e := newErrorCountTestEngine(d)
	e.baseline = newBaselineController(BaselineConfig{Enabled: true, DurationSec: 120, MuteNoisyMetrics: true}, detectorNames(e.detectors))

	sec := int64(100)
	// Warm up both services (30 buckets = 150s); detector becomes ready at bucket 30.
	for range 30 {
		ingestServiceErrors(e, sec, "flapping", 0)
		ingestServiceErrors(e, sec, "clean", 0)
		require.Empty(t, e.Advance(sec+4).anomalies)
		sec += 5
	}
	require.True(t, d.Ready())

	// During the 120s baseline window (25 buckets), flapping surges and gets muted.
	for range 25 {
		ingestServiceErrors(e, sec, "flapping", 15)
		ingestServiceErrors(e, sec, "clean", 0)
		require.Empty(t, e.Advance(sec+4).anomalies)
		sec += 5
	}
	// Baseline is complete; flapping recovers and surges again (must stay muted),
	// while clean surges for the first time (must report).
	for range 45 {
		ingestServiceErrors(e, sec, "flapping", 0)
		ingestServiceErrors(e, sec, "clean", 0)
		e.Advance(sec + 4)
		sec += 5
	}
	var reported []string
	for range 25 {
		ingestServiceErrors(e, sec, "flapping", 20)
		ingestServiceErrors(e, sec, "clean", 20)
		for _, a := range e.Advance(sec + 4).anomalies {
			a.Source.Tags.ForEach(func(tag string) { reported = append(reported, tag) })
		}
		sec += 5
	}
	require.Contains(t, reported, "service:clean")
	require.NotContains(t, reported, "service:flapping")
}

func TestLogFailureDoesNotCombineServices(t *testing.T) {
	d := NewLogFailureDetector()
	e := newErrorCountTestEngine(d)
	for i := range 35 {
		sec := int64(100 + i*5)
		for _, service := range []string{"a", "b", "c"} {
			ingestServiceErrors(e, sec, service, 0)
		}
		require.Empty(t, e.Advance(sec+4).anomalies)
	}
	// Rotate single errors across services so no individual service sustains an increase.
	services := []string{"a", "b", "c"}
	for i := range 30 {
		sec := int64(275 + i*5)
		for j, service := range services {
			errs := 0
			if i%len(services) == j {
				errs = 2
			}
			ingestServiceErrors(e, sec, service, errs)
		}
		require.Empty(t, e.Advance(sec+4).anomalies)
	}
}

func TestLogFailureExperimentConfig(t *testing.T) {
	for name, parse := range map[string]func(map[string]json.RawMessage) (ComponentSettings, error){
		"core": ParseSettingsFromJSON, "replay": ParseTestbenchSettingsFromJSON,
	} {
		t.Run(name, func(t *testing.T) {
			custom := DefaultLogFailureConfig()
			custom.WeightMultiplier = 4.5
			custom.MinPoints = 24
			custom.MaxPoints = 90
			custom.MinSegment = 10
			custom.MinRelativeChange = 0.15
			custom.MinDelta = 2.5

			weighted := DefaultLogFailureConfig()
			weighted.WeightMultiplier = 6

			for _, tc := range []struct {
				raw  string
				want LogFailureConfig
			}{
				{`{"enabled":true}`, DefaultLogFailureConfig()},
				{`{"enabled":true,"weight_multiplier":6}`, weighted},
				{`{"enabled":true,"weight_multiplier":4.5,"min_points":24,"max_points":90,"min_segment":10,"min_relative_change":0.15,"min_delta":2.5}`, custom},
			} {
				settings, err := parse(map[string]json.RawMessage{LogFailureDetectorName: json.RawMessage(tc.raw)})
				require.NoError(t, err)
				_, _, _, extractors, components, err := defaultCatalog().Instantiate(settings)
				require.NoError(t, err)
				det := components[LogFailureDetectorName].instance.(*LogFailureDetector)
				require.Equal(t, tc.want, det.config)
				require.Equal(t, tc.want, det.effectiveConfig())
				require.Equal(t, observer.DetectorPointWindow{MinPoints: tc.want.MinPoints, MaxPoints: tc.want.MaxPoints}, det.DetectorPointWindow())
				require.NotNil(t, errorCountBucketizer(extractors))
			}
		})
	}
	for _, raw := range []string{
		`{"weight_multiplier":0}`, `{"weight_multiplier":-1}`, `{"weight_multiplier":6.5}`, `{"weight_multiplier":"3"}`, `{"weight_multiplier":null}`, `null`,
		`{"failure_weight":3}`,
		`{"min_points":0}`, `{"min_points":122}`, `{"max_points":122}`, `{"max_points":20,"min_points":30}`, `{"min_segment":0}`, `{"min_segment":70}`,
		`{"min_relative_change":-0.1}`, `{"min_delta":-1}`, `{"min_errors":3}`, `{"window_seconds":30}`,
	} {
		t.Run(raw, func(t *testing.T) {
			_, err := ParseSettingsFromJSON(map[string]json.RawMessage{LogFailureDetectorName: json.RawMessage(raw)})
			require.Error(t, err, "invalid settings and unknown fields must be rejected")
		})
	}
	catalog := defaultCatalog()
	for _, tc := range []struct {
		yaml string
		want LogFailureConfig
	}{
		{"enabled: true", DefaultLogFailureConfig()},
		{"weight_multiplier: 6", func() LogFailureConfig { c := DefaultLogFailureConfig(); c.WeightMultiplier = 6; return c }()},
		{"weight_multiplier: 0", DefaultLogFailureConfig()},
		{"weight_multiplier: -1", DefaultLogFailureConfig()},
		{"weight_multiplier: 6.5", DefaultLogFailureConfig()},
		{"min_points: 20\n      max_points: 60\n      min_segment: 10\n      min_relative_change: 0.2\n      min_delta: 3", LogFailureConfig{
			WeightMultiplier: defaultLogFailureWeightMultiplier, MinPoints: 20, MaxPoints: 60, MinSegment: 10, MinRelativeChange: 0.2, MinDelta: 3,
		}},
		{"min_points: 10\n      max_points: 16", LogFailureConfig{
			WeightMultiplier: defaultLogFailureWeightMultiplier, MinPoints: 10, MaxPoints: 16, MinSegment: 8, MinRelativeChange: defaultLogFailureMinRelativeChange, MinDelta: defaultLogFailureMinDelta,
		}},
		{"min_points: -5\n      min_delta: -2\n      min_relative_change: -1", DefaultLogFailureConfig()},
		{"min_points: 150\n      max_points: 150", DefaultLogFailureConfig()},
	} {
		cfg := configmock.NewFromYAML(t, "anomaly_detection:\n  detectors:\n    log_failure:\n      "+tc.yaml+"\n")
		settings, err := settingsFromAgentConfig(catalog, cfg)
		require.NoError(t, err)
		_, _, _, _, components, err := catalog.Instantiate(settings)
		require.NoError(t, err, "an invalid Agent setting falls back instead of blocking startup")
		require.Equal(t, tc.want, components[LogFailureDetectorName].instance.(*LogFailureDetector).config, tc.yaml)
	}
	_, _, _, _, _, err := catalog.Instantiate(ComponentSettings{configs: map[string]any{LogFailureDetectorName: LogFailureConfig{WeightMultiplier: 7}}})
	require.Error(t, err, "programmatic settings also validate before constructing the detector")
}

func TestLogFailureAgentOptInAndRequiredExtractor(t *testing.T) {
	catalog := defaultCatalog()
	settings, err := settingsFromAgentConfig(catalog, configmock.NewFromYAML(t, `
anomaly_detection:
  detectors:
    log_failure:
      enabled: true
`))
	require.NoError(t, err)
	for _, pipeline := range []bool{false, true} {
		settings.UseMetricPipeline = pipeline
		detectors, _, _, extractors, _, err := catalog.Instantiate(settings)
		require.NoError(t, err)
		require.True(t, hasLogFailureDetector(detectors))
		require.NotNil(t, errorCountBucketizer(extractors))
		require.NotContains(t, settings.Enabled, LogErrorCountExtractorName, "dependency resolution must not mutate caller settings")
	}
	settings.Enabled[LogErrorCountExtractorName] = false
	_, _, _, extractors, _, err := catalog.Instantiate(settings)
	require.NoError(t, err)
	require.NotNil(t, errorCountBucketizer(extractors), "an explicit extractor disable is ignored")
}

func TestLogFailureStorageReplayParityAndAggregationScope(t *testing.T) {
	liveDetector := NewLogFailureDetector()
	live := newErrorCountTestEngine(liveDetector)
	retained := newErrorCountTestEngine()
	var want []observer.Anomaly

	for i := range 55 {
		sec := int64(100 + i*5)
		errs := 0
		if i >= 35 {
			errs = 5
		}
		if errs == 0 {
			l := &logObs{timestampMs: sec * 1000, status: "info", content: `{"level":"info"}`, tags: []string{"service:api"}}
			live.IngestLog("logs", l)
			retained.IngestLog("logs", l)
		} else {
			for range errs {
				l := &logObs{timestampMs: sec * 1000, content: `{"level":"error"}`, tags: []string{"service:api"}}
				live.IngestLog("logs", l)
				retained.IngestLog("logs", l)
			}
		}
		want = append(want, live.Advance(sec+4).anomalies...)
		retained.Advance(sec + 4)
	}
	replay := NewLogFailureDetector()
	var got []observer.Anomaly
	for i := range 55 {
		sec := int64(104 + i*5)
		anomalies := replay.Detect(retained.storage, sec, observer.DetectionFilter{}).Anomalies
		for j := range anomalies {
			retained.enrichAnomaly(&anomalies[j])
		}
		got = append(got, anomalies...)
	}
	require.Len(t, want, 1)
	require.Equal(t, want, got, "preloaded future buckets cannot affect an earlier decision")

	countOnly := NewLogFailureDetector()
	require.Empty(t, countOnly.Detect(retained.storage, 374, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateCount}}).Anomalies)
	require.False(t, countOnly.Ready())

	other := newTimeSeriesStorage()
	for i := range 55 {
		val := 0.0
		if i >= 35 {
			val = 5.0
		}
		other.Add("application", logErrorCountMetric, val, int64(104+i*5), nil)
	}
	require.Empty(t, NewLogFailureDetector().Detect(other, 374, observer.DetectionFilter{}).Anomalies, "ordinary metrics cannot impersonate extracted errors")
}

func BenchmarkApplicationLogSeverity(b *testing.B) {
	for _, input := range []struct{ name, body string }{
		{"json", `{"level":"error","message":"request failed","service":"api","timestamp":"2026-11-12T12:00:00Z","request_id":"1234","status_code":503}`},
		{"text", "2026-11-12T12:00:00Z ERROR: request failed"},
		{"unknown", "routine container stderr output without application severity"},
	} {
		b.Run(input.name, func(b *testing.B) {
			l := &logObs{content: input.body, status: "error"}
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				applicationLogSeverity(l)
			}
		})
	}
}

func BenchmarkLogFailureAdvance256(b *testing.B) {
	s := newTimeSeriesStorage()
	for i := range 256 {
		tags := []string{fmt.Sprintf("service:s%d", i)}
		for j := range 50 {
			val := 0.0
			if j >= 35 {
				val = 5.0
			}
			s.Add(LogErrorCountExtractorName, logErrorCountMetric, val, int64(104+j*5), tags)
		}
	}
	d := NewLogFailureDetector()
	d.Detect(s, 349, observer.DetectionFilter{})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d.Detect(s, 349, observer.DetectionFilter{})
	}
}

func BenchmarkLogFailureFresh256(b *testing.B) {
	d := NewLogFailureDetector()
	s := newTimeSeriesStorage()
	for i := range 256 {
		tags := []string{fmt.Sprintf("service:%d", i)}
		for j := range 50 {
			val := 0.0
			if j >= 35 {
				val = 5.0
			}
			s.Add(LogErrorCountExtractorName, logErrorCountMetric, val, int64(104+j*5), tags)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d.Reset()
		d.Detect(s, 349, observer.DetectionFilter{})
	}
}

func TestLogFailureDoesNotAllocateStatisticalErrorModels(t *testing.T) {
	b := NewBOCPDDetector(BOCPDConfig{WarmupPoints: 2})
	e := newErrorCountTestEngine(b, NewLogFailureDetector())
	for sec := int64(100); sec < 160; sec += 5 {
		e.storage.Add("check", "ordinary", 10, sec, nil)
		e.IngestLog("logs", &logObs{timestampMs: sec * 1000, content: `{"level":"ERROR"}`, tags: []string{"service:api"}})
		e.Advance(sec + 4)
	}
	require.NotEmpty(t, b.series, "ordinary metrics must still be modeled")
	for key := range b.series {
		require.Equal(t, "check", e.storage.GetSeriesMeta(key.ref).Namespace)
	}
	require.Len(t, b.selection.refs, 1)
}
