// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package observerimpl

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/stretchr/testify/require"
)

func TestLogErrorCountSeverity(t *testing.T) {
	for status, counted := range map[string]bool{
		"error": true, " ERROR ": true, "critical": true, "fatal": true, "alert": true, "emergency": true,
		"warn": false, "info": false, "debug": false, "trace": false,
	} {
		t.Run(status, func(t *testing.T) {
			out := (&LogErrorCountExtractor{}).ProcessLog(&logObs{source: "datadog-agent",
				status: status, content: "error in the text does not determine severity",
				tags: []string{"service:api", "env:prod", "container_id:123", "source:java", "level:" + status},
			})
			if !counted {
				require.Empty(t, out.Metrics, "non-error logs create no error-count series")
				return
			}
			require.Len(t, out.Metrics, 1)
			require.Equal(t, 1.0, out.Metrics[0].Value)
			require.True(t, out.Metrics[0].Tags.Find(func(tag string) bool { return tag == "service:api" }))
			require.True(t, out.Metrics[0].Tags.Find(func(tag string) bool { return tag == "env:prod" }))
			require.Equal(t, 2, out.Metrics[0].Tags.Len())
		})
	}
}

func newErrorCountTestEngine(detectors ...observerdef.Detector) *engine {
	registrations := make([]detectorRegistration, len(detectors))
	for i, detector := range detectors {
		registrations[i] = detectorRegistration{detector: detector}
	}
	return mustNewEngine(engineConfig{
		storage:    newTimeSeriesStorageWith(StorageConfig{}),
		extractors: []observerdef.LogMetricsExtractor{&LogErrorCountExtractor{}},
		detectors:  registrations,
	})
}

func errorCountTestSeries(e *engine, service string) *observerdef.Series {
	return e.storage.GetSeries(LogErrorCountExtractorName, logErrorCountMetric,
		[]string{"observer_source:logs", "service:" + service}, observerdef.AggregateAverage)
}

func TestLogErrorCountPoolsPatternsBeforeFirstError(t *testing.T) {
	e := newErrorCountTestEngine()
	// Pattern bucketization remains disabled. Container and pattern changes
	// must not split the error count; non-error logs contribute nothing.
	for _, input := range []struct {
		sec                        int64
		status, content, container string
	}{
		{100, "info", "started", "a"}, {103, "info", "ready", "a"},
		{105, "info", "served request", "b"}, {108, "warn", "retrying", "b"},
		{110, "error", "first-ever failed write", "c"}, {111, "fatal", "new fatal pattern", "d"},
	} {
		e.IngestLog("logs", &logObs{source: "datadog-agent", timestampMs: input.sec * 1000, status: input.status,
			content: input.content, tags: []string{"service:api", "container_id:" + input.container}})
		e.Advance(input.sec - 1)
	}
	e.Advance(114)
	series := errorCountTestSeries(e, "api")
	require.NotNil(t, series)
	require.Equal(t, []observerdef.Point{{Timestamp: 114, Value: 2}}, series.Points)
	meta := e.storage.ListSeries(observerdef.WorkloadSeriesFilter())
	require.Len(t, meta, 1)
	require.True(t, e.storage.SupportsAggregate(meta[0].Ref, observerdef.AggregateAverage))
	require.False(t, e.storage.SupportsAggregate(meta[0].Ref, observerdef.AggregateCount))
}

func TestLogErrorCountMissingIntervalsAndServiceIsolation(t *testing.T) {
	e := newErrorCountTestEngine()
	e.IngestLog("logs", &logObs{source: "datadog-agent", timestampMs: 101_000, status: "info", tags: []string{"service:api"}})
	e.IngestLog("logs", &logObs{source: "datadog-agent", timestampMs: 102_000, status: "error", tags: []string{"service:worker"}})
	e.Advance(104)
	// Other services or metric activity cannot assert this service is healthy.
	e.Advance(199)
	e.IngestLog("logs", &logObs{source: "datadog-agent", timestampMs: 201_000, status: "error", tags: []string{"service:api"}})
	e.Advance(204)
	require.Equal(t, []observerdef.Point{{Timestamp: 204, Value: 1}}, errorCountTestSeries(e, "api").Points)
	require.Equal(t, []observerdef.Point{{Timestamp: 104, Value: 1}}, errorCountTestSeries(e, "worker").Points)
	// Completed history must never be rewritten by late errors.
	e.IngestLog("logs", &logObs{source: "datadog-agent", timestampMs: 102_000, status: "error", tags: []string{"service:api"}})
	require.Equal(t, int64(1), e.latePoints.Load())
	require.Empty(t, e.errorCounts.series)
}

func TestLogErrorCountDoesNotInheritPatternIdleZeros(t *testing.T) {
	e := mustNewEngine(engineConfig{
		storage:         newTimeSeriesStorageWith(StorageConfig{}),
		extractors:      []observerdef.LogMetricsExtractor{&LogErrorCountExtractor{}, &fixedLogCountExtractor{}},
		logCountBuckets: LogCountBucketConfig{Enabled: true, BucketSeconds: 10, IdleTTLSeconds: 60},
	})
	e.IngestLog("logs", &logObs{source: "datadog-agent", timestampMs: 101_000, status: "error", tags: []string{"service:api"}})
	e.Advance(170)
	require.Equal(t, []observerdef.Point{{Timestamp: 104, Value: 1}}, errorCountTestSeries(e, "api").Points)
	patterns := e.storage.GetSeries("fixed_log_count", "log.fixed.count",
		[]string{"observer_source:logs", "service:api"}, observerdef.AggregateAverage)
	require.Greater(t, len(patterns.Points), 1, "existing pattern idle-zero behavior is preserved")
}

func TestLogErrorCountPendingBoundsAndReset(t *testing.T) {
	e := newErrorCountTestEngine()
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)
	e.onErrorCountCapacityHit = tel.recordErrorCountCapacityHit
	// Non-error logs take no pending state, so they cannot crowd out errors.
	for i := 0; i < 300; i++ {
		e.IngestLog("logs", &logObs{source: "datadog-agent", status: "info", timestampMs: 100_000, tags: []string{fmt.Sprintf("service:quiet%d", i)}})
	}
	require.Empty(t, e.errorCounts.series)
	for i := 0; i < 300; i++ {
		e.IngestLog("logs", &logObs{source: "datadog-agent", status: "error", timestampMs: 100_000, tags: []string{fmt.Sprintf("service:s%d", i)}})
	}
	require.Len(t, e.errorCounts.series, 256)
	tel.flushEngine()
	require.Equal(t, 44.0, observerMetric(t, telComp, telemetryErrorCountCapacityDropped, nil).GetCounter().GetValue())
	for sec := int64(105); sec < 200; sec += 5 {
		e.IngestLog("logs", &logObs{source: "datadog-agent", status: "error", timestampMs: sec * 1000, tags: []string{"service:s0"}})
	}
	for _, state := range e.errorCounts.series {
		require.LessOrEqual(t, len(state.values), 2)
	}
	e.Reset()
	require.Empty(t, e.errorCounts.series)
	require.NoError(t, e.SetExtractors(nil))
	require.Nil(t, e.errorCounts)
	require.NoError(t, e.SetExtractors([]observerdef.LogMetricsExtractor{&LogErrorCountExtractor{}}))
	require.NotNil(t, e.errorCounts)
}

func TestLogErrorCountFollowsLogFailure(t *testing.T) {
	_, _, _, extractors, _, err := defaultCatalog().Instantiate(ComponentSettings{})
	require.NoError(t, err)
	require.Nil(t, errorCountBucketizer(extractors))
	catalog := defaultCatalog()
	for _, tc := range []struct {
		yaml string
		want bool
	}{
		{"log_error_count_extractor:\n      enabled: true", false},
		{"log_failure:\n      enabled: true\n    log_error_count_extractor:\n      enabled: false", true},
	} {
		cfg := configmock.NewFromYAML(t, "anomaly_detection:\n  detectors:\n    "+tc.yaml+"\n")
		settings, err := settingsFromAgentConfig(catalog, cfg)
		require.NoError(t, err)
		_, _, _, extractors, _, err := catalog.Instantiate(settings)
		require.NoError(t, err, "an explicit extractor toggle never blocks startup")
		require.Equal(t, tc.want, errorCountBucketizer(extractors) != nil, "the extractor runs exactly when log_failure does")
	}
}

func TestLogFailureDoesNotActivateWithoutConsumer(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  detectors:
    log_failure:
      enabled: true
`)
	telComp := telemetryimpl.NewMock(t)
	provides, err := NewComponent(Requires{
		Lifecycle: &testLifecycle{}, Config: cfg, Telemetry: telComp,
	})
	require.NoError(t, err)
	require.IsType(t, &noopObserveHandle{}, provides.Comp.GetHandle("logs"))
	requireNoObserverMetricFamilies(t, telComp)
}

func TestLogFailureRespectsHandleAdmissionAndApplicationLevel(t *testing.T) {
	for _, tc := range []struct {
		name, minimum, status, level string
		want                         bool
	}{
		{"stdout_error_admitted", "info", "info", "ERROR", true},
		// Container stdout arrives as info; the declared level admits it at the default minimum.
		{"stdout_error_admitted_at_default_minimum", "warn", "info", "ERROR", true},
		{"minimum_above_error_still_filters", "critical", "info", "ERROR", false},
		{"stderr_info_is_not_failure", "warn", "error", "INFO", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  reporting:
    events:
      enabled: true
  logs:
    internal:
      enabled: false
    containers:
      min_severity: `+tc.minimum+`
      max_rate_low_priority: -1
      max_rate_high_priority: -1
  detectors:
    bocpd:
      enabled: false
    log_pattern_extractor:
      enabled: false
    log_metrics_extractor:
      enabled: false
    log_failure:
      enabled: true
`)
			lc := &testLifecycle{}
			provides, err := NewComponent(Requires{Lifecycle: lc, Config: cfg, Telemetry: telemetryimpl.NewMock(t)})
			require.NoError(t, err)
			obs := provides.Comp.(*observerImpl)
			h := obs.GetHandle("logs")
			for _, sec := range []int64{100, 100, 105, 110} {
				h.ObserveLog(&logObs{source: "docker", status: tc.status, content: `{"level":"` + tc.level + `"}`,
					timestampMs: sec * 1000, tags: []string{"service:api"}})
			}
			require.Len(t, lc.hooks, 1)
			require.NoError(t, lc.hooks[0].OnStop(context.Background()))
			found := false
			for _, registration := range obs.engine.detectors {
				found = found || registration.detector.Name() == LogFailureDetectorName
			}
			require.True(t, found)
			// Startup failures fall in the baseline window, so check the counted
			// errors rather than detector output.
			counted := false
			if series := errorCountTestSeries(obs.engine, "api"); series != nil {
				for _, point := range series.Points {
					counted = counted || point.Value > 0
				}
			}
			require.Equal(t, tc.want, counted)
		})
	}
}

func TestDeclaredErrorAdmissionRequiresErrorCountExtraction(t *testing.T) {
	logsCh := make(chan observation, 4)
	filter := &logAdmissionFilter{
		kubelet:    newLogSourceRateState("warn", -1, -1, -1),
		containers: newLogSourceRateState("warn", -1, -1, -1),
	}
	h := &handle{logsCh: logsCh, source: "logs", logFilter: filter}
	observe := func(content string) {
		h.ObserveLog(&logObs{source: "docker", status: "info", content: content, tags: []string{"service:api"}})
	}

	observe(`{"level":"error"}`)
	require.Empty(t, logsCh, "without error-count extraction the transport minimum applies unchanged")

	filter.admitDeclaredErrors = true
	observe(`{"level":"info","msg":"error budget healthy"}`)
	observe(`2026-11-16 10:00:00 INFO request served`)
	require.Empty(t, logsCh, "declared non-error output stays below the minimum")
	observe(`2026-11-16 10:00:00.123 ERROR [main] write failed`)
	require.Len(t, logsCh, 1)
	admitted := (<-logsCh).log
	require.Equal(t, "error", admitted.status, "admission and rate limiting use the declared level")
	observe(`{"severity":50,"msg":"write failed"}`)
	require.Len(t, logsCh, 1, "numeric levels under any supported key pass the pre-check")
	require.Equal(t, "error", (<-logsCh).log.status)
}

// TestErrorLevelPreCheckMatchesReferenceRegexp keeps the scan equivalent to the
// regexp it replaced, which was too slow for every below-minimum stdout line.
func TestErrorLevelPreCheckMatchesReferenceRegexp(t *testing.T) {
	keys := make([]string, len(jsonLevelKeys))
	for i, key := range jsonLevelKeys {
		keys[i] = regexp.QuoteMeta(key)
	}
	reference := regexp.MustCompile(`(?i)err|crit|fatal|panic|alert|emerg|"(?:` + strings.Join(keys, "|") + `)"\s*:\s*[56]0|^\s*[EF]\d{4} `)
	for _, content := range []string{
		"", "nothing here", "stderr stream", "Terror", "alerting rules", "CRITICAL path", "Fatal", "PaNiC", "EMERGENCY",
		"E1123 10:00:00.1 x", "  f1123 x", "\tF1123 ", "I1123 10:00:00.1 x", "E112 x", "xE1123 x", "E1123",
		`{"level":50}`, `{"LEVEL" : 60}`, "{\"lvl\":\t50}", `{"log.level":50}`, `{"logXlevel":50}`, `{"levelname":60}`,
		`{"level":40}`, `{"level":"50"}`, `{"severity":500}`, `{"level":5}`, `{"level"`, `"`, `{"level":30,"msg":"ok"}`,
		`2026-11-16 10:00:00 INFO request served`, "naïve café ünïcode", "\x02level\":50",
	} {
		require.Equal(t, reference.MatchString(content), mayDeclareErrorLevel(content), "%q", content)
	}
}

// TestJSONLevelMatchesMapDecoding keeps the top-level key scan equivalent to the
// map decoding it replaced, which allocated every field to read one.
func TestJSONLevelMatchesMapDecoding(t *testing.T) {
	reference := func(content string) (string, bool) {
		var fields map[string]json.RawMessage
		if json.Unmarshal([]byte(content), &fields) != nil {
			return "", false
		}
		for _, key := range jsonLevelKeys {
			for name, raw := range fields {
				if !strings.EqualFold(name, key) {
					continue
				}
				var text string
				if json.Unmarshal(raw, &text) == nil {
					if level, ok := declaredLogLevel(text); ok {
						return level, true
					}
				}
				var number int
				if json.Unmarshal(raw, &number) == nil {
					if level, ok := pinoLevels[number]; ok {
						return level, true
					}
				}
			}
		}
		return "", false
	}
	for _, content := range []string{
		`{}`, ` { } `, `{"level":"ERROR"}`, `{"LEVEL":"warn"}`, `{"Severity":"critical"}`, `{"log.level":"error"}`,
		`{"levelname":"WARNING"}`, `{"lvl":"err"}`, `{"loglevel":"panic"}`, `{"level":50}`, `{"level":60,"msg":"x"}`,
		`{"level":30}`, `{"level":3}`, `{"level":"50"}`, `{"level":50.0}`, `{"level":-50}`, `{"level":5e1}`,
		`{"level":true}`, `{"level":null}`, `{"level":{"name":"error"}}`, `{"level":["error"]}`,
		`{"severity":"info","level":"error"}`, `{"level":"bogus","severity":"error"}`, `{"level":"info","level":"error"}`,
		`{"meta":{"level":"error"},"level":"info"}`, `{"msg":"level: error","x":[1,{"level":"error"}]}`,
		`{"msg":"quote \" and brace } inside","level":"error"}`, `{"lev\u0065l":"error"}`, `{"level":"err\u006fr"}`,
		"{\n\t\"level\" :\t\"error\" ,\r\n\"msg\":\"x\"\n}", `{"time":1,"msg":"done","lvl":"WARN"}`,
		`{"message":"ERROR: fake level inside message"}`, `{"level":"info"} trailing text`, `{"level":`,
	} {
		content := strings.TrimSpace(content)
		wantLevel, wantOK := reference(content)
		var gotLevel string
		var gotOK bool
		if json.Valid([]byte(content)) {
			gotLevel, gotOK = jsonLogLevel(content)
		}
		require.Equal(t, wantOK, gotOK, "%q", content)
		require.Equal(t, wantLevel, gotLevel, "%q", content)
	}
}

func TestLogErrorCountHostEnvironmentAndIngressIsolation(t *testing.T) {
	e := newErrorCountTestEngine()
	for _, input := range []struct{ host, env, source string }{
		{"host-a", "prod", "logs"}, {"host-b", "prod", "logs"},
		{"host-a", "staging", "logs"}, {"host-a", "prod", "agent_logs"},
	} {
		e.IngestLog(input.source, &logObs{source: "datadog-agent", timestampMs: 100_000, hostname: input.host,
			status: "error", tags: []string{"service:api", "env:" + input.env}})
	}
	e.Advance(104)
	series := e.storage.AllSeries(LogErrorCountExtractorName, observerdef.AggregateAverage)
	require.Len(t, series, 4)
	for _, s := range series {
		require.Equal(t, []observerdef.Point{{Timestamp: 104, Value: 1}}, s.Points)
	}
}

func TestLogErrorCountEvictionAndReplayReset(t *testing.T) {
	e := newErrorCountTestEngine()
	e.storage.cfg.InactiveSeriesTTLSeconds = 10
	e.storage.cfg.InactiveSeriesCheckIntervalSeconds = 1
	e.IngestLog("logs", &logObs{source: "datadog-agent", timestampMs: 100_000, status: "error", tags: []string{"service:api"}})
	e.Advance(104)
	require.NotNil(t, errorCountTestSeries(e, "api"))
	e.Advance(120)
	require.Nil(t, errorCountTestSeries(e, "api"))
	require.Empty(t, e.errorCounts.series)
	// Replaying earlier timestamps must not inherit a previous run's watermark.
	require.NoError(t, e.ResetForReplay(nil, nil, nil, []observerdef.LogMetricsExtractor{&LogErrorCountExtractor{}}, StorageConfig{}, BaselineConfig{}))
	e.IngestLog("logs", &logObs{source: "datadog-agent", timestampMs: 100_000, status: "error", tags: []string{"service:api"}})
	e.Advance(104)
	require.Equal(t, []observerdef.Point{{Timestamp: 104, Value: 1}}, errorCountTestSeries(e, "api").Points)
}

func TestLogErrorCountServicePrecedenceAndAnomalyContext(t *testing.T) {
	// GetService takes precedence over service: tags and sets MetricContext.Service without mutating tags.
	out := (&LogErrorCountExtractor{}).ProcessLog(&logObs{
		source:  "containerd",
		service: "checkout",
		content: `{"level":"error"}`,
		tags:    []string{"service:legacy", "env:prod", "container_id:123"},
	})
	require.Len(t, out.Metrics, 1)
	require.True(t, out.Metrics[0].HasContext)
	require.Equal(t, LogErrorCountExtractorName, out.Metrics[0].Context.Source)
	require.Equal(t, "checkout", out.Metrics[0].Context.Service)
	require.True(t, out.Metrics[0].Tags.Find(func(tag string) bool { return tag == "env:prod" }))
	require.False(t, out.Metrics[0].Tags.Find(func(tag string) bool { return tag == "service:legacy" }))

	// Distinct GetService values without service: tags stay isolated and propagate Service onto log_failure anomalies.
	e := newErrorCountTestEngine(NewLogFailureDetector())
	for _, ts := range []int64{100_000, 100_100, 100_200, 100_300} {
		e.IngestLog("logs", &logObs{
			source:      "containerd",
			service:     "checkout",
			timestampMs: ts,
			content:     `{"level":"error"}`,
			tags:        []string{"env:prod"},
		})
	}
	e.IngestLog("logs", &logObs{
		source:      "containerd",
		service:     "payments",
		timestampMs: 100_000,
		content:     `{"level":"error"}`,
		tags:        []string{"env:prod"},
	})
	require.Empty(t, e.Advance(104).anomalies)
	for _, ts := range []int64{105_000, 105_100, 105_200, 110_000, 110_100, 110_200} {
		e.IngestLog("logs", &logObs{
			source:      "containerd",
			service:     "checkout",
			timestampMs: ts,
			content:     `{"level":"error"}`,
			tags:        []string{"env:prod"},
		})
	}
	for _, ts := range []int64{105_000, 110_000} {
		e.IngestLog("logs", &logObs{
			source:      "containerd",
			service:     "payments",
			timestampMs: ts,
			content:     `{"level":"error"}`,
			tags:        []string{"env:prod"},
		})
	}
	res := e.Advance(114)
	require.Len(t, e.storage.AllSeries(LogErrorCountExtractorName, observerdef.AggregateAverage), 2)
	require.Len(t, res.anomalies, 1)
	require.Equal(t, LogFailureDetectorName, res.anomalies[0].DetectorAlgorithm())
	require.Equal(t, "checkout", res.anomalies[0].Context.Service)
	require.Equal(t, LogErrorCountExtractorName, res.anomalies[0].Context.Source)
}

func BenchmarkLogErrorCountIngest(b *testing.B) {
	e := newErrorCountTestEngine()
	l := &logObs{source: "datadog-agent", status: "error", tags: []string{"service:api", "container_id:123"}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sec := int64(100 + i/100)
		l.timestampMs = sec * 1000
		e.IngestLog("logs", l)
		if i%100 == 0 {
			e.Advance(sec - 1)
		}
	}
}
