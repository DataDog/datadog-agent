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
	"github.com/DataDog/datadog-agent/pkg/util/log"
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
	err = l.apply(config, profile)
	profilingMu.Unlock()
	if err == nil {
		config.Set(l.enabledKey(), profile, source)
	}

	return nil
}

// OnConfigUpdate starts or stops profiling when its enabled setting changes.
func (l *ProfilingRuntimeSetting) OnConfigUpdate(config config.Component, setting string, _ interface{}) {
	if setting != l.enabledKey() {
		return
	}
	profilingMu.Lock()
	defer profilingMu.Unlock()
	if err := l.apply(config, config.GetBool(setting)); err != nil {
		log.Warnf("Unable to start internal profiling: %v", err)
	}
}

func (l *ProfilingRuntimeSetting) enabledKey() string {
	return l.ConfigPrefix + "internal_profiling.enabled"
}

// apply starts or stops profiling, unless it is already in that state.
func (l *ProfilingRuntimeSetting) apply(config config.Component, profile bool) error {
	if profile == profiling.IsRunning() {
		return nil
	}
	if !profile {
		profiling.Stop()
		return nil
	}
	// populate site
	s := constants.DefaultSite
	if config.IsConfigured(l.ConfigPrefix + "site") {
		s = config.GetString(l.ConfigPrefix + "site")
	}

	// allow full url override for development use
	site := fmt.Sprintf(profiling.ProfilingURLTemplate, s)
	if config.IsConfigured(l.ConfigPrefix + "internal_profiling.profile_dd_url") {
		site = config.GetString(l.ConfigPrefix + "internal_profiling.profile_dd_url")
	}

	// Note that we must derive a new profiling.Settings on every
	// invocation, as many of these settings may have changed at runtime.

	tags := config.GetStringSlice(l.ConfigPrefix + "internal_profiling.extra_tags")
	tags = profiling.GetBaseProfilingTags(tags)

	service := l.Service
	if l.Service == "datadog-agent" && helper.IsCLCRunner(config) {
		service = clcRunnerProfilingService
	}

	settings := profiling.Settings{
		ProfilingURL:         site,
		Socket:               config.GetString(l.ConfigPrefix + "internal_profiling.unix_socket"),
		Env:                  config.GetString(l.ConfigPrefix + "env"),
		Service:              service,
		Period:               config.GetDuration(l.ConfigPrefix + "internal_profiling.period"),
		CPUDuration:          config.GetDuration(l.ConfigPrefix + "internal_profiling.cpu_duration"),
		MutexProfileFraction: config.GetInt(l.ConfigPrefix + "internal_profiling.mutex_profile_fraction"),
		BlockProfileRate:     config.GetInt(l.ConfigPrefix + "internal_profiling.block_profile_rate"),
		WithGoroutineProfile: config.GetBool(l.ConfigPrefix + "internal_profiling.enable_goroutine_stacktraces"),
		WithBlockProfile:     config.GetBool(l.ConfigPrefix + "internal_profiling.enable_block_profiling"),
		WithMutexProfile:     config.GetBool(l.ConfigPrefix + "internal_profiling.enable_mutex_profiling"),
		WithDeltaProfiles:    config.GetBool(l.ConfigPrefix + "internal_profiling.delta_profiles"),
		Tags:                 tags,
		CustomAttributes:     config.GetStringSlice(l.ConfigPrefix + "internal_profiling.custom_attributes"),
	}
	return profiling.Start(settings)
}
