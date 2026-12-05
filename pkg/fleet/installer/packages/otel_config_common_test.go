// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package packages

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestEnableOTelCollectorConfigInDatadogYAML(t *testing.T) {
	// linux uses the unix socket, other platforms the TCP listener
	var expectedAgentIPC []string
	if runtime.GOOS == "linux" {
		expectedAgentIPC = []string{"    use_socket: true\n", "    socket_path: /opt/datadog-packages/run/agent_ipc.socket\n"}
	} else {
		expectedAgentIPC = []string{"    port: 5009\n"}
	}

	tests := []struct {
		name          string
		datadogYAML   string
		expectContent []string
		isDatadogYAML bool
	}{
		{
			name:          "adds otelcollector.enabled and agent_ipc defaults when datadog.yaml is present",
			datadogYAML:   "initial_configuration: present\n",
			expectContent: append([]string{"otelcollector:\n    enabled: true", "agent_ipc:\n", "    config_refresh_interval: 60\n"}, expectedAgentIPC...),
			isDatadogYAML: true,
		},
		{
			name:          "Skip when datadog.yaml is not present",
			isDatadogYAML: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()

			datadogYamlPath := filepath.Join(dir, "datadog.yaml")
			if tc.isDatadogYAML {
				require.NoError(t, os.WriteFile(datadogYamlPath, []byte(tc.datadogYAML), 0o644))
			}

			ctx := HookContext{Context: context.Background()}
			require.NoError(t, enableOTelCollectorConfigInDatadogYAML(ctx, datadogYamlPath))

			if tc.isDatadogYAML {
				content, err := os.ReadFile(datadogYamlPath)
				require.NoError(t, err)

				for _, expected := range tc.expectContent {
					assert.Contains(t, string(content), expected)
				}
			}
		})
	}
}

func TestWriteOTelConfigCommonSiteSubstitution(t *testing.T) {
	// Both the bare and the double-quoted placeholder forms must render the same, so a
	// template from an older Agent (bare) and a current one (quoted) both produce strings.
	templates := map[string]string{
		"bare placeholders":   "exporters:\n  datadog:\n    api:\n      key: ${env:DD_API_KEY}\n      site: ${env:DD_SITE}\n",
		"quoted placeholders": "exporters:\n  datadog:\n    api:\n      key: \"${env:DD_API_KEY}\"\n      site: \"${env:DD_SITE}\"\n",
	}

	tests := []struct {
		name           string
		datadogYAML    string
		expectedAPIKey string
		expectedSite   string
		isDatadogYAML  bool
	}{
		{
			name:           "defaults to datadoghq.com when site is not set",
			datadogYAML:    "api_key: testapikey\n",
			expectedAPIKey: "testapikey",
			expectedSite:   "datadoghq.com",
			isDatadogYAML:  true,
		},
		{
			name:           "uses explicit site when set",
			datadogYAML:    "api_key: testapikey\nsite: datadoghq.eu\n",
			expectedAPIKey: "testapikey",
			expectedSite:   "datadoghq.eu",
			isDatadogYAML:  true,
		},
		{
			// Regression: an all-digit key used to be written unquoted and parsed as an int,
			// which made otel-agent fail with "'api.key' expected type 'configopaque.String'".
			name:           "all-digit api key stays a string",
			datadogYAML:    "api_key: \"00000000000000000000000000000000\"\n",
			expectedAPIKey: "00000000000000000000000000000000",
			expectedSite:   "datadoghq.com",
			isDatadogYAML:  true,
		},
		{
			name:           "api key that looks like a float stays a string",
			datadogYAML:    "api_key: \"1e10\"\n",
			expectedAPIKey: "1e10",
			expectedSite:   "datadoghq.com",
			isDatadogYAML:  true,
		},
		{
			name:           "api key with YAML special characters is escaped",
			datadogYAML:    "api_key: 'ab\"c: #d\\e'\n",
			expectedAPIKey: `ab"c: #d\e`,
			expectedSite:   "datadoghq.com",
			isDatadogYAML:  true,
		},
		{
			name:           "Fallback when datadog.yaml is not present",
			expectedAPIKey: "${env:DD_API_KEY}",
			expectedSite:   "datadoghq.com",
			isDatadogYAML:  false,
		},
	}

	for templateName, template := range templates {
		for _, tc := range tests {
			t.Run(templateName+"/"+tc.name, func(t *testing.T) {
				t.Setenv("DD_API_KEY", "")
				t.Setenv("DD_SITE", "")
				dir := t.TempDir()

				datadogYamlPath := filepath.Join(dir, "datadog.yaml")
				if tc.isDatadogYAML {
					require.NoError(t, os.WriteFile(datadogYamlPath, []byte(tc.datadogYAML), 0o644))
				}

				templatePath := filepath.Join(dir, "otel-config.yaml.tmpl")
				require.NoError(t, os.WriteFile(templatePath, []byte(template), 0o644))

				outPath := filepath.Join(dir, "otel-config.yaml")
				ctx := HookContext{Context: context.Background()}
				require.NoError(t, writeOTelConfigCommon(ctx, datadogYamlPath, templatePath, outPath, false, 0o644))

				content, err := os.ReadFile(outPath)
				require.NoError(t, err)
				assert.NotContains(t, string(content), "${env:DD_SITE}")

				// Parse the rendered file the way the collector does: key and site must be strings.
				var rendered struct {
					Exporters struct {
						Datadog struct {
							API map[string]any `yaml:"api"`
						} `yaml:"datadog"`
					} `yaml:"exporters"`
				}
				require.NoError(t, yaml.Unmarshal(content, &rendered), "rendered config must be valid YAML:\n%s", content)
				api := rendered.Exporters.Datadog.API
				assert.IsType(t, "", api["key"], "api.key must be a YAML string:\n%s", content)
				assert.Equal(t, tc.expectedAPIKey, api["key"])
				assert.IsType(t, "", api["site"], "api.site must be a YAML string:\n%s", content)
				assert.Equal(t, tc.expectedSite, api["site"])
			})
		}
	}
}
