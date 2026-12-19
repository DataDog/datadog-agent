// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build test

package configstreamconsumerimpl

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	configstreamconsumer "github.com/DataDog/datadog-agent/comp/core/configstreamconsumer/def"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
)

func isEnabled(cliConfigPath string) bool {
	enabled, _ := consumerModes(cliConfigPath)
	return enabled
}

func isShadowEnabled(cliConfigPath string) bool {
	_, shadow := consumerModes(cliConfigPath)
	return shadow
}

func TestIsEnabled(t *testing.T) {
	t.Run("yaml disables the consumer", func(t *testing.T) {
		os.Unsetenv(enabledEnvVar)
		path := writeYAML(t, `
remote_agent:
  configstream:
    consumer:
      enabled: false
`)
		require.False(t, isEnabled(path))
	})

	t.Run("yaml enables the consumer", func(t *testing.T) {
		os.Unsetenv(enabledEnvVar)
		path := writeYAML(t, `
remote_agent:
  configstream:
    consumer:
      enabled: true
`)
		require.True(t, isEnabled(path))
	})

	t.Run("env var overrides yaml", func(t *testing.T) {
		t.Setenv(enabledEnvVar, "true")
		path := writeYAML(t, `
remote_agent:
  configstream:
    consumer:
      enabled: false
`)
		require.True(t, isEnabled(path))
	})

	t.Run("env var disables the default", func(t *testing.T) {
		t.Setenv(enabledEnvVar, "false")
		path := writeYAML(t, "")
		require.False(t, isEnabled(path))
	})

	t.Run("missing yaml falls back to the default", func(t *testing.T) {
		os.Unsetenv(enabledEnvVar)
		require.Equal(t, defaultEnabled, isEnabled("/does/not/exist/datadog.yaml"))
	})
}

func TestIsShadowEnabled(t *testing.T) {
	t.Run("on by default", func(t *testing.T) {
		os.Unsetenv(shadowEnabledEnvVar)
		require.True(t, isShadowEnabled(writeYAML(t, "")))
		require.Equal(t, defaultShadowEnabled, isShadowEnabled("/does/not/exist/datadog.yaml"))
	})

	t.Run("yaml opts out", func(t *testing.T) {
		os.Unsetenv(shadowEnabledEnvVar)
		require.False(t, isShadowEnabled(writeYAML(t, `
remote_agent:
  configstream:
    consumer:
      shadow:
        enabled: false
`)))
	})

	t.Run("env var overrides yaml", func(t *testing.T) {
		t.Setenv(shadowEnabledEnvVar, "true")
		require.True(t, isShadowEnabled(writeYAML(t, `
remote_agent:
  configstream:
    consumer:
      shadow:
        enabled: false
`)))
		t.Setenv(shadowEnabledEnvVar, "false")
		require.False(t, isShadowEnabled(writeYAML(t, "")))
	})
}

func TestNewComponentOnlySubscribesInShadowModeWhenEnabled(t *testing.T) {
	t.Setenv(enabledEnvVar, "false")
	newComp := func(t *testing.T, yaml string) (Provides, *compdef.TestLifecycle) {
		lc := compdef.NewTestLifecycle(t)
		provides, err := NewComponent(Requires{
			Lifecycle: lc,
			Telemetry: telemetrymock.New(t),
			Params:    configstreamconsumer.NewParams("trace-agent", writeYAML(t, yaml)),
		})
		require.NoError(t, err)
		return provides, lc
	}

	os.Unsetenv(shadowEnabledEnvVar)
	provides, lc := newComp(t, "")
	require.IsType(t, &consumer{}, provides.Comp)
	require.False(t, provides.Comp.IsActive())
	lc.AssertHooksNumber(1)

	// An opt-out leaves nothing to start, so no stream is ever opened.
	provides, lc = newComp(t, `
remote_agent:
  configstream:
    consumer:
      shadow:
        enabled: false
`)
	require.IsType(t, noopConsumer{}, provides.Comp)
	lc.AssertHooksNumber(0)
}

func TestNewComponentShadowOnlyNeverEnforces(t *testing.T) {
	t.Setenv(enabledEnvVar, "true")
	os.Unsetenv(shadowEnabledEnvVar)
	lc := compdef.NewTestLifecycle(t)
	provides, err := NewComponent(Requires{
		Lifecycle: lc,
		Telemetry: telemetrymock.New(t),
		Params:    configstreamconsumer.NewParams("otel-agent", writeYAML(t, ""), configstreamconsumer.WithShadowOnly()),
	})
	require.NoError(t, err)
	require.IsType(t, &consumer{}, provides.Comp)
	require.True(t, provides.Comp.(*consumer).shadow)
}
