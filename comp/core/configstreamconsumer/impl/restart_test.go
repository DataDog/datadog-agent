// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build test

package configstreamconsumerimpl

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	configstreamconsumer "github.com/DataDog/datadog-agent/comp/core/configstreamconsumer/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/configstreambootstrap"
	pkglog "github.com/DataDog/datadog-agent/pkg/util/log"
)

func newMetricsTestConsumer(t *testing.T, clientName string) (*consumer, telemetry.Mock) {
	t.Helper()
	tel := telemetrymock.New(t)
	c := &consumer{
		log:       pkglog.NewWrapper(2),
		telemetry: tel,
		params:    configstreamconsumer.NewParams(clientName, ""),
	}
	c.initMetrics()
	return c, tel
}

// gaugeSettings returns the setting tag of every series of a configstream_consumer gauge.
func gaugeSettings(t *testing.T, tel telemetry.Mock, name string) []string {
	t.Helper()
	metrics, err := tel.GetGaugeMetric("configstream_consumer", name)
	if err != nil {
		// The mock reports a gauge without series as missing.
		require.ErrorContains(t, err, "not found")
		return nil
	}
	settings := make([]string, 0, len(metrics))
	for _, m := range metrics {
		settings = append(settings, m.Tags()["setting"])
	}
	return settings
}

func TestTrackRestartRequiredReportsSettingsReadAtStartup(t *testing.T) {
	configstreambootstrap.ResetGlobalConfig(t)
	cfg := configstreambootstrap.Config()
	c, tel := newMetricsTestConsumer(t, "trace-agent")

	const sampler = "apm_config.probabilistic_sampler.enabled"
	keys := []string{sampler, "log_level", "site"}

	before := captureValues(cfg, keys)
	cfg.Set(sampler, true, pkgconfigmodel.SourceFile)
	cfg.Set("log_level", "debug", pkgconfigmodel.SourceFile)
	c.trackRestartRequired(before)

	// log_level is applied as it changes; the sampler is read once at startup.
	require.Equal(t, []string{sampler}, gaugeSettings(t, tel, "restart_required_settings"))
	require.Contains(t, c.restartPending, sampler)

	// Changing it again keeps the value the process started on.
	before = captureValues(cfg, keys)
	cfg.Set(sampler, false, pkgconfigmodel.SourceAgentRuntime)
	cfg.UnsetForSource(sampler, pkgconfigmodel.SourceFile)
	c.trackRestartRequired(before)
	require.Empty(t, c.restartPending, "the setting is back to the value the process started on")
	require.Empty(t, gaugeSettings(t, tel, "restart_required_settings"))
}

func TestIsHotReloaded(t *testing.T) {
	configstreambootstrap.ResetGlobalConfig(t)
	cfg := configstreambootstrap.Config()
	endpoints := func(apiKey string, hosts ...string) map[string][]string {
		out := make(map[string][]string, len(hosts))
		for _, host := range hosts {
			out[host] = []string{apiKey}
		}
		return out
	}
	tests := []struct {
		name             string
		client, key      string
		startup, current any
		// apmAPIKey configures the deprecated apm_config.api_key, which stops trace-agent's api_key refresh.
		apmAPIKey bool
		hot       bool
	}{
		{name: "log level, in every agent", client: "security-agent", key: "log_level", startup: "info", current: "debug", hot: true},
		{name: "namespaced log level", client: "trace-agent", key: "apm_config.log_level", current: "debug", hot: true},
		{name: "read once at startup", client: "trace-agent", key: "apm_config.profiling_additional_endpoints", hot: false},
		{name: "api key in an agent that doesn't refresh it", client: "security-agent", key: "api_key", startup: "a", current: "b", hot: false},
		{name: "api key rotation", client: "trace-agent", key: "api_key", startup: "a", current: "b", hot: true},
		{name: "api key overridden by apm_config.api_key", client: "trace-agent", key: "api_key", startup: "a", current: "b", apmAPIKey: true, hot: false},
		{name: "app key rotation", client: "trace-agent", key: "app_key", startup: "a", current: "b", hot: true},
		// The AI Guard route is only registered when an application key is set at startup.
		{name: "app key added after startup", client: "trace-agent", key: "app_key", startup: "", current: "b", hot: false},
		{name: "endpoint key rotation", client: "trace-agent", key: "apm_config.additional_endpoints", startup: endpoints("a", "https://a"), current: endpoints("b", "https://a"), hot: true},
		// The running writer only sends to the hosts it started with.
		{name: "endpoint host added", client: "trace-agent", key: "apm_config.additional_endpoints", startup: endpoints("a", "https://a"), current: endpoints("a", "https://a", "https://b"), hot: false},
		{name: "endpoint host removed", client: "process-agent", key: "additional_endpoints", startup: endpoints("a", "https://a", "https://b"), current: endpoints("a", "https://a"), hot: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.apmAPIKey {
				// Undeclared in the schema: datadog.yaml still loads it, while Set needs the dynamic schema.
				configstreambootstrap.UseDynamicSchema(t)
				cfg.Set("apm_config.api_key", "apm-key", pkgconfigmodel.SourceFile)
				t.Cleanup(func() { cfg.UnsetForSource("apm_config.api_key", pkgconfigmodel.SourceFile) })
			}
			c, _ := newMetricsTestConsumer(t, tt.client)
			require.Equal(t, tt.hot, c.isHotReloaded(tt.key, tt.startup, tt.current))
		})
	}
}

func TestTrackRestartRequiredIgnoresAnAppKeyRotation(t *testing.T) {
	configstreambootstrap.ResetGlobalConfig(t)
	cfg := configstreambootstrap.Config()
	cfg.Set("app_key", "startup-key", pkgconfigmodel.SourceFile)

	// Started with one: rotating it, even through an empty value, is applied on the fly.
	c, tel := newMetricsTestConsumer(t, "trace-agent")
	for _, next := range []string{"", "rotated-key"} {
		before := captureValues(cfg, []string{"app_key"})
		cfg.Set("app_key", next, pkgconfigmodel.SourceFile)
		c.trackRestartRequired(before)
	}
	require.Empty(t, c.restartPending)
	require.Empty(t, gaugeSettings(t, tel, "restart_required_settings"))
}

// warnRecorder keeps the warnings logged through it and passes everything else to the embedded logger.
type warnRecorder struct {
	log.Component
	warnings []string
}

func (w *warnRecorder) Warnf(format string, params ...interface{}) error {
	w.warnings = append(w.warnings, fmt.Sprintf(format, params...))
	return nil
}

func recordWarnings(t *testing.T, c *consumer) *warnRecorder {
	t.Helper()
	recorder := &warnRecorder{Component: logmock.New(t)}
	c.log = recorder
	return recorder
}

func TestRestartWarningNamesTheSettingAndTheAgentToRestart(t *testing.T) {
	configstreambootstrap.ResetGlobalConfig(t)
	cfg := configstreambootstrap.Config()
	c, _ := newMetricsTestConsumer(t, "trace-agent")
	recorder := recordWarnings(t, c)
	change := func(key string, value any) {
		before := captureValues(cfg, []string{key})
		cfg.Set(key, value, pkgconfigmodel.SourceFile)
		c.trackRestartRequired(before)
	}

	// While components are still being constructed, one may already have read the new value.
	change("apm_config.probabilistic_sampler.enabled", true)
	require.Equal(t, []string{"configstreamconsumer[trace-agent]: these settings changed on the core Agent while trace-agent was starting, and may only take effect once trace-agent restarts: apm_config.probabilistic_sampler.enabled"}, recorder.warnings)

	c.started.Store(true)
	change("apm_config.receiver_port", 8127)
	require.Len(t, recorder.warnings, 2)
	require.Equal(t, "configstreamconsumer[trace-agent]: these settings changed on the core Agent after trace-agent started, and only take effect once trace-agent restarts: apm_config.receiver_port", recorder.warnings[1])

	// A setting already pending isn't warned about again.
	change("apm_config.receiver_port", 8128)
	require.Len(t, recorder.warnings, 2)
}
