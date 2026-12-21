// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package probe

import (
	"context"
	"math"
	"time"

	"go.uber.org/atomic"
)

// usageGate releases the usage reports once the event stream has handed every
// event queued before it started: the first event stamped at or after the
// start comes after them.
type usageGate struct {
	start   *atomic.Uint64 // kernel monotonic time of the start of the stream
	opened  *atomic.Bool
	release func()
	nop     func() error // queues a NOP event
}

// newUsageGate returns a gate that calls release once it opens, and nop to
// queue a NOP event.
func newUsageGate(release func(), nop func() error) *usageGate {
	return &usageGate{
		start:   atomic.NewUint64(math.MaxUint64),
		opened:  atomic.NewBool(false),
		release: release,
		nop:     nop,
	}
}

// started records t, the kernel monotonic time at which the stream started.
func (g *usageGate) started(t uint64) {
	g.start.Store(t)
}

// observe opens the gate on an event stamped ts at or after the start.
func (g *usageGate) observe(ts uint64) {
	if !g.opened.Load() && ts >= g.start.Load() {
		g.open()
	}
}

// open opens the gate, once, and reports whether this call opened it.
func (g *usageGate) open() bool {
	if !g.opened.CompareAndSwap(false, true) {
		return false
	}
	g.release()
	return true
}

// isOpen reports whether the gate opened.
func (g *usageGate) isOpen() bool {
	return g.opened.Load()
}

// push queues a NOP event each second until the gate opens or ctx is done, and
// opens it after backstop, reported with the last error of nop.
func (g *usageGate) push(ctx context.Context, backstop time.Duration) (timedOut bool, err error) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	timer := time.NewTimer(backstop)
	defer timer.Stop()
	for !g.isOpen() {
		err = g.nop()
		select {
		case <-ticker.C:
		case <-timer.C:
			return g.open(), err
		case <-ctx.Done():
			return false, err
		}
	}
	return false, err
}
