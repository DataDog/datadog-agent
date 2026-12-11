// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package module

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	nooptelemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/impl/noops"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
)

// fakeHostname fails until available is set, like the remote hostname while the core agent
// is not reachable.
type fakeHostname struct{ available atomic.Bool }

func (f *fakeHostname) Get(context.Context) (string, error) {
	if !f.available.Load() {
		return "", errors.New("backoff: retries exhausted")
	}
	return "node-1", nil
}

func (f *fakeHostname) GetWithProvider(ctx context.Context) (hostnameinterface.Data, error) {
	h, err := f.Get(ctx)
	return hostnameinterface.Data{Hostname: h, Provider: "fake"}, err
}

func (f *fakeHostname) GetSafe(ctx context.Context) string {
	h, _ := f.Get(ctx)
	return h
}

type fakeModule struct{ closed atomic.Bool }

func (*fakeModule) GetStats() map[string]interface{} { return map[string]interface{}{} }
func (*fakeModule) Register(*Router) error           { return nil }
func (m *fakeModule) Close()                         { m.closed.Store(true) }

const hostnameModule sysconfigtypes.ModuleName = "needs_hostname"

// hostnameFactory behaves like event_monitor and network_tracer: it needs the hostname.
func hostnameFactory(calls *atomic.Int32) *Factory {
	return &Factory{
		Name:      hostnameModule,
		NeedsEBPF: func() bool { return false },
		Fn: func(_ *sysconfigtypes.Config, deps FactoryDependencies) (Module, error) {
			calls.Add(1)
			if _, err := deps.Hostname.Get(context.Background()); err != nil {
				return nil, fmt.Errorf("failed to get hostname: %w: %w", ErrHostnameUnavailable, err)
			}
			return &fakeModule{}, nil
		},
	}
}

func runRegister(t *testing.T, overrides map[string]interface{}, host *fakeHostname, calls *atomic.Int32) error {
	orig := l
	l = &loader{
		modules: make(map[sysconfigtypes.ModuleName]Module),
		errors:  make(map[sysconfigtypes.ModuleName]error),
		routers: make(map[sysconfigtypes.ModuleName]*Router),
	}
	t.Cleanup(func() { l = orig })

	cfg := &sysconfigtypes.Config{EnabledModules: map[sysconfigtypes.ModuleName]struct{}{hostnameModule: {}}}
	deps := FactoryDependencies{
		CoreConfig: config.NewMockWithOverrides(t, overrides),
		Hostname:   host,
		Telemetry:  nooptelemetry.GetCompatComponent(),
	}
	return Register(cfg, http.NewServeMux(), []*Factory{hostnameFactory(calls)}, nil, deps)
}

// stopLoader closes the loader and lets its background loops (15s tickers) notice it, so that
// the synctest bubble can end.
func stopLoader() {
	Close()
	time.Sleep(time.Minute)
}

// TestSplitModeModuleWaitsForHostname: in split mode, with the core agent absent for longer
// than the remote hostname retry budget (about 4 minutes in the ticket 04 run), the module is
// created once the hostname resolves, without a restart.
func TestSplitModeModuleWaitsForHostname(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := &fakeHostname{}
		var calls atomic.Int32
		err := runRegister(t, map[string]interface{}{"cmd_socket_path": "/var/run/datadog-system-probe/ipc/cmd.socket"}, host, &calls)
		require.NoError(t, err, "a module waiting for the hostname does not fail the startup")
		assert.False(t, IsLoaded(hostnameModule))

		time.Sleep(10 * time.Minute)
		assert.False(t, IsLoaded(hostnameModule), "still waiting while the core agent is absent")
		assert.Equal(t, int32(1), calls.Load(), "the factory is not called again until the hostname resolves")

		host.available.Store(true)
		time.Sleep(hostnameRetryMaxDelay + time.Second)
		synctest.Wait()
		assert.True(t, IsLoaded(hostnameModule), "created once the core agent is there")
		assert.Equal(t, int32(2), calls.Load())
		l.Lock()
		_, hasErr := l.errors[hostnameModule]
		l.Unlock()
		assert.False(t, hasErr, "the startup error is cleared from the stats")

		stopLoader()
	})
}

// TestDefaultPathModuleHostnameFailureIsFinal keeps today's behaviour without cmd_socket_path:
// the module fails once and is never created again.
func TestDefaultPathModuleHostnameFailureIsFinal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := &fakeHostname{}
		var calls atomic.Int32
		err := runRegister(t, nil, host, &calls)
		require.EqualError(t, err, "no module could be loaded")

		host.available.Store(true)
		time.Sleep(10 * time.Minute)
		assert.False(t, IsLoaded(hostnameModule))
		assert.Equal(t, int32(1), calls.Load())

		stopLoader()
	})
}
