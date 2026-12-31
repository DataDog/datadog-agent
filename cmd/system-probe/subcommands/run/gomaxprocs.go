// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package run

import (
	"strings"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/log/def"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	ddruntime "github.com/DataDog/datadog-agent/pkg/runtime"
)

const (
	// maxProcsWithoutCPULimitKey is the config key of the GOMAXPROCS cap applied
	// when no CPU limit is detected.
	maxProcsWithoutCPULimitKey = configPrefix + "max_procs_without_cpu_limit"

	// Keys of the features for which the default cap is skipped. The first
	// three live in the system-probe config; the SBOM usage one lives in the
	// core agent config.
	cwsEnabledKey                    = configPrefix + "runtime_security_config.enabled"
	fimEnabledKey                    = configPrefix + "runtime_security_config.fim_enabled"
	sbomUsageEnabledKey              = "sbom.enrichment.usage.enabled"
	dynamicInstrumentationEnabledKey = configPrefix + "dynamic_instrumentation.enabled"
)

// maxProcsConfig is the subset of the config reader that the GOMAXPROCS cap
// decision needs.
type maxProcsConfig interface {
	GetInt(key string) int
	GetBool(key string) bool
	IsConfigured(key string) bool
}

// maxProcsWithoutCPULimit returns the value to pass to
// ddruntime.WithMaxProcsWithoutCPULimit, or 0 to leave GOMAXPROCS uncapped,
// along with the reasons the default cap was skipped (empty when it was not).
//
// An explicitly configured value always applies, including 0 to disable the
// cap entirely. The default cap (schema default 8) is skipped when a CWS-class
// feature is enabled: those event consumers need enough parallelism to keep up
// with kernel events, and a capped run drops them (lab data in the PR
// description).
func maxProcsWithoutCPULimit(sysConfig, coreConfig maxProcsConfig) (int, []string) {
	if sysConfig.IsConfigured(maxProcsWithoutCPULimitKey) {
		return sysConfig.GetInt(maxProcsWithoutCPULimitKey), nil
	}
	if reasons := defaultCapSkipReasons(sysConfig, coreConfig); len(reasons) > 0 {
		return 0, reasons
	}
	return sysConfig.GetInt(maxProcsWithoutCPULimitKey), nil
}

// defaultCapSkipReasons lists the enabled features for which the default
// GOMAXPROCS cap is skipped. CWS, FIM and runtime usage consume their events
// in-process through the event monitor, whose consumers need the parallelism
// an uncapped GOMAXPROCS provides to keep up with kernel events; a capped run
// drops them. Dynamic instrumentation is listed for the same reason: it
// delivers its probe and log events through the same event-monitor consumers,
// and unlike network telemetry those events cannot be re-derived from flow
// data once dropped.
//
// Network telemetry consumers (NPM network process events, the USM event
// stream) are deliberately not listed: the default cap stays on for them.
func defaultCapSkipReasons(sysConfig, coreConfig maxProcsConfig) []string {
	var reasons []string
	if sysConfig.GetBool(cwsEnabledKey) {
		reasons = append(reasons, "runtime security (CWS) is enabled")
	}
	if sysConfig.GetBool(fimEnabledKey) {
		reasons = append(reasons, "file integrity monitoring (FIM) is enabled")
	}
	if coreConfig.GetBool(sbomUsageEnabledKey) {
		reasons = append(reasons, "runtime usage (SBOM enrichment) is enabled")
	}
	if sysConfig.GetBool(dynamicInstrumentationEnabledKey) {
		reasons = append(reasons, "dynamic instrumentation is enabled")
	}
	return reasons
}

// setSystemProbeMaxProcs applies system-probe's GOMAXPROCS policy at startup.
func setSystemProbeMaxProcs(logger log.Component, sysConfig sysprobeconfig.Component, cfg config.Component) {
	limit, skipReasons := maxProcsWithoutCPULimit(sysConfig, cfg)
	if len(skipReasons) > 0 {
		logger.Infof(
			"runtime: skipping the default GOMAXPROCS cap because %s: these event consumers need enough parallelism to keep up with kernel events, and a capped run drops them (set %s explicitly to cap GOMAXPROCS anyway)",
			strings.Join(skipReasons, ", "), maxProcsWithoutCPULimitKey)
	}
	ddruntime.SetMaxProcs(
		// On hosts where system-probe's container has no CPU limit,
		// GOMAXPROCS would otherwise match the host's CPU count; cap it to
		// keep the runtime and GC from scaling with the host. 0 disables the
		// cap.
		ddruntime.WithMaxProcsWithoutCPULimit(limit),
	)
}
