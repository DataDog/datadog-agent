// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package module

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
)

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
