// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package settings

import (
	"errors"
	"sync"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/profiling"
)

// profilingMu serializes applying the process-wide profiling state, so the last config value written is the one
// applied whichever source wrote it.
var profilingMu sync.Mutex

// FollowProfilingConfig applies the internal profiling settings under prefix, toggled by enabledKey, whenever they
// change, whoever writes them: the CLI, remote config or config streaming. The process that starts profiling calls it once.
func FollowProfilingConfig(cfg model.Reader, enabledKey, prefix, service string) {
	cfg.OnUpdate(func(setting string, _ model.Source, _, _ any, _ uint64, _ model.Source) {
		switch setting {
		case enabledKey:
			profilingMu.Lock()
			defer profilingMu.Unlock()
			if err := applyProfiling(cfg, prefix, service, cfg.GetBool(setting)); err != nil {
				log.Warnf("Unable to start internal profiling: %v", err)
			}
		case prefix + "internal_profiling.mutex_profile_fraction":
			profilingMu.Lock()
			defer profilingMu.Unlock()
			applyMutexProfileFraction(cfg, setting)
		case prefix + "internal_profiling.block_profile_rate":
			profilingMu.Lock()
			defer profilingMu.Unlock()
			applyBlockProfileRate(cfg, setting)
		}
	})
}

// applyMutexProfileFraction sets the mutex profile fraction to key's config value.
func applyMutexProfileFraction(cfg model.Reader, key string) {
	if rate := cfg.GetInt(key); rate != profiling.GetMutexProfileFraction() {
		profiling.SetMutexProfileFraction(rate)
	}
}

// applyBlockProfileRate sets the block profile rate to key's config value. It's applied unconditionally: the runtime's
// rate can't be read back, and the profiler sets it without updating the cached one.
func applyBlockProfileRate(cfg model.Reader, key string) {
	profiling.SetBlockProfileRate(cfg.GetInt(key))
}

func checkProfilingNeedsRestart(old, new int) error {
	if old == 0 && new != 0 && profiling.IsRunning() {
		return errors.New("go runtime setting applied; manually restart internal profiling to capture profile data in the app")
	}
	return nil
}
