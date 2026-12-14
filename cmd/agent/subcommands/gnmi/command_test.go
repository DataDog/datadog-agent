// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test && gnmi

package gnmi

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/cmd/agent/command"
	"github.com/DataDog/datadog-agent/comp/core"
	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/client"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func TestSubscribeCommandOneShot(t *testing.T) {
	fxutil.TestOneShotSubcommand(t,
		Commands(&command.GlobalParams{}),
		[]string{"gnmi", "subscribe", "--address", "router-1", "--interval", "3s"},
		runSubscribe,
		func(_ core.BundleParams, params *cliParams) {
			assert.Equal(t, "router-1", params.address)
			assert.Equal(t, 3*time.Second, params.interval)
			assert.True(t, params.useTLS)
		})
}

func TestFormatCacheKey(t *testing.T) {
	key := formatCacheKey(client.CachedValue{
		Key: client.CacheKey{
			Path: "/system/state/hostname",
		},
	})
	assert.Equal(t, "/system/state/hostname", key)

	key = formatCacheKey(client.CachedValue{
		Key: client.CacheKey{
			Path: "/interfaces/interface/state/counters/in-octets",
			Keys: map[string]string{"name": "eth0"},
		},
	})
	assert.Equal(t, "/interfaces/interface/state/counters/in-octets{name=eth0}", key)
}

func TestFormatRejectedSubscriptions(t *testing.T) {
	lines := formatRejectedSubscriptions(map[string]string{
		"/z": "device error\nsecond line",
		"/a": "NotFound: missing",
	})
	require.Len(t, lines, 2)
	require.Equal(t, `rejected_path="/a" error="NotFound: missing"`, lines[0])
	require.Equal(t, `rejected_path="/z" error="device error\nsecond line"`, lines[1])
	require.Empty(t, formatRejectedSubscriptions(nil))
}

func TestCommandsRegistersSubscribeAndPreviewMetrics(t *testing.T) {
	commands := Commands(&command.GlobalParams{})
	require.Len(t, commands, 1)
	require.Len(t, commands[0].Commands(), 2)

	names := []string{
		commands[0].Commands()[0].Name(),
		commands[0].Commands()[1].Name(),
	}
	assert.ElementsMatch(t, []string{"subscribe", "preview-metrics"}, names)

	subscribe, _, err := commands[0].Find([]string{"subscribe"})
	require.NoError(t, err)
	assert.Equal(t, "true", subscribe.Flags().Lookup("use-tls").DefValue)
	preview, _, err := commands[0].Find([]string{"preview-metrics"})
	require.NoError(t, err)
	assert.Equal(t, "true", preview.Flags().Lookup("use-tls").DefValue)
}

func TestValidatePreviewMetricsParams(t *testing.T) {
	require.Error(t, validatePreviewMetricsParams(nil))
	require.Error(t, validatePreviewMetricsParams(&previewMetricsParams{cliParams: &cliParams{}}))
	require.Error(t, validatePreviewMetricsParams(&previewMetricsParams{
		cliParams: &cliParams{interval: time.Second},
		once:      true,
		timeout:   0,
	}))
	require.NoError(t, validatePreviewMetricsParams(&previewMetricsParams{
		cliParams: &cliParams{interval: time.Second},
		once:      true,
		timeout:   time.Second,
	}))
}

func TestValidateSubscribeParams(t *testing.T) {
	require.Error(t, validateSubscribeParams(nil))
	require.Error(t, validateSubscribeParams(&cliParams{}))
	require.Error(t, validateSubscribeParams(&cliParams{interval: -time.Second}))
	require.NoError(t, validateSubscribeParams(&cliParams{interval: time.Second}))
}

// The password must never be passed as a flag: it would be visible in the
// process list and shell history.
func TestSubscribeHasNoPasswordFlag(t *testing.T) {
	subscribe := Commands(&command.GlobalParams{})[0].Commands()[0]
	assert.Nil(t, subscribe.Flags().Lookup("password"))
	assert.Contains(t, subscribe.Long, passwordEnvVar)
}

func TestResolveSubscribeTargetPassword(t *testing.T) {
	profilePath := filepath.Join(t.TempDir(), "profile.yaml")
	require.NoError(t, os.WriteFile(profilePath, []byte(`metrics:
  - path: /system/state/uptime
    metric: snmp.sysUpTime
    type: gauge
`), 0o600))
	newParams := func() *cliParams {
		return &cliParams{address: "10.0.0.1", username: "admin", profile: profilePath, useTLS: true, instanceIndex: -1}
	}

	t.Run("from environment variable", func(t *testing.T) {
		t.Setenv(passwordEnvVar, "from-env")
		instance, _, err := resolveSubscribeTarget(config.NewMock(t), newParams())
		require.NoError(t, err)
		assert.Equal(t, "from-env", instance.Password)
	})

	t.Run("missing password names the supported sources", func(t *testing.T) {
		t.Setenv(passwordEnvVar, "")
		_, _, err := resolveSubscribeTarget(config.NewMock(t), newParams())
		require.Error(t, err)
		assert.Contains(t, err.Error(), passwordEnvVar)
		assert.Contains(t, err.Error(), "--instance")
	})
}

func TestResolveSubscribeTargetNamespace(t *testing.T) {
	profilePath := filepath.Join(t.TempDir(), "profile.yaml")
	require.NoError(t, os.WriteFile(profilePath, []byte(`metrics:
  - path: /system/state/uptime
    metric: snmp.sysUpTime
    type: gauge
`), 0o600))
	t.Setenv(passwordEnvVar, "pw")
	params := &cliParams{address: "10.0.0.1", username: "admin", profile: profilePath, useTLS: true, instanceIndex: -1}

	instance, _, err := resolveSubscribeTarget(config.NewMock(t), params)
	require.NoError(t, err)
	assert.Equal(t, "default", instance.Namespace)

	cfg := config.NewMockWithOverrides(t, map[string]interface{}{"network_devices.namespace": "gnmi-lab"})
	instance, _, err = resolveSubscribeTarget(cfg, params)
	require.NoError(t, err)
	assert.Equal(t, "gnmi-lab", instance.Namespace)
}
