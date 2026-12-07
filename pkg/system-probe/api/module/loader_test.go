// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package module

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	"github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
)

func TestRegistrationFailureCleansUpAndOtherModulesStart(t *testing.T) {
	original := l
	t.Cleanup(func() { l = original })
	tm := telemetrymock.New(t)
	synctest.Test(t, func(t *testing.T) {
		l = &loader{
			modules: make(map[types.ModuleName]Module),
			errors:  make(map[types.ModuleName]error),
			routers: make(map[types.ModuleName]*Router),
		}
		defer func() {
			Close()
			<-time.After(15 * time.Second)
			synctest.Wait()
		}()
		registrationErr := errors.New("endpoint registration failed")
		failed := &registrationTestModule{registerErr: registrationErr}
		survivor := &registrationTestModule{}
		cfg := &types.Config{Enabled: true, EnabledModules: map[types.ModuleName]struct{}{
			types.DynamicInstrumentationModule: {}, types.PingModule: {},
		}}
		mux := http.NewServeMux()
		err := Register(cfg, mux, []*Factory{
			newRegistrationTestFactory(types.DynamicInstrumentationModule, failed),
			newRegistrationTestFactory(types.PingModule, survivor),
		}, nil, FactoryDependencies{Telemetry: tm})
		require.NoError(t, err)
		require.ErrorIs(t, l.errors[types.DynamicInstrumentationModule], registrationErr)
		require.Equal(t, 1, failed.closeCalls)
		require.Zero(t, survivor.closeCalls)
		require.False(t, IsLoaded(types.DynamicInstrumentationModule))
		require.True(t, IsLoaded(types.PingModule))
		for _, tc := range []struct {
			name   types.ModuleName
			status int
		}{
			{types.DynamicInstrumentationModule, http.StatusNotFound},
			{types.PingModule, http.StatusOK},
		} {
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/"+string(tc.name)+"/check", nil))
			require.Equal(t, tc.status, response.Code)
		}
		Close()
		require.Equal(t, 1, failed.closeCalls, "a failed module must not be closed twice")
		require.Equal(t, 1, survivor.closeCalls)
	})
}

type registrationTestModule struct {
	registerErr error
	closeCalls  int
}

func (m *registrationTestModule) Register(router *Router) error {
	router.HandleFunc("GET /check", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return m.registerErr
}
func (*registrationTestModule) GetStats() map[string]any { return nil }
func (m *registrationTestModule) Close()                 { m.closeCalls++ }

func TestGetStatsLoadedModules(t *testing.T) {
	original := l
	t.Cleanup(func() { l = original })
	l = &loader{
		modules: make(map[types.ModuleName]Module),
		cfg: &types.Config{EnabledModules: map[types.ModuleName]struct{}{
			types.DynamicInstrumentationModule: {},
		}},
		errors: map[types.ModuleName]error{types.DynamicInstrumentationModule: errors.New("initialization failed")},
	}

	// Neither configuration nor error/stat entries prove successful startup.
	stats := GetStats()
	require.Equal(t, []types.ModuleName{}, stats["loaded_modules"])
	l.stats = map[string]any{
		string(types.DynamicInstrumentationModule): map[string]string{"Error": "initialization failed"},
		"uptime": "1s",
	}
	require.Equal(t, []types.ModuleName{}, GetStats()["loaded_modules"])

	// Only registry membership matters, even before the stats workers run.
	// Nil module values suffice here: GetStats must not call module methods.
	l.modules[types.PingModule] = nil
	l.modules[types.DynamicInstrumentationModule] = nil
	stats = GetStats()
	require.Equal(t, []types.ModuleName{types.DynamicInstrumentationModule, types.PingModule}, stats["loaded_modules"])
	require.Equal(t, "1s", stats["uptime"])
	require.NotContains(t, l.stats, "loaded_modules", "snapshots must not mutate the stats cache")

	delete(l.modules, types.DynamicInstrumentationModule)
	require.Equal(t, []types.ModuleName{types.PingModule}, GetStats()["loaded_modules"])
	require.Equal(t, []types.ModuleName{types.DynamicInstrumentationModule, types.PingModule}, stats["loaded_modules"], "snapshots must not alias the registry")
}
