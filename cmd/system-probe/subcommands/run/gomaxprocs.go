// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product contains software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package run

import (
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
)

// maxProcsWithoutCPULimitKey is the config key of the GOMAXPROCS cap applied
// when no CPU limit is detected.
const maxProcsWithoutCPULimitKey = configPrefix + "max_procs_without_cpu_limit"

// maxProcsConfig is the subset of the config reader that the GOMAXPROCS cap
// decision needs.
type maxProcsConfig interface {
	GetInt(key string) int
	IsConfigured(key string) bool
}

// maxProcsWithoutCPULimit returns the value to pass to
// ddruntime.WithMaxProcsWithoutCPULimit, or 0 to leave GOMAXPROCS uncapped.
//
// An explicitly configured value always applies, including 0 to disable the
// cap entirely. The default cap (schema default 8) only applies when the event
// monitor module is disabled: that module hosts the runtime security (CWS) and
// other event consumers, and capping their parallelism makes them fall behind
// on busy hosts. In a lab run on a 32-vCPU node with CWS and USM enabled
// (kernel 6.18, an exec + file-open load), GOMAXPROCS capped at 8 kept CWS's
// 16 MB event ring buffer 100% full for the whole run, so events were dropped,
// where the uncapped build stayed between 1.5% and 5% full. Configurations
// without the event monitor (NPM/USM-only and friends) do not run those
// consumers and keep the default cap.
func maxProcsWithoutCPULimit(cfg maxProcsConfig, syscfg *sysconfigtypes.Config) int {
	if cfg.IsConfigured(maxProcsWithoutCPULimitKey) {
		return cfg.GetInt(maxProcsWithoutCPULimitKey)
	}
	if syscfg.ModuleIsEnabled(sysconfigtypes.EventMonitorModule) {
		return 0
	}
	return cfg.GetInt(maxProcsWithoutCPULimitKey)
}
