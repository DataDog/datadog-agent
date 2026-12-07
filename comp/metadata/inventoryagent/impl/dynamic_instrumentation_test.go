// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package inventoryagentimpl

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	"github.com/DataDog/datadog-agent/pkg/system-probe/api/server/testutil"
	sysprobetypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

func TestDynamicInstrumentationInventoryUsesLoadedStatus(t *testing.T) {
	original := fetchSystemProbeConfig
	t.Cleanup(func() { fetchSystemProbeConfig = original })
	fetchSystemProbeConfig = func(model.Reader, ipc.HTTPClient) (string, error) {
		return "", errors.New("use local configuration")
	}
	for _, tc := range []struct {
		name       string
		configured bool
		enabled    bool
		loaded     bool
		statusErr  error
		want       bool
	}{
		{name: "automatic loaded", loaded: true, want: true},
		{name: "automatic skipped"},
		{name: "explicit loaded", configured: true, enabled: true, loaded: true, want: true},
		{name: "explicit initialization failed", configured: true, enabled: true},
		{name: "explicit opt-out", configured: true},
		{name: "automatic unavailable", statusErr: errors.New("Agent absent")},
		{name: "explicit unavailable", configured: true, enabled: true, statusErr: errors.New("Agent absent")},
		{name: "failed status cannot claim success", loaded: true, statusErr: errors.New("invalid response")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socketPath := testutil.SystemProbeSocketPath(t, "inventory")
			overrides := map[string]any{"system_probe_config.sysprobe_socket": socketPath}
			if tc.configured {
				overrides["dynamic_instrumentation.enabled"] = tc.enabled
			}
			ia := getTestInventoryPayload(t, nil, overrides)
			fetchSystemProbeModuleLoaded = func(ctx context.Context, client *http.Client, name sysprobetypes.ModuleName) (bool, error) {
				require.Equal(t, sysprobetypes.DynamicInstrumentationModule, name)
				require.Same(t, sysprobeclient.Get(socketPath), client)
				deadline, ok := ctx.Deadline()
				require.True(t, ok, "inventory must not wait indefinitely for system-probe")
				require.LessOrEqual(t, time.Until(deadline), time.Second)
				return tc.loaded, tc.statusErr
			}
			ia.fetchSystemProbeMetadata()
			require.Equal(t, tc.want, ia.Get()["feature_dynamic_instrumentation_enabled"])

			// The value must reach the serialized inventory payload without
			// rewriting the explicit setting or manufacturing user intent.
			data, err := ia.data.GetPayload(nil, "test-uuid").MarshalJSON()
			require.NoError(t, err)
			var payload struct {
				Metadata map[string]any `json:"agent_metadata"`
			}
			require.NoError(t, json.Unmarshal(data, &payload))
			require.Equal(t, tc.want, payload.Metadata["feature_dynamic_instrumentation_enabled"])
			cfg, ok := ia.sysprobeConf.Get()
			require.True(t, ok)
			require.Equal(t, tc.configured, cfg.IsConfigured("dynamic_instrumentation.enabled"))
			require.Equal(t, tc.enabled, cfg.GetBool("dynamic_instrumentation.enabled"))
		})
	}
}

func TestDynamicInstrumentationInventoryClearsStaleLoadedStatus(t *testing.T) {
	ia := getTestInventoryPayload(t, nil, nil)
	stubSystemProbeModuleLoaded(t, true, nil)
	ia.fetchSystemProbeMetadata()
	require.Equal(t, true, ia.Get()["feature_dynamic_instrumentation_enabled"])

	stubSystemProbeModuleLoaded(t, false, errors.New("system-probe stopped"))
	ia.fetchSystemProbeMetadata()
	require.Equal(t, false, ia.Get()["feature_dynamic_instrumentation_enabled"])
}

func TestDynamicInstrumentationInventoryWithoutSystemProbeConfig(t *testing.T) {
	ia := getTestInventoryPayload(t, nil, nil)
	ia.sysprobeConf = option.None[sysprobeconfig.Component]()
	fetchSystemProbeModuleLoaded = func(context.Context, *http.Client, sysprobetypes.ModuleName) (bool, error) {
		t.Fatal("must not query system-probe when its configuration is unavailable")
		return false, nil
	}
	ia.fetchSystemProbeMetadata()
	require.Equal(t, false, ia.Get()["feature_dynamic_instrumentation_enabled"])
}
