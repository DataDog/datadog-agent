// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build test

package configstreamconsumerimpl

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/configstreambootstrap"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

func TestEqualSettingValues(t *testing.T) {
	// Numbers cross the wire as float64.
	require.True(t, equalSettingValues(5, float64(5)))
	require.True(t, equalSettingValues(true, true))
	require.False(t, equalSettingValues("datadoghq.eu", "datadoghq.com"))
	require.True(t, equalSettingValues([]string{"a", "b"}, []any{"a", "b"}))
	// YAML decodes maps with interface keys, which a JSON round trip can't handle as is.
	require.True(t, equalSettingValues(map[interface{}]interface{}{"k": 1}, map[string]any{"k": float64(1)}))
	// The core Agent never sends nil settings, so an absent value and an empty one look alike.
	require.True(t, equalSettingValues("", nil))
	require.True(t, equalSettingValues([]string{}, nil))
	require.False(t, equalSettingValues("value", nil))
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

// reported returns the kind and origin of each reported mismatch among keys.
func reported(c *consumer, keys ...string) map[string]string {
	out := make(map[string]string)
	for _, key := range keys {
		if diff, ok := c.reportedShadowDiffs[key]; ok {
			out[key] = diff.kind + " " + diff.origin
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
	t.Setenv("DD_LOG_LEVEL", "debug")
	configstreambootstrap.ResetGlobalConfig(t)
	const port, sampler = "apm_config.receiver_port", "apm_config.probabilistic_sampler.enabled"

	c, tel := newMetricsTestConsumer(t, "trace-agent")
	update := func(s *pb.ConfigSetting) {
		c.applyShadowUpdate(&pb.ConfigUpdate{Setting: s})
		c.compareShadow(c.keysAffectedBy(s.Key))
	}
	// The core Agent leaves the port at its default; everything else matches.
	c.applyShadowSnapshot(coreSnapshot(t, setting(port, structpb.NewNumberValue(8126), pkgconfigmodel.SourceDefault)))
	c.compareShadow(nil)
	require.Equal(t, map[string]string{port: "local_only DD_APM_RECEIVER_PORT"}, reported(c, port, sampler, "log_level"))

	// An unrelated update leaves the report alone.
	update(setting("site", structpb.NewStringValue("datadoghq.eu"), pkgconfigmodel.SourceFile))
	require.Equal(t, map[string]string{port: "local_only DD_APM_RECEIVER_PORT"}, reported(c, port, sampler, "log_level"))

	// The core Agent drops the sampler, so it falls back to the default.
	update(&pb.ConfigSetting{Key: sampler, Value: structpb.NewBoolValue(false), Source: string(pkgconfigmodel.SourceDefault), UnsetSource: string(pkgconfigmodel.SourceEnvVar)})
	// The core Agent catches up on the port.
	update(setting(port, structpb.NewNumberValue(8127), pkgconfigmodel.SourceFile))
	// The namespaced level is what trace-agent would run log_level on: both set it, differently.
	update(setting("apm_config.log_level", structpb.NewStringValue("info"), pkgconfigmodel.SourceFile))

	require.Equal(t, map[string]string{
		sampler:     "local_only DD_APM_PROBABILISTIC_SAMPLER_ENABLED",
		"log_level": "conflict DD_LOG_LEVEL",
	}, reported(c, port, sampler, "log_level"))
	require.Subset(t, gaugeSettings(t, tel, "shadow_config_diffs"), []string{sampler, "log_level"})
	require.NotContains(t, gaugeSettings(t, tel, "shadow_config_diffs"), port)
}

func TestCompareShadowReportsEverySourceButAgentRuntime(t *testing.T) {
	configstreambootstrap.ResetGlobalConfig(t)
	cfg := configstreambootstrap.Config()
	for key, source := range map[string]pkgconfigmodel.Source{
		"site":                           pkgconfigmodel.SourceFile,
		"apm_config.receiver_port":       pkgconfigmodel.SourceFleetPolicies,
		"apm_config.enable_rare_sampler": pkgconfigmodel.SourceAgentRuntime,
	} {
		value := map[string]any{"site": "datadoghq.eu", "apm_config.receiver_port": 8127, "apm_config.enable_rare_sampler": true}[key]
		cfg.Set(key, value, source)
		t.Cleanup(func() { cfg.UnsetForSource(key, source) })
	}
	c, tel := newMetricsTestConsumer(t, "trace-agent")
	c.applyShadowSnapshot(coreSnapshot(t,
		setting("site", structpb.NewStringValue("datadoghq.com"), pkgconfigmodel.SourceDefault),
		setting("apm_config.receiver_port", structpb.NewNumberValue(9000), pkgconfigmodel.SourceFile),
		setting("apm_config.enable_rare_sampler", structpb.NewBoolValue(false), pkgconfigmodel.SourceDefault),
	))
	c.compareShadow(nil)

	require.Equal(t, map[string]string{
		"site":                     "local_only file",
		"apm_config.receiver_port": "conflict fleet-policies",
	}, reported(c, "site", "apm_config.receiver_port", "apm_config.enable_rare_sampler"),
		"the process overrides an agent-runtime value whatever is streamed")

	metrics, err := tel.GetGaugeMetric("configstream_consumer", "shadow_config_diffs")
	require.NoError(t, err)
	for _, m := range metrics {
		if m.Tags()["setting"] == "apm_config.receiver_port" {
			require.Equal(t, map[string]string{"setting": "apm_config.receiver_port", "kind": "conflict", "local_source": "fleet-policies", "install_method": "unknown"}, m.Tags())
		}
	}
}

func TestCompareShadowResolvesLogLevelOverridesLikeStreaming(t *testing.T) {
	t.Setenv("DD_LOG_LEVEL", "debug")
	configstreambootstrap.ResetGlobalConfig(t)
	snapshot := func(baseSource pkgconfigmodel.Source) *pb.ConfigSnapshot {
		return coreSnapshot(t,
			setting("log_level", structpb.NewStringValue("debug"), baseSource),
			setting("apm_config.log_level", structpb.NewStringValue("info"), pkgconfigmodel.SourceFile),
		)
	}

	// The namespaced level replaces a file-sourced base, so trace-agent would run on info.
	c, _ := newMetricsTestConsumer(t, "trace-agent")
	c.applyShadowSnapshot(snapshot(pkgconfigmodel.SourceFile))
	c.compareShadow(nil)
	require.Contains(t, c.reportedShadowDiffs, "log_level")

	// A base set with `agent config set` outranks the override, so trace-agent would keep debug.
	c, _ = newMetricsTestConsumer(t, "trace-agent")
	c.applyShadowSnapshot(snapshot(pkgconfigmodel.SourceCLI))
	c.compareShadow(nil)
	require.NotContains(t, c.reportedShadowDiffs, "log_level")

	// system-probe's override targets its own config object, so the streamed base is what it compares.
	c, _ = newMetricsTestConsumer(t, "system-probe")
	c.applyShadowSnapshot(coreSnapshot(t,
		setting("log_level", structpb.NewStringValue("debug"), pkgconfigmodel.SourceFile),
		setting("system_probe.log_level", structpb.NewStringValue("info"), pkgconfigmodel.SourceFile),
	))
	c.compareShadow(nil)
	require.NotContains(t, c.reportedShadowDiffs, "log_level")
}

func TestCompareShadowAttributesResolvedSecretsToTheirHandle(t *testing.T) {
	t.Setenv("DD_API_KEY", "ENC[api_key]")
	configstreambootstrap.ResetGlobalConfig(t)
	cfg := configstreambootstrap.Config()
	// What the secrets backend writes once it resolves the handle.
	cfg.Set("api_key", "resolved-local-key", pkgconfigmodel.SourceSecret)
	t.Cleanup(func() { cfg.UnsetForSource("api_key", pkgconfigmodel.SourceSecret) })
	coreKey := setting("api_key", structpb.NewStringValue("resolved-core-key"), pkgconfigmodel.SourceSecret)

	c, _ := newMetricsTestConsumer(t, "trace-agent")
	c.applyShadowSnapshot(coreSnapshot(t, coreKey))
	c.compareShadow(nil)
	require.Equal(t, map[string]string{"api_key": "conflict DD_API_KEY"}, reported(c, "api_key"))

	// The same resolved credential on both sides is no mismatch.
	c.applyShadowSnapshot(coreSnapshot(t))
	c.compareShadow(nil)
	require.Empty(t, reported(c, "api_key"))

	// A fleet policy's handle masks the env var's.
	cfg.Set("api_key", "ENC[fleet_api_key]", pkgconfigmodel.SourceFleetPolicies)
	t.Cleanup(func() { cfg.UnsetForSource("api_key", pkgconfigmodel.SourceFleetPolicies) })
	c.applyShadowSnapshot(coreSnapshot(t, coreKey))
	c.compareShadow(nil)
	require.Equal(t, map[string]string{"api_key": "conflict fleet-policies"}, reported(c, "api_key"))
}

func TestShadowWarningNamesSettingsAndOriginsButNeverValues(t *testing.T) {
	t.Setenv("DD_APM_RECEIVER_PORT", "8127")
	t.Setenv("DD_HOSTNAME", "local-only-hostname")
	configstreambootstrap.ResetGlobalConfig(t)
	c, _ := newMetricsTestConsumer(t, "trace-agent")
	recorder := recordWarnings(t, c)
	c.applyShadowSnapshot(coreSnapshot(t,
		setting("apm_config.receiver_port", structpb.NewNumberValue(8126), pkgconfigmodel.SourceDefault),
		setting("hostname", structpb.NewStringValue("core-only-hostname"), pkgconfigmodel.SourceFile),
	))

	c.compareShadow(nil)
	require.Equal(t, []string{
		"configstreamconsumer[trace-agent]: these settings are set on this process but left at their default on the core Agent, which config streaming would apply instead; set them on the core Agent: DD_APM_RECEIVER_PORT (apm_config.receiver_port)",
		"configstreamconsumer[trace-agent]: these settings are set to different values on this process and on the core Agent, whose value config streaming would apply: DD_HOSTNAME (hostname)",
	}, recorder.warnings)

	// The same mismatches don't warn again.
	c.compareShadow(nil)
	require.Len(t, recorder.warnings, 2)
}

func TestCompareShadowReportsProxyEnvVarsWithoutTheirURLs(t *testing.T) {
	t.Setenv("DD_PROXY_HTTPS", "http://user:local-proxy-secret@local-proxy:3128")
	configstreambootstrap.ResetGlobalConfig(t)
	// The proxy loader, not the env layer, reads DD_PROXY_*.
	configstreambootstrap.LoadProxyFromEnv()
	cfg := configstreambootstrap.Config()
	require.Equal(t, pkgconfigmodel.SourceConfigPostInit, cfg.GetSource("proxy.https"))

	c, tel := newMetricsTestConsumer(t, "trace-agent")
	recorder := recordWarnings(t, c)
	c.applyShadowSnapshot(coreSnapshot(t, setting("proxy.https", structpb.NewStringValue("http://core-proxy:3128"), pkgconfigmodel.SourceConfigPostInit)))
	c.compareShadow(nil)

	require.Equal(t, map[string]string{"proxy.https": "conflict DD_PROXY_HTTPS"}, reported(c, "proxy.https"))
	require.Contains(t, gaugeSettings(t, tel, "shadow_config_diffs"), "proxy.https")
	require.Len(t, recorder.warnings, 1)
	require.Contains(t, recorder.warnings[0], "DD_PROXY_HTTPS (proxy.https)")
	require.NotContains(t, recorder.warnings[0], "local-proxy-secret")
	require.NotContains(t, recorder.warnings[0], "core-proxy")

	// The core Agent's own proxy loader writes an empty value: it doesn't set a proxy.
	c.applyShadowSnapshot(coreSnapshot(t, setting("proxy.https", structpb.NewStringValue(""), pkgconfigmodel.SourceConfigPostInit)))
	c.compareShadow(nil)
	require.Equal(t, map[string]string{"proxy.https": "local_only DD_PROXY_HTTPS"}, reported(c, "proxy.https"))
}

func TestCompareShadowSkipsSettingsOfLocalConfigFiles(t *testing.T) {
	configstreambootstrap.ResetGlobalConfig(t)
	cfg := configstreambootstrap.Config()
	// As merged from security-agent.yaml, and from datadog.yaml, at the same file source.
	for key, value := range map[string]any{"runtime_security_config.enabled": true, "site": "datadoghq.eu"} {
		cfg.Set(key, value, pkgconfigmodel.SourceFile)
		t.Cleanup(func() { cfg.UnsetForSource(key, pkgconfigmodel.SourceFile) })
	}
	securityAgentYAML := filepath.Join(t.TempDir(), "security-agent.yaml")
	require.NoError(t, os.WriteFile(securityAgentYAML, []byte("runtime_security_config:\n  enabled: true\n"), 0600))

	c, _ := newMetricsTestConsumer(t, "security-agent")
	c.localFileSettings = readLocalConfigFiles([]string{securityAgentYAML, filepath.Join(t.TempDir(), "absent.yaml")}, c.log)
	c.applyShadowSnapshot(coreSnapshot(t,
		setting("runtime_security_config.enabled", structpb.NewBoolValue(false), pkgconfigmodel.SourceDefault),
		setting("site", structpb.NewStringValue("datadoghq.com"), pkgconfigmodel.SourceDefault),
	))
	c.compareShadow(nil)

	// Streaming keeps what security-agent.yaml sets; only the datadog.yaml setting would be lost.
	require.Equal(t, map[string]string{"site": "local_only file"}, reported(c, "runtime_security_config.enabled", "site"))
}
