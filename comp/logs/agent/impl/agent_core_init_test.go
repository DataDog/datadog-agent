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
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/comp/logs-library/sender/foldspace"
	logsconfig "github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	"github.com/DataDog/datadog-agent/pkg/logs/status"
)

func TestBuildEndpoints(t *testing.T) {
	config := config.NewMock(t)

	endpoints, err := buildEndpoints(config)
	assert.Nil(t, err)
	assert.Equal(t, "agent-intake.logs.datadoghq.com.", endpoints.Main.Host)
}

func TestValidateFoldspaceMissingTag(t *testing.T) {
	cfg := config.NewMock(t)
	cfg.SetInTest("logs_config.foldspace.enabled", true)
	endpoints, err := buildHTTPEndpointsForRestart(cfg)
	require.NoError(t, err)
	err = validateFoldspace(cfg, endpoints)
	if foldspace.BuiltWithFoldspace {
		assert.NoError(t, err)
		return
	}
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "foldspace tag")
}

// TestFoldspaceDisabledByEndpoints asserts that endpoints foldspace cannot
// carry resolve as they would without it, start the agent, and are reported
// as an error log and a status page warning.
func TestFoldspaceDisabledByEndpoints(t *testing.T) {
	tests := []struct {
		name     string
		settings map[string]any
		useHTTP  bool
		reason   string
	}{
		{name: "force_use_tcp", settings: map[string]any{"logs_config.force_use_tcp": true}, reason: "TCP"},
		{name: "socks5", settings: map[string]any{"logs_config.socks5_proxy_address": "127.0.0.1:1080"}, reason: "TCP"},
		{
			name: "additional endpoints",
			settings: map[string]any{"logs_config.additional_endpoints": []map[string]interface{}{
				{"api_key": "k", "host": "extra.example", "port": 443},
			}},
			reason: "TCP",
		},
		{
			name: "observability pipelines worker",
			settings: map[string]any{
				"observability_pipelines_worker.logs.enabled": true,
				"observability_pipelines_worker.logs.url":     "https://opw.example:8443",
			},
			useHTTP: true,
			reason:  "Observability Pipelines Worker",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.NewMock(t)
			cfg.SetInTest("logs_config.foldspace.enabled", true)
			for k, v := range tt.settings {
				cfg.SetInTest(k, v)
			}
			status.InitStatus(cfg, sources.NewLogSources())
			defer status.Clear()

			endpoints, err := buildEndpoints(cfg)
			require.NoError(t, err)
			assert.Equal(t, tt.useHTTP, endpoints.UseHTTP)
			assert.NoError(t, validateFoldspace(cfg, endpoints))

			reportFoldspaceEndpoints(logmock.New(t), cfg, endpoints)
			warnings := status.Get(false).Warnings
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0], "foldspace is disabled")
			assert.Contains(t, warnings[0], tt.reason)
		})
	}
}

// TestFoldspaceWarningClearsOnHTTP asserts the status warning goes away once
// the endpoints can carry foldspace, as after an upgrade from TCP to HTTP.
func TestFoldspaceWarningClearsOnHTTP(t *testing.T) {
	cfg := config.NewMock(t)
	cfg.SetInTest("logs_config.foldspace.enabled", true)
	status.InitStatus(cfg, sources.NewLogSources())
	defer status.Clear()

	tcp := logsconfig.NewEndpoints(logsconfig.NewMockEndpoint(), nil, false, false)
	reportFoldspaceEndpoints(logmock.New(t), cfg, tcp)
	require.Len(t, status.Get(false).Warnings, 1)

	httpEndpoints, err := buildHTTPEndpointsForRestart(cfg)
	require.NoError(t, err)
	reportFoldspaceEndpoints(logmock.New(t), cfg, httpEndpoints)
	assert.Empty(t, status.Get(false).Warnings)
}
