// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/logsfilter"
	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/servicefilter"
	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	recorderdef "github.com/DataDog/datadog-agent/comp/anomalydetection/recorder/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type precheckOnlyLogView struct {
	source string
	status string
}

func (l *precheckOnlyLogView) GetSource() string          { return l.source }
func (*precheckOnlyLogView) GetService() string           { panic("service must not be read") }
func (l *precheckOnlyLogView) GetStatus() string          { return l.status }
func (*precheckOnlyLogView) Tags() []string               { panic("tags must not be read") }
func (*precheckOnlyLogView) GetContent() string           { panic("content must not be read") }
func (*precheckOnlyLogView) GetHostname() string          { panic("hostname must not be read") }
func (*precheckOnlyLogView) GetTimestampUnixMilli() int64 { panic("timestamp must not be read") }

type sourceOnlyPrecheckLogView struct {
	source string
}

func (l *sourceOnlyPrecheckLogView) GetSource() string          { return l.source }
func (*sourceOnlyPrecheckLogView) GetService() string           { panic("service must not be read") }
func (*sourceOnlyPrecheckLogView) GetStatus() string            { panic("status must not be read") }
func (*sourceOnlyPrecheckLogView) Tags() []string               { panic("tags must not be read") }
func (*sourceOnlyPrecheckLogView) GetContent() string           { panic("content must not be read") }
func (*sourceOnlyPrecheckLogView) GetHostname() string          { panic("hostname must not be read") }
func (*sourceOnlyPrecheckLogView) GetTimestampUnixMilli() int64 { panic("timestamp must not be read") }

func TestLogHandoffRejectsSourceOnlyAndMinSeverityBeforeSnapshot(t *testing.T) {
	rules, err := logsfilter.NewRules([]logsfilter.ProcessingRule{
		{Name: "drop_containerd", Type: "exclude_at_match", Source: "containerd"},
	})
	require.NoError(t, err)

	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)
	filter := &logAdmissionFilter{
		rules:      rules,
		containers: newLogSourceRateState("warn", -1, -1, -1),
	}

	ch := make(chan observation, 1)
	h := &handle{logsCh: ch, source: "logs", telemetry: tel, logFilter: filter}
	h.initTelemetryHandles()

	// Conclusive source-only exclusion rejects before reading status, tags, or content.
	h.ObserveLog(&sourceOnlyPrecheckLogView{source: "containerd"})
	assert.Empty(t, ch)
	tel.flush()
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryFilteredLogs, nil).GetCounter().GetValue())

	// Below min_severity rejects before reading tags or content.
	h.ObserveLog(&precheckOnlyLogView{source: "docker", status: "info"})
	assert.Empty(t, ch)
	tel.flush()
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryFilteredLogs, nil).GetCounter().GetValue())
}

func TestLogHandoffSnapshotsReusableLogFieldsAndRetainsImmutableTags(t *testing.T) {
	rules, err := logsfilter.NewRules([]logsfilter.ProcessingRule{
		{Name: "keep_prod_api", Type: "include_at_match", Tags: []string{"env:prod", "service:api"}},
		{Name: "drop_all", Type: "exclude_at_match"},
	})
	require.NoError(t, err)

	filter := &logAdmissionFilter{
		rules:      rules,
		containers: newLogSourceRateState("info", -1, -1, -1),
	}

	ch := make(chan observation, 1)
	h := &handle{logsCh: ch, source: "logs", logFilter: filter}

	callerTags := []string{"zeta:1", "service:api", "alpha:2", "env:prod"}
	sample := &logObs{
		source:      "nginx",
		service:     "api",
		content:     "GET /health 200",
		status:      "info",
		tags:        callerTags,
		hostname:    "host-a",
		timestampMs: 0,
	}

	before := time.Now()
	h.ObserveLog(sample)
	after := time.Now()

	// Replace the caller's fields; tags remain shared and immutable.
	sample.source = "mutated-source"
	sample.service = "mutated-service"
	sample.content = "mutated-content"
	sample.status = "debug"
	sample.hostname = "host-b"
	sample.tags = []string{"service:other"}

	queued := <-ch
	require.NotNil(t, queued.log)
	assert.Equal(t, "nginx", queued.log.GetSource())
	assert.Equal(t, "api", queued.log.GetService())
	assert.Equal(t, "containers", queued.log.logSource)
	assert.Equal(t, "GET /health 200", queued.log.GetContent())
	assert.Equal(t, "info", queued.log.GetStatus())
	assert.Equal(t, "host-a", queued.log.GetHostname())
	assert.Equal(t, []string{"zeta:1", "service:api", "alpha:2", "env:prod"}, queued.log.Tags())
	require.Same(t, &callerTags[0], &queued.log.tags[0])
	assert.GreaterOrEqual(t, queued.log.GetTimestampUnixMilli(), before.UnixMilli())
	assert.LessOrEqual(t, queued.log.GetTimestampUnixMilli(), after.UnixMilli())

	admitted, reason := filter.admit(queued.log)
	assert.True(t, admitted)
	assert.Empty(t, reason)
	assert.Equal(t, []string{"zeta:1", "service:api", "alpha:2", "env:prod"}, queued.log.Tags())
	assert.Equal(t, callerTags, queued.log.Tags())
}

func TestLogHandoffRetainsNilAndEmptyTags(t *testing.T) {
	for _, tags := range [][]string{nil, {}} {
		ch := make(chan observation, 1)
		h := &handle{logsCh: ch, source: "logs"}
		h.ObserveLog(&logObs{
			source: "nginx", content: "GET /health 200", status: "info",
			tags: tags, hostname: "host-a", timestampMs: 1,
		})

		queued := <-ch
		require.NotNil(t, queued.log)
		assert.Empty(t, queued.log.Tags())
		if tags == nil {
			assert.Nil(t, queued.log.tags)
		} else {
			assert.NotNil(t, queued.log.tags)
		}
	}
}

func TestLogAdmissionExcludedLogsDoNotChargeRateBudgetAndUseAdmissionTime(t *testing.T) {
	rules, err := logsfilter.NewRules([]logsfilter.ProcessingRule{
		{Name: "keep_prod", Type: "include_at_match", Tags: []string{"env:prod"}},
		{Name: "drop_containerd", Type: "exclude_at_match", Source: "containerd"},
	})
	require.NoError(t, err)

	filter := &logAdmissionFilter{
		rules:      rules,
		containers: newLogSourceRateState("info", 0.1, 0.1, 0.1), // 1 per 10s window per tier
		kubelet:    newLogSourceRateState("info", 0.1, 0.1, 0.1),
	}

	t0 := time.Unix(1_700_000_000, 0)

	// Excluded by deferred tag rule: must not consume the 1-log container high-tier budget.
	admitted, reason := filter.admit(&logObs{
		source:        "containerd",
		logSource:     "containers",
		status:        "error",
		tags:          []string{"env:dev"},
		admissionTime: t0,
	})
	assert.False(t, admitted)
	assert.Equal(t, "filtered", reason)

	// Admitted prod container error consumes the single container high-tier slot at t0.
	admitted, reason = filter.admit(&logObs{
		source:        "containerd",
		logSource:     "containers",
		status:        "error",
		tags:          []string{"env:prod"},
		admissionTime: t0.Add(time.Second),
	})
	assert.True(t, admitted)
	assert.Empty(t, reason)

	// Second prod container error in the same 10s window is rate-limited.
	admitted, reason = filter.admit(&logObs{
		source:        "containerd",
		logSource:     "containers",
		status:        "error",
		tags:          []string{"env:prod"},
		admissionTime: t0.Add(2 * time.Second),
	})
	assert.False(t, admitted)
	assert.Equal(t, "high", reason)

	// Kubelet has an independent rate budget.
	admitted, reason = filter.admit(&logObs{
		source:        "kubelet",
		logSource:     "kubelet",
		status:        "error",
		tags:          []string{"source:kubelet", "env:prod"},
		admissionTime: t0.Add(2 * time.Second),
	})
	assert.True(t, admitted)
	assert.Empty(t, reason)

	// Container log admitted 10s after the first admitted log opens the next window based on admissionTime.
	admitted, reason = filter.admit(&logObs{
		source:        "containerd",
		logSource:     "containers",
		status:        "error",
		tags:          []string{"env:prod"},
		admissionTime: t0.Add(time.Second + logsfilter.RateWindowDuration),
	})
	assert.True(t, admitted)
	assert.Empty(t, reason)
}

type capturingLogRecorder struct {
	recorded []recorderdef.LogData
}

func (r *capturingLogRecorder) GetHandle(inner observerdef.HandleFunc) observerdef.HandleFunc {
	return inner
}

func (r *capturingLogRecorder) RecordLog(source string, msg observerdef.LogView) {
	r.recorded = append(r.recorded, recorderdef.LogData{
		Source:      source,
		TimestampMs: msg.GetTimestampUnixMilli(),
		Content:     []byte(msg.GetContent()),
		Status:      msg.GetStatus(),
		Hostname:    msg.GetHostname(),
		Tags:        copyTags(msg.Tags()),
	})
}

func TestLogHandoffBackpressureDropsWithoutRecordingOrRateCharge(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)
	tel.initLogsInFlight()

	filter := &logAdmissionFilter{
		rules:      &logsfilter.Rules{},
		containers: newLogSourceRateState("warn", 0.1, 0.1, 0.1), // 1 per 10s window
	}

	ch := make(chan observation, 1)
	ch <- observation{} // Fill channel
	h := &handle{logsCh: ch, source: "logs", telemetry: tel, logFilter: filter}
	h.initTelemetryHandles()

	h.ObserveLog(&logObs{
		source:      "containerd",
		content:     "dropped on full queue",
		status:      "error",
		tags:        []string{"env:prod"},
		timestampMs: 1_000_000,
	})

	assert.Equal(t, int64(1), h.dropCount.Load())
	tel.flush()
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryObservationsDropped, map[string]string{"kind": "logs", "source": "containers"}).GetCounter().GetValue())
	assert.Equal(t, 0.0, observerMetric(t, telComp, telemetryLogsInFlightCount, map[string]string{"log_source": "containers"}).GetGauge().GetValue())

	// Rate window was not charged by the queue-dropped log.
	admitted, _ := filter.admit(&logObs{
		source:        "containerd",
		logSource:     "containers",
		status:        "error",
		tags:          []string{"env:prod"},
		admissionTime: time.Now(),
	})
	assert.True(t, admitted)
}

func TestObserverFilteredAsyncLogRecordingAndShutdownFlush(t *testing.T) {
	for _, recordingOnly := range []bool{false, true} {
		t.Run(map[bool]string{false: "analysis_and_recording", true: "recording_only"}[recordingOnly], func(t *testing.T) {
			cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  recording:
    enabled: true
    only: `+map[bool]string{false: "false", true: "true"}[recordingOnly]+`
    output_dir: ""
  reporting:
    events:
      enabled: true
  logs:
    internal:
      enabled: false
    containers:
      min_severity: warn
      max_rate_high_priority: 0.1
    processing_rules:
      - type: include_at_match
        name: keep_nginx_prod
        source: nginx
        tags: ["env:prod"]
      - type: exclude_at_match
        name: drop_containerd
        source: containerd
      - type: exclude_at_match
        name: drop_dev
        tags: ["env:dev"]
`)
			lc := &testLifecycle{}
			rec := &capturingLogRecorder{}
			telComp := telemetryimpl.NewMock(t)

			provides, err := NewComponent(Requires{
				Lifecycle: lc,
				Config:    cfg,
				Telemetry: telComp,
				Recorder:  option.New[recorderdef.Component](rec),
			})
			require.NoError(t, err)
			obs := provides.Comp.(*observerImpl)
			t.Cleanup(func() { close(obs.metricsCh); close(obs.logsCh) })

			h := obs.GetHandle("logs")
			// 1. Source-only excluded (precheck).
			h.ObserveLog(&logObs{source: "containerd", content: "dropped-source", status: "error", tags: []string{"env:prod"}, timestampMs: 1_000})
			// 2. Tag-dependent excluded (deferred).
			h.ObserveLog(&logObs{source: "docker", content: "dropped-tag", status: "error", tags: []string{"env:dev"}, timestampMs: 2_000})
			// 3. Below min_severity=warn.
			h.ObserveLog(&logObs{source: "nginx", content: "dropped-severity", status: "info", tags: []string{"env:prod"}, timestampMs: 3_000})
			// 4. Admitted (first high-priority log in 10s window).
			h.ObserveLog(&logObs{source: "nginx", content: "admitted-1", status: "error", tags: []string{"service:web", "env:prod"}, timestampMs: 4_000})
			// 5. Rate-limited (second high-priority log in same 10s window at 0.1/s).
			h.ObserveLog(&logObs{source: "nginx", content: "dropped-rate", status: "error", tags: []string{"service:web", "env:prod"}, timestampMs: 5_000})

			require.Len(t, lc.hooks, 1)
			require.NoError(t, lc.hooks[0].OnStop(t.Context()))

			require.Len(t, rec.recorded, 1)
			assert.Equal(t, "logs", rec.recorded[0].Source)
			assert.Equal(t, []byte("admitted-1"), rec.recorded[0].Content)
			assert.Equal(t, []string{"service:web", "env:prod"}, rec.recorded[0].Tags)
			assert.Equal(t, 2.0, observerMetric(t, telComp, telemetryFilteredLogs, nil).GetCounter().GetValue())
			assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryLogsInputRateLimiterDropped, map[string]string{"source": "containers", "priority": "high"}).GetCounter().GetValue())
			assert.Equal(t, 0.0, observerMetric(t, telComp, telemetryLogsInFlightCount, map[string]string{"log_source": "containers"}).GetGauge().GetValue())
		})
	}
}

func TestObserverFlushCtxHonorsExpiredContext(t *testing.T) {
	obs := &observerImpl{
		metricsCh: make(chan observation),
		logsCh:    make(chan observation), // unbuffered and no consumer running
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, obs.flushCtx(ctx), context.Canceled)
}

func TestObserverFlushCtxCancellationAfterMetricBarrier(t *testing.T) {
	obs := &observerImpl{
		metricsCh: make(chan observation),
		logsCh:    make(chan observation),
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- obs.flushCtx(ctx) }()
	metricBarrier := <-obs.metricsCh
	close(metricBarrier.flush)
	// With no log consumer, cancellation must interrupt the second enqueue.
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestObserverFlushCtxCancellationWaitingForLogBarrier(t *testing.T) {
	obs := &observerImpl{
		metricsCh: make(chan observation),
		logsCh:    make(chan observation),
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- obs.flushCtx(ctx) }()
	metricBarrier := <-obs.metricsCh
	logBarrier := <-obs.logsCh
	close(metricBarrier.flush)
	// The metric acknowledgement alone must not complete the flush.
	select {
	case err := <-done:
		t.Fatalf("flush completed before the log barrier was acknowledged: %v", err)
	default:
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	// A cancelled caller does not prevent the worker acknowledging later.
	close(logBarrier.flush)
}

type servicePrecheckLogView struct {
	service   string
	tags      []string
	tagsCalls int
}

func (*servicePrecheckLogView) GetSource() string    { panic("source must not be read") }
func (l *servicePrecheckLogView) GetService() string { return l.service }
func (*servicePrecheckLogView) GetStatus() string    { panic("status must not be read") }
func (l *servicePrecheckLogView) Tags() []string {
	l.tagsCalls++
	return l.tags
}
func (*servicePrecheckLogView) GetContent() string           { panic("content must not be read") }
func (*servicePrecheckLogView) GetHostname() string          { panic("hostname must not be read") }
func (*servicePrecheckLogView) GetTimestampUnixMilli() int64 { panic("timestamp must not be read") }

type countingTagsLogView struct {
	source    string
	service   string
	status    string
	tags      []string
	content   string
	tagsCalls int
}

func (l *countingTagsLogView) GetSource() string  { return l.source }
func (l *countingTagsLogView) GetService() string { return l.service }
func (l *countingTagsLogView) GetStatus() string  { return l.status }
func (l *countingTagsLogView) Tags() []string {
	l.tagsCalls++
	return l.tags
}
func (l *countingTagsLogView) GetContent() string           { return l.content }
func (l *countingTagsLogView) GetHostname() string          { return "host-1" }
func (l *countingTagsLogView) GetTimestampUnixMilli() int64 { return 1234 }

func TestLogHandoffServiceFilter(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)
	filter := &logAdmissionFilter{
		containers: newLogSourceRateState("trace", -1, -1, -1),
	}
	filter.setServiceFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))

	ch := make(chan observation, 2)
	h := &handle{logsCh: ch, source: "logs", telemetry: tel, logFilter: filter}

	// Disallowed non-empty GetService rejects before reading any other LogView fields.
	h.ObserveLog(&servicePrecheckLogView{service: "billing", tags: []string{"service:api"}})
	assert.Empty(t, ch)
	tel.flush()
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryFilteredLogs, nil).GetCounter().GetValue())

	// Empty GetService falls back to Tags; disallowed or missing service tag rejects lazily.
	disallowedTagsView := &servicePrecheckLogView{tags: []string{"service:worker"}}
	h.ObserveLog(disallowedTagsView)
	assert.Empty(t, ch)
	assert.Equal(t, 1, disallowedTagsView.tagsCalls)
	tel.flush()
	assert.Equal(t, 2.0, observerMetric(t, telComp, telemetryFilteredLogs, nil).GetCounter().GetValue())

	missingTagsView := &servicePrecheckLogView{tags: []string{"env:prod"}}
	h.ObserveLog(missingTagsView)
	assert.Empty(t, ch)
	assert.Equal(t, 1, missingTagsView.tagsCalls)
	tel.flush()
	assert.Equal(t, 3.0, observerMetric(t, telComp, telemetryFilteredLogs, nil).GetCounter().GetValue())

	// Empty GetService with allowed service tag enqueues and reads Tags only once even when logSource == "".
	allowedTagsView := &countingTagsLogView{
		source:  "custom",
		status:  "info",
		tags:    []string{"env:prod", "service:api"},
		content: "ok",
	}
	h.ObserveLog(allowedTagsView)
	require.Len(t, ch, 1)
	assert.Equal(t, 1, allowedTagsView.tagsCalls)
	queued := <-ch
	assert.Equal(t, []string{"env:prod", "service:api"}, queued.log.tags)

	// Allowed non-empty GetService enqueues without reading Tags during filter check.
	allowedServiceView := &countingTagsLogView{
		source:  "docker",
		service: "api",
		status:  "info",
		tags:    []string{"env:prod"},
		content: "ok",
	}
	h.ObserveLog(allowedServiceView)
	require.Len(t, ch, 1)
	assert.Equal(t, 1, allowedServiceView.tagsCalls)
	<-ch

	// Rejected log does not trigger channel-drop telemetry when logsCh is full.
	fullCh := make(chan observation, 1)
	fullCh <- observation{}
	fullHandle := &handle{logsCh: fullCh, source: "logs", telemetry: tel, logFilter: filter}
	fullHandle.ObserveLog(&servicePrecheckLogView{service: "billing"})
	assert.Zero(t, fullHandle.dropCount.Load())
}

func TestLogHandoffServiceBlockAllAndBlocklist(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)
	filter := &logAdmissionFilter{
		containers: newLogSourceRateState("trace", -1, -1, -1),
	}
	ch := make(chan observation, 4)
	h := &handle{logsCh: ch, source: "logs", telemetry: tel, logFilter: filter}

	// Block-all rejects before reading GetService or Tags.
	filter.setServiceFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, nil))
	h.ObserveLog(&sourceOnlyPrecheckLogView{source: "docker"})
	assert.Empty(t, ch)
	tel.flush()
	assert.Equal(t, 1.0, observerMetric(t, telComp, telemetryFilteredLogs, nil).GetCounter().GetValue())

	// PolicyAllow blocklist rejects listed service and tag, allows others and untagged logs.
	filter.setServiceFilter(servicefilter.NewFilter(servicefilter.PolicyAllow, servicefilter.UntaggedInherit, []string{"load-gen"}))
	h.ObserveLog(&servicePrecheckLogView{service: "load-gen", tags: []string{"service:other"}})
	assert.Empty(t, ch)
	tel.flush()
	assert.Equal(t, 2.0, observerMetric(t, telComp, telemetryFilteredLogs, nil).GetCounter().GetValue())

	blockedByTag := &servicePrecheckLogView{tags: []string{"service:load-gen"}}
	h.ObserveLog(blockedByTag)
	assert.Empty(t, ch)
	assert.Equal(t, 1, blockedByTag.tagsCalls)
	tel.flush()
	assert.Equal(t, 3.0, observerMetric(t, telComp, telemetryFilteredLogs, nil).GetCounter().GetValue())

	h.ObserveLog(&countingTagsLogView{source: "docker", service: "checkout", status: "info", content: "ok"})
	h.ObserveLog(&countingTagsLogView{source: "agent_logs", status: "info", tags: []string{"source:agent_logs"}, content: "ok"})
	assert.Len(t, ch, 2)
	<-ch
	<-ch

	// PolicyBlock with UntaggedAllow admits untagged logs and blocks unlisted services.
	filter.setServiceFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedAllow, []string{"api"}))
	h.ObserveLog(&countingTagsLogView{source: "docker", status: "info", tags: []string{"env:prod"}, content: "ok"})
	assert.Len(t, ch, 1)
	<-ch
	h.ObserveLog(&servicePrecheckLogView{service: "other"})
	assert.Empty(t, ch)
	tel.flush()
	assert.Equal(t, 4.0, observerMetric(t, telComp, telemetryFilteredLogs, nil).GetCounter().GetValue())
}

func TestReplayLogIngestionAppliesServiceFilter(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
logs_config:
  experimental_adaptive_sampling:
    smart_severity_profiles:
      enabled: true
anomaly_detection:
  ingest:
    default_service_policy: block
    allowed_services:
      - checkout
`)
	telComp := telemetryimpl.NewMock(t)
	lc := &testLifecycle{}
	provides, err := NewComponent(Requires{
		Config:    cfg,
		Telemetry: telComp,
		Recorder:  option.None[recorderdef.Component](),
		Lifecycle: lc,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, v := range slices.Backward(lc.hooks) {
			if v.OnStop != nil {
				_ = v.OnStop(context.Background())
			}
		}
	})
	obs := provides.Comp.(*observerImpl)

	obs.IngestLogForReplay("docker", &countingTagsLogView{source: "docker", service: "billing", status: "error", content: "drop"})
	obs.IngestLogAndAdvance("docker", &countingTagsLogView{source: "docker", service: "billing", status: "error", content: "drop"})
	assert.Equal(t, 2.0, observerMetric(t, telComp, telemetryFilteredLogs, nil).GetCounter().GetValue())

	obs.IngestLogForReplay("docker", &countingTagsLogView{source: "docker", service: "checkout", status: "error", content: "accept"})
	assert.Greater(t, observerMetric(t, telComp, telemetryLogsAcceptedBytes, map[string]string{"source": "containers"}).GetCounter().GetValue(), 0.0)
}

func TestLogHandoffDefersAdmissionTimeWhenTimestampPresent(t *testing.T) {
	rules, err := logsfilter.NewRules(nil)
	require.NoError(t, err)

	filter := &logAdmissionFilter{
		rules:      rules,
		containers: newLogSourceRateState("warn", 0.1, 0.1, 0.1),
	}

	ch := make(chan observation, 2)
	h := &handle{logsCh: ch, source: "logs", logFilter: filter}

	h.ObserveLog(&logObs{
		source:      "nginx",
		content:     "first",
		status:      "error",
		timestampMs: 1_700_000_000_000,
	})
	h.ObserveLog(&logObs{
		source:      "nginx",
		content:     "second",
		status:      "error",
		timestampMs: 1_700_000_001_000,
	})

	first := <-ch
	require.NotNil(t, first.log)
	assert.True(t, first.log.admissionTime.IsZero())

	second := <-ch
	require.NotNil(t, second.log)
	assert.True(t, second.log.admissionTime.IsZero())

	admitted, reason := filter.admit(first.log)
	assert.True(t, admitted)
	assert.Empty(t, reason)

	admitted, reason = filter.admit(second.log)
	assert.False(t, admitted)
	assert.Equal(t, "high", reason)
}
