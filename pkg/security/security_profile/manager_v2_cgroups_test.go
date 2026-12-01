// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package securityprofile

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

const sessionCgroupPattern = `^/user\.slice/user-\d+\.slice/(?P<service>session)-\d+\.scope$`

// newCgroupTestManagerV2 builds a ManagerV2 profiling the non-container cgroups matching the patterns, which knows
// the given cgroups. A nil list of patterns disables the profiling of non-container cgroups.
func newCgroupTestManagerV2(t *testing.T, patterns []string, cgroups map[containerutils.CGroupID]uint64) *ManagerV2 {
	t.Helper()

	m := newTagResolutionTestManagerV2(t, 100, 100)
	for cgroupID, inode := range cgroups {
		require.NotNil(t, m.resolvers.CGroupResolver.Add(model.CGroupContext{
			CGroupID:      cgroupID,
			CGroupPathKey: model.PathKey{Inode: inode, MountID: 1},
		}))
	}
	if patterns != nil {
		m.config.RuntimeSecurity.SecurityProfileV2CgroupsEnabled = true
		m.config.RuntimeSecurity.SecurityProfileV2CgroupsAllowedPatterns = patterns
		m.cgroupWorkloads = newCgroupWorkloads(patterns, func(id containerutils.CGroupID) ([]string, error) {
			return m.resolvers.TagsResolver.ResolveWithErr(id)
		})
	}
	return m
}

// newTestCgroupEventV2 forges an event of the provided type in a cgroup that isn't a container
func newTestCgroupEventV2(eventType model.EventType, cgroupID containerutils.CGroupID, inode uint64, variant string) *model.Event {
	event := newTestEventV2(eventType, "", variant)
	entry := event.ProcessCacheEntry
	entry.ContainerContext = model.ContainerContext{}
	entry.CGroup.CGroupID = cgroupID
	entry.CGroup.CGroupPathKey = model.PathKey{Inode: inode, MountID: 1}
	entry.Ancestor.FileEvent.PathnameStr = "/usr/lib/systemd/systemd"
	entry.Ancestor.FileEvent.BasenameStr = "systemd"
	return event
}

func profileFor(m *ManagerV2, name string) *cgroupModel.WorkloadSelector {
	m.profilesLock.Lock()
	defer m.profilesLock.Unlock()
	for selector := range m.profiles {
		if selector.Image == name {
			return &selector
		}
	}
	return nil
}

func TestManagerV2_ProcessEvent_cgroups(t *testing.T) {
	const (
		serviceCgroup  = containerutils.CGroupID("/system.slice/foo.service")
		session3Cgroup = containerutils.CGroupID("/user.slice/user-1000.slice/session-3.scope")
		session4Cgroup = containerutils.CGroupID("/user.slice/user-1000.slice/session-4.scope")
	)
	cgroups := map[containerutils.CGroupID]uint64{
		serviceCgroup:  100,
		session3Cgroup: 103,
		session4Cgroup: 104,
	}

	t.Run("profiles a system service with the default pattern", func(t *testing.T) {
		m := newCgroupTestManagerV2(t, []string{defaultCgroupPattern}, cgroups)

		event := newTestCgroupEventV2(model.FileOpenEventType, serviceCgroup, 100, "known")
		m.ProcessEvent(event)

		assert.Empty(t, m.profilePendingEvents, "the tags of a cgroup shouldn't wait for the tagger")
		selector := profileFor(m, "foo.service")
		require.NotNil(t, selector)
		p := m.profiles[*selector]
		assert.Equal(t, cgroupModel.WorkloadSelector{Image: "foo.service", Tag: "*"}, *selector)
		assert.Equal(t, serviceCgroup, p.Metadata.CGroupContext.CGroupID)
		assert.Empty(t, p.Metadata.ContainerID)
		assert.NotNil(t, findTestEventNode(p, model.FileOpenEventType, "known"))
		versionTags, ok := p.GetVersionContextTags("latest")
		require.True(t, ok)
		assert.Contains(t, versionTags, "service:foo.service")

		assert.Empty(t, event.ProcessContext.Process.ContainerContext.Tags, "the cgroup tags shouldn't leak into the container tags of the process")
	})

	t.Run("cgroups named the same by a pattern share a profile", func(t *testing.T) {
		m := newCgroupTestManagerV2(t, []string{defaultCgroupPattern, sessionCgroupPattern}, cgroups)

		m.ProcessEvent(newTestCgroupEventV2(model.FileOpenEventType, session3Cgroup, 103, "known"))
		m.ProcessEvent(newTestCgroupEventV2(model.FileOpenEventType, session4Cgroup, 104, "new"))

		require.Len(t, m.profiles, 1)
		selector := profileFor(m, "session")
		require.NotNil(t, selector)
		p := m.profiles[*selector]
		assert.NotNil(t, findTestEventNode(p, model.FileOpenEventType, "known"))
		assert.NotNil(t, findTestEventNode(p, model.FileOpenEventType, "new"))
		assert.Len(t, p.Instances, 2, "both sessions should be instances of the profile")
		versionTags, ok := p.GetVersionContextTags("latest")
		require.True(t, ok)
		assert.Contains(t, versionTags, "service:session")
		assert.NotContains(t, versionTags, "service:session-3.scope")
	})

	t.Run("ignores the cgroups that don't match a pattern", func(t *testing.T) {
		m := newCgroupTestManagerV2(t, []string{defaultCgroupPattern}, cgroups)

		m.ProcessEvent(newTestCgroupEventV2(model.FileOpenEventType, session3Cgroup, 103, "known"))

		assert.Empty(t, m.profiles)
		assert.Empty(t, m.profilePendingEvents)
	})

	t.Run("ignores cgroups when disabled", func(t *testing.T) {
		m := newCgroupTestManagerV2(t, nil, cgroups)

		m.ProcessEvent(newTestCgroupEventV2(model.FileOpenEventType, serviceCgroup, 100, "known"))

		assert.Empty(t, m.profiles)
		assert.Empty(t, m.profilePendingEvents)
	})

	t.Run("ignores the syscalls of cgroups", func(t *testing.T) {
		m := newCgroupTestManagerV2(t, []string{defaultCgroupPattern}, cgroups)
		m.config.RuntimeSecurity.SecurityProfileV2EventTypes = append(m.config.RuntimeSecurity.SecurityProfileV2EventTypes, model.SyscallsEventType)

		m.ProcessEvent(newTestCgroupEventV2(model.SyscallsEventType, serviceCgroup, 100, "known"))

		assert.Empty(t, m.profiles)
	})

	t.Run("forgets the name of a deleted cgroup", func(t *testing.T) {
		m := newCgroupTestManagerV2(t, []string{defaultCgroupPattern}, cgroups)

		m.ProcessEvent(newTestCgroupEventV2(model.FileOpenEventType, serviceCgroup, 100, "known"))
		require.Contains(t, m.cgroupWorkloads.cache, serviceCgroup)

		m.onCGroupDeleted(m.resolvers.CGroupResolver.GetCacheEntryByCgroupID(serviceCgroup))
		assert.NotContains(t, m.cgroupWorkloads.cache, serviceCgroup)
	})
}
