// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package securityprofile

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	activity_tree "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree"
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
		m.cgroupWorkloads = newCgroupWorkloads(
			patterns,
			func(id containerutils.CGroupID) ([]string, error) {
				return m.resolvers.TagsResolver.ResolveWithErr(id)
			},
			func(id containerutils.CGroupID) bool {
				return m.resolvers.CGroupResolver.GetCacheEntryByCgroupID(id) != nil
			},
		)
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

// newNamedContainerEventV2 forges a container event whose image_name and container ID are explicit.
func newNamedContainerEventV2(eventType model.EventType, containerID containerutils.ContainerID, cgroupID containerutils.CGroupID, imageName, imageTag, variant string) *model.Event {
	event := newTestEventV2(eventType, imageTag, variant)
	entry := event.ProcessCacheEntry
	entry.ContainerContext.ContainerID = containerID
	entry.ContainerContext.Tags = []string{"image_name:" + imageName, "image_tag:" + imageTag}
	entry.CGroup.CGroupID = cgroupID
	return event
}

func profileFor(m *ManagerV2, name string, isCGroup bool) *cgroupModel.WorkloadSelector {
	m.profilesLock.Lock()
	defer m.profilesLock.Unlock()
	for selector := range m.profiles {
		if selector.Image == name && selector.IsCGroup == isCGroup {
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
		selector := profileFor(m, "foo.service", true)
		require.NotNil(t, selector)
		p := m.profiles[*selector]
		assert.Equal(t, cgroupModel.WorkloadSelector{Image: "foo.service", Tag: "*", IsCGroup: true}, *selector)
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
		selector := profileFor(m, "session", true)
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

	t.Run("filters event types before resolving cgroup tags", func(t *testing.T) {
		m := newCgroupTestManagerV2(t, []string{defaultCgroupPattern}, cgroups)
		m.config.RuntimeSecurity.SecurityProfileV2EventTypes = []model.EventType{model.FileOpenEventType}

		resolveCalls := 0
		m.cgroupWorkloads = newCgroupWorkloads(
			[]string{defaultCgroupPattern},
			func(containerutils.CGroupID) ([]string, error) {
				resolveCalls++
				return []string{"service:foo.service", "version:1.0"}, nil
			},
			func(id containerutils.CGroupID) bool {
				return m.resolvers.CGroupResolver.GetCacheEntryByCgroupID(id) != nil
			},
		)

		// ExecEventType is not in SecurityProfileV2EventTypes: must not resolve cgroup tags or populate cache.
		m.ProcessEvent(newTestCgroupEventV2(model.ExecEventType, serviceCgroup, 100, "known"))
		assert.Zero(t, resolveCalls, "ignored event types must not trigger cgroup tag resolution")
		assert.NotContains(t, m.cgroupWorkloads.cache, serviceCgroup)
	})

	t.Run("uses a single tag snapshot per event across mid-event version updates", func(t *testing.T) {
		m := newCgroupTestManagerV2(t, []string{defaultCgroupPattern}, cgroups)
		m.config.RuntimeSecurity.AnomalyDetectionEnabled = true
		m.config.RuntimeSecurity.SecurityProfileV2ProfileReportingDelayTimeBased = true
		m.config.RuntimeSecurity.SecurityProfileV2ProfileReportingDelayDuration = 0

		var emitted []*model.Event
		m.sendAnomalyDetection = func(event *model.Event) {
			emitted = append(emitted, event)
		}

		version := "latest"
		resolveCalls := 0
		m.cgroupWorkloads = newCgroupWorkloads(
			[]string{defaultCgroupPattern},
			func(containerutils.CGroupID) ([]string, error) {
				resolveCalls++
				return []string{"service:foo.service", "version:" + version}, nil
			},
			func(id containerutils.CGroupID) bool {
				return m.resolvers.CGroupResolver.GetCacheEntryByCgroupID(id) != nil
			},
		)
		// Disable cooldown so any second cgroupWorkloads.get during the same event would see the updated version.
		m.cgroupWorkloads.refreshInterval = 0
		// Simulate the host SBOM resolving version 1.2 right in the middle of processing the event.
		m.afterProfileLookup = func() {
			version = "1.2"
		}

		event := newTestCgroupEventV2(model.FileOpenEventType, serviceCgroup, 100, "known")
		m.ProcessEvent(event)

		assert.Equal(t, 1, resolveCalls, "ProcessEvent must resolve cgroup tags at most once per admitted event")
		selector := profileFor(m, "foo.service", true)
		require.NotNil(t, selector)
		p := m.profiles[*selector]
		_, hasLatest := p.GetVersionContext("latest")
		_, hasUpdated := p.GetVersionContext("1.2")
		assert.True(t, hasLatest, "activity must be recorded under the event's initial version snapshot")
		assert.False(t, hasUpdated, "mid-event version update must not leak into the in-flight event")
		require.Len(t, emitted, 1)
		assert.Contains(t, emitted[0].SecurityProfileContext.Tags, "version:latest")
		assert.NotContains(t, emitted[0].SecurityProfileContext.Tags, "version:1.2")
	})

	t.Run("forgets the name of a deleted cgroup and does not cache late events for it", func(t *testing.T) {
		m := newCgroupTestManagerV2(t, []string{defaultCgroupPattern}, cgroups)

		m.ProcessEvent(newTestCgroupEventV2(model.FileOpenEventType, serviceCgroup, 100, "known"))
		require.Contains(t, m.cgroupWorkloads.cache, serviceCgroup)

		cgce := m.resolvers.CGroupResolver.GetCacheEntryByCgroupID(serviceCgroup)
		require.NotNil(t, cgce)
		cgce.SetAsDeleted()
		m.onCGroupDeleted(cgce)
		assert.NotContains(t, m.cgroupWorkloads.cache, serviceCgroup)

		// A late event arriving after deletion must not repopulate the cgroup cache.
		m.ProcessEvent(newTestCgroupEventV2(model.FileOpenEventType, serviceCgroup, 100, "new"))
		assert.NotContains(t, m.cgroupWorkloads.cache, serviceCgroup)
	})
}

func TestManagerV2_ProcessEvent_containerAndCgroupIdentitySeparation(t *testing.T) {
	const (
		sharedName      = "nginx"
		cgroupPattern   = `^/system\.slice/(?P<service>[^/]+)\.service$`
		nginxCgroup     = containerutils.CGroupID("/system.slice/nginx.service")
		containerCgroup = containerutils.CGroupID("/kubepods/pod1/ctr1")
		containerID     = containerutils.ContainerID("1111111111111111111111111111111111111111111111111111111111111111")
	)

	cgroups := map[containerutils.CGroupID]uint64{
		nginxCgroup: 200,
	}

	t.Run("cgroup first then excluded container with same name still excludes the container", func(t *testing.T) {
		m := newCgroupTestManagerV2(t, []string{cgroupPattern}, cgroups)
		var err error
		m.imageExcluder, err = newImageExcluder([]string{"nginx:*"})
		require.NoError(t, err)

		// Cgroup creates its profile first.
		m.ProcessEvent(newTestCgroupEventV2(model.FileOpenEventType, nginxCgroup, 200, "known"))
		cgSelector := profileFor(m, sharedName, true)
		require.NotNil(t, cgSelector)

		// Excluded container with the same workload name arrives second.
		ctrEvent := newNamedContainerEventV2(model.FileOpenEventType, containerID, containerCgroup, sharedName, "1.0", "new")
		m.onEventTagsResolved(ctrEvent)

		assert.Nil(t, profileFor(m, sharedName, false), "excluded container must not create a container profile")
		assert.Len(t, m.profiles, 1, "only the cgroup profile should exist")
		cgProfile := m.profiles[*cgSelector]
		assert.NotNil(t, findTestEventNode(cgProfile, model.FileOpenEventType, "known"))
		assert.Nil(t, findTestEventNode(cgProfile, model.FileOpenEventType, "new"), "excluded container event must not merge into cgroup profile")
	})

	t.Run("cgroup first then non-excluded container with same name keeps separate profiles", func(t *testing.T) {
		m := newCgroupTestManagerV2(t, []string{cgroupPattern}, cgroups)

		m.ProcessEvent(newTestCgroupEventV2(model.FileOpenEventType, nginxCgroup, 200, "known"))
		ctrEvent := newNamedContainerEventV2(model.FileOpenEventType, containerID, containerCgroup, sharedName, "1.0", "new")
		m.onEventTagsResolved(ctrEvent)

		require.Len(t, m.profiles, 2, "container and cgroup with the same name must keep distinct profiles")
		cgSelector := profileFor(m, sharedName, true)
		ctrSelector := profileFor(m, sharedName, false)
		require.NotNil(t, cgSelector)
		require.NotNil(t, ctrSelector)

		assert.NotNil(t, findTestEventNode(m.profiles[*cgSelector], model.FileOpenEventType, "known"))
		assert.Nil(t, findTestEventNode(m.profiles[*cgSelector], model.FileOpenEventType, "new"))
		assert.NotNil(t, findTestEventNode(m.profiles[*ctrSelector], model.FileOpenEventType, "new"))
		assert.Nil(t, findTestEventNode(m.profiles[*ctrSelector], model.FileOpenEventType, "known"))
	})

	t.Run("container first then cgroup with same name keeps separate profiles", func(t *testing.T) {
		m := newCgroupTestManagerV2(t, []string{cgroupPattern}, cgroups)

		ctrEvent := newNamedContainerEventV2(model.FileOpenEventType, containerID, containerCgroup, sharedName, "1.0", "known")
		m.onEventTagsResolved(ctrEvent)
		m.ProcessEvent(newTestCgroupEventV2(model.FileOpenEventType, nginxCgroup, 200, "new"))

		require.Len(t, m.profiles, 2, "container and cgroup with the same name must keep distinct profiles")
		cgSelector := profileFor(m, sharedName, true)
		ctrSelector := profileFor(m, sharedName, false)
		require.NotNil(t, cgSelector)
		require.NotNil(t, ctrSelector)

		assert.NotNil(t, findTestEventNode(m.profiles[*ctrSelector], model.FileOpenEventType, "known"))
		assert.Nil(t, findTestEventNode(m.profiles[*ctrSelector], model.FileOpenEventType, "new"))
		assert.NotNil(t, findTestEventNode(m.profiles[*cgSelector], model.FileOpenEventType, "new"))
		assert.Nil(t, findTestEventNode(m.profiles[*cgSelector], model.FileOpenEventType, "known"))
	})

	t.Run("eviction keys separate container and cgroup workloads with the same name", func(t *testing.T) {
		m := newCgroupTestManagerV2(t, []string{cgroupPattern}, cgroups)
		const binPath = "/usr/sbin/nginx"

		oldTime := time.Now().Add(-time.Hour)
		cgEvent := newTestCgroupEventV2(model.ExecEventType, nginxCgroup, 200, "known")
		cgEvent.Timestamp = oldTime
		cgEvent.TimestampRaw = uint64(oldTime.UnixNano())
		cgEvent.ProcessCacheEntry.FileEvent.PathnameStr = binPath
		cgEvent.ProcessCacheEntry.FileEvent.BasenameStr = "nginx"
		m.ProcessEvent(cgEvent)

		ctrEvent := newNamedContainerEventV2(model.ExecEventType, containerID, containerCgroup, sharedName, "latest", "known")
		ctrEvent.Timestamp = oldTime
		ctrEvent.TimestampRaw = uint64(oldTime.UnixNano())
		ctrEvent.ProcessCacheEntry.FileEvent.PathnameStr = binPath
		ctrEvent.ProcessCacheEntry.FileEvent.BasenameStr = "nginx"
		m.onEventTagsResolved(ctrEvent)

		cgSelector := profileFor(m, sharedName, true)
		ctrSelector := profileFor(m, sharedName, false)
		require.NotNil(t, cgSelector)
		require.NotNil(t, ctrSelector)
		cgProfile := m.profiles[*cgSelector]
		ctrProfile := m.profiles[*ctrSelector]

		// Only the container workload has binPath live in the process cache.
		inProcessCache := map[activity_tree.ImageProcessKey]bool{
			{ImageName: sharedName, ImageTag: "latest", Filepath: binPath, IsCGroup: false}: true,
		}
		evictionTime := time.Now().Add(-time.Minute)

		cgEvicted := cgProfile.ActivityTree.EvictUnusedNodes(evictionTime, inProcessCache, cgSelector.Image, cgSelector.IsCGroup)
		assert.Positive(t, cgEvicted, "container live process must not protect a cgroup profile node from eviction")

		ctrEvicted := ctrProfile.ActivityTree.EvictUnusedNodes(evictionTime, inProcessCache, ctrSelector.Image, ctrSelector.IsCGroup)
		assert.Equal(t, 0, ctrEvicted, "container live process must protect its own container profile node")
	})
}
