// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package queryactionsimpl

import (
	"fmt"
	"maps"
	"net"
	"strconv"
	"strings"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"go.yaml.in/yaml/v3"
)

// clusterIntegrationSpec describes per-integration endpoint normalization and runner
// version requirements for the Cluster Agent DO query-actions runtime.
type clusterIntegrationSpec struct {
	name           string
	defaultPort    int
	minAgentMajor  int64
	minAgentMinor  int64
	minAgentPatch  int64
	rejectUnixSock bool
}

// clusterSupportedIntegrations is the v1 Cluster Agent integration table.
// Core reconciliation, eligibility probing, and placement enforcement are integration-agnostic;
// adding another database engine only requires adding its spec here after execution qualification.
//
// Bundled execution baselines:
//   - postgres: Agent 7.84.0 (bundles postgres integration >= 23.12.0, fixing shared monitor_id scheduling)
//   - mysql:    Agent 7.84.0 (bundles mysql integration >= 15.21.0)
var clusterSupportedIntegrations = map[string]clusterIntegrationSpec{
	"postgres": {
		name:           "postgres",
		defaultPort:    5432,
		minAgentMajor:  7,
		minAgentMinor:  84,
		minAgentPatch:  0,
		rejectUnixSock: true,
	},
	"mysql": {
		name:           "mysql",
		defaultPort:    3306,
		minAgentMajor:  7,
		minAgentMinor:  84,
		minAgentPatch:  0,
		rejectUnixSock: true,
	},
}

func isClusterSupportedIntegration(name string) bool {
	_, ok := clusterSupportedIntegrations[name]
	return ok
}

func hasUnresolvedADTemplate(value string) bool {
	first := strings.Index(value, "%%")
	if first < 0 {
		return false
	}
	return strings.Contains(value[first+2:], "%%")
}

func isUnixSocketEndpoint(instance map[string]any, host string) bool {
	if strings.HasPrefix(strings.TrimSpace(host), "/") {
		return true
	}
	if sock, ok := instance["sock"].(string); ok && strings.TrimSpace(sock) != "" {
		return true
	}
	return false
}

// normalizeClusterEndpoint normalizes a literal TCP host or host:port endpoint with case-insensitive
// DNS normalization and default-port expansion. Returns ok=false for empty values, unresolved
// Autodiscovery templates, Unix socket paths, or invalid port numbers.
func normalizeClusterEndpoint(raw string, defaultPort int) (host string, port int, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || hasUnresolvedADTemplate(trimmed) || strings.HasPrefix(trimmed, "/") {
		return "", 0, false
	}

	if h, p, err := net.SplitHostPort(trimmed); err == nil {
		h = strings.TrimSpace(h)
		if h == "" || hasUnresolvedADTemplate(h) || hasUnresolvedADTemplate(p) {
			return "", 0, false
		}
		parsedPort, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || parsedPort <= 0 || parsedPort > 65535 {
			return "", 0, false
		}
		return strings.ToLower(h), parsedPort, true
	}

	// Reject bare IPv6 with trailing garbage or unbracketed host:invalid-port.
	if strings.Count(trimmed, ":") == 1 {
		return "", 0, false
	}
	trimmed = strings.TrimSuffix(strings.TrimPrefix(trimmed, "["), "]")
	if trimmed == "" {
		return "", 0, false
	}
	return strings.ToLower(trimmed), defaultPort, true
}

// clusterInstanceEndpoint extracts and normalizes the TCP endpoint from a canonical cluster-check
// instance. It returns invalidReason when the instance carries an unsupported or unresolvable
// endpoint (such as a Unix socket or %%host%% template).
func clusterInstanceEndpoint(instance map[string]any, spec clusterIntegrationSpec) (host string, port int, invalidReason string, ok bool) {
	rawHost := strings.TrimSpace(instanceHost(instance))
	if rawHost == "" {
		return "", 0, "empty instance host", false
	}
	if hasUnresolvedADTemplate(rawHost) {
		return "", 0, "unresolved host template", false
	}
	if spec.rejectUnixSock && isUnixSocketEndpoint(instance, rawHost) {
		return "", 0, "unix socket endpoints are not supported", false
	}

	if rawPort, exists := instance["port"]; exists && rawPort != nil {
		if strPort, isStr := rawPort.(string); isStr && hasUnresolvedADTemplate(strPort) {
			return "", 0, "unresolved port template", false
		}
		parsedPort, valid := instancePort(instance)
		if !valid || parsedPort <= 0 || parsedPort > 65535 {
			return "", 0, "invalid instance port", false
		}
		port = parsedPort
	} else {
		port = spec.defaultPort
	}

	// Allow host itself to contain host:port only if port was not explicitly configured.
	if h, p, err := net.SplitHostPort(rawHost); err == nil {
		if _, hasExplicitPort := instance["port"]; !hasExplicitPort {
			parsedPort, convErr := strconv.Atoi(strings.TrimSpace(p))
			if convErr != nil || parsedPort <= 0 || parsedPort > 65535 {
				return "", 0, "invalid host:port", false
			}
			return strings.ToLower(strings.TrimSpace(h)), parsedPort, "", true
		}
	}

	rawHost = strings.TrimSuffix(strings.TrimPrefix(rawHost, "["), "]")
	return strings.ToLower(rawHost), port, "", true
}

// instanceHasLocalDOQueries reports whether the canonical base instance already declares a
// non-empty data_observability.queries list locally.
func instanceHasLocalDOQueries(instance map[string]any) bool {
	doSection, ok := instance["data_observability"].(map[string]any)
	if !ok {
		return false
	}
	rawQueries, exists := doSection["queries"]
	if !exists || rawQueries == nil {
		return false
	}
	switch q := rawQueries.(type) {
	case []any:
		return len(q) > 0
	case []map[string]any:
		return len(q) > 0
	default:
		return true
	}
}

type clusterInstanceOverlay struct {
	instanceIdx    int
	parsedInstance map[string]any
	remoteConfigID string
	queries        []QuerySpec
}

// overlayClusterBaseConfig deep-copies base and injects RC-owned data_observability query fields
// onto only the matched instances, preserving InitConfig, ClusterCheck, sibling instances, tags,
// secrets references, provider/source metadata, and non-RC data_observability settings.
func overlayClusterBaseConfig(base integration.Config, overlays []clusterInstanceOverlay) (integration.Config, error) {
	effective := base
	if base.ADIdentifiers != nil {
		effective.ADIdentifiers = append([]string(nil), base.ADIdentifiers...)
	}
	if base.InitConfig != nil {
		effective.InitConfig = append(integration.Data(nil), base.InitConfig...)
	}
	if base.LogsConfig != nil {
		effective.LogsConfig = append(integration.Data(nil), base.LogsConfig...)
	}
	if base.MetricConfig != nil {
		effective.MetricConfig = append(integration.Data(nil), base.MetricConfig...)
	}
	effective.Instances = make([]integration.Data, len(base.Instances))
	for i, inst := range base.Instances {
		effective.Instances[i] = append(integration.Data(nil), inst...)
	}

	for _, ov := range overlays {
		if ov.instanceIdx < 0 || ov.instanceIdx >= len(effective.Instances) {
			return integration.Config{}, fmt.Errorf("overlay instance index %d out of range", ov.instanceIdx)
		}
		instanceFields := maps.Clone(ov.parsedInstance)
		doFields := make(map[string]any)
		if existingDO, ok := instanceFields["data_observability"].(map[string]any); ok {
			maps.Copy(doFields, existingDO)
		}
		doFields["enabled"] = true
		if _, hasInterval := doFields["collection_interval"]; !hasInterval {
			doFields["collection_interval"] = 10
		}
		doFields["config_id"] = ov.remoteConfigID
		doFields["queries"] = queryFields(ov.queries)
		instanceFields["data_observability"] = doFields

		marshaled, err := yaml.Marshal(instanceFields)
		if err != nil {
			return integration.Config{}, fmt.Errorf("failed to marshal overlaid cluster-check instance: %w", err)
		}
		effective.Instances[ov.instanceIdx] = marshaled
	}

	return effective, nil
}

// configRequiresDOExecution inspects the actual final config (including sharded child configs)
// to determine whether any instance carries non-empty data_observability.queries for a
// cluster-supported integration.
func configRequiresDOExecution(cfg integration.Config) (integrationName string, requires bool) {
	if !isClusterSupportedIntegration(cfg.Name) {
		return "", false
	}
	for _, rawInst := range cfg.Instances {
		var instance map[string]any
		if err := yaml.Unmarshal(rawInst, &instance); err != nil {
			continue
		}
		if instanceHasLocalDOQueries(instance) {
			return cfg.Name, true
		}
	}
	return "", false
}
