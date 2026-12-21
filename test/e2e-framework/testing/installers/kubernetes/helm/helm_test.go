// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package helm

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/fakeintake"
)

func TestMergeMaps(t *testing.T) {
	dst := map[string]interface{}{
		"agents": map[string]interface{}{
			"useHostNetwork": true,
			"image":          map[string]interface{}{"tag": "latest"},
		},
		"datadog": map[string]interface{}{"apiKey": "abc"},
	}
	src := map[string]interface{}{
		"agents": map[string]interface{}{
			"useHostNetwork": false,
		},
		"newTopLevel": "value",
	}

	MergeValues(dst, src)

	assert.Equal(t, false, dst["agents"].(map[string]interface{})["useHostNetwork"])
	assert.Equal(t, "latest", dst["agents"].(map[string]interface{})["image"].(map[string]interface{})["tag"])
	assert.Equal(t, "abc", dst["datadog"].(map[string]interface{})["apiKey"])
	assert.Equal(t, "value", dst["newTopLevel"])
}

func TestMergeMapsOverridesMapWithNonMap(t *testing.T) {
	dst := map[string]interface{}{"agents": map[string]interface{}{"image": map[string]interface{}{"tag": "latest"}}}
	src := map[string]interface{}{"agents": "disabled"}

	MergeValues(dst, src)

	assert.Equal(t, "disabled", dst["agents"])
}

func TestBuildValuesConfiguresFakeintakeRemoteConfig(t *testing.T) {
	values := buildValues(
		chartParams{RCRootJSON: "root-json"},
		"kind-cluster",
		&fakeintake.FakeintakeOutput{URL: "http://fakeintake"},
		"cluster-agent-token",
	)

	expected := []interface{}{
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_RC_DD_URL", "value": "http://fakeintake"},
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_NO_TLS", "value": "true"},
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_NO_TLS_VALIDATION", "value": "true"},
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_CONFIG_ROOT", "value": "root-json"},
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_DIRECTOR_ROOT", "value": "root-json"},
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_REFRESH_INTERVAL", "value": "5s"},
	}

	assert.Subset(t, values["datadog"].(map[string]interface{})["env"], expected)
	assert.Subset(t, values["clusterAgent"].(map[string]interface{})["env"], expected)
}

func TestBuildValuesPointsEveryProductAtFakeintake(t *testing.T) {
	values := buildValues(chartParams{}, "kind-cluster", &fakeintake.FakeintakeOutput{URL: "http://fakeintake"}, "cluster-agent-token")

	// Logs fall back to the real intake over TCP unless they get their own URL and HTTP.
	expected := []interface{}{
		map[string]interface{}{"name": "DD_LOGS_CONFIG_LOGS_DD_URL", "value": "http://fakeintake"},
		map[string]interface{}{"name": "DD_LOGS_CONFIG_USE_HTTP", "value": "true"},
		map[string]interface{}{"name": "DD_APM_DD_URL", "value": "http://fakeintake"},
		map[string]interface{}{"name": "DD_PROCESS_CONFIG_PROCESS_DD_URL", "value": "http://fakeintake"},
		map[string]interface{}{"name": "DD_ORCHESTRATOR_EXPLORER_ORCHESTRATOR_DD_URL", "value": "http://fakeintake"},
		map[string]interface{}{"name": "DD_RUNTIME_SECURITY_CONFIG_ENDPOINTS_LOGS_DD_URL", "value": "http://fakeintake"},
		map[string]interface{}{"name": "DD_COMPLIANCE_CONFIG_ENDPOINTS_LOGS_DD_URL", "value": "http://fakeintake"},
	}
	assert.Subset(t, values["datadog"].(map[string]interface{})["env"], expected)
	assert.Equal(t, "http://fakeintake", values["datadog"].(map[string]interface{})["dd_url"])
}

func TestMergeMapsAddsToEnv(t *testing.T) {
	dst := map[string]interface{}{"datadog": map[string]interface{}{"env": []interface{}{
		map[string]interface{}{"name": "DD_LOGS_CONFIG_LOGS_DD_URL", "value": "http://fakeintake"},
		map[string]interface{}{"name": "DD_LOG_LEVEL", "value": "info"},
	}}}
	src := map[string]interface{}{"datadog": map[string]interface{}{"env": []interface{}{
		map[string]interface{}{"name": "DD_LOG_LEVEL", "value": "debug"},
	}}}

	MergeValues(dst, src)

	// The fakeintake routing stays, and the caller's value wins for a variable set on both sides.
	assert.Equal(t, []interface{}{
		map[string]interface{}{"name": "DD_LOGS_CONFIG_LOGS_DD_URL", "value": "http://fakeintake"},
		map[string]interface{}{"name": "DD_LOG_LEVEL", "value": "debug"},
	}, dst["datadog"].(map[string]interface{})["env"])
}

func TestBuildValuesPullSecret(t *testing.T) {
	values := buildValues(chartParams{PullSecret: "registry-credentials"}, "c", nil, "token")
	want := []interface{}{map[string]interface{}{"name": "registry-credentials"}}
	for _, section := range []string{"agents", "clusterAgent", "clusterChecksRunner", "otelAgentGateway"} {
		image := values[section].(map[string]interface{})["image"].(map[string]interface{})
		assert.Equal(t, want, image["pullSecrets"], section)
	}

	values = buildValues(chartParams{}, "c", nil, "token")
	assert.NotContains(t, values["agents"].(map[string]interface{})["image"], "pullSecrets", "no Secret without credentials")
}
