// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !serverless

package agentimpl

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	logsconfig "github.com/DataDog/datadog-agent/comp/logs/agent/config"
)

func TestEndpointSelectorRejectsUnsupportedDelivery(t *testing.T) {
	for _, tc := range []struct {
		name string
		http bool
		key  string
	}{
		{name: "TCP"},
		{name: "MRF", http: true, key: "multi_region_failover.enabled"},
		{name: "Observability Pipelines", http: true, key: "observability_pipelines_worker.logs.enabled"},
		{name: "Vector", http: true, key: "vector.logs.enabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.NewMock(t)
			cfg.SetInTest("logs_config.primary_endpoint", map[string]any{
				"experimental": map[string]any{"include_if": map[string]any{"ottl": `body == "match"`}},
			})
			if tc.key != "" {
				cfg.SetInTest(tc.key, true)
			}
			a := &logAgent{config: cfg, endpoints: &logsconfig.Endpoints{UseHTTP: tc.http}}
			provider, err := buildPipelineProvider(a, nil, nil, nil, nil)
			require.ErrorContains(t, err, "require normal HTTP Logs delivery")
			require.Nil(t, provider)
		})
	}
}

func TestBuildEndpoints(t *testing.T) {
	config := config.NewMock(t)

	endpoints, err := buildEndpoints(config)
	assert.Nil(t, err)
	assert.Equal(t, "agent-intake.logs.datadoghq.com.", endpoints.Main.Host)
}
