// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package connection

import (
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network"
)

// TestTracerHold is a measurement helper, not a test: with TRACER_HOLD=<duration> it loads one tracer
// configuration and polls it like system-probe does until the duration elapses or the file
// TRACER_HOLD_STOP exists. It writes TRACER_HOLD_READY once the tracer has started, so a driver
// script can start its workload, and logs the poll timings at the end.
//
//   - TRACER_HOLD_ARM: kprobe, fentry (default), fentry-sc (PARITY_SC_SENT / PARITY_SC_RECV apply) or sk
//   - TRACER_HOLD_POLL: poll interval (default 30s, system-probe's default check interval)
func TestTracerHold(t *testing.T) {
	hold, err := time.ParseDuration(os.Getenv("TRACER_HOLD"))
	if err != nil {
		t.Skip("set TRACER_HOLD=<duration> to run")
	}
	poll := 30 * time.Second
	if v := os.Getenv("TRACER_HOLD_POLL"); v != "" {
		poll, err = time.ParseDuration(v)
		require.NoError(t, err)
	}
	var arm parityArm
	switch os.Getenv("TRACER_HOLD_ARM") {
	case "kprobe":
		arm = kprobeArm
	case "", "fentry":
		arm = fentryArm
	case "fentry-sc":
		arm = socketCountersArm()
	case "sk":
		arm = parityArm{label: "sk", sk: true}
	default:
		t.Fatalf("unknown TRACER_HOLD_ARM %q", os.Getenv("TRACER_HOLD_ARM"))
	}

	p := startParityTracer(t, arm)
	if f := os.Getenv("TRACER_HOLD_READY"); f != "" {
		require.NoError(t, os.WriteFile(f, []byte(strconv.Itoa(os.Getpid())), 0o644))
	}

	stop := os.Getenv("TRACER_HOLD_STOP")
	var durations []time.Duration
	var conns []int
	end := time.Now().Add(hold)
	next := time.Now().Add(poll)
	all := func(*network.ConnectionStats) bool { return true }
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for time.Now().Before(end) {
		if stop != "" {
			if _, err := os.Stat(stop); err == nil {
				break
			}
		}
		if time.Now().Before(next) {
			<-tick.C
			continue
		}
		next = next.Add(poll)
		buf := network.NewConnectionBuffer(1024, 1024)
		start := time.Now()
		require.NoError(t, p.tr.GetConnections(buf, all))
		durations = append(durations, time.Since(start))
		conns = append(conns, len(buf.Connections()))
		p.mu.Lock()
		p.closed = p.closed[:0]
		p.mu.Unlock()
	}

	if len(durations) == 0 {
		t.Logf("hold %s: no polls", arm.label)
		return
	}
	sorted := slices.Clone(durations)
	slices.Sort(sorted)
	t.Logf("hold %s: polls=%d poll_ms_median=%.3f poll_ms_max=%.3f conns_last=%d conns_max=%d",
		arm.label, len(durations), float64(sorted[len(sorted)/2].Microseconds())/1000,
		float64(sorted[len(sorted)-1].Microseconds())/1000, conns[len(conns)-1], slices.Max(conns))
}
