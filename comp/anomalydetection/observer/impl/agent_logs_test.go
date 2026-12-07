// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/logsfilter"
	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	pkglog "github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/log/observer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type captureHandle struct {
	mu   sync.Mutex
	logs []observerdef.LogView
}

func (h *captureHandle) ObserveMetric(_ observerdef.MetricView, _ uint64) {}
func (h *captureHandle) ObserveLog(msg observerdef.LogView) {
	// Copy tags so the captured view remains valid after the callback returns.
	tags := make([]string, len(msg.Tags()))
	copy(tags, msg.Tags())
	h.mu.Lock()
	defer h.mu.Unlock()
	h.logs = append(h.logs, &agentLogView{
		content:     msg.GetContent(),
		status:      msg.GetStatus(),
		tags:        tags,
		hostname:    msg.GetHostname(),
		timestampMs: msg.GetTimestampUnixMilli(),
	})
}

func (h *captureHandle) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.logs)
}

func (h *captureHandle) snapshot() []observerdef.LogView {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]observerdef.LogView, len(h.logs))
	copy(out, h.logs)
	return out
}

type blockingHandle struct {
	started     chan struct{}
	release     chan struct{}
	startOnce   sync.Once
	releaseOnce sync.Once
	observed    atomic.Int64
}

func newBlockingHandle() *blockingHandle {
	return &blockingHandle{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (h *blockingHandle) ObserveMetric(_ observerdef.MetricView, _ uint64) {}
func (h *blockingHandle) ObserveLog(_ observerdef.LogView) {
	h.startOnce.Do(func() { close(h.started) })
	<-h.release
	h.observed.Add(1)
}

func (h *blockingHandle) unblock() {
	h.releaseOnce.Do(func() { close(h.release) })
}

func TestInstallAgentLogTap(t *testing.T) {
	h := &captureHandle{}
	// -1 = unlimited for all priorities, no min_severity → forward everything including trace
	tap := installAgentLogTap(h, "", nil)
	t.Cleanup(tap.stop)

	simulateLogEmit(pkglog.InfoLvl, "test info message")
	simulateLogEmit(pkglog.WarnLvl, "test warn message")
	simulateLogEmit(pkglog.DebugLvl, "test debug message")
	tap.stop()

	require.Len(t, h.logs, 3)

	// Verify info log
	msg := h.logs[0]
	assert.Equal(t, "info", msg.GetStatus())
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(msg.GetContent()), &payload))
	assert.Equal(t, "test info message", payload["msg"])
	assert.True(t, containsAgentLogTag(msg.Tags(), "source:datadog-agent"))
	assert.True(t, containsAgentLogTag(msg.Tags(), "level:info"))

	// Verify warn log
	assert.Equal(t, "warn", h.logs[1].GetStatus())

	// Verify debug log
	assert.Equal(t, "debug", h.logs[2].GetStatus())
}

func TestInstallAgentLogTapTraceTreatedLikeDebug(t *testing.T) {
	h := &captureHandle{}
	// min_severity="" → no filtering; trace falls into the low-priority bucket (same as debug).
	tap := installAgentLogTap(h, "", nil)
	t.Cleanup(tap.stop)

	simulateLogEmit(pkglog.TraceLvl, "trace message")
	simulateLogEmit(pkglog.DebugLvl, "debug message")
	simulateLogEmit(pkglog.InfoLvl, "info message")
	tap.stop()

	require.Len(t, h.logs, 3, "trace, debug, and info must all be forwarded when min_severity is empty")
	assert.Equal(t, "trace", h.logs[0].GetStatus())
	assert.Equal(t, "debug", h.logs[1].GetStatus())
	assert.Equal(t, "info", h.logs[2].GetStatus())
}

func TestInstallAgentLogTapTraceFilteredByMinSeverity(t *testing.T) {
	h := &captureHandle{}
	// min_severity="warn" (default) → trace and debug are filtered before rate-limiting.
	tap := installAgentLogTap(h, "warn", nil)
	t.Cleanup(tap.stop)

	simulateLogEmit(pkglog.TraceLvl, "trace message")
	simulateLogEmit(pkglog.DebugLvl, "debug message")
	simulateLogEmit(pkglog.WarnLvl, "warn message")
	tap.stop()

	assert.Len(t, h.logs, 1, "only warn should be forwarded with min_severity=warn")
	assert.Equal(t, "warn", h.logs[0].GetStatus())
}

func TestInstallAgentLogTapDebugMinSeverity(t *testing.T) {
	h := &captureHandle{}
	// min_severity="debug" → trace is filtered out, debug and above pass.
	tap := installAgentLogTap(h, "debug", nil)
	t.Cleanup(tap.stop)

	simulateLogEmit(pkglog.TraceLvl, "trace message")
	simulateLogEmit(pkglog.DebugLvl, "debug message")
	simulateLogEmit(pkglog.InfoLvl, "info message")
	tap.stop()

	require.Len(t, h.logs, 2, "debug and info should pass; trace should be filtered")
	assert.Equal(t, "debug", h.logs[0].GetStatus())
	assert.Equal(t, "info", h.logs[1].GetStatus())
}

func TestInstallAgentLogTapSeverityFilterDoesNotTriggerOnDropped(t *testing.T) {
	h := &captureHandle{}
	tap := installAgentLogTap(h, "error", nil)
	t.Cleanup(tap.stop)

	simulateLogEmit(pkglog.TraceLvl, "trace")
	simulateLogEmit(pkglog.DebugLvl, "debug")
	simulateLogEmit(pkglog.InfoLvl, "info")
	simulateLogEmit(pkglog.WarnLvl, "warn")
	tap.stop()

	assert.Empty(t, h.logs, "no logs should be forwarded below min_severity=error")
}

func TestInstallAgentLogTapErrorMinSeverity(t *testing.T) {
	h := &captureHandle{}
	// min_severity="error" → only error/critical pass; warn is filtered out.
	tap := installAgentLogTap(h, "error", nil)
	t.Cleanup(tap.stop)

	simulateLogEmit(pkglog.WarnLvl, "warn message")
	simulateLogEmit(pkglog.ErrorLvl, "error message")
	simulateLogEmit(pkglog.CriticalLvl, "critical message")
	tap.stop()

	require.Len(t, h.logs, 2, "only error and critical should pass min_severity=error")
	assert.Equal(t, "error", h.logs[0].GetStatus())
	assert.Equal(t, "critical", h.logs[1].GetStatus())
}

func TestInstallAgentLogTapDropsAnomalyDetectionLogsWithoutRateCharge(t *testing.T) {
	h := &captureHandle{}
	tap := installAgentLogTap(h, "", nil)
	t.Cleanup(tap.stop)

	simulateLogEmit(pkglog.InfoLvl, "[anomalydetection] observer configured")
	simulateLogEmit(pkglog.InfoLvl, "ordinary agent log")
	tap.stop()

	require.Len(t, h.logs, 1)
	assert.Contains(t, h.logs[0].GetContent(), "ordinary agent log")
}

func TestInstallAgentLogTapNilRulesAllowsAll(t *testing.T) {
	h := &captureHandle{}
	tap := installAgentLogTap(h, "", nil)
	t.Cleanup(tap.stop)

	simulateLogEmit(pkglog.InfoLvl, "info")
	simulateLogEmit(pkglog.WarnLvl, "warn")
	tap.stop()

	require.Len(t, h.logs, 2, "nil rules should allow all logs")
}

func TestAgentLogTapDoesNotBlockWhenWorkerAndQueueAreFull(t *testing.T) {
	h := newBlockingHandle()
	var queueDropped atomic.Uint64
	tap := installAgentLogTapWithQueueSize(
		h,
		"",
		func(count uint64) { queueDropped.Add(count) },
		1,
	)
	t.Cleanup(func() {
		h.unblock()
		tap.stop()
	})

	// The worker takes the first log and blocks in ObserveLog. The second log
	// fills the one-entry tap queue, so the third must be dropped immediately.
	simulateLogEmit(pkglog.InfoLvl, "worker blocked")
	select {
	case <-h.started:
	case <-time.After(time.Second):
		t.Fatal("agent-log worker did not begin processing")
	}
	simulateLogEmit(pkglog.InfoLvl, "queue full")

	callbackReturned := make(chan struct{})
	go func() {
		simulateLogEmit(pkglog.InfoLvl, "must not block")
		close(callbackReturned)
	}()
	select {
	case <-callbackReturned:
	case <-time.After(time.Second):
		t.Fatal("agent-log callback blocked on a full queue")
	}

	h.unblock()
	tap.stop()
	assert.Equal(t, int64(2), h.observed.Load(), "accepted logs should drain during shutdown")
	assert.Equal(t, uint64(1), queueDropped.Load(), "the full queue should drop exactly one log")
}

func TestAgentLogTapLogLevelsMatchPriorityBuckets(t *testing.T) {
	tests := []struct {
		name     string
		level    pkglog.LogLevel
		priority logsfilter.PriorityBucket
	}{
		{"trace", pkglog.TraceLvl, logsfilter.TracePriority},
		{"debug", pkglog.DebugLvl, logsfilter.DebugPriority},
		{"info", pkglog.InfoLvl, logsfilter.InfoPriority},
		{"warn", pkglog.WarnLvl, logsfilter.WarnPriority},
		{"error", pkglog.ErrorLvl, logsfilter.ErrorPriority},
		{"critical", pkglog.CriticalLvl, logsfilter.CriticalPriority},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.priority, logsfilter.PriorityBucket(test.level))
		})
	}
}

func TestAgentLogTapConcurrentEnqueueAndStop(t *testing.T) {
	const (
		iterations = 25
		producers  = 8
		emits      = 100
	)

	for range iterations {
		tap := installAgentLogTapWithQueueSize(
			&captureHandle{},
			"",
			nil,
			1,
		)

		start := make(chan struct{})
		var producersDone sync.WaitGroup
		producersDone.Add(producers)
		for range producers {
			go func() {
				defer producersDone.Done()
				<-start
				for range emits {
					tap.enqueue(pkglog.InfoLvl, "concurrent shutdown")
				}
			}()
		}

		stopDone := make(chan struct{})
		go func() {
			<-start
			tap.stop()
			close(stopDone)
		}()

		close(start)
		producersDone.Wait()
		select {
		case <-stopDone:
		case <-time.After(time.Second):
			t.Fatal("agent-log tap shutdown deadlocked with concurrent producers")
		}
	}
}

func BenchmarkAgentLogTapEnqueueFullQueue(b *testing.B) {
	tap := &agentLogTap{
		minBucket: logsfilter.TracePriority - 1,
		queue:     make(chan queuedAgentLog, 1),
	}
	tap.queue <- queuedAgentLog{}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		tap.enqueue(pkglog.InfoLvl, "benchmark")
	}
}

// RateWindow unit tests live in comp/anomalydetection/internal/logsfilter/logsfilter_test.go.

// simulateLogEmit calls the registered LogObserver directly, simulating what
// maybeObserve does inside pkg/util/log at every emit site.
func simulateLogEmit(level pkglog.LogLevel, message string) {
	observer.SimulateLogEmit(level, message) //nolint:staticcheck
}

func containsAgentLogTag(tags []string, tag string) bool {
	for _, t := range tags {
		if strings.EqualFold(t, tag) {
			return true
		}
	}
	return false
}

func TestAgentLogTapSuppression(t *testing.T) {
	capHandle := &captureHandle{}
	var queueDrops atomic.Uint64
	tap := installAgentLogTapWithQueueSize(capHandle, "info", func(count uint64) {
		queueDrops.Add(count)
	}, 4)
	defer tap.stop()

	tap.setSuppressed(true)
	for range 10 {
		simulateLogEmit(pkglog.ErrorLvl, "suppressed message")
	}

	tap.setSuppressed(false)
	simulateLogEmit(pkglog.ErrorLvl, "active message")

	require.Eventually(t, func() bool {
		return capHandle.count() == 1
	}, 2*time.Second, 10*time.Millisecond)

	logs := capHandle.snapshot()
	require.Len(t, logs, 1)
	assert.Contains(t, logs[0].GetContent(), "active message")
	assert.Zero(t, queueDrops.Load())
}
