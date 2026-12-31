// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package config

import (
	"runtime"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
)

func adjustSecurity(cfg model.Config) {
	// BEGIN deprecated security_profile config aliases (consolidated from activity_dump.* and security_profile.v2.*)
	deprecateGeneric(cfg, secNS("activity_dump.dump_duration"), secNS("security_profile.period"))
	deprecateBool(cfg, secNS("activity_dump.cgroup_differentiate_args"), secNS("security_profile.cgroup_differentiate_args"))
	deprecateBool(cfg, secNS("activity_dump.trace_systemd_cgroups"), secNS("security_profile.trace_systemd_cgroups"))
	deprecateBool(cfg, secNS("activity_dump.local_storage.compression"), secNS("security_profile.local_storage.compression"))
	deprecateGeneric(cfg, secNS("activity_dump.local_storage.formats"), secNS("security_profile.local_storage.formats"))
	deprecateInt(cfg, secNS("activity_dump.local_storage.max_dumps_count"), secNS("security_profile.local_storage.max_dumps_count"))
	deprecateString(cfg, secNS("activity_dump.local_storage.output_directory"), secNS("security_profile.local_storage.output_directory"))

	deprecateBool(cfg, secNS("security_profile.v2.enabled"), secNS("security_profile.enabled"))
	deprecateBool(cfg, secNS("activity_dump.enabled"), secNS("security_profile.enabled"))
	deprecateGeneric(cfg, secNS("security_profile.v2.event_types"), secNS("security_profile.event_types"))
	deprecateGeneric(cfg, secNS("security_profile.v2.excluded_images"), secNS("security_profile.excluded_images"))
	deprecateInt(cfg, secNS("security_profile.v2.max_dump_size"), secNS("security_profile.max_dump_size"))
	deprecateInt(cfg, secNS("security_profile.v2.max_syscalls_events_per_second"), secNS("security_profile.max_syscalls_events_per_second"))
	deprecateGeneric(cfg, secNS("security_profile.v2.sample_refresh_period"), secNS("security_profile.sample_refresh_period"))
	deprecateGeneric(cfg, secNS("security_profile.v2.profiling_startup_delay"), secNS("security_profile.profiling_startup_delay"))
	deprecateBool(cfg, secNS("security_profile.v2.clear_local_profiles_on_start"), secNS("security_profile.clear_local_profiles_on_start"))
	deprecateBool(cfg, secNS("security_profile.v2.anomaly_detection.per_image_tag"), secNS("security_profile.anomaly_detection.per_image_tag"))
	deprecateBool(cfg, secNS("security_profile.v2.path_patterns.enabled"), secNS("security_profile.path_patterns.enabled"))
	deprecateInt(cfg, secNS("security_profile.v2.path_patterns.max_children"), secNS("security_profile.path_patterns.max_children"))
	deprecateInt(cfg, secNS("security_profile.v2.path_patterns.min_date_group_size"), secNS("security_profile.path_patterns.min_date_group_size"))
	deprecateInt(cfg, secNS("security_profile.v2.path_patterns.min_group_size"), secNS("security_profile.path_patterns.min_group_size"))
	deprecateInt(cfg, secNS("security_profile.v2.path_patterns.min_group_size_on_insert"), secNS("security_profile.path_patterns.min_group_size_on_insert"))
	deprecateGeneric(cfg, secNS("security_profile.v2.profile_reporting_delay.duration"), secNS("security_profile.profile_reporting_delay.duration"))
	deprecateBool(cfg, secNS("security_profile.v2.profile_reporting_delay.time_based"), secNS("security_profile.profile_reporting_delay.time_based"))
	deprecateInt(cfg, secNS("security_profile.v2.tag_resolution.max_pending_events"), secNS("security_profile.tag_resolution.max_pending_events"))
	deprecateInt(cfg, secNS("security_profile.v2.tag_resolution.max_pending_events_per_cgroup"), secNS("security_profile.tag_resolution.max_pending_events_per_cgroup"))
	// END deprecated security_profile config aliases

	if cfg.GetBool(secNS("enabled")) {
		// if runtime is enabled then we enable fim as well (except if force disabled)
		if runtime.GOOS != "windows" || !cfg.IsConfigured(secNS("fim_enabled")) {
			cfg.Set(secNS("fim_enabled"), true, model.SourceAgentRuntime)
		}
	} else {
		// if runtime is disabled then we force disable security profiles
		cfg.Set(secNS("security_profile.enabled"), false, model.SourceAgentRuntime)
	}

	if pkgconfigsetup.Datadog().GetBool("sbom.enrichment.usage.enabled") {
		cfg.Set(secNS("event_sampling.open.enabled"), true, model.SourceAgentRuntime)
	}

	// further adjustments done in RuntimeSecurityConfig.sanitize
	// because it requires access to security packages
}
