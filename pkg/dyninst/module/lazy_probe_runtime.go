// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package module

import (
	"errors"
	"fmt"
	"sync"

	"github.com/DataDog/datadog-agent/pkg/dyninst/compiler"
	"github.com/DataDog/datadog-agent/pkg/dyninst/dispatcher"
	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
	"github.com/DataDog/datadog-agent/pkg/dyninst/loader"
)

// lazyProbeRuntime owns the loader and dispatcher as a pair. Loading a program
// initializes both before its sink can be registered; idle modules allocate
// neither ring buffers nor the parsed object spec. The actuator is shut down
// before this runtime, so all program/sink operations finish before Shutdown.
type lazyProbeRuntime struct {
	mu          sync.Mutex
	initialize  func() (KernelLoader, Dispatcher, func() error, error)
	loader      KernelLoader
	dispatcher  Dispatcher
	closeLoader func() error
	closed      bool
}

func (r *lazyProbeRuntime) Load(program compiler.Program) (*loader.Program, error) {
	l, err := r.getLoader()
	if err != nil {
		return nil, err
	}
	// Only initialization is serialized; independent program loads retain
	// their existing concurrency. Shutdown runs after the actuator drains them.
	return l.Load(program)
}

func (r *lazyProbeRuntime) getLoader() (KernelLoader, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, errors.New("probe runtime is closed")
	}
	if r.loader == nil {
		l, d, closeLoader, err := r.initialize()
		if err != nil {
			// Do not cache failures: a later probe update may succeed after resource
			// pressure or a missing object has been resolved.
			return nil, fmt.Errorf("error initializing probe runtime: %w", err)
		}
		r.loader, r.dispatcher, r.closeLoader = l, d, closeLoader
	}
	return r.loader, nil
}

func (r *lazyProbeRuntime) RegisterSink(id ir.ProgramID, sink dispatcher.Sink) {
	r.mu.Lock()
	d := r.dispatcher
	r.mu.Unlock()
	d.RegisterSink(id, sink)
}

func (r *lazyProbeRuntime) UnregisterSink(id ir.ProgramID) {
	r.mu.Lock()
	d := r.dispatcher
	r.mu.Unlock()
	if d != nil {
		d.UnregisterSink(id)
	}
}

func (r *lazyProbeRuntime) EvictOlderThan(id ir.ProgramID, cutoff uint64) {
	r.mu.Lock()
	d := r.dispatcher
	r.mu.Unlock()
	if d != nil {
		d.EvictOlderThan(id, cutoff)
	}
}

func (r *lazyProbeRuntime) Shutdown() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	if r.dispatcher == nil {
		return nil
	}
	// Stop readers before releasing their maps. Always close the loader even
	// when stopping the dispatcher fails.
	err := r.dispatcher.Shutdown()
	err = errors.Join(err, r.closeLoader())
	r.loader, r.dispatcher, r.closeLoader = nil, nil, nil
	return err
}
