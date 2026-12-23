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
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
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
				require.Empty(t, out.Metrics, "non-error logs emit no nonzero error-count metric")
				return
			}
			require.Len(t, out.Metrics, 1)
			require.Equal(t, 1.0, out.Metrics[0].Value)
			require.True(t, out.Metrics[0].Tags.Find(func(tag string) bool { return tag == "service:api" }))
			require.Equal(t, 1, out.Metrics[0].Tags.Len())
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
	var tags []string
	if service != "" {
		tags = []string{"service:" + service}
	}
	return e.storage.GetSeries(LogErrorCountExtractorName, logErrorCountMetric, tags, observerdef.AggregateAverage)
}

func TestLogErrorCountPoolsPatternsAndRecordsHealthyZerosBeforeFirstError(t *testing.T) {
	e := newErrorCountTestEngine()
	// Pattern bucketization remains disabled. Container and pattern changes
	// must not split the error count; non-error logs populate zero-compressed
	// healthy buckets on the same series before the first error arrives.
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
	require.Equal(t, []observerdef.Point{
		{Timestamp: 104, Value: 0},
		{Timestamp: 109, Value: 0},
		{Timestamp: 114, Value: 2},
	}, series.Points)
	meta := e.storage.ListSeries(observerdef.WorkloadSeriesFilter())
	require.Len(t, meta, 1)
}

func TestLogErrorCountZeroCompressedIdleTTLAndServiceIsolation(t *testing.T) {
	e := newErrorCountTestEngine()
	e.IngestLog("logs", &logObs{source: "datadog-agent", timestampMs: 101_000, status: "info", tags: []string{"service:api"}})
	e.IngestLog("logs", &logObs{source: "datadog-agent", timestampMs: 102_000, status: "error", tags: []string{"service:worker"}})
	e.Advance(104)
	// Within IdleTTLSeconds (300s), quiet buckets compress to zeros while services stay active.
	e.Advance(199)
	e.IngestLog("logs", &logObs{source: "datadog-agent", timestampMs: 201_000, status: "error", tags: []string{"service:api"}})
	e.Advance(204)

	apiPoints := errorCountTestSeries(e, "api").Points
	workerPoints := errorCountTestSeries(e, "worker").Points
	require.Len(t, apiPoints, 21) // 104..204 inclusive every 5s
	require.Equal(t, observerdef.Point{Timestamp: 104, Value: 0}, apiPoints[0])
	require.Equal(t, observerdef.Point{Timestamp: 199, Value: 0}, apiPoints[len(apiPoints)-2])
	require.Equal(t, observerdef.Point{Timestamp: 204, Value: 1}, apiPoints[len(apiPoints)-1])

	require.Len(t, workerPoints, 21)
	require.Equal(t, observerdef.Point{Timestamp: 104, Value: 1}, workerPoints[0])
	require.Equal(t, observerdef.Point{Timestamp: 204, Value: 0}, workerPoints[len(workerPoints)-1])

	// Once a service stays quiet past IdleTTLSeconds (300s), it stops emitting zeros.
	// worker's last event was at 102s, so 102+300=402s makes 399s the final completed bucket.
	e.Advance(700)
	workerAfterIdle := errorCountTestSeries(e, "worker").Points
	require.Equal(t, int64(399), workerAfterIdle[len(workerAfterIdle)-1].Timestamp)

	// Completed history must never be rewritten by late errors.
	e.IngestLog("logs", &logObs{source: "datadog-agent", timestampMs: 102_000, status: "error", tags: []string{"service:api"}})
	require.Equal(t, int64(1), e.latePoints.Load())
}

func TestLogErrorCountMetricHeartbeatSharesSeriesWithLogErrors(t *testing.T) {
	e := newErrorCountTestEngine()
	checkoutTags := tagset.CompositeTagsFromSlice([]string{"service:checkout", "env:prod", "pod_name:checkout-abc"})
	// Emit only application metrics for 20 five-second buckets (no logs at all).
	for sec := int64(100); sec < 200; sec += 5 {
		e.IngestMetric("dogstatsd", &metricObs{
			name:       "http.requests",
			host:       "node-1",
			value:      42,
			timestamp:  sec,
			tags:       checkoutTags,
			metricType: metrics.GaugeType,
		})
		// Untagged host metrics must not create an empty-service error-count series.
		e.IngestMetric("system", &metricObs{
			name:       "system.cpu.user",
			host:       "node-1",
			value:      15,
			timestamp:  sec,
			tags:       tagset.CompositeTagsFromSlice([]string{"env:prod"}),
			metricType: metrics.GaugeType,
		})
		e.Advance(sec + 4)
	}
	// Now an error log arrives for the same (host, service) scope without an env: tag.
	e.IngestLog("logs", &logObs{
		source:      "containerd",
		hostname:    "node-1",
		timestampMs: 201_000,
		status:      "error",
		content:     `{"level":"error","msg":"db timeout"}`,
		tags:        []string{"service:checkout", "container_id:xyz"},
	})
	e.Advance(204)

	all := e.storage.AllSeries(LogErrorCountExtractorName, observerdef.AggregateAverage)
	require.Len(t, all, 1, "metric heartbeats and log errors must share one canonical series")
	require.Equal(t, "node-1", all[0].Host)
	require.Len(t, all[0].Points, 21)
	for i := range 20 {
		require.Equal(t, 0.0, all[0].Points[i].Value)
	}
	require.Equal(t, observerdef.Point{Timestamp: 204, Value: 1}, all[0].Points[20])
}

func TestLogErrorCountPendingBoundsAndReset(t *testing.T) {
	e := newErrorCountTestEngine()
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)
	e.onErrorCountCapacityHit = tel.recordErrorCountCapacityHit
	// Non-error heartbeats are bounded to 256 scopes and do not trigger error capacity drops.
	for i := range 300 {
		e.IngestLog("logs", &logObs{source: "datadog-agent", status: "info", timestampMs: 100_000, tags: []string{fmt.Sprintf("service:quiet%d", i)}})
	}
	require.Len(t, e.errorCounts.series, 256)
	for _, state := range e.errorCounts.series {
		require.Empty(t, state.values, "zero heartbeats must not allocate pending nonzero bucket entries")
	}
	tel.flushEngine()
	requireNoObserverMetricFamilies(t, telComp)

	// Actual errors displace quiet zero-only heartbeats so quiet services cannot crowd out failures.
	for i := range 300 {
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
	require.Empty(t, e.errorCountHeartbeats.entries)
	require.False(t, e.errorCountHeartbeats.hasMinBucket)
	require.NoError(t, e.SetExtractors(nil))
	require.Nil(t, e.errorCounts)
	require.NoError(t, e.SetExtractors([]observerdef.LogMetricsExtractor{&LogErrorCountExtractor{}}))
	require.NotNil(t, e.errorCounts)
}

func TestLogErrorCountLateErrorDoesNotEvictHeartbeatScope(t *testing.T) {
	e := newErrorCountTestEngine()
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)
	e.onErrorCountCapacityHit = tel.recordErrorCountCapacityHit

	for i := range errorCountMaxPendingSeries {
		e.IngestLog("logs", &logObs{
			source:      "datadog-agent",
			status:      "info",
			timestampMs: 100_000,
			tags:        []string{fmt.Sprintf("service:quiet%d", i)},
		})
	}
	e.Advance(104)
	require.Len(t, e.errorCounts.series, errorCountMaxPendingSeries)

	beforeKeys := make(map[uint64]struct{}, len(e.errorCounts.series))
	for k := range e.errorCounts.series {
		beforeKeys[k] = struct{}{}
	}

	// Late error for an unseen scope at timestamp <= flushedThrough must be
	// rejected as late without evicting any active zero-only heartbeat scope.
	e.IngestLog("logs", &logObs{
		source:      "datadog-agent",
		status:      "error",
		timestampMs: 100_000,
		tags:        []string{"service:late-unseen"},
	})
	require.Len(t, e.errorCounts.series, errorCountMaxPendingSeries)
	for k := range beforeKeys {
		require.Contains(t, e.errorCounts.series, k, "late rejected error must not evict an active heartbeat scope")
	}
	require.Equal(t, int64(1), e.latePoints.Load())
	tel.flushEngine()
	requireNoObserverMetricFamilies(t, telComp)
}

func TestErrorCountHeartbeatThrottleAmortizesOverflowPruning(t *testing.T) {
	var throttle errorCountHeartbeatThrottle
	const idleTTLBuckets = defaultLogCountIdleTTLSeconds / defaultLogCountBucketSeconds

	for i := range errorCountMaxPendingSeries {
		key := errorCountKey{host: "h1", service: fmt.Sprintf("svc-%d", i)}
		require.True(t, throttle.allow(key, 20))
		throttle.record(key, 20)
	}
	require.True(t, throttle.hasMinBucket)
	require.Equal(t, int64(20), throttle.minBucket)

	// Overflow while all tracked scopes are fresh rejects immediately without scanning.
	overflow := errorCountKey{host: "h1", service: "overflow"}
	require.False(t, throttle.allow(overflow, 20))
	require.False(t, throttle.allow(overflow, 20+idleTTLBuckets))

	// Refresh every active scope to bucket 50; minBucket stays a lower bound (20)
	// until pruneBefore advances past 20, at which point one prune scan raises
	// minBucket to 50 so subsequent overflow checks stay O(1) until bucket 50+idleTTL+1.
	for i := range errorCountMaxPendingSeries {
		key := errorCountKey{host: "h1", service: fmt.Sprintf("svc-%d", i)}
		require.True(t, throttle.allow(key, 50))
		throttle.record(key, 50)
	}
	require.Equal(t, int64(20), throttle.minBucket)
	require.False(t, throttle.allow(overflow, 20+idleTTLBuckets+1))
	require.Equal(t, int64(50), throttle.minBucket)
	require.Len(t, throttle.entries, errorCountMaxPendingSeries)

	// Keep all scopes except svc-0 alive at bucket 100; once svc-0 expires past
	// idle TTL, pruning reclaims its slot and advances minBucket to 100.
	for i := 1; i < errorCountMaxPendingSeries; i++ {
		key := errorCountKey{host: "h1", service: fmt.Sprintf("svc-%d", i)}
		require.True(t, throttle.allow(key, 100))
		throttle.record(key, 100)
	}
	require.True(t, throttle.allow(overflow, 50+idleTTLBuckets+1))
	require.Equal(t, int64(100), throttle.minBucket)
	throttle.record(overflow, 50+idleTTLBuckets+1)
	require.Len(t, throttle.entries, errorCountMaxPendingSeries)

	// Engine overflow heartbeats reject before allocating tags/context keys.
	e := newErrorCountTestEngine()
	for i := range errorCountMaxPendingSeries {
		e.recordErrorCountHeartbeat("h1", fmt.Sprintf("svc-%d", i), 100)
	}
	allocs := testing.AllocsPerRun(50, func() {
		e.recordErrorCountHeartbeat("h1", "overflow", 100)
	})
	require.Zero(t, allocs, "saturated heartbeat throttle must fast-reject overflow scopes without allocating")

	// When an actual error evicts a zero-only scope at the 256 cap, later heartbeats
	// for that evicted scope must stay throttled for the bucket instead of deleting
	// the throttle entry and re-allocating on every observation.
	e2 := newErrorCountTestEngine()
	e2.recordErrorCountHeartbeat("h1", "svc-0", 95)
	for i := 1; i < errorCountMaxPendingSeries; i++ {
		e2.recordErrorCountHeartbeat("h1", fmt.Sprintf("svc-%d", i), 100)
	}
	e2.IngestLog("logs", &logObs{
		source:      "datadog-agent",
		hostname:    "h1",
		status:      "error",
		timestampMs: 100_000,
		tags:        []string{"service:err-0"},
	})
	e2.recordErrorCountHeartbeat("h1", "svc-0", 105)
	evictedAllocs := testing.AllocsPerRun(50, func() {
		e2.recordErrorCountHeartbeat("h1", "svc-0", 105)
	})
	require.Zero(t, evictedAllocs, "capacity-rejected heartbeat must stay throttled for the bucket")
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
			// Check the counted errors directly rather than detector output.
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

func TestLogErrorCountLiveBelowMinSeverityPopulatesZerosWithoutAdmittingLogs(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  reporting:
    events:
      enabled: true
  logs:
    internal:
      enabled: false
    containers:
      min_severity: warn
      max_rate_low_priority: -1
      max_rate_high_priority: -1
  detectors:
    bocpd:
      enabled: false
    log_pattern_extractor:
      enabled: false
    log_metrics_extractor:
      enabled: true
    log_failure:
      enabled: true
`)
	lc := &testLifecycle{}
	provides, err := NewComponent(Requires{Lifecycle: lc, Config: cfg, Telemetry: telemetryimpl.NewMock(t)})
	require.NoError(t, err)
	obs := provides.Comp.(*observerImpl)
	h := obs.GetHandle("logs")

	// Emit INFO logs below min_severity=warn across several 5s buckets, then ERROR logs.
	for sec := int64(100); sec < 120; sec += 5 {
		h.ObserveLog(&logObs{source: "docker", status: "info", content: `{"level":"INFO","msg":"routine request"}`,
			timestampMs: sec * 1000, tags: []string{"service:api"}})
	}
	h.ObserveLog(&logObs{source: "docker", status: "info", content: `{"level":"ERROR","msg":"db write failed"}`,
		timestampMs: 120_000, tags: []string{"service:api"}})
	h.ObserveLog(&logObs{source: "docker", status: "info", content: `{"level":"INFO","msg":"next tick"}`,
		timestampMs: 125_000, tags: []string{"service:api"}})
	require.NoError(t, lc.hooks[0].OnStop(context.Background()))

	series := errorCountTestSeries(obs.engine, "api")
	require.NotNil(t, series)
	require.GreaterOrEqual(t, len(series.Points), 5)
	for i := range 4 {
		require.Equal(t, 0.0, series.Points[i].Value, "dropped INFO logs must populate zero buckets")
	}
	require.Equal(t, 1.0, series.Points[4].Value, "declared ERROR log increments the same series")

	// Dropped INFO logs must never have entered log_metrics_extractor.
	lmeSeries := obs.engine.storage.AllSeries("log_metrics_extractor", observerdef.AggregateAverage)
	require.Empty(t, lmeSeries)
}

func TestDeclaredErrorAdmissionRequiresErrorCountExtraction(t *testing.T) {
	logsCh := make(chan observation, 4)
	filter := &logAdmissionFilter{
		kubelet:    newLogSourceRateState("warn", -1, -1, -1),
		containers: newLogSourceRateState("warn", -1, -1, -1),
	}
	h := &handle{logsCh: logsCh, source: "logs", logFilter: filter}
	observe := func(content string) {
		h.ObserveLog(&logObs{source: "docker", status: "info", content: content, timestampMs: 100_000, tags: []string{"service:api"}})
	}

	observe(`{"level":"error"}`)
	require.Empty(t, logsCh, "without error-count extraction the transport minimum applies unchanged")

	filter.admitDeclaredErrors = true
	observe(`{"level":"info","msg":"error budget healthy"}`)
	observe(`2026-11-16 10:00:00 INFO request served`)
	require.Len(t, logsCh, 1, "dropped non-error logs send at most one throttled liveness heartbeat per 5s bucket")
	hbObs := <-logsCh
	require.Nil(t, hbObs.log, "declared non-error output is not admitted as a full log")
	require.NotNil(t, hbObs.errorHeartbeat)
	require.Equal(t, "api", hbObs.errorHeartbeat.service)

	observe(`2026-11-16 10:00:00.123 ERROR [main] write failed`)
	require.Len(t, logsCh, 1)
	admitted := (<-logsCh).log
	require.NotNil(t, admitted)
	require.Equal(t, "error", admitted.status, "admission and rate limiting use the declared level")
	observe(`{"severity":50,"msg":"write failed"}`)
	require.Len(t, logsCh, 1, "numeric levels under any supported key pass the pre-check")
	require.Equal(t, "error", (<-logsCh).log.status)

	// Throttled below-minimum logs with GetService() set never call Tags().
	view := &tagsCountingLogView{logObs: logObs{
		source:      "docker",
		service:     "checkout",
		status:      "info",
		content:     `2026-11-16 10:00:00 INFO routine request`,
		timestampMs: 100_000,
		tags:        []string{"service:checkout", "env:prod"},
	}}
	for range 5 {
		h.ObserveLog(view)
	}
	require.Len(t, logsCh, 1)
	require.Equal(t, "checkout", (<-logsCh).errorHeartbeat.service)
	require.Zero(t, view.tagsCalls, "below-minimum heartbeat with GetService() must not read Tags()")
}

type tagsCountingLogView struct {
	logObs
	tagsCalls int
}

func (v *tagsCountingLogView) Tags() []string {
	v.tagsCalls++
	return v.logObs.Tags()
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

func TestLogErrorCountHostIsolation(t *testing.T) {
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
	// Canonical (host, service) identity omits observer_source and env so logs
	// and metric heartbeats share one series per host and service.
	require.Len(t, series, 2)
	totals := make(map[string]float64, len(series))
	for _, s := range series {
		require.False(t, s.Tags.Find(func(tag string) bool { return strings.HasPrefix(tag, "env:") }))
		totals[s.Host] = s.Points[0].Value
	}
	require.Equal(t, map[string]float64{
		"host-a": 3,
		"host-b": 1,
	}, totals)
}

func TestLogErrorCountEvictionAndReplayReset(t *testing.T) {
	e := newErrorCountTestEngine()
	e.storage.cfg.InactiveSeriesTTLSeconds = 10
	e.storage.cfg.InactiveSeriesCheckIntervalSeconds = 1
	e.IngestLog("logs", &logObs{source: "datadog-agent", timestampMs: 100_000, status: "error", tags: []string{"service:api"}})
	e.Advance(104)
	require.NotNil(t, errorCountTestSeries(e, "api"))
	// Advance past IdleTTLSeconds + InactiveSeriesTTLSeconds so the idle series evicts.
	e.Advance(450)
	require.Nil(t, errorCountTestSeries(e, "api"))
	require.Empty(t, e.errorCounts.series)
	// Replaying earlier timestamps must not inherit a previous run's watermark.
	require.NoError(t, e.ResetForReplay(nil, nil, nil, []observerdef.LogMetricsExtractor{&LogErrorCountExtractor{}}, StorageConfig{}, BaselineConfig{}))
	e.IngestLog("logs", &logObs{source: "datadog-agent", timestampMs: 100_000, status: "error", tags: []string{"service:api"}})
	e.Advance(104)
	require.Equal(t, []observerdef.Point{{Timestamp: 104, Value: 1}}, errorCountTestSeries(e, "api").Points)
}

func TestLogErrorCountServicePrecedenceAndAnomalyContext(t *testing.T) {
	// GetService takes precedence over service: tags, populates canonical service:
	// tag, and sets MetricContext.Service.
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
	require.True(t, out.Metrics[0].Tags.Find(func(tag string) bool { return tag == "service:checkout" }))
	require.Equal(t, 1, out.Metrics[0].Tags.Len())
	require.False(t, out.Metrics[0].Tags.Find(func(tag string) bool { return tag == "service:legacy" }))
	require.False(t, out.Metrics[0].Tags.Find(func(tag string) bool { return tag == "env:prod" }))

	// Distinct GetService values without service: tags stay isolated and propagate Service onto log_failure anomalies.
	e := newErrorCountTestEngine(NewLogFailureDetector())
	for i := range 35 {
		sec := int64(100 + i*5)
		for _, svc := range []string{"checkout", "payments"} {
			e.IngestLog("logs", &logObs{
				source:      "containerd",
				service:     svc,
				timestampMs: sec * 1000,
				status:      "info",
				content:     `{"level":"info"}`,
				tags:        []string{"env:prod"},
			})
		}
		require.Empty(t, e.Advance(sec+4).anomalies)
	}
	var anomalies []observerdef.Anomaly
	for i := range 15 {
		sec := int64(275 + i*5)
		for range 5 {
			e.IngestLog("logs", &logObs{
				source:      "containerd",
				service:     "checkout",
				timestampMs: sec * 1000,
				content:     `{"level":"error"}`,
				tags:        []string{"env:prod"},
			})
		}
		e.IngestLog("logs", &logObs{
			source:      "containerd",
			service:     "payments",
			timestampMs: sec * 1000,
			status:      "info",
			content:     `{"level":"info"}`,
			tags:        []string{"env:prod"},
		})
		anomalies = append(anomalies, e.Advance(sec+4).anomalies...)
	}
	require.Len(t, e.storage.AllSeries(LogErrorCountExtractorName, observerdef.AggregateAverage), 2)
	require.Len(t, anomalies, 1)
	require.Equal(t, "log_failure:scanmw", anomalies[0].DetectorName)
	require.Equal(t, "scanmw", anomalies[0].DetectorAlgorithm())
	require.Equal(t, "checkout", anomalies[0].Context.Service)
	require.Equal(t, LogErrorCountExtractorName, anomalies[0].Context.Source)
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
