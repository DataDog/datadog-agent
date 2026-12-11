// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package module

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/dyninst/compiler"
	"github.com/DataDog/datadog-agent/pkg/dyninst/dispatcher"
	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
	"github.com/DataDog/datadog-agent/pkg/dyninst/loader"
)

type shutdownDispatcher struct {
	sinks    map[ir.ProgramID]dispatcher.Sink
	shutdown func() error
}

func (d *shutdownDispatcher) RegisterSink(id ir.ProgramID, sink dispatcher.Sink) { d.sinks[id] = sink }
func (d *shutdownDispatcher) UnregisterSink(id ir.ProgramID)                     { delete(d.sinks, id) }
func (*shutdownDispatcher) EvictOlderThan(ir.ProgramID, uint64)                  {}
func (d *shutdownDispatcher) Shutdown() error {
	if d.shutdown != nil {
		return d.shutdown()
	}
	return nil
}

type lazyTestLoader struct{}

func (*lazyTestLoader) Load(compiler.Program) (*loader.Program, error) { return &loader.Program{}, nil }

func TestModuleDependenciesDeferProbeRuntime(t *testing.T) {
	cfg := &Config{}
	cfg.ActuatorConfig.CircuitBreakerConfig.Interval = time.Second
	preflights := 0
	cfg.TestingKnobs.LoaderPreflight = func(...loader.Option) error {
		preflights++
		return nil
	}
	loaderCalls := 0
	cfg.TestingKnobs.NewLoader = func(...loader.Option) (*loader.Loader, error) {
		loaderCalls++
		return nil, errors.New("module construction must not allocate the full loader")
	}
	deps, err := makeRealDependencies(cfg, nil, nil)
	require.NoError(t, err)
	defer deps.shutdown()
	require.Equal(t, 1, preflights)
	require.Zero(t, loaderCalls)
	require.NotNil(t, deps.probeRuntime)
	require.Nil(t, deps.probeRuntime.loader)
	d := deps.asDependencies()
	require.Same(t, deps.probeRuntime, d.KernelLoader)
	require.Same(t, deps.probeRuntime, d.Dispatcher)
}

func TestLazyProbeRuntimeIdleShutdown(t *testing.T) {
	r := &lazyProbeRuntime{initialize: func() (KernelLoader, Dispatcher, func() error, error) {
		t.Fatal("idle module must not initialize the loader or dispatcher")
		return nil, nil, nil, nil
	}}
	r.UnregisterSink(1)
	r.EvictOlderThan(1, 1)
	require.NoError(t, r.Shutdown())
	require.NoError(t, r.Shutdown())
	_, err := r.Load(compiler.Program{})
	require.ErrorContains(t, err, "closed")
}

func TestLazyProbeRuntimeRetryAndShutdown(t *testing.T) {
	failure := errors.New("allocation denied")
	attempts := 0
	var shutdownOrder []string
	d := &shutdownDispatcher{
		sinks: make(map[ir.ProgramID]dispatcher.Sink),
		shutdown: func() error {
			shutdownOrder = append(shutdownOrder, "dispatcher")
			return failure
		},
	}
	r := &lazyProbeRuntime{initialize: func() (KernelLoader, Dispatcher, func() error, error) {
		attempts++
		if attempts == 1 {
			return nil, nil, nil, failure
		}
		return &lazyTestLoader{}, d, func() error {
			shutdownOrder = append(shutdownOrder, "loader")
			return nil
		}, nil
	}}
	require.Zero(t, attempts)
	_, err := r.Load(compiler.Program{})
	require.ErrorIs(t, err, failure)
	p, err := r.Load(compiler.Program{})
	require.NoError(t, err)
	require.NotNil(t, p)
	_, err = r.Load(compiler.Program{})
	require.NoError(t, err)
	require.Equal(t, 2, attempts)
	r.RegisterSink(1, nil)
	require.Contains(t, d.sinks, ir.ProgramID(1))
	r.UnregisterSink(1)
	require.Empty(t, d.sinks)
	require.ErrorIs(t, r.Shutdown(), failure)
	require.Equal(t, []string{"dispatcher", "loader"}, shutdownOrder)
	require.NoError(t, r.Shutdown())
	require.Len(t, shutdownOrder, 2)
}

func TestLazyProbeRuntimeConcurrentLoadsInitializeOnce(t *testing.T) {
	attempts := 0
	r := &lazyProbeRuntime{initialize: func() (KernelLoader, Dispatcher, func() error, error) {
		attempts++
		return &lazyTestLoader{}, &shutdownDispatcher{}, func() error { return nil }, nil
	}}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := r.Load(compiler.Program{})
			if err != nil {
				t.Errorf("load: %v", err)
			}
		})
	}
	wg.Wait()
	require.Equal(t, 1, attempts)
	require.NoError(t, r.Shutdown())
}
