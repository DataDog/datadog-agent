// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && test

package probe

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	manager "github.com/DataDog/ebpf-manager"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"golang.org/x/sys/unix"

	pconfig "github.com/DataDog/datadog-agent/pkg/security/probe/config"
	"github.com/DataDog/datadog-agent/pkg/security/probe/erpc"
	"github.com/DataDog/datadog-agent/pkg/security/probe/eventstream"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/inuse"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

// TestUsageGate checks that the gate opens on the first event stamped at or
// after the start of the stream, or on open, and releases once.
func TestUsageGate(t *testing.T) {
	releases := 0
	g := newUsageGate(func() { releases++ }, func() error { return nil })

	g.observe(math.MaxUint64 - 1)
	assert.False(t, g.isOpen(), "opened before the stream started")

	g.started(100)
	g.observe(99)
	assert.False(t, g.isOpen(), "opened on an event of the backlog")

	g.observe(100)
	assert.True(t, g.isOpen())
	g.observe(200)
	g.open()
	assert.Equal(t, 1, releases)

	opened := newUsageGate(func() { releases++ }, func() error { return nil })
	opened.open()
	assert.True(t, opened.isOpen())
	assert.Equal(t, 2, releases)
}

// TestUsageGatePush checks that push queues a NOP every second, opens the gate
// at the backstop, and returns when the gate opens or the context is done.
func TestUsageGatePush(t *testing.T) {
	errNop := errors.New("nop failed")
	t.Run("backstop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			nops := 0
			g := newUsageGate(func() {}, func() error { nops++; return errNop })
			timedOut, err := g.push(context.Background(), time.Minute+time.Second/2)
			assert.True(t, timedOut)
			assert.ErrorIs(t, err, errNop)
			assert.True(t, g.isOpen())
			assert.Equal(t, 61, nops, "a NOP at the start, then one each second")
		})
	})
	t.Run("event", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			nops := 0
			var g *usageGate
			g = newUsageGate(func() {}, func() error {
				nops++
				if nops == 3 {
					g.observe(math.MaxUint64)
				}
				return nil
			})
			timedOut, err := g.push(context.Background(), time.Minute)
			assert.False(t, timedOut)
			assert.NoError(t, err)
			assert.Equal(t, 3, nops)
		})
	})
	t.Run("stop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			g := newUsageGate(func() {}, func() error { return nil })
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(1500*time.Millisecond, cancel)
			timedOut, _ := g.push(ctx, time.Minute)
			assert.False(t, timedOut)
			assert.False(t, g.isOpen(), "opened on stop")
		})
	})
}

// nopRecord returns the kernel record of a NOP event stamped ts.
func nopRecord(ts uint64) []byte {
	record := make([]byte, 16)
	binary.NativeEndian.PutUint64(record[0:8], ts)
	binary.NativeEndian.PutUint32(record[8:12], uint32(model.NopEventType))
	return record
}

// TestUsageGateHandleEvent checks that the handler opens the gate on the kernel
// stamp of a record, a NOP's included, and that an event stamped in user space
// leaves it shut.
func TestUsageGateHandleEvent(t *testing.T) {
	p := newFuzzEBPFProbe(t)
	releases := 0
	p.usageGate = newUsageGate(func() { releases++ }, func() error { return nil })
	p.usageGate.started(2000)

	p.handleEvent(0, nopRecord(1999))
	assert.Equal(t, 0, releases, "opened on a record of the backlog")

	replayed := p.newEBPFPooledEventFromPCE(model.NewPlaceholderProcessCacheEntry(1, 1, false))
	p.DispatchEvent(replayed, true)
	assert.Equal(t, 0, releases, "opened on an event stamped in user space")

	p.handleEvent(0, nopRecord(2000))
	assert.Equal(t, 1, releases, "left shut by a NOP stamped at the start")
}

// startStream is an event stream that notes the kernel time it starts at, and
// returns err from Start.
type startStream struct {
	startedAt uint64
	err       error
}

func (s *startStream) Init(*manager.Manager, *pconfig.Config) error { return nil }
func (s *startStream) SetMonitor(eventstream.LostEventCounter)      {}
func (s *startStream) Start(*sync.WaitGroup) error {
	s.startedAt = monotonicNow()
	return s.err
}
func (s *startStream) Pause() error     { return nil }
func (s *startStream) Resume() error    { return nil }
func (s *startStream) SendStats() error { return nil }

// monotonicNow returns CLOCK_MONOTONIC, the clock of bpf_ktime_get_ns.
func monotonicNow() uint64 {
	var ts unix.Timespec
	// CLOCK_MONOTONIC is always there on Linux.
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts)
	return uint64(ts.Nano())
}

// TestUsageGateStartEventStream checks that the gate takes the kernel time
// after the stream started, and opens when the stream fails to start.
func TestUsageGateStartEventStream(t *testing.T) {
	nops := make(chan struct{}, 1)
	newProbe := func(t *testing.T, stream EventStream) *EBPFProbe {
		p := newFuzzEBPFProbe(t)
		p.eventStream = stream
		p.ctx, p.cancelFnc = context.WithCancel(context.Background())
		p.usageGate = newUsageGate(func() {}, func() error {
			select {
			case nops <- struct{}{}:
			default:
			}
			return nil
		})
		return p
	}

	t.Run("started", func(t *testing.T) {
		stream := &startStream{}
		p := newProbe(t, stream)
		require.NoError(t, p.startEventStream())
		after := monotonicNow()
		select {
		case <-nops:
		case <-time.After(10 * time.Second):
			t.Fatal("no NOP queued")
		}
		p.cancelFnc()
		p.wg.Wait()
		start := p.usageGate.start.Load()
		assert.GreaterOrEqual(t, start, stream.startedAt, "stamped before the stream started")
		assert.LessOrEqual(t, start, after, "stamped after it returned, or in another clock")
		assert.False(t, p.usageGate.isOpen(), "opened without an event")
	})
	t.Run("failed", func(t *testing.T) {
		errStart := errors.New("no reader")
		p := newProbe(t, &startStream{err: errStart})
		assert.ErrorIs(t, p.startEventStream(), errStart)
		assert.True(t, p.usageGate.isOpen(), "left shut after the stream failed")
		p.cancelFnc()
		p.wg.Wait()
	})
}

// TestUsageGateStart checks that Start creates the gate and its NOP events
// exactly when a usage recorder runs, and that the gate releases the recorder.
func TestUsageGateStart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recorder *inuse.Recorder
	}{
		{name: "without a recorder"},
		{name: "with a recorder", recorder: inuse.NewTestRecorder()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newFuzzEBPFProbe(t)
			rpc, err := erpc.NewERPC()
			require.NoError(t, err)
			t.Cleanup(func() { rpc.Close() })
			p.Erpc = rpc
			p.eventStream = &startStream{}
			p.ctx, p.cancelFnc = context.WithCancel(context.Background())
			p.Resolvers.UsageRecorder = tc.recorder
			require.NoError(t, p.Start())
			p.cancelFnc()
			p.wg.Wait()
			if tc.recorder == nil {
				assert.Nil(t, p.usageGate)
				return
			}
			require.NotNil(t, p.usageGate)
			assert.NotEqual(t, uint64(math.MaxUint64), p.usageGate.start.Load(), "the stream start went unrecorded")
			assert.Nil(t, tc.recorder.HoldEnd(), "released ahead of the gate")
			p.usageGate.observe(p.usageGate.start.Load())
			assert.NotNil(t, tc.recorder.HoldEnd(), "the gate left the recorder holding")
		})
	}
}

// TestUsageGateStopWaits checks that the wait group that Stop waits for counts
// the NOP in flight after the context is cancelled, and that the gate stays
// shut.
func TestUsageGateStopWaits(t *testing.T) {
	p := newFuzzEBPFProbe(t)
	p.eventStream = &startStream{}
	synctest.Test(t, func(t *testing.T) {
		p.ctx, p.cancelFnc = context.WithCancel(context.Background())
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		p.usageGate = newUsageGate(func() {}, func() error {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			return nil
		})
		require.NoError(t, p.startEventStream())
		<-entered
		p.cancelFnc()
		waited := atomic.NewBool(false)
		go func() {
			p.wg.Wait()
			waited.Store(true)
		}()
		synctest.Wait()
		assert.False(t, waited.Load(), "p.wg.Wait returned during the NOP")
		close(release)
		synctest.Wait()
		assert.True(t, waited.Load(), "the NOP goroutine outlived the cancel")
		assert.False(t, p.usageGate.isOpen(), "the gate opened on stop")
	})
}
