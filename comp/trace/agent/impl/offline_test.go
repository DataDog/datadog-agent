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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/trace/teststatsd"
)

func TestNewOfflineReporter(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("run_path", "/run/dd")
	assert.Nil(t, newOfflineReporter(&teststatsd.Client{}), "disabled by default")

	cfg.SetInTest("telemetry.offlinereporter.enabled", true)
	r := newOfflineReporter(&teststatsd.Client{})
	require.NotNil(t, r)
	assert.Equal(t, filepath.Join("/run/dd", "trace_agent_heartbeat"), r.path)
	assert.Equal(t, 5*time.Second, r.heartbeatInterval)
	assert.Equal(t, time.Minute, r.resendInterval*time.Duration(r.resendCount), "re-sent for 1 minute")
	assert.Equal(t, 5*time.Second, r.resendInterval)
}

func runOfflineReporter(t *testing.T, path string) *teststatsd.Client {
	statsd := &teststatsd.Client{}
	r := &offlineReporter{
		path:              path,
		heartbeatInterval: time.Hour, // only the first write, done before the first send
		resendInterval:    time.Millisecond,
		resendCount:       3,
		statsd:            statsd,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return statsd
}

func gaugeCalls(statsd *teststatsd.Client) []teststatsd.MetricsArgs {
	if g, ok := statsd.GetGaugeSummaries()[offlineDurationMetric]; ok {
		return g.Calls
	}
	return nil
}

func TestOfflineReporter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace_agent_heartbeat")
	previous := time.Now().Add(-30 * time.Second).Unix()
	require.NoError(t, os.WriteFile(path, []byte(strconv.FormatInt(previous, 10)), 0600))

	statsd := runOfflineReporter(t, path)

	// Sent once, then resendCount more times, with the same value.
	require.Eventually(t, func() bool { return len(gaugeCalls(statsd)) == 4 }, 5*time.Second, time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	calls := gaugeCalls(statsd)
	require.Len(t, calls, 4, "no send after the window")
	assert.InDelta(t, 30, calls[0].Value, 2)
	for _, c := range calls {
		assert.Equal(t, calls[0].Value, c.Value)
	}

	// The heartbeat now holds this run's time.
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	ts, err := strconv.ParseInt(string(data), 10, 64)
	require.NoError(t, err)
	assert.Greater(t, ts, previous)
}

func TestOfflineReporterFirstRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace_agent_heartbeat")

	statsd := runOfflineReporter(t, path)

	require.Eventually(t, func() bool {
		_, err := os.Stat(path)
		return err == nil
	}, 5*time.Second, time.Millisecond, "heartbeat written")
	assert.Empty(t, gaugeCalls(statsd), "nothing to report on the first run")
}
