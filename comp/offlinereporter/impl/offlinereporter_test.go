// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build test

package offlinereporterimpl

import (
	"context"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	config "github.com/DataDog/datadog-agent/comp/core/config"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	offlinereporter "github.com/DataDog/datadog-agent/comp/offlinereporter/def"
)

const testRunPath = "/run"

var testFilePath = filepath.Join(testRunPath, AgentHeartbeatFile)

type gaugeCall struct {
	name  string
	value float64
	tags  []string
	rate  float64
}

// fakeSender records Gauge calls.
type fakeSender struct {
	mu    sync.Mutex
	calls []gaugeCall
}

func (s *fakeSender) Gauge(name string, value float64, tags []string, rate float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, gaugeCall{name, value, tags, rate})
	return nil
}

func (s *fakeSender) Calls() []gaugeCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]gaugeCall(nil), s.calls...)
}

// fakeLifecycle collects the hooks NewComponent appends, so a test can start
// and stop the component without fx.
type fakeLifecycle struct {
	hooks []compdef.Hook
}

func (l *fakeLifecycle) Append(h compdef.Hook) { l.hooks = append(l.hooks, h) }

type testEnv struct {
	fs       afero.Fs
	clk      *clock.Mock
	sender   *fakeSender
	lc       *fakeLifecycle
	reporter offlinereporter.Component
}

type testOpts struct {
	enabled  bool
	interval string
	params   Params
	sender   offlinereporter.Sender
}

func newTestEnv(t *testing.T, opts testOpts) *testEnv {
	t.Helper()
	if opts.interval == "" {
		opts.interval = "5s"
	}
	env := &testEnv{
		fs:     opts.params.Fs,
		clk:    clock.NewMock(),
		sender: &fakeSender{},
		lc:     &fakeLifecycle{},
	}
	if env.fs == nil {
		env.fs = afero.NewMemMapFs()
	}
	params := opts.params
	params.Fs = env.fs
	params.Clk = env.clk
	cfg := config.NewMockWithOverrides(t, map[string]interface{}{
		"telemetry.offlinereporter.enabled":            opts.enabled,
		"telemetry.offlinereporter.heartbeat_interval": opts.interval,
		"run_path": testRunPath,
	})
	provides, err := NewComponent(Requires{
		Lifecycle: env.lc,
		Config:    cfg,
		Log:       logmock.New(t),
		Params:    params,
		Sender:    opts.sender,
	})
	require.NoError(t, err)
	env.reporter = provides.Comp
	return env
}

// start runs the OnStart hooks and stops the component at the end of the test.
func (e *testEnv) start(t *testing.T) {
	t.Helper()
	for _, h := range e.lc.hooks {
		require.NoError(t, h.OnStart(context.Background()))
	}
	t.Cleanup(func() { e.stop(t) })
}

// stop runs the OnStop hooks, once.
func (e *testEnv) stop(t *testing.T) {
	t.Helper()
	for _, h := range e.lc.hooks {
		require.NoError(t, h.OnStop(context.Background()))
	}
	e.lc.hooks = nil
}

func writeHeartbeat(t *testing.T, fs afero.Fs, path string, ts time.Time) {
	t.Helper()
	require.NoError(t, afero.WriteFile(fs, path, []byte(strconv.FormatInt(ts.Unix(), 10)), 0600))
}

func readHeartbeat(t *testing.T, fs afero.Fs, path string) int64 {
	t.Helper()
	data, err := afero.ReadFile(fs, path)
	require.NoError(t, err)
	secs, err := strconv.ParseInt(string(data), 10, 64)
	require.NoError(t, err)
	return secs
}

// TestFirstRun verifies that both send methods are no-ops when no previous
// heartbeat file exists.
func TestFirstRun(t *testing.T) {
	inProcess := &fakeSender{}
	env := newTestEnv(t, testOpts{enabled: true, sender: inProcess})
	env.start(t)

	env.reporter.SendOfflineDuration("test.offline", nil)
	env.reporter.ReportOfflineDuration(env.sender, "test.offline", nil)
	env.clk.Add(ResendInterval * (ResendCount + 1))

	assert.Empty(t, inProcess.Calls())
	assert.Empty(t, env.sender.Calls())
}

// TestSendOfflineDuration verifies SendOfflineDuration sends a gauge equal to
// the seconds since the previous heartbeat, once, through the in-process
// sender.
func TestSendOfflineDuration(t *testing.T) {
	inProcess := &fakeSender{}
	env := newTestEnv(t, testOpts{enabled: true, sender: inProcess})
	writeHeartbeat(t, env.fs, testFilePath, env.clk.Now().Add(-10*time.Second))
	env.start(t)

	env.reporter.SendOfflineDuration("test.offline", []string{"env:test"})

	assert.Equal(t, []gaugeCall{{"test.offline", 10, []string{"env:test"}, 1}}, inProcess.Calls())
}

// TestSendOfflineDuration_NoInProcessSender verifies SendOfflineDuration is a
// no-op in a process without an in-process sender (the trace agent).
func TestSendOfflineDuration_NoInProcessSender(t *testing.T) {
	env := newTestEnv(t, testOpts{enabled: true})
	writeHeartbeat(t, env.fs, testFilePath, env.clk.Now().Add(-10*time.Second))
	env.start(t)

	assert.NotPanics(t, func() { env.reporter.SendOfflineDuration("test.offline", nil) })
}

// TestCorruptFile verifies that a corrupt heartbeat file is treated as a first run.
func TestCorruptFile(t *testing.T) {
	env := newTestEnv(t, testOpts{enabled: true})
	require.NoError(t, afero.WriteFile(env.fs, testFilePath, []byte("not-a-timestamp"), 0600))
	env.start(t)

	env.reporter.ReportOfflineDuration(env.sender, "test.offline", nil)

	assert.Empty(t, env.sender.Calls(), "corrupt file should be treated as first run")
}

// TestOnStart_WritesFile verifies the heartbeat file is written synchronously
// in the OnStart hook.
func TestOnStart_WritesFile(t *testing.T) {
	env := newTestEnv(t, testOpts{enabled: true})
	env.start(t)

	assert.Equal(t, env.clk.Now().Unix(), readHeartbeat(t, env.fs, testFilePath))
}

// TestHeartbeatInterval verifies the heartbeat file is rewritten every
// heartbeat_interval, and no longer once the component stops.
func TestHeartbeatInterval(t *testing.T) {
	env := newTestEnv(t, testOpts{enabled: true, interval: "5s"})
	start := env.clk.Now()
	env.start(t)

	for i := 1; i <= 3; i++ {
		env.clk.Add(5 * time.Second)
		want := start.Add(time.Duration(i) * 5 * time.Second).Unix()
		require.Eventually(t, func() bool {
			// The loop may be mid-write, so tolerate an unreadable file here.
			data, err := afero.ReadFile(env.fs, testFilePath)
			return err == nil && string(data) == strconv.FormatInt(want, 10)
		}, time.Second, time.Millisecond, "heartbeat %d", i)
	}

	env.stop(t)
	stoppedAt := readHeartbeat(t, env.fs, testFilePath)
	env.clk.Add(time.Minute)
	assert.Equal(t, stoppedAt, readHeartbeat(t, env.fs, testFilePath), "no heartbeat after stop")
}

// TestReportOfflineDuration_Resends verifies the re-send schedule: one send
// right away, then one per ResendInterval, ResendCount times, all with the
// value measured at the first send, and nothing after that.
func TestReportOfflineDuration_Resends(t *testing.T) {
	env := newTestEnv(t, testOpts{enabled: true})
	writeHeartbeat(t, env.fs, testFilePath, env.clk.Now().Add(-42*time.Second))
	env.start(t)

	env.reporter.ReportOfflineDuration(env.sender, "trace.offline", []string{"a:b"})
	want := gaugeCall{"trace.offline", 42, []string{"a:b"}, 1}
	require.Equal(t, []gaugeCall{want}, env.sender.Calls(), "first send is synchronous")

	for i := 2; i <= ResendCount+1; i++ {
		env.clk.Add(ResendInterval)
		require.Eventually(t, func() bool { return len(env.sender.Calls()) == i }, time.Second, time.Millisecond, "send %d", i)
	}
	for _, c := range env.sender.Calls() {
		assert.Equal(t, want, c, "every re-send carries the first value")
	}

	env.clk.Add(10 * ResendInterval)
	time.Sleep(20 * time.Millisecond)
	assert.Len(t, env.sender.Calls(), ResendCount+1, "no send after the window")
}

// TestReportOfflineDuration_StopsOnShutdown verifies the re-sends stop when
// the component stops, and that a report after stop sends nothing.
func TestReportOfflineDuration_StopsOnShutdown(t *testing.T) {
	env := newTestEnv(t, testOpts{enabled: true})
	writeHeartbeat(t, env.fs, testFilePath, env.clk.Now().Add(-10*time.Second))
	env.start(t)

	env.reporter.ReportOfflineDuration(env.sender, "trace.offline", nil)
	env.clk.Add(ResendInterval)
	require.Eventually(t, func() bool { return len(env.sender.Calls()) == 2 }, time.Second, time.Millisecond)

	env.stop(t) // waits for the re-send goroutine to exit
	env.clk.Add(ResendInterval * ResendCount)
	env.reporter.ReportOfflineDuration(env.sender, "trace.offline", nil)
	assert.Len(t, env.sender.Calls(), 2)
}

// TestFileName verifies the trace agent's Params use their own heartbeat file
// and leave the core agent's alone.
func TestFileName(t *testing.T) {
	fs := afero.NewMemMapFs()
	agentFile := filepath.Join(testRunPath, AgentHeartbeatFile)
	traceFile := filepath.Join(testRunPath, TraceAgentHeartbeatFile)

	params := NewTraceAgentParams()
	params.Fs = fs
	env := newTestEnv(t, testOpts{enabled: true, params: params})
	writeHeartbeat(t, fs, agentFile, env.clk.Now().Add(-time.Hour))
	writeHeartbeat(t, fs, traceFile, env.clk.Now().Add(-7*time.Second))
	env.start(t)

	env.reporter.ReportOfflineDuration(env.sender, "trace.offline", nil)

	require.NotEmpty(t, env.sender.Calls())
	assert.Equal(t, 7.0, env.sender.Calls()[0].value, "duration comes from the trace agent's file")
	assert.Equal(t, env.clk.Now().Unix(), readHeartbeat(t, fs, traceFile))
	assert.Equal(t, env.clk.Now().Add(-time.Hour).Unix(), readHeartbeat(t, fs, agentFile), "core agent file untouched")
}

// TestDisabled verifies that when telemetry.offlinereporter.enabled=false,
// no hook is registered and nothing is sent even when a previous heartbeat
// file exists.
func TestDisabled(t *testing.T) {
	inProcess := &fakeSender{}
	env := newTestEnv(t, testOpts{enabled: false, sender: inProcess})
	writeHeartbeat(t, env.fs, testFilePath, env.clk.Now().Add(-10*time.Second))
	assert.Empty(t, env.lc.hooks)
	env.start(t)

	env.reporter.SendOfflineDuration("test.offline", nil)
	env.reporter.ReportOfflineDuration(env.sender, "test.offline", nil)

	assert.Empty(t, inProcess.Calls())
	assert.Empty(t, env.sender.Calls())
}

// TestNegativeInterval verifies that a non-positive heartbeat_interval
// disables the reporter even when it is enabled.
func TestNegativeInterval(t *testing.T) {
	env := newTestEnv(t, testOpts{enabled: true, interval: "-1s"})
	assert.Empty(t, env.lc.hooks)
	env.start(t)

	exists, err := afero.Exists(env.fs, testFilePath)
	require.NoError(t, err)
	assert.False(t, exists, "heartbeat file should not be written when interval is negative")
}
