// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

func TestIdentifierConfigConfigured(t *testing.T) {
	tests := []struct {
		name string
		in   IdentifierConfig
		want bool
	}{
		{"empty", IdentifierConfig{}, false},
		{"label", IdentifierConfig{Key: "a/b", Type: IdentifierTypeLabel}, true},
		{"annotation", IdentifierConfig{Key: "a/b", Type: IdentifierTypeAnnotation}, true},
		{"env", IdentifierConfig{Key: "JOB_ID", Type: IdentifierTypeEnv}, true},
		{"missing key", IdentifierConfig{Type: IdentifierTypeLabel}, false},
		{"unknown type", IdentifierConfig{Key: "a/b", Type: "other"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.in.Configured())
		})
	}
}

func TestNewJobsConfig(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("gpu.jobs.run.key", "_RAY_SUBMISSION_ID")
	cfg.SetInTest("gpu.jobs.run.type", "env")
	cfg.SetInTest("gpu.jobs.group.key", "example/job-group-annotation")
	cfg.SetInTest("gpu.jobs.group.type", "Annotation")

	got := New()

	assert.Equal(t, NewJobsConfig(cfg), got.JobsConfig)
	assert.Equal(t, IdentifierConfig{Key: "_RAY_SUBMISSION_ID", Type: IdentifierTypeEnv}, got.JobsConfig.Run)
	assert.Equal(t, IdentifierConfig{Key: "example/job-group-annotation", Type: IdentifierTypeAnnotation}, got.JobsConfig.Group)
}

func TestNewNVMLCollectorSettings(t *testing.T) {
	cfg := configmock.New(t)
	got := New()
	assert.False(t, got.GPUMonitoringEnabled)
	assert.True(t, got.IntegrateWithWorkloadmetaProcesses)
	assert.False(t, got.KAISchedulerEnabled)

	cfg.SetInTest("gpu.enabled", true)
	cfg.SetInTest("gpu.integrate_with_workloadmeta_processes", false)
	cfg.SetInTest("gpu.schedulers.kai.gpu_sharing.enabled", true)
	got = New()
	assert.True(t, got.GPUMonitoringEnabled)
	assert.False(t, got.IntegrateWithWorkloadmetaProcesses)
	assert.True(t, got.KAISchedulerEnabled)
}

func TestNewJobsConfigDefaults(t *testing.T) {
	configmock.New(t)

	got := New()

	assert.Equal(t, IdentifierConfig{Key: "training.datadoghq.com/run-id", Type: IdentifierTypeAnnotation}, got.JobsConfig.Run)
	assert.Equal(t, IdentifierConfig{Key: "training.datadoghq.com/group-id", Type: IdentifierTypeAnnotation}, got.JobsConfig.Group)
	assert.True(t, got.JobsConfig.Run.Configured())
	assert.True(t, got.JobsConfig.Group.Configured())
}

func TestNewJobsConfigLabelOverride(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
gpu:
  jobs:
    run:
      key: existing-run-id
      type: label
`)

	got := NewJobsConfig(cfg)

	assert.Equal(t, IdentifierConfig{Key: "existing-run-id", Type: IdentifierTypeLabel}, got.Run)
	assert.Equal(t, IdentifierConfig{Key: "training.datadoghq.com/group-id", Type: IdentifierTypeAnnotation}, got.Group)
}

func TestNewJobsConfigDisabledIdentifiers(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
gpu:
  jobs:
    run:
      key: ""
    group:
      key: ""
`)

	got := NewJobsConfig(cfg)

	assert.False(t, got.Run.Configured())
	assert.False(t, got.Group.Configured())
}

func TestNewTracingConfig(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
gpu:
  tracing:
    enabled: true
    tracer_versions:
      c: "0.24.0"
`)

	got := New()

	assert.Equal(t, NewTracingConfig(cfg), got.TracingConfig)
	assert.Equal(t, TracingConfig{
		Enabled:        true,
		TracerVersions: map[string]string{"c": "0.24.0"},
	}, got.TracingConfig)
}

func TestNewTracingConfigFromEnv(t *testing.T) {
	t.Setenv("DD_GPU_TRACING_ENABLED", "true")
	t.Setenv("DD_GPU_TRACING_TRACER_VERSIONS", `{"c":"0.24.0"}`)
	cfg := configmock.New(t)

	got := NewTracingConfig(cfg)

	assert.True(t, got.Enabled)
	assert.Equal(t, map[string]string{"c": "0.24.0"}, got.TracerVersions)
}

func TestNewTracingConfigDefaults(t *testing.T) {
	cfg := configmock.New(t)

	got := NewTracingConfig(cfg)

	assert.False(t, got.Enabled)
	assert.Equal(t, map[string]string{"c": "0"}, got.TracerVersions)
}

func TestNewTracingConfigTracerVersionsReplaceDefault(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
gpu:
  tracing:
    tracer_versions:
      python: "3"
`)

	assert.Equal(t, map[string]string{"python": "3"}, NewTracingConfig(cfg).TracerVersions)
}
