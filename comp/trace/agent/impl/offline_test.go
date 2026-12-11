// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agentimpl

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/trace/teststatsd"
)

func TestNewOfflineReporter(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("run_path", "/run/dd")
	assert.Nil(t, newOfflineReporter(cfg, &teststatsd.Client{}), "disabled by default")

	cfg.SetInTest("telemetry.offlinereporter.enabled", true)
	r := newOfflineReporter(cfg, &teststatsd.Client{})
	require.NotNil(t, r)
	assert.Equal(t, filepath.Join("/run/dd", "trace_agent_heartbeat"), r.path)
	assert.Equal(t, 5*time.Second, r.heartbeatInterval)
	assert.Equal(t, time.Minute, r.resendInterval*time.Duration(r.resendCount), "re-sent for 1 minute")
	assert.Equal(t, 5*time.Second, r.resendInterval)
}

// startOfflineReporter runs a reporter with the production intervals. Call it
// inside a synctest bubble, where time only advances when every goroutine
// is blocked, so the schedule can be checked exactly.
func startOfflineReporter(path string) (statsd *teststatsd.Client, stop func()) {
	statsd = &teststatsd.Client{}
	r := &offlineReporter{
		path:              path,
		heartbeatInterval: 5 * time.Second,
		resendInterval:    5 * time.Second,
		resendCount:       12,
		statsd:            statsd,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.run(ctx); close(done) }()
	return statsd, func() { cancel(); <-done }
}

func gaugeCalls(statsd *teststatsd.Client) []teststatsd.MetricsArgs {
	if g, ok := statsd.GetGaugeSummaries()[offlineDurationMetric]; ok {
		return g.Calls
	}
	return nil
}

func readHeartbeatFile(t *testing.T, path string) time.Time {
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	secs, err := strconv.ParseInt(string(data), 10, 64)
	require.NoError(t, err)
	return time.Unix(secs, 0)
}

func TestOfflineReporter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace_agent_heartbeat")
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		previous := start.Add(-30 * time.Second)
		require.NoError(t, os.WriteFile(path, []byte(strconv.FormatInt(previous.Unix(), 10)), 0600))

		statsd, stop := startOfflineReporter(path)
		synctest.Wait()
		require.Len(t, gaugeCalls(statsd), 1, "sent right away")
		assert.Equal(t, 30.0, gaugeCalls(statsd)[0].Value)
		assert.Equal(t, start, readHeartbeatFile(t, path), "heartbeat written right away")

		// The heartbeat is refreshed every interval.
		time.Sleep(5 * time.Second)
		synctest.Wait()
		assert.Equal(t, start.Add(5*time.Second), readHeartbeatFile(t, path))

		// 12 re-sends over the next minute, all with the first value, then none.
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		calls := gaugeCalls(statsd)
		require.Len(t, calls, 13)
		for _, c := range calls {
			assert.Equal(t, 30.0, c.Value)
		}
		assert.Equal(t, start.Add(125*time.Second), readHeartbeatFile(t, path))

		// After stop, the heartbeat is no longer written.
		stop()
		stoppedAt := readHeartbeatFile(t, path)
		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Equal(t, stoppedAt, readHeartbeatFile(t, path))
	})
}

func TestOfflineReporterFirstRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace_agent_heartbeat")
	synctest.Test(t, func(t *testing.T) {
		statsd, stop := startOfflineReporter(path)
		defer stop()
		synctest.Wait()
		assert.Equal(t, time.Now(), readHeartbeatFile(t, path), "heartbeat written")

		time.Sleep(2 * time.Minute)
		synctest.Wait()
		assert.Empty(t, gaugeCalls(statsd), "nothing to report on the first run")
	})
}
