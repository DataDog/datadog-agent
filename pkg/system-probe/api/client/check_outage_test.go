// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build unix

package client

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/system-probe/api/server/testutil"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// TestCheckClientMidLifeOutage covers system-probe restarting under running clients (e.g. its
// own DaemonSet rolling): the outage is reported as ErrNotStartedYet, which checks ignore,
// and the client recovers by itself once the socket is back.
func TestCheckClientMidLifeOutage(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/debug/stats", "/outage/check":
			_, _ = w.Write([]byte(`{"Str": "ok"}`))
		case "/outagefail/check":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	socketPath := testutil.SystemProbeSocketPath(t, "outage")
	server, err := testutil.NewSystemProbeTestServer(handler, socketPath)
	require.NoError(t, err)
	server.Start()

	checker := &startChecker{
		startTime:      time.Now(),
		startupTimeout: time.Hour,
		startedCh:      make(chan struct{}),
		warnLimit:      log.NewLogLimit(notStartedWarnLimitCount, notStartedWarnLimitInterval),
	}
	client := GetCheckClient(WithSocketPath(socketPath))
	client.startupChecker = checker

	resp, err := GetCheck[testData](client, "outage")
	require.NoError(t, err)
	assert.Equal(t, "ok", resp.Str)
	require.True(t, checker.started)

	// An HTTP error from a live system-probe is a real error and keeps the started state.
	_, err = GetCheck[testData](client, "outagefail")
	require.Error(t, err)
	assert.Error(t, IgnoreStartupError(err))
	assert.True(t, checker.started)

	// system-probe goes away: quiet, and the grace period starts over.
	server.Close()
	_, err = GetCheck[testData](client, "outage")
	require.ErrorIs(t, err, ErrNotStartedYet)
	assert.NoError(t, IgnoreStartupError(err))
	assert.False(t, checker.started)

	_, err = GetCheck[testData](client, "outage")
	require.ErrorIs(t, err, ErrNotStartedYet, "still quiet while it is down")

	// system-probe is back on the same socket: the next call recovers without a restart.
	server, err = testutil.NewSystemProbeTestServer(handler, socketPath)
	require.NoError(t, err)
	server.Start()
	t.Cleanup(server.Close)

	resp, err = GetCheck[testData](client, "outage")
	require.NoError(t, err)
	assert.Equal(t, "ok", resp.Str)
	assert.True(t, checker.started)
}

// TestCheckClientOutageLongerThanGracePeriod covers a system-probe that stays down longer than
// check_system_probe_startup_time (e.g. CrashLoopBackOff): dial errors stay ErrNotStartedYet,
// so checks never turn them into one error per run, and the warning goes through the limiter.
func TestCheckClientOutageLongerThanGracePeriod(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/debug/stats", "/outage/check":
			_, _ = w.Write([]byte(`{"Str": "ok"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	socketPath := testutil.SystemProbeSocketPath(t, "longoutage")
	server, err := testutil.NewSystemProbeTestServer(handler, socketPath)
	require.NoError(t, err)
	server.Start()

	checker := &startChecker{
		startTime: time.Now(),
		// Any outage outlasts this grace period.
		startupTimeout: time.Nanosecond,
		startedCh:      make(chan struct{}),
		warnLimit:      log.NewLogLimit(notStartedWarnLimitCount, notStartedWarnLimitInterval),
	}
	client := GetCheckClient(WithSocketPath(socketPath))
	client.startupChecker = checker

	_, err = GetCheck[testData](client, "outage")
	require.NoError(t, err)

	server.Close()
	for range 5 {
		_, err = GetCheck[testData](client, "outage")
		require.ErrorIs(t, err, ErrNotStartedYet)
		require.NoError(t, IgnoreStartupError(err), "checks must not report an error")
	}
	assert.False(t, checker.shouldWarn(), "the outage warnings must have gone through the limiter")

	server, err = testutil.NewSystemProbeTestServer(handler, socketPath)
	require.NoError(t, err)
	server.Start()
	t.Cleanup(server.Close)
	resp, err := GetCheck[testData](client, "outage")
	require.NoError(t, err)
	assert.Equal(t, "ok", resp.Str)
}

// TestNeverStartedSystemProbe keeps the default path unchanged: a system-probe that never
// answered surfaces as a check error after the grace period, unless in split mode, where
// system-probe may be crash-looping in its own pod.
func TestNeverStartedSystemProbe(t *testing.T) {
	newClient := func(splitMode bool) *CheckClient {
		client := GetCheckClient(WithSocketPath(testutil.SystemProbeSocketPath(t, "never")))
		client.startupChecker = &startChecker{
			startTime:      time.Now(),
			startupTimeout: time.Nanosecond,
			startedCh:      make(chan struct{}),
			warnLimit:      log.NewLogLimit(notStartedWarnLimitCount, notStartedWarnLimitInterval),
			splitMode:      splitMode,
		}
		return client
	}

	t.Run("default path errors after the grace period", func(t *testing.T) {
		_, err := GetCheck[testData](newClient(false), "never")
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrNotStartedYet)
		assert.Error(t, IgnoreStartupError(err), "checks report it, as before")
		assert.True(t, isDialError(err))
	})

	t.Run("split mode stays quiet", func(t *testing.T) {
		_, err := GetCheck[testData](newClient(true), "never")
		require.ErrorIs(t, err, ErrNotStartedYet)
		assert.NoError(t, IgnoreStartupError(err))
	})
}

func TestStartCheckerSplitModeFromConfig(t *testing.T) {
	cfg := configmock.New(t)
	assert.False(t, newStartChecker().splitMode, "default: cmd_socket_path unset")
	cfg.SetInTest("cmd_socket_path", "/var/run/datadog-system-probe/ipc/cmd.socket")
	assert.True(t, newStartChecker().splitMode)
}
