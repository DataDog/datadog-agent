// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"

	compconfig "github.com/DataDog/datadog-agent/comp/core/config"
)

func TestObserverRequired(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want bool
	}{
		{
			name: "disabled by default",
			yaml: ``,
			want: false,
		},
		{
			name: "enabled by smart severity profiles",
			yaml: `
logs_config:
  experimental_adaptive_sampling:
    smart_severity_profiles:
      enabled: true
`,
			want: true,
		},
		{
			name: "enabled by reporting events",
			yaml: `
anomaly_detection:
  reporting:
    events:
      enabled: true
`,
			want: true,
		},
		{
			name: "enabled by scorer dry run",
			yaml: `
anomaly_detection:
  anomaly_scorer:
    dry_run:
      enabled: true
`,
			want: true,
		},
		{
			name: "enabled by recording",
			yaml: `
anomaly_detection:
  recording:
    enabled: true
`,
			want: true,
		},
		{
			name: "stdout alone does not enable observer",
			yaml: `
anomaly_detection:
  reporting:
    stdout:
      enabled: true
`,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := compconfig.NewMockFromYAML(t, tt.yaml)
			assert.Equal(t, tt.want, ObserverRequired(cfg))
		})
	}
}

func TestRecordingOnly(t *testing.T) {
	for _, tt := range []struct {
		name string
		yaml string
		want bool
	}{
		{name: "default recording-only", yaml: "", want: true},
		{name: "explicit true", yaml: "anomaly_detection:\n  recording:\n    only: true\n", want: true},
		{name: "explicit false", yaml: "anomaly_detection:\n  recording:\n    only: false\n", want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := compconfig.NewMockFromYAML(t, tt.yaml)
			assert.Equal(t, tt.want, RecordingOnly(cfg))
		})
	}
}

func TestRecordingOnlyEnvOverride(t *testing.T) {
	t.Setenv("DD_ANOMALY_DETECTION_RECORDING_ONLY", "true")
	cfg := compconfig.NewMockFromYAML(t, "anomaly_detection:\n  recording:\n    only: false\n")
	assert.True(t, RecordingOnly(cfg))
}

func TestScorerRequired(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want bool
	}{
		{
			name: "disabled by default",
			yaml: ``,
			want: false,
		},
		{
			name: "enabled by smart severity profiles",
			yaml: `
logs_config:
  experimental_adaptive_sampling:
    smart_severity_profiles:
      enabled: true
`,
			want: true,
		},
		{
			name: "enabled by reporting events",
			yaml: `
anomaly_detection:
  reporting:
    events:
      enabled: true
`,
			want: true,
		},
		{
			name: "enabled by scorer dry run",
			yaml: `
anomaly_detection:
  anomaly_scorer:
    dry_run:
      enabled: true
`,
			want: true,
		},
		{
			name: "recording alone does not require scorer",
			yaml: `
anomaly_detection:
  recording:
    enabled: true
`,
			want: false,
		},
		{
			name: "stdout alone does not require scorer",
			yaml: `
anomaly_detection:
  reporting:
    stdout:
      enabled: true
`,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := compconfig.NewMockFromYAML(t, tt.yaml)
			assert.Equal(t, tt.want, ScorerRequired(cfg))
		})
	}
}

func TestSmartSeverityProfilesOptInOnly(t *testing.T) {
	tests := []struct {
		name            string
		yaml            string
		wantEnabled     bool
		wantOptInOnly   bool
		wantObsRequired bool
		wantScorerReq   bool
	}{
		{
			name: "enabled false and opt_in_only false",
			yaml: ``,
		},
		{
			name: "enabled false and opt_in_only true",
			yaml: `
logs_config:
  experimental_adaptive_sampling:
    smart_severity_profiles:
      enabled: false
      opt_in_only: true
`,
		},
		{
			name: "enabled true and opt_in_only false",
			yaml: `
logs_config:
  experimental_adaptive_sampling:
    smart_severity_profiles:
      enabled: true
      opt_in_only: false
`,
			wantEnabled:     true,
			wantObsRequired: true,
			wantScorerReq:   true,
		},
		{
			name: "enabled true and opt_in_only true",
			yaml: `
logs_config:
  experimental_adaptive_sampling:
    smart_severity_profiles:
      enabled: true
      opt_in_only: true
`,
			wantEnabled:     true,
			wantOptInOnly:   true,
			wantObsRequired: true,
			wantScorerReq:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := compconfig.NewMockFromYAML(t, tt.yaml)
			assert.Equal(t, tt.wantEnabled, SmartSeverityProfilesEnabled(cfg))
			assert.Equal(t, tt.wantOptInOnly, SmartSeverityProfilesOptInOnly(cfg))
			assert.Equal(t, tt.wantObsRequired, ObserverRequired(cfg))
			assert.Equal(t, tt.wantScorerReq, ScorerRequired(cfg))
		})
	}
}

func TestAnomalyScorerScopedEnabled(t *testing.T) {
	for _, tt := range []struct {
		name string
		yaml string
		want bool
	}{
		{name: "disabled by default", yaml: "", want: false},
		{
			name: "explicit true",
			yaml: "anomaly_detection:\n  anomaly_scorer:\n    scoped:\n      enabled: true\n",
			want: true,
		},
		{
			name: "explicit false",
			yaml: "anomaly_detection:\n  anomaly_scorer:\n    scoped:\n      enabled: false\n",
			want: false,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := compconfig.NewMockFromYAML(t, tt.yaml)
			assert.Equal(t, tt.want, AnomalyScorerScopedEnabled(cfg))
		})
	}

	t.Run("scoped enabled alone does not require observer or scorer", func(t *testing.T) {
		cfg := compconfig.NewMockFromYAML(t, "anomaly_detection:\n  anomaly_scorer:\n    scoped:\n      enabled: true\n")
		assert.False(t, ObserverRequired(cfg))
		assert.False(t, ScorerRequired(cfg))
	})

	t.Run("env override", func(t *testing.T) {
		t.Setenv("DD_ANOMALY_DETECTION_ANOMALY_SCORER_SCOPED_ENABLED", "true")
		cfg := compconfig.NewMockFromYAML(t, "anomaly_detection:\n  anomaly_scorer:\n    scoped:\n      enabled: false\n")
		assert.True(t, AnomalyScorerScopedEnabled(cfg))
	})
}

func TestAnomalyScorerScopedHostMaxSeverity(t *testing.T) {
	cfg := compconfig.NewMockFromYAML(t, "")
	assert.True(t, cfg.GetBool(AnomalyScorerScopedHostScoringEnabledConfigKey))
	assert.True(t, cfg.GetBool(AnomalyScorerScopedWorkloadScoringEnabledConfigKey))
	maxSev, ok := AnomalyScorerScopedHostMaxSeverity(cfg)
	assert.True(t, ok)
	assert.Equal(t, "high", maxSev)

	cfgMedium := compconfig.NewMockFromYAML(t, `
anomaly_detection:
  anomaly_scorer:
    scoped:
      host_scoring:
        enabled: false
        max_severity: "  MEDIUM "
      workload_scoring:
        enabled: false
`)
	assert.False(t, cfgMedium.GetBool(AnomalyScorerScopedHostScoringEnabledConfigKey))
	assert.False(t, cfgMedium.GetBool(AnomalyScorerScopedWorkloadScoringEnabledConfigKey))
	maxSev, ok = AnomalyScorerScopedHostMaxSeverity(cfgMedium)
	assert.True(t, ok)
	assert.Equal(t, "medium", maxSev)

	cfgInvalid := compconfig.NewMockFromYAML(t, `
anomaly_detection:
  anomaly_scorer:
    scoped:
      host_scoring:
        max_severity: low
`)
	maxSev, ok = AnomalyScorerScopedHostMaxSeverity(cfgInvalid)
	assert.False(t, ok)
	assert.Equal(t, "high", maxSev)

	t.Setenv("DD_ANOMALY_DETECTION_ANOMALY_SCORER_SCOPED_HOST_SCORING_MAX_SEVERITY", "medium")
	cfgEnv := compconfig.NewMockFromYAML(t, "")
	maxSev, ok = AnomalyScorerScopedHostMaxSeverity(cfgEnv)
	assert.True(t, ok)
	assert.Equal(t, "medium", maxSev)
}
