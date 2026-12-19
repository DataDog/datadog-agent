// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package config

import (
	"runtime"
	"strconv"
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
		sysprobe    []string     // set to true
		core        []string     // set to true
		coreOff     []string     // set to false
		explicit    *bool        // sbom.enrichment.usage.enabled, unset when nil
		source      model.Source // the source of explicit, model.SourceUnknown when empty
		ebpfless    *bool        // runtime_security_config.ebpfless.enabled, unset when nil
		sidecar     bool         // runs as an ECS Fargate sidecar
		ecsMode     string       // ecs_deployment_mode on ECS Managed Instances, "" elsewhere
		samplingOff bool         // runtime_security_config.event_sampling.open.enabled set to false
		expected    bool         // on Linux
	}{
		{name: "CWS and container image SBOMs", sysprobe: cws, core: containers, expected: true},
		{name: "CWS and host SBOM", sysprobe: cws, core: host, expected: true},
		{name: "CWS and host SBOM without container_image.enabled", sysprobe: cws, core: host, coreOff: []string{"container_image.enabled"}, expected: true},
		{name: "FIM alone and host SBOM", sysprobe: []string{"runtime_security_config.fim_enabled"}, core: host, expected: true},
		{name: "CWS without SBOM scanning", sysprobe: cws},
		{name: "CWS and SBOM scans without sbom.enabled", sysprobe: cws, core: []string{"sbom.container_image.enabled", "sbom.host.enabled"}},
		{name: "CWS and sbom.enabled alone", sysprobe: cws, core: []string{"sbom.enabled"}},
		{name: "CWS and container image SBOMs without container_image.enabled", sysprobe: cws, core: containers, coreOff: []string{"container_image.enabled"}},
		{name: "SBOM scanning without CWS", core: []string{"sbom.enabled", "sbom.container_image.enabled", "sbom.host.enabled"}},
		{name: "eBPF-less CWS", sysprobe: cws, core: host, ebpfless: new(true)},
		{name: "CWS in a sidecar", sysprobe: cws, core: host, sidecar: true},
		{name: "CWS with eBPF in a sidecar", sysprobe: cws, core: host, sidecar: true, ebpfless: new(false), expected: true},
		{name: "CWS in a sidecar on ECS Managed Instances", sysprobe: cws, core: host, ecsMode: "sidecar"},
		{name: "CWS on ECS Managed Instances", sysprobe: cws, core: host, ecsMode: "auto", expected: true},
		{name: "CWS on EKS Fargate", sysprobe: cws, core: []string{"sbom.enabled", "sbom.host.enabled", "eks_fargate"}},
		{name: "CWS and host SBOM with open sampling off", sysprobe: cws, core: host, samplingOff: true},
		{name: "explicit false with CWS and SBOM scanning", sysprobe: cws, core: host, explicit: new(false)},
		{name: "explicit true without CWS", explicit: new(true), expected: true},
		{name: "explicit true from Fleet without CWS", explicit: new(true), source: model.SourceFleetPolicies, expected: true},
		{name: "explicit true from a secret without CWS", explicit: new(true), source: model.SourceSecret, expected: true},
		{name: "explicit false from the environment with CWS and SBOM scanning", sysprobe: cws, core: host, explicit: new(false), source: model.SourceEnvVar},
	}

	for _, te := range tests {
		t.Run(te.name, func(t *testing.T) {
			// The sidecar test reads the environment of the runner.
			t.Setenv("ECS_FARGATE", "")
			t.Setenv("AWS_EXECUTION_ENV", "")
			if te.sidecar {
				t.Setenv("ECS_FARGATE", "true")
			}
			if te.ecsMode != "" {
				t.Setenv("AWS_EXECUTION_ENV", "AWS_ECS_MANAGED_INSTANCES")
			}
			if te.source == model.SourceEnvVar {
				t.Setenv("DD_SBOM_ENRICHMENT_USAGE_ENABLED", strconv.FormatBool(*te.explicit))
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
			for _, key := range te.coreOff {
				coreCfg.SetInTest(key, false)
			}
			if te.ecsMode != "" {
				coreCfg.SetInTest("ecs_deployment_mode", te.ecsMode)
			}
			source := model.SourceAgentRuntime
			if te.explicit != nil {
				source = model.SourceUnknown
				if te.source != "" {
					source = te.source
				}
				// The environment reaches the config as it loads.
				if source != model.SourceEnvVar {
					coreCfg.Set(sbomUsageKey, *te.explicit, source)
				}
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

			cfg, err := New("/doesnotexist", "", &schemanoopimpl.SchemaNoop{})
			require.NoError(t, err)

			assert.Equal(t, expected, coreCfg.GetBool(sbomUsageKey))
			assert.Equal(t, source, coreCfg.GetSource(sbomUsageKey))
			assert.Equal(t, expected, sysprobeCfg.GetBool(openSampling) && sysprobeCfg.GetSource(openSampling) == model.SourceAgentRuntime, "the enrichment turns %s on", openSampling)
			assert.Equal(t, len(te.sysprobe) > 0 || expected, cfg.ModuleIsEnabled(types.EventMonitorModule), "event monitor")
		})
	}
}

// TestSBOMUsageStreamedDefault checks that system-probe keeps the default of
// the runtime usage enrichment that the core agent resolved, which config
// streaming hands it, where its own settings allow the enrichment, and that
// the open sampler and the event monitor follow.
func TestSBOMUsageStreamedDefault(t *testing.T) {
	const openSampling = "runtime_security_config.event_sampling.open.enabled"
	tests := []struct {
		name        string
		streamed    bool // the default of the core agent
		cws         bool // runtime_security_config.enabled in system-probe
		samplingOff bool // runtime_security_config.event_sampling.open.enabled set to false in system-probe
		expected    bool // on Linux
	}{
		{name: "off in the core agent, CWS in system-probe", cws: true},
		{name: "on in the core agent, CWS in system-probe", streamed: true, cws: true, expected: true},
		{name: "on in the core agent, CWS off in system-probe", streamed: true},
		{name: "on in the core agent, open sampling off in system-probe", streamed: true, cws: true, samplingOff: true},
	}

	for _, te := range tests {
		t.Run(te.name, func(t *testing.T) {
			t.Setenv("ECS_FARGATE", "")
			t.Setenv("AWS_EXECUTION_ENV", "")
			coreCfg := mock.New(t)
			coreCfg.SetInTest("sbom.enabled", true)
			coreCfg.SetInTest("sbom.host.enabled", true)
			// The stream writes the value at its source.
			coreCfg.Set(sbomUsageKey, te.streamed, model.SourceAgentRuntime)

			sysprobeCfg := mock.NewSystemProbe(t)
			if te.cws {
				sysprobeCfg.SetInTest("runtime_security_config.enabled", true)
			}
			if te.samplingOff {
				sysprobeCfg.SetInTest(openSampling, false)
			}
			cfg, err := New("/doesnotexist", "", &schemanoopimpl.SchemaNoop{})
			require.NoError(t, err)

			expected := te.expected && runtime.GOOS == "linux"
			assert.Equal(t, expected, coreCfg.GetBool(sbomUsageKey))
			assert.Equal(t, model.SourceAgentRuntime, coreCfg.GetSource(sbomUsageKey))
			assert.Equal(t, expected, sysprobeCfg.GetBool(openSampling) && sysprobeCfg.GetSource(openSampling) == model.SourceAgentRuntime, "the enrichment turns %s on", openSampling)
			assert.Equal(t, te.cws || expected, cfg.ModuleIsEnabled(types.EventMonitorModule), "event monitor")
		})
	}
}
