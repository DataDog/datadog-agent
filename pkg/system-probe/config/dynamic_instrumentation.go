// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package config

import (
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
)

func enableAutomaticDynamicInstrumentation(cfg model.Config, coreCfg model.Reader, c *types.Config, supported bool) {
	if cfg.IsConfigured(diNS("enabled")) || c.ModuleIsEnabled(types.DynamicInstrumentationModule) ||
		len(c.EnabledModules) == 0 || c.ExternalSystemProbe ||
		cfg.GetBool(netNS("enable_ebpfless")) ||
		!cfg.GetBool(spNS("core_agent_ipc", "enabled")) ||
		!coreCfg.GetBool("remote_configuration.enabled") {
		return
	}
	// Preserve the discovery-only lite path, including its fallback when the
	// lite executable is missing. DI must not change which binary is selected.
	if cfg.GetBool(discoveryNS("use_system_probe_lite")) &&
		len(c.EnabledModules) == 1 && c.ModuleIsEnabled(types.DiscoveryModule) {
		return
	}
	if !supported {
		return
	}
	c.EnabledModules[types.DynamicInstrumentationModule] = struct{}{}
	c.DynamicInstrumentationAutoEnabled = true
	// Publish effective enablement, not successful startup. load clears this
	// derived source before recomputing selection on subsequent config loads.
	cfg.Set(diNS("enabled"), true, model.SourceAgentRuntime)
}
