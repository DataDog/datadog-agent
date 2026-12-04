// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package tracer

import (
	"context"
	"errors"
	"sync"
	"time"

	telemetryComp "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const ebpfConntrackerModuleName = "network_tracer__ebpf_conntracker"

// States of the eBPF conntracker's initial conntrack dump, which backfills the
// NAT translations of the connections that existed before its probes attached.
const (
	// backfillRunning is used while the dump runs in the background
	backfillRunning = "running"
	// backfillComplete is used once the dump walked every conntrack table
	backfillComplete = "complete"
	// backfillIncomplete is used when the dump stopped before walking every
	// conntrack table: it timed out, or the conntracker was closed first
	backfillIncomplete = "incomplete"
	// backfillFailed is used when the dump returned an error
	backfillFailed = "failed"
)

var conntrackBackfillTelemetry = struct {
	total   telemetryComp.Counter
	running telemetryComp.Gauge
}{
	telemetryimpl.GetCompatComponent().NewCounter(ebpfConntrackerModuleName, "init_backfill_total", []string{"result"}, "Counter measuring the result of the eBPF conntracker's background initial conntrack dump, tagged by result: complete (every conntrack table was dumped), incomplete (the dump timed out or the conntracker was closed before it finished) or failed (the dump returned an error)"),
	telemetryimpl.GetCompatComponent().NewGauge(ebpfConntrackerModuleName, "init_backfill_running", []string{}, "Gauge set to 1 while the eBPF conntracker's background initial conntrack dump runs, 0 otherwise"),
}

// conntrackBackfillStatus is a snapshot of the initial dump's state, reported
// in the network tracer's stats.
type conntrackBackfillStatus struct {
	// Async is true when the dump runs in the background, false when startup
	// waited for it
	Async bool `json:"async"`
	// State is one of backfillRunning, backfillComplete, backfillIncomplete
	// or backfillFailed
	State string `json:"state"`
	// Reason explains an incomplete or failed dump
	Reason string `json:"reason,omitempty"`
	// Timeout is the deadline of a background dump
	Timeout string `json:"timeout,omitempty"`
	// StartedAt is when the dump started
	StartedAt time.Time `json:"started_at,omitzero"`
	// Duration is how long the dump ran, or has been running
	Duration string `json:"duration,omitempty"`
}

// conntrackBackfill runs the eBPF conntracker's initial conntrack dump in the
// background, under its own deadline, and tracks its outcome. Connections
// created after the conntracker's probes attached are captured by its insert
// hook, so the dump only backfills the ones that already existed; until it
// finishes, those lack their NAT translation.
type conntrackBackfill struct {
	timeout time.Duration
	cancel  context.CancelFunc
	done    chan struct{}

	mu     sync.Mutex
	state  string
	reason string
	start  time.Time
	end    time.Time
}

// startConntrackBackfill runs dump in a goroutine with a context that expires
// after timeout, then calls onExit whatever the outcome, before the state is
// reported, so a finished state implies onExit has returned. The goroutine
// exits once dump returns: dump must return promptly once its context is done.
func startConntrackBackfill(timeout time.Duration, dump func(context.Context) error, onExit func()) *conntrackBackfill {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	b := &conntrackBackfill{
		timeout: timeout,
		cancel:  cancel,
		done:    make(chan struct{}),
		state:   backfillRunning,
		start:   time.Now(),
	}

	conntrackBackfillTelemetry.running.Set(1)
	log.Infof("starting the ebpf conntracker's initial conntrack dump in the background, with a timeout of %s", timeout)
	go func() {
		defer close(b.done)
		defer cancel()

		err := dump(ctx)
		if onExit != nil {
			onExit()
		}
		b.finish(ctx, err)
	}()
	return b
}

// finish records the dump's outcome, reports it and logs it: a timed-out or
// failed dump is logged at WARN so missing NAT translations can be traced to it.
func (b *conntrackBackfill) finish(ctx context.Context, err error) {
	b.mu.Lock()
	b.end = time.Now()
	elapsed := b.end.Sub(b.start)
	switch {
	case err == nil:
		b.state = backfillComplete
		log.Infof("ebpf conntracker initial conntrack dump completed in %s", elapsed)
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		b.state = backfillIncomplete
		b.reason = "timed out after " + b.timeout.String()
		log.Warnf("ebpf conntracker initial conntrack dump timed out after %s: connections that existed before system-probe started and were not dumped yet have no NAT translation. Raise network_config.conntrack_init_async_timeout to give the dump more time", b.timeout)
	case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
		// the conntracker was closed: system-probe is stopping, not a failure
		b.state = backfillIncomplete
		b.reason = "stopped before completion"
		log.Infof("ebpf conntracker initial conntrack dump stopped after %s, before it completed", elapsed)
	default:
		b.state = backfillFailed
		b.reason = err.Error()
		log.Warnf("ebpf conntracker initial conntrack dump failed after %s: %s. Connections that existed before system-probe started may have no NAT translation", elapsed, err)
	}
	state := b.state
	b.mu.Unlock()

	conntrackBackfillTelemetry.running.Set(0)
	conntrackBackfillTelemetry.total.Inc(state)
}

// Stop cancels the dump if it is still running and waits for its goroutine,
// including onExit, to return. It can be called more than once.
func (b *conntrackBackfill) Stop() {
	b.cancel()
	<-b.done
}

// Done is closed once the dump's goroutine has returned.
func (b *conntrackBackfill) Done() <-chan struct{} {
	return b.done
}

// Status returns a snapshot of the dump's state.
func (b *conntrackBackfill) Status() conntrackBackfillStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	end := b.end
	if end.IsZero() {
		end = time.Now()
	}
	return conntrackBackfillStatus{
		Async:     true,
		State:     b.state,
		Reason:    b.reason,
		Timeout:   b.timeout.String(),
		StartedAt: b.start,
		Duration:  end.Sub(b.start).Round(time.Millisecond).String(),
	}
}
