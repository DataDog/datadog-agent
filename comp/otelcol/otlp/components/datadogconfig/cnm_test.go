// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/confmap"
)

func TestCNMConfigDefaults(t *testing.T) {
	cfg := CreateDefaultConfig().(*Config)
	assert.False(t, cfg.CNM.Enabled)
	assert.Equal(t, DefaultCNMInterval, cfg.CNM.EffectiveInterval())
	assert.Equal(t, DefaultCNMMaxConnsPerMessage, cfg.CNM.EffectiveMaxConnsPerMessage())
}

func TestCNMConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		cnm     CNMConfig
		wantErr string
	}{
		{name: "zero values use defaults", cnm: CNMConfig{Enabled: true}},
		{name: "explicit values", cnm: CNMConfig{Enabled: true, Interval: 10 * time.Second, MaxConnsPerMessage: MaxCNMConnsPerMessage}},
		{name: "negative interval", cnm: CNMConfig{Interval: -time.Second}, wantErr: "cnm::interval must not be negative"},
		{name: "negative max conns", cnm: CNMConfig{MaxConnsPerMessage: -1}, wantErr: "cnm::max_conns_per_message must be between 0 and 1000"},
		{name: "max conns over cap", cnm: CNMConfig{MaxConnsPerMessage: MaxCNMConnsPerMessage + 1}, wantErr: "cnm::max_conns_per_message must be between 0 and 1000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := CreateDefaultConfig().(*Config)
			cfg.API.Key = "notnull"
			cfg.CNM = tt.cnm
			err := cfg.Validate()
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestCNMConfigUnmarshal(t *testing.T) {
	cfg := CreateDefaultConfig().(*Config)
	conf := confmap.NewFromStringMap(map[string]any{
		"api": map[string]any{"key": "notnull"},
		"cnm": map[string]any{
			"enabled":               true,
			"interval":              "15s",
			"max_conns_per_message": 250,
		},
	})
	require.NoError(t, cfg.Unmarshal(conf))
	assert.Equal(t, CNMConfig{Enabled: true, Interval: 15 * time.Second, MaxConnsPerMessage: 250}, cfg.CNM)
	assert.Equal(t, 15*time.Second, cfg.CNM.EffectiveInterval())
	assert.Equal(t, 250, cfg.CNM.EffectiveMaxConnsPerMessage())
}
