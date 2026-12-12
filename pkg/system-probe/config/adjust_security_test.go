// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package config

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	schemanoopimpl "github.com/DataDog/datadog-agent/comp/core/schema/noop-impl"
	"github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
)

// TestSBOMUsageDefault checks that the runtime usage enrichment of SBOMs turns
// on, while its setting is unset, where the Agent scans SBOMs and the eBPF
// probe of CWS runs, which a sidecar runs in eBPF-less mode by default, and
// that the event monitor and the open sampler follow.
func TestSBOMUsageDefault(t *testing.T) {
	const openSampling = "runtime_security_config.event_sampling.open.enabled"
	cws := []string{"runtime_security_config.enabled"}
	containers := []string{"sbom.enabled", "sbom.container_image.enabled"}
	host := []string{"sbom.enabled", "sbom.host.enabled"}

	tests := []struct {
		name        string
		sysprobe    []string // set to true
		core        []string // set to true
		explicit    *bool    // sbom.enrichment.usage.enabled, unset when nil
		ebpfless    *bool    // runtime_security_config.ebpfless.enabled, unset when nil
		sidecar     bool     // runs as an ECS Fargate sidecar
		samplingOff bool     // runtime_security_config.event_sampling.open.enabled set to false
		expected    bool     // on Linux
	}{
		{name: "CWS and container image SBOMs", sysprobe: cws, core: containers, expected: true},
		{name: "CWS and host SBOM", sysprobe: cws, core: host, expected: true},
		{name: "FIM alone and host SBOM", sysprobe: []string{"runtime_security_config.fim_enabled"}, core: host, expected: true},
		{name: "CWS without SBOM scanning", sysprobe: cws},
		{name: "CWS and SBOM scans without sbom.enabled", sysprobe: cws, core: []string{"sbom.container_image.enabled", "sbom.host.enabled"}},
		{name: "SBOM scanning without CWS", core: []string{"sbom.enabled", "sbom.container_image.enabled", "sbom.host.enabled"}},
		{name: "eBPF-less CWS", sysprobe: cws, core: host, ebpfless: new(true)},
		{name: "CWS in a sidecar", sysprobe: cws, core: host, sidecar: true},
		{name: "CWS with eBPF in a sidecar", sysprobe: cws, core: host, sidecar: true, ebpfless: new(false), expected: true},
		{name: "CWS and host SBOM with open sampling off", sysprobe: cws, core: host, samplingOff: true},
		{name: "explicit false with CWS and SBOM scanning", sysprobe: cws, core: host, explicit: new(false)},
		{name: "explicit true without CWS", explicit: new(true), expected: true},
	}

	for _, te := range tests {
		t.Run(te.name, func(t *testing.T) {
			// The sidecar test reads the environment of the runner.
			t.Setenv("ECS_FARGATE", "")
			t.Setenv("AWS_EXECUTION_ENV", "")
			if te.sidecar {
				t.Setenv("ECS_FARGATE", "true")
			}
			// Fresh configs, as Adjust runs once per system-probe config.
			coreCfg := mock.New(t)
			sysprobeCfg := mock.NewSystemProbe(t)
			// SetInTest, as New reloads the file layer of the system-probe config.
			for _, key := range te.sysprobe {
				sysprobeCfg.SetInTest(key, true)
			}
			for _, key := range te.core {
				coreCfg.SetInTest(key, true)
			}
			if te.explicit != nil {
				coreCfg.SetInTest(sbomUsageKey, *te.explicit)
			}
			if te.ebpfless != nil {
				sysprobeCfg.SetInTest("runtime_security_config.ebpfless.enabled", *te.ebpfless)
			}
			if te.samplingOff {
				sysprobeCfg.SetInTest(openSampling, false)
			}
			require.Equal(t, te.explicit != nil, coreCfg.IsConfigured(sbomUsageKey), "%s is set", sbomUsageKey)

			// Unset, the setting resolves on Linux alone.
			expected := te.expected && (te.explicit != nil || runtime.GOOS == "linux")
			source := model.SourceAgentRuntime
			if te.explicit != nil {
				source = model.SourceUnknown
			}

			cfg, err := New("/doesnotexist", "", &schemanoopimpl.SchemaNoop{})
			require.NoError(t, err)

			assert.Equal(t, expected, coreCfg.GetBool(sbomUsageKey))
			assert.Equal(t, source, coreCfg.GetSource(sbomUsageKey))
			assert.Equal(t, expected, sysprobeCfg.GetSource(openSampling) == model.SourceAgentRuntime, "the enrichment turns %s on", openSampling)
			assert.Equal(t, len(te.sysprobe) > 0 || expected, cfg.ModuleIsEnabled(types.EventMonitorModule), "event monitor")
		})
	}
}

// TestSBOMUsageDefaultFollowsCoreAgent checks that system-probe keeps the
// value of the runtime usage enrichment that the core agent resolved, which
// config streaming hands it, where system-probe alone sees CWS run.
func TestSBOMUsageDefaultFollowsCoreAgent(t *testing.T) {
	t.Setenv("ECS_FARGATE", "")
	t.Setenv("AWS_EXECUTION_ENV", "")
	coreCfg := mock.New(t)
	coreCfg.SetInTest("sbom.enabled", true)
	coreCfg.SetInTest("sbom.host.enabled", true)
	// The core agent resolved the default with CWS off, and the stream writes
	// the value at its source.
	coreCfg.Set(sbomUsageKey, false, model.SourceAgentRuntime)

	sysprobeCfg := mock.NewSystemProbe(t)
	sysprobeCfg.SetInTest("runtime_security_config.enabled", true)
	cfg, err := New("/doesnotexist", "", &schemanoopimpl.SchemaNoop{})
	require.NoError(t, err)

	assert.False(t, coreCfg.GetBool(sbomUsageKey))
	assert.NotEqual(t, model.SourceAgentRuntime, sysprobeCfg.GetSource("runtime_security_config.event_sampling.open.enabled"), "open sampling")
	assert.True(t, cfg.ModuleIsEnabled(types.EventMonitorModule), "event monitor")
}
