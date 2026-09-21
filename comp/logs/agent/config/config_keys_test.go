// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
)

func getLogsConfigKeys(t *testing.T) (config.Component, *LogsConfigKeys) {
	mockConfig := config.NewMockWithOverrides(t, map[string]any{"api_key": "1234"})
	return mockConfig, defaultLogsConfigKeys(mockConfig)
}

func TestGetAPIKeyGetter(t *testing.T) {
	mockConfig, l := getLogsConfigKeys(t)

	apiKey, path := l.getMainAPIKey()
	assert.Equal(t, "1234", apiKey)
	assert.Equal(t, "api_key", path)

	mockConfig.SetInTest("api_key", "abcd")
	apiKey, path = l.getMainAPIKey()
	assert.Equal(t, "abcd", apiKey)
	assert.Equal(t, "api_key", path)

	mockConfig.SetInTest("logs_config.api_key", "5678")
	apiKey, path = l.getMainAPIKey()
	assert.Equal(t, "5678", apiKey)
	assert.Equal(t, "logs_config.api_key", path)
}

func TestGetAdditionalEndpoints(t *testing.T) {
	expected := []unmarshalEndpoint{
		{
			APIKey:     "apiKey2",
			IsReliable: pointer.Ptr(true),
			UseSSL:     pointer.Ptr(true),
			Endpoint: Endpoint{
				Host: "http://localhost1",
				Port: 1234,
			},
		},
		{
			APIKey:     "apiKey3",
			IsReliable: pointer.Ptr(false),
			Endpoint: Endpoint{
				Host: "http://localhost2",
				Port: 5678,
			},
		},
	}

	mockConfig, l := getLogsConfigKeys(t)

	// Test with a JSON directly set
	jsonString := `[{
			"api_key":     "apiKey2",
			"Host":        "http://localhost1",
			"Port":        1234,
			"is_reliable": true,
			"use_ssl":     true
		},
		{
			"api_key":     "apiKey3",
			"Host":        "http://localhost2",
			"Port":        5678,
			"is_reliable": false
		}]`
	mockConfig.SetInTest("logs_config.additional_endpoints", jsonString)

	endpoints, path := l.getAdditionalEndpoints()
	assert.Equal(t, expected, endpoints)
	assert.Equal(t, "logs_config.additional_endpoints", path)

	// Test with a regular setup from the configuration file
	mockConfig.UnsetForSource("logs_config.additional_endpoints", model.SourceUnknown)
	mockConfig.SetInTest("logs_config.additional_endpoints", []map[string]interface{}{{"api_key": "apiKey2", "Host": "http://localhost1", "Port": 1234, "is_reliable": true, "use_ssl": true}, {"api_key": "apiKey3", "Host": "http://localhost2", "Port": 5678, "is_reliable": false}})

	endpoints, _ = l.getAdditionalEndpoints()
	assert.Equal(t, expected, endpoints)
	assert.Equal(t, "logs_config.additional_endpoints", path)
}

func TestFoldspaceDefaults(t *testing.T) {
	_, l := getLogsConfigKeys(t)
	assert.False(t, l.foldspaceEnabled())
	assert.False(t, l.foldspaceDualShip())
}

// TestFoldspaceTapChannelSize asserts the ingest buffer falls back to the shared
// channel size when unset, and overrides it independently when set.
func TestFoldspaceTapChannelSize(t *testing.T) {
	mockConfig, l := getLogsConfigKeys(t)
	mockConfig.SetInTest("logs_config.message_channel_size", 100)
	assert.Equal(t, 100, l.foldspaceTapChannelSize())

	mockConfig.SetInTest("logs_config.foldspace.tap_channel_size", 30000)
	assert.Equal(t, 30000, l.foldspaceTapChannelSize())
	assert.Equal(t, 100, mockConfig.GetInt("logs_config.message_channel_size"),
		"sizing the ingest buffer must not disturb the shared channel size")
}

func TestFoldspaceEnvAndYAML(t *testing.T) {
	mockConfig, l := getLogsConfigKeys(t)
	mockConfig.SetInTest("logs_config.foldspace.enabled", true)
	mockConfig.SetInTest("logs_config.foldspace.dual_ship", true)
	assert.True(t, l.foldspaceEnabled())
	assert.True(t, l.foldspaceDualShip())
}

// TestFoldspaceKeepsTransportSelection asserts enabling foldspace leaves the
// TCP rules as they are, so endpoints resolve as they would without it.
func TestFoldspaceKeepsTransportSelection(t *testing.T) {
	mockConfig, l := getLogsConfigKeys(t)
	mockConfig.SetInTest("logs_config.additional_endpoints", []map[string]interface{}{
		{"api_key": "k", "Host": "extra.example", "Port": 443},
	})
	mockConfig.SetInTest("logs_config.foldspace.enabled", true)
	assert.True(t, l.shouldUseTCP())
}

func TestFoldspaceIncompatibility(t *testing.T) {
	tests := []struct {
		name     string
		settings map[string]any
		reason   string
	}{
		{name: "http", reason: ""},
		{name: "force_use_tcp", settings: map[string]any{"logs_config.force_use_tcp": true}, reason: "logs are sent over TCP"},
		{name: "socks5", settings: map[string]any{"logs_config.socks5_proxy_address": "127.0.0.1:1080"}, reason: "logs are sent over TCP"},
		{
			name: "additional endpoints without force_use_http",
			settings: map[string]any{"logs_config.additional_endpoints": []map[string]interface{}{
				{"api_key": "k", "Host": "extra.example", "Port": 443},
			}},
			reason: "logs are sent over TCP",
		},
		{
			name: "observability pipelines worker",
			settings: map[string]any{
				"observability_pipelines_worker.logs.enabled": true,
				"observability_pipelines_worker.logs.url":     "https://opw.example:8443",
			},
			reason: "logs are sent to an Observability Pipelines Worker",
		},
		{
			name: "observability pipelines worker dual ship",
			settings: map[string]any{
				"observability_pipelines_worker.logs.enabled":   true,
				"observability_pipelines_worker.logs.url":       "https://opw.example:8443",
				"observability_pipelines_worker.logs.dual_ship": true,
			},
			reason: "logs are sent to an Observability Pipelines Worker",
		},
		{
			name: "legacy vector",
			settings: map[string]any{
				"vector.logs.enabled": true,
				"vector.logs.url":     "https://vector.example:8443",
			},
			reason: "logs are sent to an Observability Pipelines Worker",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockConfig, _ := getLogsConfigKeys(t)
			mockConfig.SetInTest("logs_config.foldspace.enabled", true)
			for k, v := range tt.settings {
				mockConfig.SetInTest(k, v)
			}
			endpoints, err := BuildEndpointsWithVectorOverride(mockConfig, HTTPConnectivitySuccess, "logs", AgentJSONIntakeProtocol, DefaultIntakeOrigin)
			require.NoError(t, err)
			assert.Equal(t, tt.reason, FoldspaceIncompatibility(endpoints))
			assert.Equal(t, tt.reason == "", FoldspaceActive(mockConfig, endpoints))
		})
	}
}

func TestFoldspaceActiveNeedsEnabled(t *testing.T) {
	mockConfig, _ := getLogsConfigKeys(t)
	endpoints, err := BuildEndpointsWithVectorOverride(mockConfig, HTTPConnectivitySuccess, "logs", AgentJSONIntakeProtocol, DefaultIntakeOrigin)
	require.NoError(t, err)
	assert.False(t, FoldspaceActive(mockConfig, endpoints))
}
