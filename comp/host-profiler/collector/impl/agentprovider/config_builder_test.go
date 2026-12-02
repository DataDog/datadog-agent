// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux && test

package agentprovider

import (
	"testing"

	"github.com/DataDog/datadog-agent/pkg/util/confmaputils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildExportersAdditionalHTTPHeaders(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
		hostProfilerConfig: hostProfilerConfig{
			AdditionalHTTPHeaders: map[string]string{
				"x-datadog-profiling-metadata": "workspace:peterg17,env:staging",
				"x-custom-routing":             "some-value",
			},
		},
	}
	conf := make(confMap)
	buildExporters(conf, agent)

	exporters, ok := conf["exporters"].(confMap)
	require.True(t, ok)
	exporter, ok := exporters["otlp_http/datadoghq.com_0"].(confMap)
	require.True(t, ok)
	headers, ok := exporter["headers"].(confMap)
	require.True(t, ok)

	assert.Equal(t, "workspace:peterg17,env:staging", headers["x-datadog-profiling-metadata"])
	assert.Equal(t, "some-value", headers["x-custom-routing"])
	assert.Equal(t, "test_key", headers["dd-api-key"])
}

func TestBuildExportersNoAdditionalHTTPHeaders(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
	}
	conf := make(confMap)
	buildExporters(conf, agent)

	exporters, ok := conf["exporters"].(confMap)
	require.True(t, ok)
	exporter, ok := exporters["otlp_http/datadoghq.com_0"].(confMap)
	require.True(t, ok)
	headers, ok := exporter["headers"].(confMap)
	require.True(t, ok)

	assert.Equal(t, "test_key", headers["dd-api-key"])
	assert.Len(t, headers, 4) // dd-api-key, dd-evp-origin, dd-evp-origin-version, resource_as_attributes
}

func TestBuildConfigDDProfilingEnabled(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
		hostProfilerConfig: hostProfilerConfig{
			DDProfiling: ddProfilingConfig{Enabled: true},
		},
	}
	conf := buildConfig(agent, testCollectorParams{})

	extensions, ok := conf["extensions"].(confMap)
	require.True(t, ok)
	ddprofiling, ok := extensions[ddprofilingName].(confMap)
	require.True(t, ok)
	assert.Empty(t, ddprofiling, "ddprofiling config should be empty when period is not set")

	service, ok := conf["service"].(confMap)
	require.True(t, ok)
	svcExtensions, ok := service["extensions"].([]any)
	require.True(t, ok)
	assert.Contains(t, svcExtensions, ddprofilingName)
	assert.Contains(t, svcExtensions, hpflareName)
}

func TestBuildConfigDDProfilingEnabledWithPeriod(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
		hostProfilerConfig: hostProfilerConfig{
			DDProfiling: ddProfilingConfig{Enabled: true, Period: 30},
		},
	}
	conf := buildConfig(agent, testCollectorParams{})

	extensions, ok := conf["extensions"].(confMap)
	require.True(t, ok)
	ddprofiling, ok := extensions[ddprofilingName].(confMap)
	require.True(t, ok)
	profilerOptions, ok := ddprofiling["profiler_options"].(confMap)
	require.True(t, ok)
	assert.Equal(t, 30, profilerOptions["period"])

	service, ok := conf["service"].(confMap)
	require.True(t, ok)
	svcExtensions, ok := service["extensions"].([]any)
	require.True(t, ok)
	assert.Contains(t, svcExtensions, ddprofilingName)
}

func TestBuildConfigDDProfilingEnabledWithPort(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
		hostProfilerConfig: hostProfilerConfig{
			DDProfiling: ddProfilingConfig{Enabled: true, Port: 1234},
		},
	}
	conf := buildConfig(agent, testCollectorParams{})

	extensions, ok := conf["extensions"].(confMap)
	require.True(t, ok)
	ddprofiling, ok := extensions[ddprofilingName].(confMap)
	require.True(t, ok)
	assert.Equal(t, "1234", ddprofiling["endpoint"])
}

func TestBuildConfigDDProfilingEnabledDefaultPort(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
		hostProfilerConfig: hostProfilerConfig{
			DDProfiling: ddProfilingConfig{Enabled: true},
		},
	}
	conf := buildConfig(agent, testCollectorParams{})

	extensions, ok := conf["extensions"].(confMap)
	require.True(t, ok)
	ddprofiling, ok := extensions[ddprofilingName].(confMap)
	require.True(t, ok)
	_, ok = ddprofiling["endpoint"]
	assert.False(t, ok, "endpoint should not be set when port is unset; extension applies its own default")
}

func TestBuildConfigDDProfilingDisabled(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
	}
	conf := buildConfig(agent, testCollectorParams{})

	extensions, ok := conf["extensions"].(confMap)
	require.True(t, ok)
	_, ok = extensions[ddprofilingName]
	assert.False(t, ok, "ddprofiling extension should not be present when disabled")

	service, ok := conf["service"].(confMap)
	require.True(t, ok)
	svcExtensions, ok := service["extensions"].([]any)
	require.True(t, ok)
	assert.NotContains(t, svcExtensions, ddprofilingName)
	assert.Contains(t, svcExtensions, hpflareName)
}

func TestBuildConfigHPFlareCustomPort(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
		hostProfilerConfig: hostProfilerConfig{
			HPFlare: hpFlareConfig{Port: 9999},
		},
	}
	conf := buildConfig(agent, testCollectorParams{})

	extensions, ok := conf["extensions"].(confMap)
	require.True(t, ok)
	hpflare, ok := extensions[hpflareName].(confMap)
	require.True(t, ok)
	assert.Equal(t, "localhost:9999", hpflare["endpoint"])
}

func TestBuildConfigHPFlareDefaultPort(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
	}
	conf := buildConfig(agent, testCollectorParams{})

	extensions, ok := conf["extensions"].(confMap)
	require.True(t, ok)
	hpflare, ok := extensions[hpflareName].(confMap)
	require.True(t, ok)
	assert.Equal(t, "localhost:7778", hpflare["endpoint"])
}

func TestBuildReceiversSymbolUploaderReportBothPositive(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
		hostProfilerConfig: hostProfilerConfig{
			SymbolUploaderReport: symbolUploaderReportConfig{
				Interval:          600,
				MaxPathsPerReport: 42,
			},
		},
	}
	conf := make(confMap)
	buildReceivers(conf, agent)

	interval, ok := confmaputils.Get[int](conf, "receivers::profiling::symbol_uploader::report::interval")
	require.True(t, ok, "interval key should be present when positive")
	assert.Equal(t, 600, interval)

	max, ok := confmaputils.Get[int](conf, "receivers::profiling::symbol_uploader::report::max_paths_per_report")
	require.True(t, ok, "max_paths_per_report key should be present when positive")
	assert.Equal(t, 42, max)
}

func TestBuildReceiversSymbolUploaderReportBothZeroAddsNoReportKey(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
	}
	conf := make(confMap)
	buildReceivers(conf, agent)

	_, hasReport := confmaputils.Get[confMap](conf, "receivers::profiling::symbol_uploader::report")
	assert.False(t, hasReport, "report key should not be added when both fields are zero")
}

func TestBuildReceiversSymbolUploaderReportOnlyIntervalPositive(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
		hostProfilerConfig: hostProfilerConfig{
			SymbolUploaderReport: symbolUploaderReportConfig{
				Interval: 600,
			},
		},
	}
	conf := make(confMap)
	buildReceivers(conf, agent)

	interval, ok := confmaputils.Get[int](conf, "receivers::profiling::symbol_uploader::report::interval")
	require.True(t, ok, "interval key should be present when positive")
	assert.Equal(t, 600, interval)

	_, hasMax := confmaputils.Get[int](conf, "receivers::profiling::symbol_uploader::report::max_paths_per_report")
	assert.False(t, hasMax, "max_paths_per_report key should not be added when zero, independent of interval")
}

func TestBuildReceiversSymbolUploaderReportOnlyMaxPositive(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
		hostProfilerConfig: hostProfilerConfig{
			SymbolUploaderReport: symbolUploaderReportConfig{
				MaxPathsPerReport: 42,
			},
		},
	}
	conf := make(confMap)
	buildReceivers(conf, agent)

	_, hasInterval := confmaputils.Get[string](conf, "receivers::profiling::symbol_uploader::report::interval")
	assert.False(t, hasInterval, "interval key should not be added when zero, independent of max_paths_per_report")

	max, ok := confmaputils.Get[int](conf, "receivers::profiling::symbol_uploader::report::max_paths_per_report")
	require.True(t, ok, "max_paths_per_report key should be present when positive")
	assert.Equal(t, 42, max)
}

func TestBuildReceiversSymbolUploaderReportIntervalAboveCeilingNotForwarded(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
		hostProfilerConfig: hostProfilerConfig{
			SymbolUploaderReport: symbolUploaderReportConfig{
				Interval:          maxReportIntervalSeconds + 1,
				MaxPathsPerReport: 42,
			},
		},
	}
	conf := make(confMap)
	buildReceivers(conf, agent)

	_, hasInterval := confmaputils.Get[string](conf, "receivers::profiling::symbol_uploader::report::interval")
	assert.False(t, hasInterval, "interval key should not be added when above MaxReportIntervalSeconds")

	max, ok := confmaputils.Get[int](conf, "receivers::profiling::symbol_uploader::report::max_paths_per_report")
	require.True(t, ok, "max_paths_per_report key should be present when positive, independent of interval")
	assert.Equal(t, 42, max)
}

func TestBuildReceiversSymbolUploaderReportMaxAboveCeilingNotForwarded(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
		hostProfilerConfig: hostProfilerConfig{
			SymbolUploaderReport: symbolUploaderReportConfig{
				Interval:          600,
				MaxPathsPerReport: maxReportMaxPathsPerReport + 1,
			},
		},
	}
	conf := make(confMap)
	buildReceivers(conf, agent)

	interval, ok := confmaputils.Get[int](conf, "receivers::profiling::symbol_uploader::report::interval")
	require.True(t, ok, "interval key should be present when positive, independent of max_paths_per_report")
	assert.Equal(t, 600, interval)

	_, hasMax := confmaputils.Get[int](conf, "receivers::profiling::symbol_uploader::report::max_paths_per_report")
	assert.False(t, hasMax, "max_paths_per_report key should not be added when above MaxReportMaxPathsPerReport")
}

func TestBuildExportersAdditionalHTTPHeadersDoNotOverrideRequired(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
		hostProfilerConfig: hostProfilerConfig{
			AdditionalHTTPHeaders: map[string]string{
				"dd-api-key": "should-not-override",
			},
		},
	}
	conf := make(confMap)
	buildExporters(conf, agent)

	exporters, ok := conf["exporters"].(confMap)
	require.True(t, ok)
	exporter, ok := exporters["otlp_http/datadoghq.com_0"].(confMap)
	require.True(t, ok)
	headers, ok := exporter["headers"].(confMap)
	require.True(t, ok)

	assert.Equal(t, "test_key", headers["dd-api-key"], "required headers must not be overridden")
}

func TestBuildConfigMemcacheDisabledByDefault(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
	}
	conf := buildConfig(agent, testCollectorParams{})

	extensions, ok := conf["extensions"].(confMap)
	require.True(t, ok)
	_, hasMemcache := extensions[memcacheName]
	assert.False(t, hasMemcache)

	service, ok := conf["service"].(confMap)
	require.True(t, ok)
	svcExtensions, ok := service["extensions"].([]any)
	require.True(t, ok)
	assert.NotContains(t, svcExtensions, memcacheName)

	receivers, ok := conf["receivers"].(confMap)
	require.True(t, ok)
	profiling, ok := receivers["profiling"].(confMap)
	require.True(t, ok)
	_, hasProbes := profiling["probes"]
	assert.False(t, hasProbes)
}

func TestBuildConfigMemcacheEnabled(t *testing.T) {
	agent := configManager{
		endpoints: []endpoint{{
			site:    "datadoghq.com",
			apiKeys: []string{"test_key"},
		}},
		endpointsTotalLength: 1,
		hostProfilerConfig: hostProfilerConfig{
			Memcache: memcacheConfig{
				Enabled: true,
				Event:   []string{"LLC-load-misses", "L1-dcache-load-misses"},
				Freq:    11,
			},
		},
	}
	conf := buildConfig(agent, testCollectorParams{})

	extensions, ok := conf["extensions"].(confMap)
	require.True(t, ok)
	memcacheConf, ok := extensions[memcacheName].(confMap)
	require.True(t, ok)
	assert.Equal(t, []any{"LLC-load-misses", "L1-dcache-load-misses"}, memcacheConf["event"])
	assert.Equal(t, 11, memcacheConf["freq"])
	_, hasCount := memcacheConf["count"]
	assert.False(t, hasCount)

	service, ok := conf["service"].(confMap)
	require.True(t, ok)
	svcExtensions, ok := service["extensions"].([]any)
	require.True(t, ok)
	assert.Contains(t, svcExtensions, memcacheName)

	receivers, ok := conf["receivers"].(confMap)
	require.True(t, ok)
	profiling, ok := receivers["profiling"].(confMap)
	require.True(t, ok)
	assert.Equal(t, []any{memcacheName}, profiling["probes"])
}
