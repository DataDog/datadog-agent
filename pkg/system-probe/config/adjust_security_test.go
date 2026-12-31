// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
)

func TestAdjustSecurityDeprecatedAliases(t *testing.T) {
	t.Run("activity_dump.dump_duration maps to security_profile.period", func(t *testing.T) {
		tests := []struct {
			name         string
			dumpDuration *string
			period       *string
			expected     time.Duration
		}{
			{name: "neither set", expected: 15 * time.Minute},
			{name: "only old key", dumpDuration: new("20m"), expected: 20 * time.Minute},
			{name: "only new key", period: new("30m"), expected: 30 * time.Minute},
			{name: "new key wins over old key", dumpDuration: new("20m"), period: new("30m"), expected: 30 * time.Minute},
		}

		for _, te := range tests {
			t.Run(te.name, func(t *testing.T) {
				cfg := mock.NewSystemProbe(t)
				if te.dumpDuration != nil {
					cfg.Set(secNS("activity_dump.dump_duration"), *te.dumpDuration, model.SourceFile)
				}
				if te.period != nil {
					cfg.Set(secNS("security_profile.period"), *te.period, model.SourceFile)
				}
				adjustSecurity(cfg)

				assert.Equal(t, te.expected, cfg.GetDuration(secNS("security_profile.period")))
			})
		}
	})

	t.Run("activity_dump and security_profile.v2 aliases fall back when new keys unset", func(t *testing.T) {
		cfg := mock.NewSystemProbe(t)
		cfg.Set(secNS("enabled"), true, model.SourceFile)
		cfg.Set(secNS("activity_dump.cgroup_differentiate_args"), true, model.SourceFile)
		cfg.Set(secNS("activity_dump.trace_systemd_cgroups"), true, model.SourceFile)
		cfg.Set(secNS("activity_dump.local_storage.compression"), true, model.SourceFile)
		cfg.Set(secNS("activity_dump.local_storage.formats"), []string{"json"}, model.SourceFile)
		cfg.Set(secNS("activity_dump.local_storage.max_dumps_count"), 42, model.SourceFile)
		cfg.Set(secNS("activity_dump.local_storage.output_directory"), "/tmp/custom-profiles", model.SourceFile)
		cfg.Set(secNS("security_profile.v2.enabled"), false, model.SourceFile)
		cfg.Set(secNS("security_profile.v2.event_types"), []string{"exec", "open"}, model.SourceFile)
		cfg.Set(secNS("security_profile.v2.excluded_images"), []string{"alpine:*"}, model.SourceFile)
		cfg.Set(secNS("security_profile.v2.max_dump_size"), 4096, model.SourceFile)
		cfg.Set(secNS("security_profile.v2.max_syscalls_events_per_second"), 512, model.SourceFile)
		cfg.Set(secNS("security_profile.v2.sample_refresh_period"), "45s", model.SourceFile)
		cfg.Set(secNS("security_profile.v2.profiling_startup_delay"), "10s", model.SourceFile)
		cfg.Set(secNS("security_profile.v2.clear_local_profiles_on_start"), true, model.SourceFile)
		cfg.Set(secNS("security_profile.v2.anomaly_detection.per_image_tag"), true, model.SourceFile)
		cfg.Set(secNS("security_profile.v2.path_patterns.enabled"), false, model.SourceFile)
		cfg.Set(secNS("security_profile.v2.path_patterns.max_children"), 20, model.SourceFile)
		cfg.Set(secNS("security_profile.v2.path_patterns.min_date_group_size"), 4, model.SourceFile)
		cfg.Set(secNS("security_profile.v2.path_patterns.min_group_size"), 6, model.SourceFile)
		cfg.Set(secNS("security_profile.v2.path_patterns.min_group_size_on_insert"), 8, model.SourceFile)
		cfg.Set(secNS("security_profile.v2.profile_reporting_delay.time_based"), true, model.SourceFile)
		cfg.Set(secNS("security_profile.v2.profile_reporting_delay.duration"), "5m", model.SourceFile)
		cfg.Set(secNS("security_profile.v2.tag_resolution.max_pending_events"), 2048, model.SourceFile)
		cfg.Set(secNS("security_profile.v2.tag_resolution.max_pending_events_per_cgroup"), 256, model.SourceFile)

		adjustSecurity(cfg)

		assert.True(t, cfg.GetBool(secNS("security_profile.cgroup_differentiate_args")))
		assert.True(t, cfg.GetBool(secNS("security_profile.trace_systemd_cgroups")))
		assert.True(t, cfg.GetBool(secNS("security_profile.local_storage.compression")))
		assert.Equal(t, []string{"json"}, cfg.GetStringSlice(secNS("security_profile.local_storage.formats")))
		assert.Equal(t, 42, cfg.GetInt(secNS("security_profile.local_storage.max_dumps_count")))
		assert.Equal(t, "/tmp/custom-profiles", cfg.GetString(secNS("security_profile.local_storage.output_directory")))
		assert.False(t, cfg.GetBool(secNS("security_profile.enabled")))
		assert.Equal(t, []string{"exec", "open"}, cfg.GetStringSlice(secNS("security_profile.event_types")))
		assert.Equal(t, []string{"alpine:*"}, cfg.GetStringSlice(secNS("security_profile.excluded_images")))
		assert.Equal(t, 4096, cfg.GetInt(secNS("security_profile.max_dump_size")))
		assert.Equal(t, 512, cfg.GetInt(secNS("security_profile.max_syscalls_events_per_second")))
		assert.Equal(t, 45*time.Second, cfg.GetDuration(secNS("security_profile.sample_refresh_period")))
		assert.Equal(t, 10*time.Second, cfg.GetDuration(secNS("security_profile.profiling_startup_delay")))
		assert.True(t, cfg.GetBool(secNS("security_profile.clear_local_profiles_on_start")))
		assert.True(t, cfg.GetBool(secNS("security_profile.anomaly_detection.per_image_tag")))
		assert.False(t, cfg.GetBool(secNS("security_profile.path_patterns.enabled")))
		assert.Equal(t, 20, cfg.GetInt(secNS("security_profile.path_patterns.max_children")))
		assert.Equal(t, 4, cfg.GetInt(secNS("security_profile.path_patterns.min_date_group_size")))
		assert.Equal(t, 6, cfg.GetInt(secNS("security_profile.path_patterns.min_group_size")))
		assert.Equal(t, 8, cfg.GetInt(secNS("security_profile.path_patterns.min_group_size_on_insert")))
		assert.True(t, cfg.GetBool(secNS("security_profile.profile_reporting_delay.time_based")))
		assert.Equal(t, 5*time.Minute, cfg.GetDuration(secNS("security_profile.profile_reporting_delay.duration")))
		assert.Equal(t, 2048, cfg.GetInt(secNS("security_profile.tag_resolution.max_pending_events")))
		assert.Equal(t, 256, cfg.GetInt(secNS("security_profile.tag_resolution.max_pending_events_per_cgroup")))
	})

	t.Run("deprecated env var maps to security_profile.enabled", func(t *testing.T) {
		t.Setenv("DD_RUNTIME_SECURITY_CONFIG_SECURITY_PROFILE_V2_ENABLED", "false")
		cfg := mock.NewSystemProbe(t)
		cfg.Set(secNS("enabled"), true, model.SourceFile)

		adjustSecurity(cfg)

		assert.False(t, cfg.GetBool(secNS("security_profile.enabled")))
	})

	t.Run("activity_dump.enabled maps to security_profile.enabled with proper precedence", func(t *testing.T) {
		t.Run("yaml false disables security_profile.enabled", func(t *testing.T) {
			cfg := mock.NewSystemProbe(t)
			cfg.Set(secNS("enabled"), true, model.SourceFile)
			cfg.Set(secNS("activity_dump.enabled"), false, model.SourceFile)

			adjustSecurity(cfg)

			assert.False(t, cfg.GetBool(secNS("security_profile.enabled")))
		})

		t.Run("env var false disables security_profile.enabled", func(t *testing.T) {
			t.Setenv("DD_RUNTIME_SECURITY_CONFIG_ACTIVITY_DUMP_ENABLED", "false")
			cfg := mock.NewSystemProbe(t)
			cfg.Set(secNS("enabled"), true, model.SourceFile)

			adjustSecurity(cfg)

			assert.False(t, cfg.GetBool(secNS("security_profile.enabled")))
		})

		t.Run("security_profile.v2.enabled wins over activity_dump.enabled", func(t *testing.T) {
			cfg := mock.NewSystemProbe(t)
			cfg.Set(secNS("enabled"), true, model.SourceFile)
			cfg.Set(secNS("activity_dump.enabled"), false, model.SourceFile)
			cfg.Set(secNS("security_profile.v2.enabled"), true, model.SourceFile)

			adjustSecurity(cfg)

			assert.True(t, cfg.GetBool(secNS("security_profile.enabled")))
		})

		t.Run("security_profile.enabled wins over deprecated aliases", func(t *testing.T) {
			cfg := mock.NewSystemProbe(t)
			cfg.Set(secNS("enabled"), true, model.SourceFile)
			cfg.Set(secNS("activity_dump.enabled"), false, model.SourceFile)
			cfg.Set(secNS("security_profile.v2.enabled"), false, model.SourceFile)
			cfg.Set(secNS("security_profile.enabled"), true, model.SourceFile)

			adjustSecurity(cfg)

			assert.True(t, cfg.GetBool(secNS("security_profile.enabled")))
		})
	})
}

func TestAdjustSecurityDisablesSecurityProfileWithoutCWS(t *testing.T) {
	tests := []struct {
		name       string
		cwsEnabled bool
		fimEnabled bool
	}{
		{name: "CWS enabled", cwsEnabled: true},
		{name: "CWS disabled", cwsEnabled: false},
		{name: "FIM only", cwsEnabled: false, fimEnabled: true},
	}

	for _, te := range tests {
		t.Run(te.name, func(t *testing.T) {
			cfg := mock.NewSystemProbe(t)
			cfg.Set(secNS("enabled"), te.cwsEnabled, model.SourceFile)
			cfg.Set(secNS("fim_enabled"), te.fimEnabled, model.SourceFile)
			cfg.Set(secNS("security_profile.enabled"), true, model.SourceFile)
			adjustSecurity(cfg)

			assert.Equal(t, te.cwsEnabled, cfg.GetBool(secNS("security_profile.enabled")))
		})
	}
}
