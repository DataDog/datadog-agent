// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

func TestEventSamplingDefaults(t *testing.T) {
	configmock.New(t)
	configmock.NewSystemProbe(t)

	cfg, err := NewRuntimeSecurityConfig()
	require.NoError(t, err)

	assert.True(t, cfg.EventSamplingOpenEnabled)
	assert.Equal(t, 500, cfg.EventSamplingOpenRate)
	assert.Equal(t, 50, cfg.EventSamplingOpenThreshold)

	assert.True(t, cfg.EventSamplingConnectEnabled)
	assert.Equal(t, 500, cfg.EventSamplingConnectRate)
	assert.Equal(t, 50, cfg.EventSamplingConnectThreshold)

	assert.True(t, cfg.EventSamplingBindEnabled)
	assert.Equal(t, 500, cfg.EventSamplingBindRate)
	assert.Equal(t, 50, cfg.EventSamplingBindThreshold)

	assert.True(t, cfg.EventSamplingDynamicEnabled)
	assert.Equal(t, 5, cfg.EventSamplingDynamicBoostFactor)
}

func TestEventSamplingEnabledFor(t *testing.T) {
	profiles := func(types ...model.EventType) RuntimeSecurityConfig {
		return RuntimeSecurityConfig{SecurityProfileV2Enabled: true, SecurityProfileV2EventTypes: types}
	}
	withOpen := func(c RuntimeSecurityConfig) RuntimeSecurityConfig {
		c.EventSamplingOpenEnabled = true
		return c
	}
	withUsage := func(c RuntimeSecurityConfig) RuntimeSecurityConfig {
		c.SBOMResolverUsageEnabled = true
		return c
	}

	for _, tc := range []struct {
		name      string
		cfg       RuntimeSecurityConfig
		eventType model.EventType
		want      bool
	}{
		{"open for profiles", withOpen(profiles(model.FileOpenEventType)), model.FileOpenEventType, true},
		{"open for profiles without opens", withOpen(profiles(model.ConnectEventType)), model.FileOpenEventType, false},
		{"open without profiles", withOpen(RuntimeSecurityConfig{}), model.FileOpenEventType, false},
		{"open for runtime usage", withUsage(withOpen(RuntimeSecurityConfig{})), model.FileOpenEventType, true},
		{"open for runtime usage without opens in profiles", withUsage(withOpen(profiles(model.ConnectEventType))), model.FileOpenEventType, true},
		{"open knob off for runtime usage", withUsage(RuntimeSecurityConfig{}), model.FileOpenEventType, false},
		{"connect for runtime usage", withUsage(RuntimeSecurityConfig{EventSamplingConnectEnabled: true}), model.ConnectEventType, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.EventSamplingEnabledFor(tc.eventType); got != tc.want {
				t.Errorf("EventSamplingEnabledFor(%v) = %v, want %v", tc.eventType, got, tc.want)
			}
		})
	}
}

func TestEventSamplingSanitize(t *testing.T) {
	valid := RuntimeSecurityConfig{
		EventSamplingOpenRate:           500,
		EventSamplingOpenThreshold:      50,
		EventSamplingConnectRate:        500,
		EventSamplingConnectThreshold:   50,
		EventSamplingBindRate:           500,
		EventSamplingBindThreshold:      50,
		EventSamplingDynamicBoostFactor: 5,
	}
	require.NoError(t, valid.sanitize())

	for _, tc := range []struct {
		name   string
		mutate func(*RuntimeSecurityConfig)
	}{
		{"zero rates and thresholds", func(c *RuntimeSecurityConfig) {
			c.EventSamplingOpenRate = 0
			c.EventSamplingConnectRate = 0
			c.EventSamplingBindRate = 0
			c.EventSamplingOpenThreshold = 0
			c.EventSamplingConnectThreshold = 0
			c.EventSamplingBindThreshold = 0
			c.EventSamplingDynamicBoostFactor = 0
		}},
		{"max valid rates and thresholds", func(c *RuntimeSecurityConfig) {
			c.EventSamplingOpenRate = 65534
			c.EventSamplingConnectRate = 65534
			c.EventSamplingBindRate = 65534
			c.EventSamplingOpenThreshold = samplingPressureCritical - 1
			c.EventSamplingConnectThreshold = samplingPressureCritical - 1
			c.EventSamplingBindThreshold = samplingPressureCritical - 1
			c.EventSamplingDynamicBoostFactor = 65534
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid
			tc.mutate(&cfg)
			assert.NoError(t, cfg.sanitize())
		})
	}

	for _, tc := range []struct {
		name   string
		mutate func(*RuntimeSecurityConfig)
	}{
		{"negative open rate", func(c *RuntimeSecurityConfig) { c.EventSamplingOpenRate = -1 }},
		{"overflow open rate", func(c *RuntimeSecurityConfig) { c.EventSamplingOpenRate = 65535 }},
		{"negative connect rate", func(c *RuntimeSecurityConfig) { c.EventSamplingConnectRate = -1 }},
		{"overflow connect rate", func(c *RuntimeSecurityConfig) { c.EventSamplingConnectRate = 65536 }},
		{"negative bind rate", func(c *RuntimeSecurityConfig) { c.EventSamplingBindRate = -1 }},
		{"overflow bind rate", func(c *RuntimeSecurityConfig) { c.EventSamplingBindRate = 65535 }},
		{"negative open threshold", func(c *RuntimeSecurityConfig) { c.EventSamplingOpenThreshold = -1 }},
		{"critical open threshold", func(c *RuntimeSecurityConfig) { c.EventSamplingOpenThreshold = samplingPressureCritical }},
		{"negative connect threshold", func(c *RuntimeSecurityConfig) { c.EventSamplingConnectThreshold = -1 }},
		{"critical connect threshold", func(c *RuntimeSecurityConfig) { c.EventSamplingConnectThreshold = samplingPressureCritical }},
		{"negative bind threshold", func(c *RuntimeSecurityConfig) { c.EventSamplingBindThreshold = -1 }},
		{"critical bind threshold", func(c *RuntimeSecurityConfig) { c.EventSamplingBindThreshold = samplingPressureCritical }},
		{"negative boost factor", func(c *RuntimeSecurityConfig) { c.EventSamplingDynamicBoostFactor = -1 }},
		{"overflow boost factor", func(c *RuntimeSecurityConfig) { c.EventSamplingDynamicBoostFactor = 65535 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid
			tc.mutate(&cfg)
			assert.Error(t, cfg.sanitize())
		})
	}
}

func TestAnyEventSamplingEnabled(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  RuntimeSecurityConfig
		want bool
	}{
		{"all off", RuntimeSecurityConfig{}, false},
		{"v2 without sampled types", RuntimeSecurityConfig{
			SecurityProfileV2Enabled:    true,
			SecurityProfileV2EventTypes: []model.EventType{model.ExecEventType, model.DNSEventType},
			EventSamplingOpenEnabled:    true,
			EventSamplingConnectEnabled: true,
			EventSamplingBindEnabled:    true,
		}, false},
		{"v2 open", RuntimeSecurityConfig{
			SecurityProfileV2Enabled:    true,
			SecurityProfileV2EventTypes: []model.EventType{model.FileOpenEventType},
			EventSamplingOpenEnabled:    true,
		}, true},
		{"v2 bind", RuntimeSecurityConfig{
			SecurityProfileV2Enabled:    true,
			SecurityProfileV2EventTypes: []model.EventType{model.BindEventType},
			EventSamplingBindEnabled:    true,
		}, true},
		{"v2 connect", RuntimeSecurityConfig{
			SecurityProfileV2Enabled:    true,
			SecurityProfileV2EventTypes: []model.EventType{model.ConnectEventType},
			EventSamplingConnectEnabled: true,
		}, true},
		{"v2 syscalls only", RuntimeSecurityConfig{
			SecurityProfileV2Enabled:    true,
			SecurityProfileV2EventTypes: []model.EventType{model.SyscallsEventType},
		}, true},
		{"sbom runtime usage only", RuntimeSecurityConfig{
			EventSamplingOpenEnabled: true,
			SBOMResolverUsageEnabled: true,
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.cfg.AnyEventSamplingEnabled())
		})
	}
}

func TestSBOMOpenUsageMask(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  RuntimeSecurityConfig
		want uint8
	}{
		{"open sampling off", RuntimeSecurityConfig{SBOMResolverUsageEnabled: true, SBOMResolverHostEnabled: true}, 0},
		{"sbom usage off", RuntimeSecurityConfig{EventSamplingOpenEnabled: true, SBOMResolverHostEnabled: true}, 0},
		{"container sbom usage only", RuntimeSecurityConfig{EventSamplingOpenEnabled: true, SBOMResolverUsageEnabled: true}, ExcludedCgroupProfile},
		{"host and container sbom usage", RuntimeSecurityConfig{EventSamplingOpenEnabled: true, SBOMResolverUsageEnabled: true, SBOMResolverHostEnabled: true}, ExcludedCgroupHost | ExcludedCgroupProfile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.cfg.SBOMOpenUsageMask())
		})
	}
}
