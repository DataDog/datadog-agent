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
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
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

func TestLogFailureColdStartRepetitionFreshnessAndRearm(t *testing.T) {
	d := NewLogFailureDetector()
	e := newErrorCountTestEngine(d)
	ingest := func(sec int64, n int) {
		for i := 0; i < n; i++ {
			e.IngestLog("logs", &logObs{timestampMs: sec * 1000, content: `{"level":"error"}`, tags: []string{"service:api"}})
		}
	}
	ingest(100, 10)
	require.Empty(t, e.Advance(104).anomalies, "one occupied interval is insufficient, regardless of volume")
	require.True(t, d.Ready(), "no warmup: ready from the first check")
	ingest(105, 1)
	require.Empty(t, e.Advance(109).anomalies, "two occupied intervals are insufficient under the default min_intervals=3")
	ingest(110, 1)
	a := e.Advance(114).anomalies
	require.Len(t, a, 1)
	require.Equal(t, observer.EvidenceFailure, a[0].Evidence)
	require.Equal(t, defaultLogFailureWeight, a[0].FailureWeight, "evidence carries the detector's scorer weight")
	require.Equal(t, 12.0, a[0].DebugInfo.CurrentValue)
	require.Equal(t, float64(defaultLogFailureMinErrors), a[0].DebugInfo.Threshold)
	require.Equal(t, defaultLogFailureMinIntervals, a[0].DebugInfo.FailureMinIntervals)
	require.Equal(t, defaultLogFailureWindowSeconds, a[0].DebugInfo.FailureWindowSeconds)
	require.NotNil(t, a[0].SourceRef)
	require.Empty(t, e.Advance(115).anomalies, "no renewal without fresh errors")
	ingest(116, 1)
	require.Len(t, e.Advance(119).anomalies, 1, "fresh arrivals renew qualified evidence")
	require.Empty(t, e.Advance(155).anomalies, "old buckets expire")
	ingest(160, 10)
	require.Empty(t, e.Advance(164).anomalies, "old episode cannot qualify new isolated batch")
	ingest(165, 1)
	require.Empty(t, e.Advance(169).anomalies, "still needs a third interval")
	ingest(170, 1)
	require.Len(t, e.Advance(174).anomalies, 1, "a later repeated failure rearms")
	refs := []observer.SeriesRef{a[0].SourceRef.Ref}
	d.RemoveSeries(refs)
	require.NotContains(t, d.lastRead, refs[0])
	d.Reset()
	require.False(t, d.Ready())
	require.Zero(t, d.checkedUpTo)
}

// The baseline window starts with the Observer. A service that fails the rule
// during it stays muted; one that only logged an isolated error does not.
func TestLogFailureBaselineMutesServicesFailingAtStartup(t *testing.T) {
	d := NewLogFailureDetector()
	e := newErrorCountTestEngine(d)
	e.baseline = newBaselineController(BaselineConfig{Enabled: true, DurationSec: 60, MuteNoisyMetrics: true}, detectorNames(e.detectors))
	// Advance with the data, as live analysis does.
	step := func(sec int64, count int, services ...string) []observer.Anomaly {
		for _, service := range services {
			for i := 0; i < count; i++ {
				e.IngestLog("logs", &logObs{timestampMs: sec * 1000, content: `{"level":"error"}`, tags: []string{"service:" + service}})
			}
		}
		return e.Advance(sec + 4).anomalies
	}
	e.IngestLog("logs", &logObs{timestampMs: 0, content: `{"level":"info"}`, tags: []string{"service:rare"}})
	require.Empty(t, e.Advance(4).anomalies)
	require.True(t, d.Ready(), "the window starts at the first check, not at the first failure")
	for sec := int64(5); sec < 65; sec += 5 {
		services := []string{"chronic"}
		if sec == 20 {
			services = append(services, "rare")
		}
		require.Empty(t, step(sec, 4, services...), "failures during the baseline window are suppressed")
	}
	var reported []string
	for sec := int64(65); sec < 100; sec += 5 {
		for _, a := range step(sec, 4, "chronic", "rare") {
			a.Source.Tags.ForEach(func(tag string) { reported = append(reported, tag) })
		}
	}
	require.Contains(t, reported, "service:rare", "an isolated startup error does not mute its service")
	require.NotContains(t, reported, "service:chronic", "a service failing at startup stays muted")
}

// Analysis advances only when input arrives, so a burst followed by silence is
// first visible to the detector well after its last bucket completed.
func TestLogFailureReportsBurstFirstSeenAfterQuietGap(t *testing.T) {
	for _, tc := range []struct {
		name      string
		advanceTo int64
	}{
		{"next input shortly after", 120},
		{"next input after the window", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newErrorCountTestEngine(NewLogFailureDetector())
			require.Empty(t, e.Advance(99).anomalies, "the detector has run before the burst, as in live analysis")
			for _, sec := range []int64{100, 100, 100, 100} {
				e.IngestLog("logs", &logObs{timestampMs: sec * 1000, content: `{"level":"error"}`, tags: []string{"service:api"}})
			}
			require.Empty(t, e.Advance(104).anomalies, "first bucket alone does not qualify")
			for _, sec := range []int64{105, 105, 105, 110, 110, 110} {
				e.IngestLog("logs", &logObs{timestampMs: sec * 1000, content: `{"level":"error"}`, tags: []string{"service:api"}})
			}
			a := e.Advance(tc.advanceTo).anomalies
			require.Len(t, a, 1)
			require.Equal(t, int64(114), a[0].Timestamp, "evidence keeps the time of the qualifying bucket")
			require.Equal(t, 10.0, a[0].DebugInfo.CurrentValue)
			require.Empty(t, e.Advance(tc.advanceTo+10).anomalies, "a bucket is reported once")
		})
	}
}

func TestLogFailureCustomThresholds(t *testing.T) {
	cfg := LogFailureConfig{
		FailureWeight: 1.5,
		MinErrors:     5,
		MinIntervals:  2,
		WindowSeconds: 15,
	}
	require.NoError(t, cfg.validate())
	d := newLogFailureDetector(cfg)
	require.Equal(t, observer.DetectorPointWindow{MinPoints: 2, MaxPoints: 3}, d.DetectorPointWindow())

	e := newErrorCountTestEngine(d)
	ingest := func(sec int64, n int) {
		for i := 0; i < n; i++ {
			e.IngestLog("logs", &logObs{timestampMs: sec * 1000, content: `{"level":"error"}`, tags: []string{"service:api"}})
		}
	}
	// 2 errors at 100s + 2 errors at 105s = 4 (< min_errors=5).
	ingest(100, 2)
	require.Empty(t, e.Advance(104).anomalies)
	ingest(105, 2)
	require.Empty(t, e.Advance(109).anomalies, "below min_errors")

	// Window is 15s (3 buckets): at 115s, the 100s bucket has fallen out (115 - 15 = 100),
	// leaving only 2 (at 105s) + 2 (at 115s) = 4 (< 5).
	ingest(115, 2)
	require.Empty(t, e.Advance(119).anomalies, "bucket outside custom window_seconds must not count")

	// Adding 3 errors at 120s gives 2 (at 115s) + 3 (at 120s) = 5 across 2 buckets within 15s.
	ingest(120, 3)
	a := e.Advance(124).anomalies
	require.Len(t, a, 1)
	require.Equal(t, 1.5, a[0].FailureWeight)
	require.Equal(t, 5.0, a[0].DebugInfo.CurrentValue)
	require.Equal(t, 5.0, a[0].DebugInfo.Threshold)
	require.Equal(t, 2, a[0].DebugInfo.FailureMinIntervals)
	require.Equal(t, int64(15), a[0].DebugInfo.FailureWindowSeconds)
}

func TestLogFailureDoesNotCombineServices(t *testing.T) {
	d := NewLogFailureDetector()
	e := newErrorCountTestEngine(d)
	for i, service := range []string{"a", "b", "c"} {
		for j := 0; j < 5; j++ {
			e.IngestLog("logs", &logObs{timestampMs: int64(100+i*5) * 1000, content: `{"level":"ERROR"}`, tags: []string{"service:" + service}})
		}
		require.Empty(t, e.Advance(int64(104+i*5)).anomalies)
	}
}

func TestLogFailureExperimentConfig(t *testing.T) {
	base := DefaultLogFailureConfig()
	withWeight := func(w float64) LogFailureConfig { c := base; c.FailureWeight = w; return c }
	for name, parse := range map[string]func(map[string]json.RawMessage) (ComponentSettings, error){
		"core": ParseSettingsFromJSON, "replay": ParseTestbenchSettingsFromJSON,
	} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				raw  string
				want LogFailureConfig
			}{
				{`{"enabled":true}`, base},
				{`{"enabled":true,"failure_weight":0}`, withWeight(0)},
				{`{"enabled":true,"failure_weight":6}`, withWeight(6)},
				{`{"enabled":true,"min_errors":25,"min_intervals":4,"window_seconds":60}`, LogFailureConfig{FailureWeight: defaultLogFailureWeight, MinErrors: 25, MinIntervals: 4, WindowSeconds: 60}},
				{`{"enabled":true,"failure_weight":1,"min_errors":5,"min_intervals":2,"window_seconds":10}`, LogFailureConfig{FailureWeight: 1, MinErrors: 5, MinIntervals: 2, WindowSeconds: 10}},
			} {
				settings, err := parse(map[string]json.RawMessage{LogFailureDetectorName: json.RawMessage(tc.raw)})
				require.NoError(t, err)
				_, _, _, extractors, components, err := defaultCatalog().Instantiate(settings)
				require.NoError(t, err)
				require.Equal(t, tc.want, components[LogFailureDetectorName].instance.(*LogFailureDetector).config)
				require.NotNil(t, errorCountBucketizer(extractors))
			}
		})
	}
	for _, raw := range []string{
		`{"failure_weight":-1}`, `{"failure_weight":6.5}`, `{"failure_weight":"3"}`, `{"failure_weight":null}`, `null`,
		`{"min_errors":0}`, `{"min_errors":-5}`, `{"min_errors":null}`, `{"min_errors":3.5}`,
		`{"min_intervals":0}`, `{"min_intervals":7}`, `{"min_intervals":null}`,
		`{"window_seconds":0}`, `{"window_seconds":7}`, `{"window_seconds":605}`, `{"window_seconds":null}`,
		`{"window_seconds":10}`, // default min_intervals=3 exceeds 10/5=2
		`{"unknown_field":1}`,
	} {
		t.Run(raw, func(t *testing.T) {
			_, err := ParseSettingsFromJSON(map[string]json.RawMessage{LogFailureDetectorName: json.RawMessage(raw)})
			require.Error(t, err, "invalid settings and unknown fields are rejected")
		})
	}

	// Verify schema defaults match Go defaults so the two cannot drift.
	mockDefaults := configmock.New(t)
	require.Equal(t, base.FailureWeight, mockDefaults.GetFloat64("anomaly_detection.detectors.log_failure.failure_weight"))
	require.Equal(t, base.MinErrors, mockDefaults.GetInt("anomaly_detection.detectors.log_failure.min_errors"))
	require.Equal(t, base.MinIntervals, mockDefaults.GetInt("anomaly_detection.detectors.log_failure.min_intervals"))
	require.Equal(t, base.WindowSeconds, int64(mockDefaults.GetInt("anomaly_detection.detectors.log_failure.window_seconds")))

	catalog := defaultCatalog()
	for _, tc := range []struct {
		yaml string
		want LogFailureConfig
	}{
		{"enabled: true", base},
		{"failure_weight: 6", withWeight(6)},
		{"failure_weight: 0", withWeight(0)},
		{"failure_weight: -1", base},
		{"failure_weight: 6.5", base},
		{"min_errors: 20\n      min_intervals: 4\n      window_seconds: 60", LogFailureConfig{FailureWeight: defaultLogFailureWeight, MinErrors: 20, MinIntervals: 4, WindowSeconds: 60}},
		{"min_errors: 0\n      min_intervals: 99\n      window_seconds: 12", base},
		{"window_seconds: 10", LogFailureConfig{FailureWeight: defaultLogFailureWeight, MinErrors: defaultLogFailureMinErrors, MinIntervals: 2, WindowSeconds: 10}},
	} {
		cfg := configmock.NewFromYAML(t, "anomaly_detection:\n  detectors:\n    log_failure:\n      "+tc.yaml+"\n")
		settings, err := settingsFromAgentConfig(catalog, cfg)
		require.NoError(t, err)
		_, _, _, _, components, err := catalog.Instantiate(settings)
		require.NoError(t, err, "invalid Agent values fall back instead of blocking startup")
		require.Equal(t, tc.want, components[LogFailureDetectorName].instance.(*LogFailureDetector).config, tc.yaml)
	}
	for _, bad := range []LogFailureConfig{
		{FailureWeight: 7, MinErrors: 10, MinIntervals: 3, WindowSeconds: 30},
		{FailureWeight: 3, MinErrors: 0, MinIntervals: 3, WindowSeconds: 30},
		{FailureWeight: 3, MinErrors: 10, MinIntervals: 0, WindowSeconds: 30},
		{FailureWeight: 3, MinErrors: 10, MinIntervals: 7, WindowSeconds: 30},
		{FailureWeight: 3, MinErrors: 10, MinIntervals: 3, WindowSeconds: 12},
	} {
		_, _, _, _, _, err := catalog.Instantiate(ComponentSettings{configs: map[string]any{LogFailureDetectorName: bad}})
		require.Error(t, err, "programmatic settings also validate before constructing the detector: %+v", bad)
	}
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
	for sec := int64(100); sec < 130; sec += 5 {
		for i := 0; i < 3; i++ {
			l := &logObs{timestampMs: sec * 1000, content: `{"level":"error"}`, tags: []string{"service:api"}}
			live.IngestLog("logs", l)
			retained.IngestLog("logs", l)
		}
		want = append(want, live.Advance(sec+4).anomalies...)
		retained.Advance(sec + 4)
	}
	replay := NewLogFailureDetector()
	var got []observer.Anomaly
	for sec := int64(104); sec < 134; sec += 5 {
		anomalies := replay.Detect(retained.storage, sec, observer.DetectionFilter{}).Anomalies
		for i := range anomalies {
			retained.enrichAnomaly(&anomalies[i])
		}
		got = append(got, anomalies...)
	}
	require.NotEmpty(t, want)
	require.Equal(t, want, got, "preloaded future buckets cannot affect an earlier decision")
	countOnly := NewLogFailureDetector()
	require.Empty(t, countOnly.Detect(retained.storage, 129, observer.DetectionFilter{Aggregations: []observer.Aggregate{observer.AggregateCount}}).Anomalies)
	require.False(t, countOnly.Ready())
	other := newTimeSeriesStorage()
	other.Add("application", logErrorCountMetric, 3, 104, nil)
	other.Add("application", logErrorCountMetric, 3, 109, nil)
	require.Empty(t, NewLogFailureDetector().Detect(other, 109, observer.DetectionFilter{}).Anomalies, "ordinary metrics cannot impersonate extracted errors")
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
	for i := 0; i < 256; i++ {
		tags := []string{fmt.Sprintf("service:s%d", i)}
		for sec := int64(104); sec <= 129; sec += 5 {
			s.Add(LogErrorCountExtractorName, logErrorCountMetric, 1, sec, tags)
		}
	}
	d := NewLogFailureDetector()
	d.Detect(s, 129, observer.DetectionFilter{})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d.Detect(s, 129, observer.DetectionFilter{})
	}
}

func BenchmarkLogFailureFresh256(b *testing.B) {
	d := NewLogFailureDetector()
	s := newTimeSeriesStorage()
	for i := 0; i < 256; i++ {
		for sec := int64(100); sec < 130; sec += 5 {
			s.Add(LogErrorCountExtractorName, logErrorCountMetric, 2, sec, []string{fmt.Sprintf("service:%d", i)})
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Exercise qualification and emission while retaining populated storage and caches.
		d.checkedUpTo = 0
		clear(d.lastRead)
		d.Detect(s, 129, observer.DetectionFilter{})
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
