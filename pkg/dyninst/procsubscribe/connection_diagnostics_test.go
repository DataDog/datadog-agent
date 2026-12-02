// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package procsubscribe

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/stretchr/testify/require"

	tracermetadata "github.com/DataDog/datadog-agent/pkg/discovery/tracermetadata/model"
	"github.com/DataDog/datadog-agent/pkg/dyninst/process"
	"github.com/DataDog/datadog-agent/pkg/dyninst/procsubscribe/procscan"
)

func TestConnectionDiagnosticsAreBoundedAcrossFailures(t *testing.T) {
	clk := clock.NewMock()
	s := &Subscriber{clk: clk}
	start := clk.Now()
	for i, err := range []error{errors.New("Agent absent"), errors.New("authentication denied"), errors.New("RC disabled")} {
		s.warnConnectionError(err)
		require.Equal(t, start, s.lastConnectionWarning, "failure %d must share the warning budget", i)
		// Mock time advances; no connection or kernel is involved.
		clk.Add(time.Minute)
	}
	clk.Add(2 * time.Minute)
	s.warnConnectionError(errors.New("still unavailable"))
	require.Equal(t, clk.Now(), s.lastConnectionWarning)
}

func TestDisconnectedSubscriberDoesNotQueueProcessChurn(t *testing.T) {
	s := &Subscriber{clk: clock.NewMock()}
	s.mu.state = makeSubscriberState()
	s.mu.callback = func(process.ProcessesUpdate) {}
	l := (*lockedSubscriber)(s)
	add := func(pid uint32, removed []procscan.ProcessID) {
		l.mu.state.onScanUpdate([]procscan.DiscoveredProcess{{
			PID:            pid,
			TracerMetadata: tracermetadata.TracerMetadata{RuntimeID: fmt.Sprintf("runtime-%d", pid)},
		}}, removed, s.clk.Now(), l)
	}
	add(1, nil)
	l.mu.state.onStreamEstablished(l)
	require.Len(t, l.mu.pendingRequests, 1)
	entry := l.mu.state.tracked["runtime-1"]
	entry.symdbEnabled = true

	l.mu.state.onStreamDisconnected(l)
	require.Empty(t, l.mu.pendingRequests)
	require.Same(t, entry, l.mu.state.tracked["runtime-1"], "disconnect must retain the last RC state")
	require.True(t, entry.symdbEnabled)
	for pid := uint32(2); pid <= 100; pid++ {
		add(pid, []procscan.ProcessID{procscan.ProcessID(pid - 1)})
		require.Empty(t, l.mu.pendingRequests, "offline churn must not accumulate TRACK/UNTRACK requests")
		require.Len(t, l.mu.state.tracked, 1)
	}
	l.mu.state.onStreamEstablished(l)
	require.Len(t, l.mu.pendingRequests, 1)
	require.Equal(t, "runtime-100", l.mu.pendingRequests[0].RuntimeId)
}
