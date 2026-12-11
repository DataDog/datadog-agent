// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
)

func TestAutomaticDynamicInstrumentation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		settings     map[string]any
		envFalse     bool
		rcDisabled   bool
		wantAuto     bool
		wantExplicit bool
	}{
		{name: "another module", settings: map[string]any{"ping.enabled": true}, wantAuto: true},
		{name: "no modules"},
		{name: "legacy enabled starts NPM", settings: map[string]any{"system_probe_config.enabled": true}, wantAuto: true},
		{name: "enabled without a module", settings: map[string]any{"system_probe_config.enabled": true, "network_config.enabled": false}},
		{name: "explicit false", settings: map[string]any{"ping.enabled": true, "dynamic_instrumentation.enabled": false}},
		{name: "environment opt out", settings: map[string]any{"ping.enabled": true}, envFalse: true},
		{name: "explicit DI alone", settings: map[string]any{"dynamic_instrumentation.enabled": true}, wantExplicit: true},
		{name: "explicit DI with another module", settings: map[string]any{"ping.enabled": true, "dynamic_instrumentation.enabled": true}, wantExplicit: true},
		{name: "lite", settings: map[string]any{"discovery.enabled": true, "discovery.use_system_probe_lite": true}},
		{name: "full discovery", settings: map[string]any{"discovery.enabled": true, "discovery.use_system_probe_lite": false}, wantAuto: true},
		{name: "standalone", settings: map[string]any{"ping.enabled": true, "system_probe_config.core_agent_ipc.enabled": false}},
		{name: "external", settings: map[string]any{"ping.enabled": true, "system_probe_config.external": true}},
		{name: "ebpfless", settings: map[string]any{"ping.enabled": true, "network_config.enable_ebpfless": true}},
		{name: "RC disabled", settings: map[string]any{"ping.enabled": true}, rcDisabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core := mock.New(t)
			core.SetInTest("remote_configuration.enabled", !tc.rcDisabled)
			cfg := mock.NewSystemProbe(t)
			cfg.SetInTest("discovery.enabled", false)
			cfg.SetInTest("injector.enable_telemetry", false)
			// Isolate DI from NPM's independently enabled process-event consumer.
			cfg.SetInTest("event_monitoring_config.network_process.enabled", false)
			for k, v := range tc.settings {
				cfg.SetInTest(k, v)
			}
			if tc.envFalse {
				t.Setenv("DD_DYNAMIC_INSTRUMENTATION_ENABLED", "false")
			}
			for range 2 { // Derived enablement must be recomputed on reload.
				c, err := load()
				require.NoError(t, err)
				wantAuto := tc.wantAuto && automaticDynamicInstrumentationSupported()
				require.Equal(t, wantAuto, c.DynamicInstrumentationAutoEnabled)
				require.Equal(t, wantAuto || tc.wantExplicit, c.ModuleIsEnabled(types.DynamicInstrumentationModule))
				if wantAuto {
					require.True(t, cfg.GetBool("dynamic_instrumentation.enabled"))
					require.Equal(t, model.SourceAgentRuntime, cfg.GetSource("dynamic_instrumentation.enabled"))
				}
				// Exercise policy deterministically even on unsupported test hosts.
				if !wantAuto {
					enableAutomaticDynamicInstrumentation(cfg, core, c, true)
				}
				require.Equal(t, tc.wantAuto, c.DynamicInstrumentationAutoEnabled)
				require.Equal(t, tc.wantAuto || tc.wantExplicit, cfg.GetBool("dynamic_instrumentation.enabled"))
				if runtime.GOOS == "linux" {
					require.False(t, c.ModuleIsEnabled(types.EventMonitorModule), "DI must not pull in EventMonitor")
				}
			}
		})
	}
}

func TestDynamicInstrumentationYAMLOptOut(t *testing.T) {
	mock.New(t)
	mock.NewSystemProbe(t)
	p := filepath.Join(t.TempDir(), "system-probe.yaml")
	require.NoError(t, os.WriteFile(p, []byte("ping:\n  enabled: true\ndynamic_instrumentation:\n  enabled: false\n"), 0o600))
	cfg, err := NewStandalone(p, "")
	require.NoError(t, err)
	require.True(t, cfg.IsConfigured("dynamic_instrumentation.enabled"))
	c := &types.Config{EnabledModules: map[types.ModuleName]struct{}{types.PingModule: {}}}
	enableAutomaticDynamicInstrumentation(cfg.(model.Config), mock.New(t), c, true)
	require.False(t, c.ModuleIsEnabled(types.DynamicInstrumentationModule))
}

func TestAutomaticDynamicInstrumentationRecomputedOnReload(t *testing.T) {
	for _, reason := range []string{"RC disabled", "IPC disabled", "no other module", "explicit opt-out", "environment opt-out", "explicit opt-in"} {
		t.Run(reason, func(t *testing.T) {
			core := mock.New(t)
			core.SetInTest("remote_configuration.enabled", true)
			cfg := mock.NewSystemProbe(t)
			cfg.SetInTest("discovery.enabled", false)
			cfg.SetInTest("ping.enabled", true)
			c := &types.Config{EnabledModules: map[types.ModuleName]struct{}{types.PingModule: {}}}
			// Seed an automatic selection even on hosts without Linux/BPF.
			enableAutomaticDynamicInstrumentation(cfg, core, c, true)
			require.True(t, c.DynamicInstrumentationAutoEnabled)
			require.True(t, cfg.GetBool("dynamic_instrumentation.enabled"))
			require.Equal(t, model.SourceAgentRuntime, cfg.GetSource("dynamic_instrumentation.enabled"))

			switch reason {
			case "RC disabled":
				core.SetInTest("remote_configuration.enabled", false)
			case "IPC disabled":
				cfg.SetInTest("system_probe_config.core_agent_ipc.enabled", false)
			case "no other module":
				cfg.SetInTest("ping.enabled", false)
			case "explicit opt-out":
				cfg.Set("dynamic_instrumentation.enabled", false, model.SourceFile)
			case "environment opt-out":
				t.Setenv("DD_DYNAMIC_INSTRUMENTATION_ENABLED", "false")
			case "explicit opt-in":
				cfg.Set("dynamic_instrumentation.enabled", true, model.SourceFile)
			}
			for range 2 {
				loaded, err := load()
				require.NoError(t, err)
				require.False(t, loaded.DynamicInstrumentationAutoEnabled)
				wantEnabled := reason == "explicit opt-in"
				require.Equal(t, wantEnabled, loaded.ModuleIsEnabled(types.DynamicInstrumentationModule))
				require.Equal(t, wantEnabled, cfg.GetBool("dynamic_instrumentation.enabled"))
				require.NotEqual(t, model.SourceAgentRuntime, cfg.GetSource("dynamic_instrumentation.enabled"))
			}
		})
	}
}
