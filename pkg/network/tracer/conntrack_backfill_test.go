// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package tracer

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/process/util"
)

// blockingDump returns a dump that blocks until its context is done, like a
// dump of a conntrack table too large to finish in time, and reports through
// started when it begins.
func blockingDump(started chan<- struct{}) func(context.Context) error {
	return func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
}

func TestConntrackBackfillStopDuringDump(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		var exited atomic.Bool
		b := startConntrackBackfill(time.Hour, blockingDump(started), func() { exited.Store(true) })

		// the dump runs in the background: start returned while it blocks
		<-started
		synctest.Wait()
		status := b.Status()
		assert.True(t, status.Async)
		assert.Equal(t, backfillRunning, status.State)
		assert.Equal(t, time.Hour.String(), status.Timeout)
		assert.False(t, exited.Load(), "onExit must not run before the dump returns")

		// Stop cancels the dump and waits for its goroutine, onExit included
		b.Stop()
		select {
		case <-b.Done():
		default:
			t.Fatal("Stop returned before the dump goroutine exited")
		}
		assert.True(t, exited.Load(), "onExit must run when the dump is cancelled")

		status = b.Status()
		assert.Equal(t, backfillIncomplete, status.State)
		assert.Equal(t, "stopped before completion", status.Reason)

		// Stop is idempotent
		b.Stop()
	})
}

func TestConntrackBackfillTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		var exited atomic.Bool
		b := startConntrackBackfill(5*time.Minute, blockingDump(started), func() { exited.Store(true) })
		<-started

		time.Sleep(5*time.Minute - time.Second)
		synctest.Wait()
		assert.Equal(t, backfillRunning, b.Status().State, "the dump must run until its own deadline")

		time.Sleep(2 * time.Second)
		<-b.Done()
		assert.True(t, exited.Load(), "onExit must run when the dump times out")
		status := b.Status()
		assert.Equal(t, backfillIncomplete, status.State)
		assert.Equal(t, "timed out after 5m0s", status.Reason)
		assert.Equal(t, (5 * time.Minute).String(), status.Duration)
		b.Stop()
	})
}

func TestConntrackBackfillOutcome(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		state  string
		reason string
	}{
		{name: "complete", err: nil, state: backfillComplete},
		{name: "failed", err: errors.New("netlink socket closed"), state: backfillFailed, reason: "netlink socket closed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var exited atomic.Bool
				b := startConntrackBackfill(time.Minute, func(context.Context) error {
					time.Sleep(time.Second)
					return tt.err
				}, func() { exited.Store(true) })
				<-b.Done()
				require.True(t, exited.Load())
				status := b.Status()
				assert.Equal(t, tt.state, status.State)
				assert.Equal(t, tt.reason, status.Reason)
				assert.Equal(t, time.Second.String(), status.Duration)
				b.Stop()
			})
		})
	}
}

// TestConntrackBackfillAbortAfterDeadline checks that a dump which reports an
// error of its own after its deadline expired (the consumer reports the
// interrupted dump as aborted) counts as a timeout, not a failure.
func TestConntrackBackfillAbortAfterDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := startConntrackBackfill(time.Minute, func(ctx context.Context) error {
			<-ctx.Done()
			return errors.New("conntrack dump aborted")
		}, nil)
		<-b.Done()
		status := b.Status()
		assert.Equal(t, backfillIncomplete, status.State)
		assert.Equal(t, "timed out after 1m0s", status.Reason)
	})
}

func TestBackfillDeletesRecordsUntilStopped(t *testing.T) {
	d := newBackfillDeletes(2)
	c1 := network.ConnectionTuple{Source: util.AddressFromString("10.0.0.1"), Dest: util.AddressFromString("10.0.0.2"), SPort: 1, DPort: 80, Type: network.TCP, Family: network.AFINET, NetNS: 1, Pid: 42, Direction: network.OUTGOING}
	c2 := c1
	c2.SPort = 2
	c3 := c1
	c3.SPort = 3

	d.record(&c1)
	// the same conntrack entry seen from another pid or direction is recorded once
	same := c1
	same.Pid = 7
	same.Direction = network.INCOMING
	d.record(&same)
	d.record(&c2)
	// over the limit
	d.record(&c3)

	keys, dropped := d.stop()
	assert.Equal(t, 1, dropped)
	want1, want2 := c1, c2
	want1.Pid, want1.Direction = 0, 0
	want2.Pid, want2.Direction = 0, 0
	assert.ElementsMatch(t, []network.ConnectionTuple{want1, want2}, keys)

	// nothing is recorded once stopped
	d.record(&c3)
	keys, dropped = d.stop()
	assert.Empty(t, keys)
	assert.Zero(t, dropped)

	// a conntracker without a background dump has no recorder
	var none *backfillDeletes
	none.record(&c1)
}
