// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package packages

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/env"
)

// enableOTelCollectorConfigInDatadogYAML adds otelcollector.enabled and agent_ipc defaults to the given datadog.yaml path
// nolint:unused // Called only from platform-specific code/contexts
func enableOTelCollectorConfigInDatadogYAML(ctx HookContext, datadogYamlPath string) (err error) {
	span, _ := ctx.StartSpan("enable_otelcollector_config_in_datadog_yaml")
	defer func() { span.Finish(err) }()

	data, err := os.ReadFile(datadogYamlPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// datadog.yaml not yet written (fresh install); the install script or a
			// subsequent configure step is responsible for enabling otelcollector.
			span.SetTag("datadog.yaml_found", false)
			return nil
		}
		span.SetTag("datadog.yaml_found", true)
		return fmt.Errorf("failed to read datadog.yaml: %w", err)
	}
	var existing map[string]any
	if err := yaml.Unmarshal(data, &existing); err != nil {
		return fmt.Errorf("failed to parse datadog.yaml: %w", err)
	}
	if existing == nil {
		existing = map[string]any{}
	}
	existing["otelcollector"] = map[string]any{"enabled": true}
	// On linux, config sync uses the IPC server over a unix socket; other
	// platforms only support the TCP listener. The socket path is explicit
	// because the default one is per-package-root, not shared in the OCI layout.
	var agentIPC map[string]any
	if runtime.GOOS == "linux" {
		agentIPC = map[string]any{
			"use_socket":              true,
			"socket_path":             "/opt/datadog-packages/run/agent_ipc.socket",
			"config_refresh_interval": 60,
		}
	} else {
		agentIPC = map[string]any{"port": 5009, "config_refresh_interval": 60}
	}
	existing["agent_ipc"] = agentIPC
	updated, err := yaml.Marshal(existing)
	if err != nil {
		return fmt.Errorf("failed to serialize datadog.yaml: %w", err)
	}
	return os.WriteFile(datadogYamlPath, updated, 0o640) // Permissions shouldn't change as the file exists
}

// disableOtelCollectorConfigCommon removes otelcollector and agent_ipc from the given datadog.yaml path
// nolint:unused // Called only from platform-specific code/contexts
func disableOtelCollectorConfigCommon(datadogYamlPath string) error {
	data, err := os.ReadFile(datadogYamlPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to read datadog.yaml: %w", err)
	}
	var existing map[string]any
	if err := yaml.Unmarshal(data, &existing); err != nil {
		return fmt.Errorf("failed to parse datadog.yaml: %w", err)
	}
	delete(existing, "otelcollector")
	delete(existing, "agent_ipc")
	updated, err := yaml.Marshal(existing)
	if err != nil {
		return fmt.Errorf("failed to serialize datadog.yaml: %w", err)
	}
	return os.WriteFile(datadogYamlPath, updated, 0o600)
}

// writeOTelConfigCommon creates otel-config.yaml from a template by substituting api_key and site found in datadog.yaml
// If preserveIfExists is true and outPath already exists, the function returns without writing.
// nolint:unused // Called only from platform-specific code/contexts
func writeOTelConfigCommon(ctx HookContext, datadogYamlPath, templatePath, outPath string, preserveIfExists bool, mode os.FileMode) (err error) {
	span, _ := ctx.StartSpan("write_otel_config_common")
	defer func() { span.Finish(err) }()

	if preserveIfExists {
		if _, err := os.Stat(outPath); err == nil {
			return nil
		}
	}

	var apiKey, site string
	data, err := os.ReadFile(datadogYamlPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("failed to read datadog.yaml: %w", err)
	}
	if err == nil {
		span.SetTag("datadog.yaml_found", true)
		var cfg map[string]any
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return fmt.Errorf("failed to parse datadog.yaml: %w", err)
		}
		apiKey, _ = cfg["api_key"].(string)
		site, _ = cfg["site"].(string)
	} else {
		// datadog.yaml not yet written (fresh install); fall back to environment variables
		span.SetTag("datadog.yaml_found", false)
		e := env.FromEnv()
		apiKey = e.APIKey
		site = e.Site
	}

	templateData, err := os.ReadFile(templatePath)
	if err != nil {
		return fmt.Errorf("failed to read otel-config template: %w", err)
	}
	content := string(templateData)
	if apiKey != "" {
		content = replaceYAMLStringPlaceholder(content, "${env:DD_API_KEY}", apiKey)
	}
	// Set default site if unset
	if site == "" {
		site = "datadoghq.com"
	}
	content = replaceYAMLStringPlaceholder(content, "${env:DD_SITE}", site)
	return os.WriteFile(outPath, []byte(content), mode)
}

// replaceYAMLStringPlaceholder replaces placeholder in a YAML template with value as a
// double-quoted YAML string, so values such as an all-digit API key keep their string type
// instead of being parsed as numbers. It accepts the placeholder both bare (`key: ${...}`) and
// already double-quoted (`key: "${...}"`), so a template from any Agent version renders the same.
// strconv.Quote only emits escapes that are also valid in YAML double-quoted scalars.
// nolint:unused // Called only from platform-specific code/contexts
func replaceYAMLStringPlaceholder(content, placeholder, value string) string {
	quoted := strconv.Quote(value)
	content = strings.ReplaceAll(content, `"`+placeholder+`"`, quoted)
	return strings.ReplaceAll(content, placeholder, quoted)
}
