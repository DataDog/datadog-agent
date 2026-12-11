// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package storeimpl

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// SlowSaves controls the slow saves set up by SetSaveDelay.
type SlowSaves struct {
	slow    atomic.Bool
	started atomic.Int32
}

// SpeedUp makes the saves that start after it fast again, so the test can stop the store within the stop deadline.
func (s *SlowSaves) SpeedUp() { s.slow.Store(false) }

// Started returns how many slow saves started.
func (s *SlowSaves) Started() int { return int(s.started.Load()) }

// SetSaveDelay makes every save of the stores created until the end of the test take delay, standing in for a slow
// disk or an unreachable Cluster Agent with remote persistence. It changes package state, so it can't be used from a
// parallel test.
func SetSaveDelay(t testing.TB, delay time.Duration) *SlowSaves {
	t.Setenv("HEALTH_PLATFORM_TEST_SAVE_DELAY", delay.String()) // panics in a parallel test
	saves := &SlowSaves{}
	saves.slow.Store(true)
	previous := wrapPersistence
	wrapPersistence = func(p issuesPersistence) issuesPersistence {
		return &slowPersistence{issuesPersistence: previous(p), delay: delay, saves: saves}
	}
	t.Cleanup(func() {
		wrapPersistence = previous
	})
	return saves
}

type slowPersistence struct {
	issuesPersistence
	delay time.Duration
	saves *SlowSaves
}

func (p *slowPersistence) save(state *PersistedState) error {
	if p.saves.slow.Load() {
		p.saves.started.Add(1)
		time.Sleep(p.delay)
	}
	return p.issuesPersistence.save(state)
}

// MemoryPersistence keeps what the stores set up by UseMemoryPersistence save. It keeps and hands out copies, so a
// store that loads the state can't change what was saved, and several stores can load it.
type MemoryPersistence struct {
	mu   sync.Mutex
	last *PersistedState
}

// Last returns a copy of the state saved last, or nil when nothing was saved yet.
func (m *MemoryPersistence) Last() *PersistedState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return copyPersistedState(m.last)
}

func (m *MemoryPersistence) load(context.Context) (*PersistedState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return copyPersistedState(m.last), nil
}

func (m *MemoryPersistence) save(state *PersistedState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.last = copyPersistedState(state)
	return nil
}

func copyPersistedState(state *PersistedState) *PersistedState {
	if state == nil {
		return nil
	}
	copied := *state
	if state.Issues != nil {
		copied.Issues = make(map[string]*PersistedIssue, len(state.Issues))
		for id, issue := range state.Issues {
			if issue != nil {
				issueCopy := *issue // PersistedIssue only has value fields
				issue = &issueCopy
			}
			copied.Issues[id] = issue
		}
	}
	return &copied
}

// UseMemoryPersistence makes the stores created until the end of the test persist in memory instead of on disk or
// remotely, for example to keep file I/O out of a synctest bubble, and returns what they save. Wrappers set up before
// it, like SetSaveDelay, still apply. It changes package state, so it can't be used from a parallel test.
func UseMemoryPersistence(t testing.TB) *MemoryPersistence {
	mem := &MemoryPersistence{}
	previous := wrapPersistence
	wrapPersistence = func(issuesPersistence) issuesPersistence { return previous(mem) }
	t.Cleanup(func() {
		wrapPersistence = previous
	})
	return mem
}

// WorkerGate holds the store's worker before it applies each change, while held. See GateWorker.
type WorkerGate struct {
	t           testing.TB
	mu          sync.Mutex
	held        chan struct{}
	parked      chan struct{}
	releaseOnce sync.Once
}

// Hold makes the worker wait before the next change it applies, so the changes made from then on queue up and a test
// can fill the queue. A change the worker is applying already finishes. Call it once the store is created: it also
// releases the worker when the test ends, before the store stops, which a held worker would never let finish.
func (g *WorkerGate) Hold() {
	g.releaseOnce.Do(func() { g.t.Cleanup(g.Release) })
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held == nil {
		g.held = make(chan struct{})
		g.parked = make(chan struct{}, 1)
	}
}

// WaitParked waits until the worker is held at the gate, after Hold and one more change. Until then the worker may
// still take a queued change, freeing a slot, so a test filling the queue must call it first.
func (g *WorkerGate) WaitParked(t testing.TB) {
	t.Helper()
	g.mu.Lock()
	parked := g.parked
	g.mu.Unlock()
	require.NotNil(t, parked, "WaitParked called without Hold")
	select {
	case <-parked:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the worker never reached the gate: was a change made after Hold?")
	}
}

// Release lets the worker apply the queued changes.
func (g *WorkerGate) Release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held != nil {
		close(g.held)
		g.held = nil
		g.parked = nil
	}
}

func (g *WorkerGate) wait() {
	g.mu.Lock()
	held, parked := g.held, g.parked
	g.mu.Unlock()
	if held != nil {
		select {
		case parked <- struct{}{}:
		default:
		}
		<-held
	}
}

// GateWorker returns a gate on the worker of the stores created until the end of the test. Call it before creating
// the store. It changes package state, so it can't be used from a parallel test.
func GateWorker(t testing.TB) *WorkerGate {
	t.Setenv("HEALTH_PLATFORM_TEST_GATE_WORKER", "set") // panics in a parallel test
	gate := &WorkerGate{t: t}
	previous := beforeApply
	beforeApply = func() {
		gate.wait()
		previous()
	}
	t.Cleanup(func() {
		gate.Release()
		beforeApply = previous
	})
	return gate
}
