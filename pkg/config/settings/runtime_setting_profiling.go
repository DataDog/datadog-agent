// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package settings

import (
	"fmt"
	"strings"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/pkg/config/helper"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	"github.com/DataDog/datadog-agent/pkg/util/profiling"
)

// clcRunnerProfilingService is the profiling service name reported by a core
// Agent running as a Cluster Check Runner (deployed as datadog-agent-cluster-worker),
// so its profiles are filterable by service without relying on pod_name.
const clcRunnerProfilingService = "datadog-agent-cluster-worker"

// ProfilingRuntimeSetting wraps operations to change profiling at runtime
type ProfilingRuntimeSetting struct {
	SettingName string
	Service     string

	ConfigPrefix string
}

// NewProfilingRuntimeSetting returns a new ProfilingRuntimeSetting
func NewProfilingRuntimeSetting(settingName string, service string) *ProfilingRuntimeSetting {
	return &ProfilingRuntimeSetting{
		SettingName: settingName,
		Service:     service,
	}
}

// Description returns the runtime setting's description
func (l *ProfilingRuntimeSetting) Description() string {
	return "Enable/disable profiling on the agent, valid values are: true, false, restart"
}

// Hidden returns whether this setting is hidden from the list of runtime settings
func (l *ProfilingRuntimeSetting) Hidden() bool {
	return true
}

// Name returns the name of the runtime setting
func (l *ProfilingRuntimeSetting) Name() string {
	return l.SettingName
}

// Get returns the current value of the runtime setting
func (l *ProfilingRuntimeSetting) Get(config config.Component) (interface{}, error) {
	return config.GetBool(l.ConfigPrefix + "internal_profiling.enabled"), nil
}

// Set changes the value of the runtime setting
func (l *ProfilingRuntimeSetting) Set(config config.Component, v interface{}, source model.Source) error {
	var profile bool
	var err error

	if v, ok := v.(string); ok && strings.ToLower(v) == "restart" {
		if err := l.Set(config, false, source); err != nil {
			return err
		}
		return l.Set(config, true, source)
	}

	profile, err = GetBool(v)

	if err != nil {
		return fmt.Errorf("Unsupported type for profile runtime setting: %v", err)
	}

	profilingMu.Lock()
	err = applyProfiling(config, l.ConfigPrefix, l.Service, profile)
	profilingMu.Unlock()
	if err != nil {
		return err
	}
	config.Set(l.enabledKey(), profile, source)
	return nil
}

func (l *ProfilingRuntimeSetting) enabledKey() string {
	return l.ConfigPrefix + "internal_profiling.enabled"
}

// applyProfiling starts or stops profiling with the settings under prefix, unless it is already in that state.
func applyProfiling(config model.Reader, prefix, service string, profile bool) error {
	if profile == profiling.IsRunning() {
		return nil
	}
	if !profile {
		profiling.Stop()
		return nil
	}
	// populate site
	s := constants.DefaultSite
	if config.IsConfigured(prefix + "site") {
		s = config.GetString(prefix + "site")
	}

	// allow full url override for development use
	site := fmt.Sprintf(profiling.ProfilingURLTemplate, s)
	if config.IsConfigured(prefix + "internal_profiling.profile_dd_url") {
		site = config.GetString(prefix + "internal_profiling.profile_dd_url")
	}

	// Note that we must derive a new profiling.Settings on every
	// invocation, as many of these settings may have changed at runtime.

	tags := config.GetStringSlice(prefix + "internal_profiling.extra_tags")
	tags = profiling.GetBaseProfilingTags(tags)

	if service == "datadog-agent" && helper.IsCLCRunner(config) {
		service = clcRunnerProfilingService
	}

	settings := profiling.Settings{
		ProfilingURL:         site,
		Socket:               config.GetString(prefix + "internal_profiling.unix_socket"),
		Env:                  config.GetString(prefix + "env"),
		Service:              service,
		Period:               config.GetDuration(prefix + "internal_profiling.period"),
		CPUDuration:          config.GetDuration(prefix + "internal_profiling.cpu_duration"),
		MutexProfileFraction: config.GetInt(prefix + "internal_profiling.mutex_profile_fraction"),
		BlockProfileRate:     config.GetInt(prefix + "internal_profiling.block_profile_rate"),
		WithGoroutineProfile: config.GetBool(prefix + "internal_profiling.enable_goroutine_stacktraces"),
		WithBlockProfile:     config.GetBool(prefix + "internal_profiling.enable_block_profiling"),
		WithMutexProfile:     config.GetBool(prefix + "internal_profiling.enable_mutex_profiling"),
		WithDeltaProfiles:    config.GetBool(prefix + "internal_profiling.delta_profiles"),
		Tags:                 tags,
		CustomAttributes:     config.GetStringSlice(prefix + "internal_profiling.custom_attributes"),
	}
	return profiling.Start(settings)
}
