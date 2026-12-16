// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package settings

import (
	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/profiling"
)

// RuntimeMutexProfileFraction wraps runtime.SetMutexProfileFraction setting.
type RuntimeMutexProfileFraction struct {
	ConfigPrefix string
	ConfigKey    string
}

// NewRuntimeMutexProfileFraction returns a new RuntimeMutexProfileFraction
func NewRuntimeMutexProfileFraction() *RuntimeMutexProfileFraction {
	return &RuntimeMutexProfileFraction{ConfigKey: "runtime_mutex_profile_fraction"}
}

// Name returns the name of the runtime setting
func (r *RuntimeMutexProfileFraction) Name() string {
	return r.ConfigKey
}

// Description returns the runtime setting's description
func (r *RuntimeMutexProfileFraction) Description() string {
	return "This setting controls the fraction of mutex contention events that are reported in the internal mutex profile"
}

// Hidden returns whether or not this setting is hidden from the list of runtime settings
func (r *RuntimeMutexProfileFraction) Hidden() bool {
	// Go runtime will start accumulating profile data as soon as this option is set to a
	// non-zero value. There is a risk that left on over a prolonged period of time, it
	// may negatively impact agent performance.
	return true
}

// Get returns the current value of the runtime setting
func (r *RuntimeMutexProfileFraction) Get(_ config.Component) (interface{}, error) {
	return profiling.GetMutexProfileFraction(), nil
}

// Set changes the value of the runtime setting
func (r *RuntimeMutexProfileFraction) Set(config config.Component, value interface{}, source model.Source) error {
	rate, err := GetInt(value)
	if err != nil {
		return err
	}

	err = checkProfilingNeedsRestart(profiling.GetMutexProfileFraction(), rate)

	config.Set(r.configKey(), rate, source)
	r.OnConfigUpdate(config, r.configKey(), rate)

	return err
}

// OnConfigUpdate applies the mutex profile fraction when its setting changes.
func (r *RuntimeMutexProfileFraction) OnConfigUpdate(config config.Component, setting string, _ interface{}) {
	if setting != r.configKey() {
		return
	}
	profilingMu.Lock()
	defer profilingMu.Unlock()
	if rate := config.GetInt(setting); rate != profiling.GetMutexProfileFraction() {
		profiling.SetMutexProfileFraction(rate)
	}
}

func (r *RuntimeMutexProfileFraction) configKey() string {
	return r.ConfigPrefix + "internal_profiling.mutex_profile_fraction"
}
