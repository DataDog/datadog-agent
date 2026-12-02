// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package agentprovider

import (
	"time"

	"github.com/DataDog/datadog-agent/comp/core/config"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// healthMetricsConfig holds configuration for the internal health metrics pipeline.
type healthMetricsConfig struct {
	Enabled bool
	Target  string
}

// ddProfilingConfig holds configuration for the ddprofiling self-profiling extension.
type ddProfilingConfig struct {
	Enabled bool
	Period  int
	// Port is the local port the ddprofiling HTTP server listens on. 0 means the
	// extension applies its own default.
	Port int
}

// hpFlareConfig holds configuration for the hpflare diagnostics extension.
type hpFlareConfig struct {
	Port int
}

// memcacheConfig holds configuration for the memcache hardware PMU probe extension.
type memcacheConfig struct {
	Enabled bool
	Event   []string
	Freq    int
	Count   int
}

// hostProfilerConfig holds host-profiler settings extracted from the Agent config.
type hostProfilerConfig struct {
	ReporterInterval      string
	EBPFDebugLogs         bool
	DebugVerbosity        string
	IncludeEnvVars        string
	SendErrorFrames       bool
	FilterMinProcessAge   time.Duration
	AdditionalHTTPHeaders map[string]string
	DDProfiling           ddProfilingConfig
	HealthMetrics         healthMetricsConfig
	HPFlare               hpFlareConfig
	Memcache              memcacheConfig
	SymbolUploaderOptions confMap
	SymbolUploaderReport  symbolUploaderReportConfig
}

// symbolUploaderReportConfig holds the symbol uploader's batched upload report settings.
type symbolUploaderReportConfig struct {
	Interval          int
	MaxPathsPerReport int
}

type endpoint struct {
	site    string
	apiKeys []string
}

type configManager struct {
	endpointsTotalLength int
	endpoints            []endpoint
	config               config.Component
	hostProfilerConfig   hostProfilerConfig
}

func newConfigManager(config config.Component) configManager {
	if config == nil {
		return configManager{}
	}

	endpointsTotalLength := 0
	profilingSendToMainEndpoint := config.GetBool("apm_config.profiling_send_to_main_endpoint")
	apiKey := config.GetString("api_key")

	profilingAdditionalEndpoints := config.GetStringMapStringSlice("apm_config.profiling_additional_endpoints")
	var endpoints []endpoint
	for endpointURL, keys := range profilingAdditionalEndpoints {
		site := configutils.ExtractSiteFromURL(endpointURL)
		if site == "" {
			log.Warnf("Could not extract site from URL %s, skipping endpoint", endpointURL)
			continue
		}

		if len(keys) == 0 {
			log.Warnf("Site %s has no API key registered, skipping endpoint", site)
			continue
		}

		endpoints = append(endpoints, endpoint{
			site:    site,
			apiKeys: keys,
		})
		endpointsTotalLength += len(keys)
	}
	if profilingSendToMainEndpoint {
		usedSite := resolveMainProfilingSite(config)
		if usedSite != "" && apiKey != "" {
			endpoints = append(endpoints, endpoint{site: usedSite, apiKeys: []string{apiKey}})
			endpointsTotalLength++
		} else if apiKey == "" {
			log.Warnf("No API key registered for main site %s", usedSite)
		} else {
			log.Warnf("Skipping main profiling endpoint: could not determine site")
		}
	}

	// Read hostprofiler fields from leaf keys directly. GetStringMap on the parent
	// key ("hostprofiler") returns defaults instead of env var overrides, so
	// mapstructure.Decode on the parent map silently drops env-var-set values.

	symbolUploaderOptions := config.GetStringMap("hostprofiler.symbol_uploader.options")
	if symbolUploaderOptions == nil {
		symbolUploaderOptions = make(confMap)
	}
	// An explicitly configured enabled setting takes precedence over the options map.
	if config.IsConfigured("hostprofiler.symbol_uploader.enabled") {
		symbolUploaderOptions["enabled"] = config.Get("hostprofiler.symbol_uploader.enabled")
	}

	healthMetricsEnabled := config.GetBool("hostprofiler.health_metrics.enabled")
	infraMode := config.GetString("infrastructure_mode")
	if healthMetricsEnabled && infraMode != "basic" && infraMode != "full" {
		log.Warnf("hostprofiler.health_metrics.enabled is set but ignored because infrastructure_mode=%q; health metrics require infrastructure_mode to be \"basic\" or \"full\"", infraMode)
		healthMetricsEnabled = false
	}
	hostProfilerConfig := hostProfilerConfig{
		ReporterInterval:      config.GetString("hostprofiler.reporter_interval"),
		EBPFDebugLogs:         config.GetBool("hostprofiler.debug.ebpf_logs"),
		DebugVerbosity:        config.GetString("hostprofiler.debug.exporter.verbosity"),
		IncludeEnvVars:        config.GetString("hostprofiler.include_env_vars"),
		SendErrorFrames:       config.GetBool("hostprofiler.send_error_frames"),
		FilterMinProcessAge:   config.GetDuration("hostprofiler.filter_min_process_age"),
		AdditionalHTTPHeaders: config.GetStringMapString("hostprofiler.additional_http_headers"),
		DDProfiling: ddProfilingConfig{
			Enabled: config.GetBool("hostprofiler.ddprofiling.enabled"),
			Period:  config.GetInt("hostprofiler.ddprofiling.period"),
			Port:    config.GetInt("hostprofiler.ddprofiling.port"),
		},
		HealthMetrics: healthMetricsConfig{
			Enabled: healthMetricsEnabled,
			Target:  config.GetString("hostprofiler.health_metrics.target"),
		},
		HPFlare: hpFlareConfig{
			Port: config.GetInt("hostprofiler.hpflare.port"),
		},
		Memcache: memcacheConfig{
			Enabled: config.GetBool("hostprofiler.memcache.enabled"),
			Event:   config.GetStringSlice("hostprofiler.memcache.event"),
			Freq:    config.GetInt("hostprofiler.memcache.freq"),
			Count:   config.GetInt("hostprofiler.memcache.count"),
		},
		SymbolUploaderOptions: symbolUploaderOptions,
		SymbolUploaderReport: symbolUploaderReportConfig{
			Interval:          config.GetInt("hostprofiler.symbol_uploader.report.interval"),
			MaxPathsPerReport: config.GetInt("hostprofiler.symbol_uploader.report.max_paths_per_report"),
		},
	}

	return configManager{
		config:               config,
		endpoints:            endpoints,
		endpointsTotalLength: endpointsTotalLength,
		hostProfilerConfig:   hostProfilerConfig,
	}
}

// resolveMainProfilingSite returns the site to use for the main profiling
// endpoint, preferring an explicit DD URL override, then the configured site,
// then falling back to datadoghq.com.
func resolveMainProfilingSite(config config.Component) string {
	if ddURL := config.GetString("apm_config.profiling_dd_url"); ddURL != "" {
		site := configutils.ExtractSiteFromURL(ddURL)
		if site == "" {
			log.Warnf("Could not extract site from apm_config.profiling_dd_url %s, skipping endpoint", ddURL)
		}
		return site
	}
	if site := config.GetString("site"); site != "" {
		return site
	}
	return "datadoghq.com"
}
