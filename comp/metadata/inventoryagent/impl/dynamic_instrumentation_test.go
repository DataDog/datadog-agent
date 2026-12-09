// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package inventoryagentimpl

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

func TestDynamicInstrumentationInventoryUsesEnablementIntent(t *testing.T) {
	original := fetchSystemProbeConfig
	t.Cleanup(func() { fetchSystemProbeConfig = original })
	for _, tc := range []struct {
		name         string
		configured   bool
		enabled      bool
		autoEnabled  bool
		remoteConfig string
		want         bool
	}{
		{name: "unset"},
		{name: "automatic selected", autoEnabled: true, want: true},
		{name: "automatic not selected"},
		{name: "explicit enabled", configured: true, enabled: true, want: true},
		{name: "explicit opt-out", configured: true},
		{name: "remote enabled", remoteConfig: "dynamic_instrumentation:\n  enabled: true\n", want: true},
		{name: "remote disabled overrides local intent", configured: true, enabled: true, remoteConfig: "dynamic_instrumentation:\n  enabled: false\n"},
		{name: "remote automatic selection", remoteConfig: "dynamic_instrumentation:\n  enabled: true\n", want: true},
		{name: "remote opt-out overrides local automatic selection", autoEnabled: true, remoteConfig: "dynamic_instrumentation:\n  enabled: false\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetchSystemProbeConfig = func(model.Reader, ipc.HTTPClient) (string, error) {
				if tc.remoteConfig == "" {
					return "", errors.New("system-probe unavailable or failed startup")
				}
				return tc.remoteConfig, nil
			}
			overrides := map[string]any{}
			if tc.configured {
				overrides["dynamic_instrumentation.enabled"] = tc.enabled
			}
			ia := getTestInventoryPayload(t, nil, overrides)
			cfg, ok := ia.sysprobeConf.Get()
			require.True(t, ok)
			// Automatic selection publishes effective enablement in config,
			// independently of module initialization succeeding.
			if tc.autoEnabled {
				cfg.Set("dynamic_instrumentation.enabled", true, model.SourceAgentRuntime)
			}
			source := cfg.GetSource("dynamic_instrumentation.enabled")
			ia.fetchSystemProbeMetadata()
			require.Equal(t, tc.want, ia.Get()["feature_dynamic_instrumentation_enabled"])

			data, err := ia.data.GetPayload(nil, "test-uuid").MarshalJSON()
			require.NoError(t, err)
			var payload struct {
				Metadata map[string]any `json:"agent_metadata"`
			}
			require.NoError(t, json.Unmarshal(data, &payload))
			require.Equal(t, tc.want, payload.Metadata["feature_dynamic_instrumentation_enabled"])
			require.Equal(t, source, cfg.GetSource("dynamic_instrumentation.enabled"))
			require.Equal(t, tc.configured || tc.autoEnabled, cfg.IsConfigured("dynamic_instrumentation.enabled"))
			require.Equal(t, tc.enabled || tc.autoEnabled, cfg.GetBool("dynamic_instrumentation.enabled"))
		})
	}
}

func TestDynamicInstrumentationInventoryWithoutSystemProbeConfig(t *testing.T) {
	ia := getTestInventoryPayload(t, nil, nil)
	ia.sysprobeConf = option.None[sysprobeconfig.Component]()
	ia.fetchSystemProbeMetadata()
	require.Equal(t, false, ia.Get()["feature_dynamic_instrumentation_enabled"])
}
