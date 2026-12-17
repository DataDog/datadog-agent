// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package listeners

import (
	"testing"

	"github.com/stretchr/testify/assert"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

// collectStaticConfigServices runs createServices synchronously and returns the
// AD identifiers of the emitted services.
func collectStaticConfigServices(l *StaticConfigListener) []string {
	ch := make(chan Service, 16)
	l.newService = ch
	l.createServices()
	close(ch)

	var ids []string
	for svc := range ch {
		ids = append(ids, svc.GetServiceID())
	}
	return ids
}

func TestStaticConfigListenerSysProbeChecks(t *testing.T) {
	tests := []struct {
		name      string
		overrides map[string]interface{}
		expected  []string
		absent    []string
	}{
		{
			name:      "nothing enabled",
			overrides: map[string]interface{}{},
			absent:    []string{"_oom_kill", "_tcp_queue_length"},
		},
		{
			name:      "oom_kill enabled",
			overrides: map[string]interface{}{"system_probe_config.enable_oom_kill": true},
			expected:  []string{"_oom_kill"},
			absent:    []string{"_tcp_queue_length"},
		},
		{
			name:      "tcp_queue_length enabled",
			overrides: map[string]interface{}{"system_probe_config.enable_tcp_queue_length": true},
			expected:  []string{"_tcp_queue_length"},
			absent:    []string{"_oom_kill"},
		},
		{
			name: "both enabled",
			overrides: map[string]interface{}{
				"system_probe_config.enable_oom_kill":         true,
				"system_probe_config.enable_tcp_queue_length": true,
			},
			expected: []string{"_oom_kill", "_tcp_queue_length"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			configmock.New(t)
			sysProbeCfg := configmock.NewSystemProbe(t)
			for k, v := range tc.overrides {
				sysProbeCfg.SetInTest(k, v)
			}

			ids := collectStaticConfigServices(&StaticConfigListener{})

			for _, id := range tc.expected {
				assert.Contains(t, ids, id)
			}
			for _, id := range tc.absent {
				assert.NotContains(t, ids, id)
			}
		})
	}
}

// The AMD GPU check only applies with GPU monitoring enabled: scheduling it
// without gpu.enabled would only report a check that refuses to load.
func TestStaticConfigListenerAMDGPURequiresGPU(t *testing.T) {
	for name, tc := range map[string]struct {
		gpu, amd bool
		expected bool
	}{
		"both enabled":    {gpu: true, amd: true, expected: true},
		"amd only":        {amd: true},
		"gpu only":        {gpu: true},
		"neither enabled": {},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := configmock.New(t)
			cfg.SetInTest("gpu.enabled", tc.gpu)
			cfg.SetInTest("gpu.amd.enabled", tc.amd)

			ids := collectStaticConfigServices(&StaticConfigListener{})
			if tc.expected {
				assert.Contains(t, ids, "_gpu_amd")
			} else {
				assert.NotContains(t, ids, "_gpu_amd")
			}
		})
	}
}

// The TPU check only applies with GPU monitoring enabled: scheduling it
// without gpu.enabled would only report a check that refuses to load.
func TestStaticConfigListenerTPURequiresGPU(t *testing.T) {
	for name, tc := range map[string]struct {
		gpu, tpu bool
		expected bool
	}{
		"both enabled":    {gpu: true, tpu: true, expected: true},
		"tpu only":        {tpu: true},
		"gpu only":        {gpu: true},
		"neither enabled": {},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := configmock.New(t)
			cfg.SetInTest("gpu.enabled", tc.gpu)
			cfg.SetInTest("gpu.tpu.enabled", tc.tpu)

			ids := collectStaticConfigServices(&StaticConfigListener{})
			if tc.expected {
				assert.Contains(t, ids, "_gpu_tpu")
			} else {
				assert.NotContains(t, ids, "_gpu_tpu")
			}
		})
	}
}

// The Trainium check only applies with GPU monitoring enabled, like the TPU check.
func TestStaticConfigListenerTrainiumRequiresGPU(t *testing.T) {
	for name, tc := range map[string]struct {
		gpu, trainium bool
		expected      bool
	}{
		"both enabled":    {gpu: true, trainium: true, expected: true},
		"trainium only":   {trainium: true},
		"gpu only":        {gpu: true},
		"neither enabled": {},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := configmock.New(t)
			cfg.SetInTest("gpu.enabled", tc.gpu)
			cfg.SetInTest("gpu.trainium.enabled", tc.trainium)

			ids := collectStaticConfigServices(&StaticConfigListener{})
			if tc.expected {
				assert.Contains(t, ids, "_gpu_trainium")
			} else {
				assert.NotContains(t, ids, "_gpu_trainium")
			}
		})
	}
}
