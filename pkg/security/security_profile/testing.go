// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && (functionaltests || test)

// Package securityprofile holds security profiles related files
package securityprofile

import (
	"time"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
)

// GetProfile returns the live profile of the provided selector, or nil if the manager has none
func (m *Manager) GetProfile(selector cgroupModel.WorkloadSelector) *profile.Profile {
	m.profilesLock.Lock()
	defer m.profilesLock.Unlock()
	return m.profiles[selector]
}

// GetProfileSnapshot returns a decoded copy of the profile of the provided selector, so that its activity tree
// can be inspected while the manager keeps inserting events in the live profile
func (m *Manager) GetProfileSnapshot(selector cgroupModel.WorkloadSelector) (*profile.Profile, error) {
	live := m.GetProfile(selector)
	if live == nil {
		return nil, nil
	}

	raw, err := live.Encode(config.Profile)
	if err != nil {
		return nil, err
	}

	snapshot := profile.New(
		profile.WithWorkloadSelector(selector),
		profile.WithEventTypes(m.config.RuntimeSecurity.SecurityProfileEventTypes),
	)
	if err := snapshot.DecodeFromReader(raw, config.Profile); err != nil {
		return nil, err
	}
	return snapshot, nil
}

// PersistAllProfiles persists all the profiles, as the persistence ticker does
func (m *Manager) PersistAllProfiles() {
	m.persistAllProfiles()
}

// EvictUnusedNodes runs one node eviction cycle, as the eviction ticker does
func (m *Manager) EvictUnusedNodes() {
	if !m.config.RuntimeSecurity.SecurityProfileEnabled || m.resolvers == nil {
		return
	}
	m.evictUnusedNodes()
}

// EvictUnusedNodesBefore runs one node eviction cycle that evicts the image tags last seen before the given time, as
// the eviction ticker does once the node eviction timeout has passed since then
func (m *Manager) EvictUnusedNodesBefore(before time.Time) {
	if !m.config.RuntimeSecurity.SecurityProfileEnabled || m.resolvers == nil {
		return
	}
	m.evictUnusedNodesBefore(before)
}

// ProfilingStartupDelayRemaining returns how long the manager keeps ignoring events because of the profiling
// startup delay, or a negative duration once the delay is over
func (m *Manager) ProfilingStartupDelayRemaining() time.Duration {
	if !m.config.RuntimeSecurity.SecurityProfileEnabled || m.resolvers == nil {
		return 0
	}
	now := m.resolvers.TimeResolver.ComputeMonotonicTimestamp(time.Now())
	return m.config.RuntimeSecurity.SecurityProfileProfilingStartupDelay - time.Duration(now-m.startTimeMono)
}
