// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build test

package configstreamconsumerimpl

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	configstreamconsumer "github.com/DataDog/datadog-agent/comp/core/configstreamconsumer/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/configstreambootstrap"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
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

func TestEqualSettingValues(t *testing.T) {
	// Numbers cross the wire as float64.
	require.True(t, equalSettingValues(5, float64(5)))
	require.True(t, equalSettingValues(true, true))
	require.False(t, equalSettingValues("datadoghq.eu", "datadoghq.com"))
	require.True(t, equalSettingValues([]string{"a", "b"}, []any{"a", "b"}))
	// YAML decodes maps with interface keys, which a JSON round trip can't handle as is.
	require.True(t, equalSettingValues(map[interface{}]interface{}{"k": 1}, map[string]any{"k": float64(1)}))
	require.False(t, equalSettingValues("", nil))
}

// coreSnapshot streams this process's config as the core Agent's, with overrides on top.
func coreSnapshot(t *testing.T, overrides ...*pb.ConfigSetting) *pb.ConfigSnapshot {
	t.Helper()
	local := configstreambootstrap.Config()
	settings, _ := local.AllFlattenedSettingsWithSequenceID()
	byKey := make(map[string]*pb.ConfigSetting, len(settings))
	for key, value := range settings {
		if value == nil {
			continue
		}
		byKey[key] = &pb.ConfigSetting{Key: key, Value: mustStreamedValue(t, value), Source: string(local.GetSource(key))}
	}
	for _, o := range overrides {
		byKey[o.Key] = o
	}
	return &pb.ConfigSnapshot{Settings: slices.Collect(maps.Values(byKey))}
}

// mustStreamedValue converts a local value to the one the core Agent would stream for it.
func mustStreamedValue(t *testing.T, v any) *structpb.Value {
	t.Helper()
	normalized, err := normalizeSettingValue(v)
	require.NoError(t, err)
	value, err := structpb.NewValue(normalized)
	require.NoError(t, err)
	return value
}

// reported returns the local source of each reported mismatch among keys.
func reported(c *consumer, keys ...string) map[string]pkgconfigmodel.Source {
	out := make(map[string]pkgconfigmodel.Source)
	for _, key := range keys {
		if source, ok := c.reportedShadowDiffs[key]; ok {
			out[key] = source
		}
	}
	return out
}

func setting(key string, value *structpb.Value, source pkgconfigmodel.Source) *pb.ConfigSetting {
	return &pb.ConfigSetting{Key: key, Value: value, Source: string(source)}
}

func TestCompareShadowFollowsTheStream(t *testing.T) {
	t.Setenv("DD_APM_RECEIVER_PORT", "8127")
	t.Setenv("DD_APM_PROBABILISTIC_SAMPLER_ENABLED", "true")
	configstreambootstrap.ResetGlobalConfig(t)
	const port, sampler = "apm_config.receiver_port", "apm_config.probabilistic_sampler.enabled"

	c, tel := newMetricsTestConsumer(t, "trace-agent")
	update := func(s *pb.ConfigSetting) {
		c.applyShadowUpdate(&pb.ConfigUpdate{Setting: s})
		c.compareShadow([]string{s.Key})
	}
	c.applyShadowSnapshot(coreSnapshot(t, setting(port, structpb.NewNumberValue(8126), pkgconfigmodel.SourceDefault)))
	c.compareShadow(nil)
	require.Equal(t, map[string]pkgconfigmodel.Source{port: pkgconfigmodel.SourceEnvVar}, reported(c, port, sampler))

	// The core Agent catches up on the port, and drops the sampler, which falls back to its default.
	update(setting(port, structpb.NewNumberValue(8127), pkgconfigmodel.SourceFile))
	update(&pb.ConfigSetting{Key: sampler, Value: structpb.NewBoolValue(false), Source: string(pkgconfigmodel.SourceDefault), UnsetSource: string(pkgconfigmodel.SourceEnvVar)})

	require.Equal(t, map[string]pkgconfigmodel.Source{sampler: pkgconfigmodel.SourceEnvVar}, reported(c, port, sampler))
	require.Contains(t, gaugeSettings(t, tel, "shadow_config_diffs"), sampler)
	require.NotContains(t, gaugeSettings(t, tel, "shadow_config_diffs"), port)
}

func TestCompareShadowSkipsSourcesStreamingKeeps(t *testing.T) {
	configstreambootstrap.ResetGlobalConfig(t)
	cfg := configstreambootstrap.Config()
	for key, source := range map[string]pkgconfigmodel.Source{
		"site":                            pkgconfigmodel.SourceFile,
		"apm_config.receiver_port":        pkgconfigmodel.SourceFleetPolicies,
		"apm_config.enable_rare_sampler":  pkgconfigmodel.SourceAgentRuntime,
		"runtime_security_config.enabled": pkgconfigmodel.SourceAdditionalConfigFile,
	} {
		value := map[string]any{"site": "datadoghq.eu", "apm_config.receiver_port": 8127, "apm_config.enable_rare_sampler": true, "runtime_security_config.enabled": true}[key]
		cfg.Set(key, value, source)
		t.Cleanup(func() { cfg.UnsetForSource(key, source) })
	}
	c, tel := newMetricsTestConsumer(t, "trace-agent")
	c.applyShadowSnapshot(coreSnapshot(t,
		setting("site", structpb.NewStringValue("datadoghq.com"), pkgconfigmodel.SourceDefault),
		setting("apm_config.receiver_port", structpb.NewNumberValue(9000), pkgconfigmodel.SourceFile),
		setting("apm_config.enable_rare_sampler", structpb.NewBoolValue(false), pkgconfigmodel.SourceDefault),
		setting("runtime_security_config.enabled", structpb.NewBoolValue(false), pkgconfigmodel.SourceDefault),
	))
	c.compareShadow(nil)

	require.Equal(t, map[string]pkgconfigmodel.Source{
		"site":                     pkgconfigmodel.SourceFile,
		"apm_config.receiver_port": pkgconfigmodel.SourceFleetPolicies,
	}, reported(c, "site", "apm_config.receiver_port", "apm_config.enable_rare_sampler", "runtime_security_config.enabled"),
		"the process overrides agent-runtime values and merges security-agent.yaml on top of the stream")

	metrics, err := tel.GetGaugeMetric("configstream_consumer", "shadow_config_diffs")
	require.NoError(t, err)
	for _, m := range metrics {
		if m.Tags()["setting"] == "apm_config.receiver_port" {
			require.Equal(t, map[string]string{"setting": "apm_config.receiver_port", "local_source": "fleet-policies", "install_method": "unknown", "install_method_version": "unknown"}, m.Tags())
		}
	}
}

func TestShadowWarningNamesSettingsAndSourcesButNeverValues(t *testing.T) {
	t.Setenv("DD_HOSTNAME", "local-only-hostname")
	configstreambootstrap.ResetGlobalConfig(t)
	c, _ := newMetricsTestConsumer(t, "trace-agent")
	recorder := recordWarnings(t, c)
	c.applyShadowSnapshot(coreSnapshot(t, setting("hostname", structpb.NewStringValue("core-only-hostname"), pkgconfigmodel.SourceFile)))

	c.compareShadow(nil)
	require.Equal(t, []string{
		"configstreamconsumer[trace-agent]: these settings are set to different values on this process and on the core Agent, whose value config streaming would apply: hostname (environment-variable)",
	}, recorder.warnings)

	// The same mismatches don't warn again.
	c.compareShadow(nil)
	require.Len(t, recorder.warnings, 1)
}
