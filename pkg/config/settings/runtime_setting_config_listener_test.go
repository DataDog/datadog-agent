// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package settings

import (
	"testing"

	"github.com/stretchr/testify/assert"

	configcomp "github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/profiling"
)

// A rate written to the config by another source, such as config streaming, is applied.
func TestProfileRatesFollowTheConfig(t *testing.T) {
	previousMutex, previousBlock := profiling.GetMutexProfileFraction(), profiling.GetBlockProfileRate()
	t.Cleanup(func() {
		profiling.SetMutexProfileFraction(previousMutex)
		profiling.SetBlockProfileRate(previousBlock)
	})
	cfg := configcomp.NewMock(t)
	mutex, block := NewRuntimeMutexProfileFraction(), NewRuntimeBlockProfileRate()

	cfg.Set("internal_profiling.mutex_profile_fraction", 7, model.SourceLocalConfigProcess)
	cfg.Set("internal_profiling.block_profile_rate", 11, model.SourceLocalConfigProcess)
	for _, key := range []string{"internal_profiling.mutex_profile_fraction", "internal_profiling.block_profile_rate", "log_level"} {
		mutex.OnConfigUpdate(cfg, key, nil)
		block.OnConfigUpdate(cfg, key, nil)
	}

	assert.Equal(t, 7, profiling.GetMutexProfileFraction())
	assert.Equal(t, 11, profiling.GetBlockProfileRate())
}

// Set applies the config's resulting value, so a value written by a higher-priority source still wins.
func TestProfileRateSetAppliesTheConfigValue(t *testing.T) {
	previous := profiling.GetMutexProfileFraction()
	t.Cleanup(func() { profiling.SetMutexProfileFraction(previous) })
	cfg := configcomp.NewMock(t)
	cfg.Set("internal_profiling.mutex_profile_fraction", 9, model.SourceCLI)

	_ = NewRuntimeMutexProfileFraction().Set(cfg, 5, model.SourceLocalConfigProcess)

	assert.Equal(t, 9, profiling.GetMutexProfileFraction())
}
