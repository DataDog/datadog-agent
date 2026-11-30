// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package converterimpl provides the implementation of the otel-agent converter.
package converterimpl

import (
	"regexp"
	"slices"
	"strings"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"go.opentelemetry.io/collector/confmap"
)

// secretPattern matches an unresolved secret handle such as ENC[my-secret].
var secretPattern = regexp.MustCompile(secretRegex)

// addCoreAgentConfig enhances the configuration with information about the core agent.
// For example, if api key is not found in otel config, it can be retrieved from core
// agent config instead.
func addCoreAgentConfig(conf *confmap.Conf, coreCfg config.Component) {
	if coreCfg == nil {
		return
	}
	addAPIKeySite(conf, coreCfg, "exporters", "datadog")
	// The datadog extension takes the same api section as the exporter, and a
	// ${env:DD_API_KEY} there is just as much an unresolved ENC[] handle.
	addAPIKeySite(conf, coreCfg, "extensions", "datadog")
	resolveOpAMPAPIKeyHeaders(conf, coreCfg)
	addEnv(conf, coreCfg)
}

// resolveOpAMPAPIKeyHeaders replaces a DD-API-KEY header, in any opamp extension,
// with the core agent API key when the header holds the very ENC[] handle the core
// agent API key was configured with (typically both come from ${env:DD_API_KEY}).
// The core agent, or the standalone secret resolver, has already resolved it.
//
// Unlike the datadog components, an opamp extension may target any server, so a
// header is replaced only when it provably refers to the core agent API key: a
// handle to another secret, another header or a plain value is left alone, and
// the key is never added where there is none.
func resolveOpAMPAPIKeyHeaders(conf *confmap.Conf, coreCfg config.Component) {
	handles := apiKeySecretHandles(coreCfg)
	if len(handles) == 0 {
		return
	}
	apiKey := coreCfg.GetString("api_key")
	stringMapConf := conf.ToStringMap()
	changed := false
	for _, cfg := range findComps(stringMapConf, opampName, "extensions") {
		server, ok := cfg["server"].(map[string]any)
		if !ok {
			continue
		}
		for _, transport := range []string{"http", "ws"} {
			transportMap, ok := server[transport].(map[string]any)
			if !ok {
				continue
			}
			headers, ok := transportMap["headers"].(map[string]any)
			if !ok {
				continue
			}
			for name, value := range headers {
				if !strings.EqualFold(name, "DD-API-KEY") {
					continue
				}
				if s, ok := value.(string); ok && slices.Contains(handles, strings.TrimSpace(s)) {
					headers[name] = apiKey
					changed = true
				}
			}
		}
	}
	if changed {
		*conf = *confmap.NewFromStringMap(stringMapConf)
	}
}

// apiKeySecretHandles returns the ENC[] handles the core agent api_key was set to
// in any configuration source (environment variable, datadog.yaml, ...). Secret
// resolution stores the resolved key in a higher-priority source, so the handles
// remain visible in the sources they were configured in.
func apiKeySecretHandles(coreCfg config.Component) []string {
	if !coreCfg.IsConfigured("api_key") {
		return nil
	}
	var handles []string
	for _, source := range coreCfg.GetAllSources("api_key") {
		if s, ok := source.Value.(string); ok && secretPattern.MatchString(s) {
			handles = append(handles, strings.TrimSpace(s))
		}
	}
	return handles
}

// addEnv adds the env from core agent config to the profiler_options env setting,
// if it is unset.
func addEnv(conf *confmap.Conf, coreCfg config.Component) {
	stringMapConf := conf.ToStringMap()
	extensions, ok := stringMapConf["extensions"]
	if !ok {
		return
	}
	extensionMap, ok := extensions.(map[string]any)
	if !ok {
		return
	}
	for extension := range extensionMap {
		if componentName(extension) == "ddprofiling" {
			ddprofiling, ok := extensionMap[extension]
			if !ok {
				return
			}
			ddprofilingMap, ok := ddprofiling.(map[string]any)
			if !ok {
				ddprofilingMap = make(map[string]any)
				extensionMap[extension] = ddprofilingMap
			}
			profilerOptions, ok := ddprofilingMap["profiler_options"]
			if !ok || profilerOptions == nil {
				profilerOptions = make(map[string]any)
				ddprofilingMap["profiler_options"] = profilerOptions
			}
			profilerOptionsMap, ok := profilerOptions.(map[string]any)
			if !ok {
				return
			}
			if profilerOptionsMap["env"] != nil && profilerOptionsMap["env"] != "" {
				return
			}
			if coreCfg.GetString("env") == "" {
				return
			}
			profilerOptionsMap["env"] = coreCfg.Get("env")
		}
	}
	*conf = *confmap.NewFromStringMap(stringMapConf)
}

// addAPIKeySite adds the API key and site from core config to the
// datadogconfig.APIConfig (api section) of every compType component of type
// compName: the key when it is unset, empty or an unresolved ENC[] handle, the
// site when it is unset or empty.
func addAPIKeySite(conf *confmap.Conf, coreCfg config.Component, compType string, compName string) {
	stringMapConf := conf.ToStringMap()
	components, ok := stringMapConf[compType]
	if !ok {
		return
	}
	componentMap, ok := components.(map[string]any)
	if !ok {
		return
	}
	for component := range componentMap {
		if componentName(component) == compName {
			datadog, ok := componentMap[component]
			if !ok {
				return
			}
			datadogMap, ok := datadog.(map[string]any)
			if !ok {
				// datadog section is there, but there is nothing in it. We
				// need to add it so we can add to it.
				componentMap[component] = make(map[string]any)
				datadogMap = componentMap[component].(map[string]any)
			}
			api, ok := datadogMap["api"]
			// ok can be true if api section is there but contains nothing (api == nil).
			// In which case, we need to add it so we can add to it.
			if !ok || api == nil {
				datadogMap["api"] = make(map[string]any, 2)
				api = datadogMap["api"]
			}
			apiMap, ok := api.(map[string]any)
			if !ok {
				return
			}

			// api::site
			apiSite := apiMap["site"]
			if apiSite == nil || apiSite == "" {
				if coreCfg.Get("site") != nil && coreCfg.Get("site") != "" {
					apiMap["site"] = coreCfg.Get("site")
				} else {
					// if site is nil or empty string, and core config site is unset, set default
					// site. Site defaults to an empty string in helm chart:
					// https://github.com/DataDog/helm-charts/blob/datadog-3.86.0/charts/datadog/templates/_otel_agent_config.yaml#L24.
					apiMap["site"] = defaultSite
				}
			}

			// api::key
			var match bool
			apiKey, ok := apiMap["key"]
			if ok {
				var key string
				if keyString, okString := apiKey.(string); okString {
					key = keyString
				}
				if key != "" {
					match = secretPattern.MatchString(key)
					if !match {
						continue
					}
				}
			}
			// TODO: add logic to either fail or log message if api key not found
			if (apiKey == nil || apiKey == "" || match) && coreCfg.IsConfigured("api_key") {
				apiMap["key"] = coreCfg.GetString("api_key")
			}
		}
	}
	*conf = *confmap.NewFromStringMap(stringMapConf)
}
