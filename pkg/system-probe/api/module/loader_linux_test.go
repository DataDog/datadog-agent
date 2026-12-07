// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package module

import (
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	rcclient "github.com/DataDog/datadog-agent/comp/remote-config/rcclient/def"
	"github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
)

type startupTestModule struct{ closed bool }

func (*startupTestModule) Register(*Router) error   { return nil }
func (*startupTestModule) GetStats() map[string]any { return nil }
func (m *startupTestModule) Close()                 { m.closed = true }

// Exercise Register, not just the eBPF-requirement predicate: the surviving
// module must actually be constructed and registered after shared setup fails.
func TestAutomaticDIStartupIsolation(t *testing.T) {
	setupErr := errors.New("rlimit memlock: operation not permitted")
	for _, tc := range []struct {
		name         string
		auto         bool
		required     bool
		setupErr     error
		diErr        error
		wantFatal    bool
		wantDICalled bool
	}{
		{name: "auto DI cannot make shared setup fatal", auto: true, setupErr: setupErr},
		{name: "original BPF requirement remains fatal", auto: true, required: true, setupErr: setupErr, wantFatal: true},
		{name: "explicit DI requirement remains fatal", setupErr: setupErr, wantFatal: true},
		{name: "DI map or cache constructor failure", auto: true, diErr: errors.New("DI initialization denied"), wantDICalled: true},
		{name: "successful DI", auto: true, wantDICalled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldLoader, oldSetup := l, setupEBPF
			t.Cleanup(func() { l, setupEBPF = oldLoader, oldSetup })
			tm := telemetrymock.New(t)
			setupEBPF = func(*ebpf.Config, rcclient.Component, telemetry.Component) error { return tc.setupErr }
			synctest.Test(t, func(t *testing.T) {
				l = &loader{modules: make(map[types.ModuleName]Module), errors: make(map[types.ModuleName]error), routers: make(map[types.ModuleName]*Router)}
				defer func() {
					Close()
					// Existing stats workers observe Close on their next tick.
					// Advance virtual time before the synctest root exits.
					<-time.After(15 * time.Second)
					synctest.Wait()
				}()
				cfg := &types.Config{
					Enabled:                           true,
					EnabledModules:                    map[types.ModuleName]struct{}{types.PingModule: {}, types.DynamicInstrumentationModule: {}},
					DynamicInstrumentationAutoEnabled: tc.auto,
				}
				original := &startupTestModule{}
				diCalled := false
				factories := []*Factory{
					{Name: types.DynamicInstrumentationModule, NeedsEBPF: func() bool { return true }, Fn: func(*types.Config, FactoryDependencies) (Module, error) {
						diCalled = true
						return &startupTestModule{}, tc.diErr
					}},
					{Name: types.PingModule, NeedsEBPF: func() bool { return tc.required }, Fn: func(*types.Config, FactoryDependencies) (Module, error) { return original, nil }},
				}
				err := Register(cfg, http.NewServeMux(), factories, nil, FactoryDependencies{Telemetry: tm})
				if tc.wantFatal {
					require.ErrorIs(t, err, setupErr)
					require.False(t, IsLoaded(types.PingModule))
				} else {
					require.NoError(t, err)
					require.True(t, IsLoaded(types.PingModule))
					require.False(t, original.closed)
					if tc.setupErr != nil || tc.diErr != nil {
						require.Error(t, l.errors[types.DynamicInstrumentationModule])
						require.False(t, IsLoaded(types.DynamicInstrumentationModule))
						require.NotContains(t, GetStats()["loaded_modules"], types.DynamicInstrumentationModule)
					} else {
						require.True(t, IsLoaded(types.DynamicInstrumentationModule))
						require.Contains(t, GetStats()["loaded_modules"], types.DynamicInstrumentationModule)
					}
				}
				require.Equal(t, tc.wantDICalled, diCalled)
				require.Len(t, cfg.EnabledModules, 2, "startup must not mutate shared configuration")
				require.True(t, cfg.ModuleIsEnabled(types.DynamicInstrumentationModule))
			})
		})
	}
}
