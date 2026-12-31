// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package securityprofile holds security profiles related files
package securityprofile

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/cilium/ebpf"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	pconfig "github.com/DataDog/datadog-agent/pkg/security/probe/config"
	"github.com/DataDog/datadog-agent/pkg/security/proto/api"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/hash"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/mount"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/path"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/tags"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	activity_tree "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree"
	mtdt "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree/metadata"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/storage"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
	"github.com/DataDog/datadog-agent/pkg/util/ktime"
)

// newTestManagerV2WithLocalStorage builds a minimal ManagerV2 wired to a real on-disk local
// storage backend, configured to persist profiles in the security-profile format (the format the
// reload path reads back). Only the fields used by persistProfile are populated.
func newTestManagerV2WithLocalStorage(t *testing.T) (*ManagerV2, string) {
	t.Helper()

	dir := t.TempDir()
	localStorage, err := storage.NewDirectory(dir, 100)
	require.NoError(t, err)

	m := &ManagerV2{
		statsdClient: &statsd.NoOpClient{},
		localStorage: localStorage,
		configuredStorageRequests: perFormatStorageRequests([]config.StorageRequest{
			config.NewStorageRequest(config.LocalStorage, config.Profile, false, dir),
		}),
	}
	return m, dir
}

func newTestProfileWithNodes(name string, nodeCount int) *profile.Profile {
	p := profile.New(profile.WithWorkloadSelector(cgroupModel.WorkloadSelector{Image: "img", Tag: "v1"}))
	p.Metadata = mtdt.Metadata{Name: name}
	imageTagID := p.ActivityTree.GetOrInsertImageTag("v1")
	for range nodeCount {
		nodeBase := activity_tree.NewNodeBase()
		nodeBase.AppendImageTagID(imageTagID, time.Now())
		p.ActivityTree.ProcessNodes = append(p.ActivityTree.ProcessNodes, &activity_tree.ProcessNode{
			NodeBase: nodeBase,
			Process: activity_tree.ProcessInfo{
				FileEvent: model.FileEvent{
					PathnameStr: "/usr/bin/proc",
					BasenameStr: "proc",
				},
			},
		})
	}
	p.ActivityTree.ComputeActivityTreeStats()
	return p
}

// TestManagerV2_persistProfile_persistsDisabledState verifies that a profile disabled by the
// max-size safeguard is persisted to local storage carrying its disabled state, so it reloads as
// disabled after an Agent restart instead of coming back enabled and re-learning the workload.
func TestManagerV2_persistProfile_persistsDisabledState(t *testing.T) {
	selector := cgroupModel.WorkloadSelector{Image: "img", Tag: "v1"}

	// A profile disabled by the safeguard (tree dropped) must still be written to disk and must
	// reload as disabled.
	t.Run("persists a disabled profile and reloads it as disabled", func(t *testing.T) {
		m, dir := newTestManagerV2WithLocalStorage(t)
		p := newTestProfileWithNodes("disabled", 8)
		p.Disable()
		require.False(t, p.IsEnabled())
		require.True(t, p.ActivityTree.IsEmpty())

		require.NoError(t, m.persistProfile(p))

		assert.False(t, p.HasAlreadyBeenSent(), "persisting a disabled profile must not open the send-gated learning window")
		filePath := filepath.Join(dir, "disabled."+config.Profile.String())
		_, err := os.Stat(filePath)
		require.NoError(t, err, "a disabled profile must be persisted so its state survives a restart")

		reloaded := profile.New(profile.WithWorkloadSelector(selector))
		ok, err := m.localStorage.Load(&selector, reloaded)
		require.NoError(t, err)
		require.True(t, ok, "the persisted disabled profile should be found on disk")
		assert.False(t, reloaded.IsEnabled(), "a profile persisted as disabled must reload as disabled")
	})

	// An enabled profile keeps being persisted with its tree and reloads as enabled.
	t.Run("persists an enabled profile and reloads it as enabled", func(t *testing.T) {
		m, _ := newTestManagerV2WithLocalStorage(t)
		p := newTestProfileWithNodes("enabled", 8)
		require.True(t, p.IsEnabled())

		require.NoError(t, m.persistProfile(p))

		reloaded := profile.New(profile.WithWorkloadSelector(selector))
		ok, err := m.localStorage.Load(&selector, reloaded)
		require.NoError(t, err)
		require.True(t, ok, "the persisted enabled profile should be found on disk")
		assert.True(t, reloaded.IsEnabled(), "an enabled profile must reload as enabled")
		assert.False(t, reloaded.ActivityTree.IsEmpty(), "an enabled profile keeps its tree")
		assert.True(t, p.HasAlreadyBeenSent(), "persisting an enabled profile ends the send-gated learning window")
	})
}

// TestManagerV2_evictUnusedNodes_skipsDisabledProfile verifies the eviction tick leaves disabled
// profiles untouched: Disable() already empties the activity tree, so there is nothing to evict,
// and re-enabling a disabled profile is owned by a separate path, not the eviction loop.
func TestManagerV2_evictUnusedNodes_skipsDisabledProfile(t *testing.T) {
	cgr, err := cgroup.NewResolver(&statsd.NoOpClient{}, nil, nil)
	require.NoError(t, err)

	maxSize := 1 << 20
	m := &ManagerV2{
		statsdClient: &statsd.NoOpClient{},
		resolvers:    &resolvers.EBPFResolvers{CGroupResolver: cgr},
		profiles:     make(map[cgroupModel.WorkloadSelector]*profile.Profile),
		evictionRuns: atomic.NewUint64(0),
		config: &config.Config{
			RuntimeSecurity: &config.RuntimeSecurityConfig{
				SecurityProfileNodeEvictionTimeout: time.Hour,
				ActivityDumpTraceSystemdCgroups:    false,
				SecurityProfileV2MaxDumpSize:       func() int { return maxSize },
			},
		},
	}

	selector := cgroupModel.WorkloadSelector{Image: "img", Tag: "v1"}
	p := newTestProfileWithNodes("over-limit", 8)
	// The max-size safeguard disables the profile and drops its tree.
	p.Disable()
	require.False(t, p.IsEnabled())
	require.True(t, p.ActivityTree.IsEmpty())
	m.profiles[selector] = p

	m.evictUnusedNodes()

	assert.False(t, p.IsEnabled(), "eviction must not re-enable a disabled profile")
}

// TestManagerV2_SendStats_reportsProfileCount verifies the profile-count gauge follows the V2
// manager: each tracked profile, enabled or disabled, is reported as 1, and an empty manager reports zero.
func TestManagerV2_SendStats_reportsProfileCount(t *testing.T) {
	newManager := func() (*ManagerV2, *gaugeRecorder) {
		m, _ := newTestManagerV2WithLocalStorage(t)
		recorder := &gaugeRecorder{values: map[string][]float64{}, tags: map[string][][]string{}}
		m.statsdClient = recorder
		m.profiles = make(map[cgroupModel.WorkloadSelector]*profile.Profile)
		m.queueSize = atomic.NewUint64(0)
		m.pendingProfiles = atomic.NewUint64(0)
		m.sampleRefreshReceived = atomic.NewUint64(0)
		m.sampleRefreshHits = atomic.NewUint64(0)
		m.sampleRefreshMisses = atomic.NewUint64(0)
		m.agentOpensSkipped = atomic.NewUint64(0)
		m.tagResolutionEventsDropped = atomic.NewUint64(0)
		m.tagResolutionCgroupsExpired = atomic.NewUint64(0)
		m.tagResolutionCappedCgroup = atomic.NewUint64(0)
		m.tagResolutionCappedTotal = atomic.NewUint64(0)
		m.evictionRuns = atomic.NewUint64(0)
		return m, recorder
	}

	t.Run("counts one workload profile per image tag", func(t *testing.T) {
		m, recorder := newManager()
		enabled := profile.New(profile.WithWorkloadSelector(cgroupModel.WorkloadSelector{Image: "gcr.io/org/app", Tag: "*"}))
		enabled.EnsureVersion("7.2", nil, 10)
		enabled.EnsureVersion("7.4", nil, 10)
		disabled := profile.New(profile.WithWorkloadSelector(cgroupModel.WorkloadSelector{Image: "gcr.io/org/worker", Tag: "*"}))
		disabled.EnsureVersion("1.0", nil, 10)
		disabled.Disable()
		// a security profile without any version holds no workload profile
		empty := profile.New(profile.WithWorkloadSelector(cgroupModel.WorkloadSelector{Image: "gcr.io/org/empty", Tag: "*"}))
		m.profiles[cgroupModel.WorkloadSelector{Image: "gcr.io/org/app", Tag: "*"}] = enabled
		m.profiles[cgroupModel.WorkloadSelector{Image: "gcr.io/org/worker", Tag: "*"}] = disabled
		m.profiles[cgroupModel.WorkloadSelector{Image: "gcr.io/org/empty", Tag: "*"}] = empty

		require.NoError(t, m.SendStats())

		got := map[string]float64{}
		for i, tags := range recorder.tags[metrics.MetricWorkloadProfileProfiles] {
			got[strings.Join(tags, ",")] = recorder.values[metrics.MetricWorkloadProfileProfiles][i]
		}
		assert.Equal(t, map[string]float64{
			"profile_image_name:gcr.io/org/app,profile_image_tag:7.2,status:enabled":     1,
			"profile_image_name:gcr.io/org/app,profile_image_tag:7.4,status:enabled":     1,
			"profile_image_name:gcr.io/org/worker,profile_image_tag:1.0,status:disabled": 1,
		}, got, "the short image tag is left off when the profile has not learned it")
	})

	t.Run("sends the profiles deleted from the local storage", func(t *testing.T) {
		m, recorder := newManager()
		dir := t.TempDir()
		localStorage, err := storage.NewDirectory(dir, 1)
		require.NoError(t, err)
		m.localStorage = localStorage
		request := config.NewStorageRequest(config.LocalStorage, config.Profile, false, dir)
		for _, image := range []string{"gcr.io/org/app", "gcr.io/org/worker"} {
			p := profile.New(profile.WithWorkloadSelector(cgroupModel.WorkloadSelector{Image: image, Tag: "*"}))
			p.Metadata.Name = "profile-" + filepath.Base(image)
			raw, err := p.Encode(config.Profile)
			require.NoError(t, err)
			require.NoError(t, localStorage.Persist(request, p, raw))
		}

		require.NoError(t, m.SendStats())

		require.Len(t, recorder.countTags[metrics.MetricSecurityProfileV2LocalStorageProfilesDeleted], 1, "the second profile evicts the first one")
		assert.ElementsMatch(t, []string{"reason:max_profiles", "profile_image_name:gcr.io/org/app", "profile_image_tag:*"},
			recorder.countTags[metrics.MetricSecurityProfileV2LocalStorageProfilesDeleted][0])
	})

	t.Run("adds the short image stored on the profile", func(t *testing.T) {
		m, recorder := newManager()

		selector := cgroupModel.WorkloadSelector{Image: "gcr.io/org/app", Tag: "*"}
		prof := profile.New(profile.WithWorkloadSelector(selector))
		// The short image is the workload tag copied onto the version context when tags resolve.
		prof.PrepareNewVersion("v1", []string{"image_name:gcr.io/org/app", "short_image:app"}, 1, 0)
		prof.Disable()
		m.profiles[selector] = prof

		// a profile that never saw a short_image tag has none
		orphanSelector := cgroupModel.WorkloadSelector{Image: "gcr.io/org/worker", Tag: "*"}
		orphan := profile.New(profile.WithWorkloadSelector(orphanSelector))
		orphan.EnsureVersion("v1", nil, 10)
		m.profiles[orphanSelector] = orphan

		require.NoError(t, m.SendStats())

		got := map[string]float64{}
		for i, tags := range recorder.tags[metrics.MetricWorkloadProfileProfiles] {
			got[strings.Join(tags, ",")] = recorder.values[metrics.MetricWorkloadProfileProfiles][i]
		}
		assert.Equal(t, map[string]float64{
			"profile_image_name:gcr.io/org/app,profile_image_tag:v1,status:disabled,profile_short_image:app": 1,
			"profile_image_name:gcr.io/org/worker,profile_image_tag:v1,status:enabled":                       1,
		}, got)

		gotSize := map[string]struct{}{}
		for _, tags := range recorder.tags[metrics.MetricSecurityProfileV2ProfileSize] {
			gotSize[strings.Join(tags, ",")] = struct{}{}
		}
		// Every tracked profile carries its status on the RAM series, disabled ones included.
		assert.Contains(t, gotSize, "profile_image_name:gcr.io/org/app,profile_image_tag:*,storage:ram,status:disabled,profile_short_image:app")
		assert.Contains(t, gotSize, "profile_image_name:gcr.io/org/worker,profile_image_tag:*,storage:ram,status:enabled")
	})

	t.Run("disk series of an untracked profile uses the stored short image", func(t *testing.T) {
		m, recorder := newManager()

		selector := cgroupModel.WorkloadSelector{Image: "gcr.io/org/app", Tag: "*"}
		prof := profile.New(profile.WithWorkloadSelector(selector))
		prof.Metadata = mtdt.Metadata{Name: "disk-only"}
		prof.PrepareNewVersion("v1", []string{"image_name:gcr.io/org/app", "short_image:app"}, 1, 0)
		encoded, err := prof.Encode(config.Profile)
		require.NoError(t, err)
		require.NoError(t, m.localStorage.Persist(config.StorageRequest{Format: config.Profile}, prof, encoded))

		require.NoError(t, m.SendStats())

		assert.Equal(t, [][]string{{
			"profile_image_name:gcr.io/org/app",
			"profile_image_tag:*",
			"storage:disk",
			"profile_short_image:app",
		}}, recorder.tags[metrics.MetricSecurityProfileV2ProfileSize])
	})

	t.Run("reports zero when no workload profile is tracked", func(t *testing.T) {
		m, recorder := newManager()
		// a tracked security profile without any version still counts as zero workload profile
		m.profiles[testSelector] = profile.New(profile.WithWorkloadSelector(testSelector))

		require.NoError(t, m.SendStats())

		assert.Equal(t, []float64{0}, recorder.values[metrics.MetricWorkloadProfileProfiles])
		assert.Equal(t, [][]string{{}}, recorder.tags[metrics.MetricWorkloadProfileProfiles])
	})
}

// TestManagerV2_shouldSendAnomalyDetection checks that each image tag of an image has its own waiting period.
//
//	security profile    image
//	├─ header v1    first seen start
//	└─ header v2    first seen start + 1h
func TestManagerV2_shouldSendAnomalyDetection(t *testing.T) {
	start := time.Now()
	twoVersions := func() *profile.Profile {
		p := profile.New(profile.WithObservedRollups())
		p.EnsureVersion("v1", nil, 10)
		p.EnsureVersion("v2", nil, 10)
		p.RecordVersionSeen("v1", start)
		p.RecordVersionSeen("v2", start.Add(time.Hour))
		return p
	}
	timeBased := func(period time.Duration) *ManagerV2 {
		return &ManagerV2{config: &config.Config{RuntimeSecurity: &config.RuntimeSecurityConfig{
			SecurityProfileV2ProfileReportingDelayTimeBased: true,
			SecurityProfileV2ProfileReportingDelayDuration:  period,
		}}}
	}

	t.Run("default withholds each version until a send carried it", func(t *testing.T) {
		p := twoVersions()
		m := &ManagerV2{config: &config.Config{RuntimeSecurity: &config.RuntimeSecurityConfig{}}}
		assert.False(t, m.shouldSendAnomalyDetection(p, "v1", start))
		p.MarkVersionsSent(p.VersionRefs("v1"))
		assert.True(t, m.shouldSendAnomalyDetection(p, "v1", start))
		assert.False(t, m.shouldSendAnomalyDetection(p, "v2", start), "a send that didn't carry v2 doesn't end its waiting period")
		p.SetHasAlreadyBeenSent()
		assert.False(t, m.shouldSendAnomalyDetection(p, "v2", start), "the waiting period of v2 doesn't follow the profile")
	})

	t.Run("the send of a profile carries the versions that saw an event", func(t *testing.T) {
		p := twoVersions()
		p.EnsureVersion("v3", nil, 10)
		p.Lock()
		var seen []string
		for _, version := range p.SeenVersionsLocked() {
			seen = append(seen, version.ImageTag)
		}
		p.Unlock()
		assert.ElementsMatch(t, []string{"v1", "v2"}, seen)
	})

	t.Run("time-based with a zero period sends as soon as the version saw an event", func(t *testing.T) {
		p := twoVersions()
		assert.True(t, timeBased(0).shouldSendAnomalyDetection(p, "v1", start))
		assert.False(t, p.HasVersionBeenSent("v1"), "time-based stabilization does not depend on persistence")
	})

	t.Run("time-based waits for the configured period after the first event of each version", func(t *testing.T) {
		p := twoVersions()
		m := timeBased(time.Hour)
		assert.False(t, m.shouldSendAnomalyDetection(p, "v1", start.Add(time.Hour-time.Nanosecond)))
		assert.True(t, m.shouldSendAnomalyDetection(p, "v1", start.Add(time.Hour)))
		assert.False(t, m.shouldSendAnomalyDetection(p, "v2", start.Add(time.Hour)), "v2 starts its own waiting period with its first event")
		assert.True(t, m.shouldSendAnomalyDetection(p, "v2", start.Add(2*time.Hour)))
	})

	t.Run("time-based keeps withholding when the clock jumps backward", func(t *testing.T) {
		p := twoVersions()
		assert.False(t, timeBased(time.Hour).shouldSendAnomalyDetection(p, "v1", start.Add(-time.Hour)))
	})

	t.Run("a version that saw no event is still waiting", func(t *testing.T) {
		p := twoVersions()
		p.EnsureVersion("v3", nil, 10)
		assert.False(t, timeBased(0).shouldSendAnomalyDetection(p, "v3", start))
		assert.False(t, timeBased(0).shouldSendAnomalyDetection(p, "unknown", start))
	})
}

func TestBaseMountNamespaceFromEvent(t *testing.T) {
	newProc := func(path, basename string, inode uint64, containerID string, mntns uint32) *model.ProcessCacheEntry {
		e := model.NewProcessCacheEntry()
		e.Process.FileEvent.PathnameStr = path
		e.Process.FileEvent.BasenameStr = basename
		e.Process.FileEvent.Inode = inode
		e.Process.FileEvent.MountID = 1 // non-zero so the file is not treated as fileless
		e.Process.ContainerContext.ContainerID = containerutils.ContainerID(containerID)
		e.Process.MntNS = mntns
		return e
	}

	eventFor := func(leaf *model.ProcessCacheEntry) *model.Event {
		ev := &model.Event{}
		ev.BaseEvent.ProcessContext = &leaf.ProcessContext
		return ev
	}

	t.Run("nil process context yields zero", func(t *testing.T) {
		nsID, authoritative := baseMountNamespaceFromEvent(&model.Event{})
		assert.Equal(t, uint32(0), nsID)
		assert.False(t, authoritative)
	})

	t.Run("falls back to the event process namespace when there is no valid root", func(t *testing.T) {
		p := newProc("/app/server", "server", 20, "c1", 4242)
		nsID, authoritative := baseMountNamespaceFromEvent(eventFor(p))
		assert.Equal(t, uint32(4242), nsID)
		// the branch is truncated, so the namespace is a guess and must stay revisable
		assert.False(t, authoritative)
	})

	t.Run("skips the container runtime and anchors on the workload root", func(t *testing.T) {
		shell := newProc("/bin/bash", "bash", 5, "", 1)
		runc := newProc("/usr/bin/runc", "runc", 10, "c1", 50)
		runc.Ancestor = shell
		app := newProc("/app/server", "server", 20, "c1", 100)
		app.Ancestor = runc
		// a sampled descendant that has setns'd into another namespace
		child := newProc("/app/child", "child", 30, "c1", 999)
		child.Ancestor = app

		nsID, authoritative := baseMountNamespaceFromEvent(eventFor(child))
		assert.Equal(t, uint32(100), nsID)
		assert.True(t, authoritative)
	})

	t.Run("does not cross the workload boundary into host processes", func(t *testing.T) {
		systemd := newProc("/usr/lib/systemd/systemd", "systemd", 1, "", 1)
		containerd := newProc("/usr/bin/containerd", "containerd", 5, "", 2)
		containerd.Ancestor = systemd
		shim := newProc("/usr/bin/containerd-shim", "containerd-shim", 10, "", 3)
		shim.Ancestor = containerd
		app := newProc("/app/server", "server", 20, "c1", 100)
		app.Ancestor = shim

		// the host containerd passes isValidRootNode, but it is outside the
		// workload and its host namespace must not be pinned as the base.
		nsID, authoritative := baseMountNamespaceFromEvent(eventFor(app))
		assert.Equal(t, uint32(100), nsID)
		assert.True(t, authoritative)
	})

	t.Run("ignores container runtime processes before workload root starts", func(t *testing.T) {
		shell := newProc("/bin/bash", "bash", 5, "", 1)
		runc := newProc("/usr/bin/runc", "runc", 10, "c1", 50)
		runc.Ancestor = shell

		nsID, authoritative := baseMountNamespaceFromEvent(eventFor(runc))
		assert.Equal(t, uint32(0), nsID)
		assert.False(t, authoritative)
	})
}

func TestManagerV2_withinProfilingStartupDelay(t *testing.T) {
	const startMono = int64(time.Hour)
	newManager := func(delay time.Duration) *ManagerV2 {
		return &ManagerV2{
			startTimeMono: startMono,
			config: &config.Config{RuntimeSecurity: &config.RuntimeSecurityConfig{
				SecurityProfileV2ProfilingStartupDelay: delay,
			}},
		}
	}

	t.Run("disabled by default", func(t *testing.T) {
		assert.False(t, newManager(0).withinProfilingStartupDelay(uint64(startMono)))
	})

	t.Run("ignores events within the delay and resumes after it", func(t *testing.T) {
		m := newManager(time.Minute)
		assert.True(t, m.withinProfilingStartupDelay(uint64(startMono)))
		assert.True(t, m.withinProfilingStartupDelay(uint64(startMono+time.Minute.Nanoseconds()-1)))
		assert.False(t, m.withinProfilingStartupDelay(uint64(startMono+time.Minute.Nanoseconds())))
	})
}

func newTestManagerV2(t *testing.T) (*ManagerV2, *lru.Cache[uint64, sampleCookieEntry]) {
	t.Helper()

	cookieMap, err := lru.New[uint64, sampleCookieEntry](128)
	require.NoError(t, err)
	timeResolver, err := ktime.NewResolver()
	require.NoError(t, err)
	m := &ManagerV2{
		resolvers:             &resolvers.EBPFResolvers{TimeResolver: timeResolver},
		sampleCookieMap:       cookieMap,
		sampleRefreshReceived: atomic.NewUint64(0),
		sampleRefreshHits:     atomic.NewUint64(0),
		sampleRefreshMisses:   atomic.NewUint64(0),
		agentOpensSkipped:     atomic.NewUint64(0),
	}
	return m, cookieMap
}

func TestManagerV2_HandleSampleRefresh(t *testing.T) {
	t.Run("unknown_cookie", func(t *testing.T) {
		m, _ := newTestManagerV2(t)
		m.HandleSampleRefresh(42)
		assert.Equal(t, uint64(1), m.sampleRefreshMisses.Load())
	})

	t.Run("valid_cookie_updates_process_and_event_node", func(t *testing.T) {
		m, cookieMap := newTestManagerV2(t)
		prof := profile.New(profile.WithWorkloadSelector(cgroupModel.WorkloadSelector{Image: "img", Tag: "v1"}))
		imageTagID := prof.ActivityTree.GetOrInsertImageTag("v1")

		processNode := &activity_tree.ProcessNode{}
		processNode.NodeBase = activity_tree.NewNodeBase()
		eventNodeBase := activity_tree.NewNodeBase()

		initialTime := time.Now().Add(-time.Hour)
		processNode.AppendImageTagID(imageTagID, initialTime)
		eventNodeBase.AppendImageTagID(imageTagID, initialTime)

		cookieMap.Add(uint64(1), sampleCookieEntry{
			profile:       prof,
			processNode:   processNode,
			eventNodeBase: &eventNodeBase,
			imageTag:      "v1",
		})

		m.HandleSampleRefresh(1)

		_, procLastSeen, ok := processNode.GetSeenTimes(imageTagID)
		assert.True(t, ok)
		assert.Greater(t, procLastSeen, initialTime.UnixNano())

		_, evtLastSeen, ok := eventNodeBase.GetSeenTimes(imageTagID)
		assert.True(t, ok)
		assert.Greater(t, evtLastSeen, initialTime.UnixNano())
	})

	t.Run("valid_cookie_nil_event_node_updates_process_only", func(t *testing.T) {
		m, cookieMap := newTestManagerV2(t)
		prof := profile.New(profile.WithWorkloadSelector(cgroupModel.WorkloadSelector{Image: "img", Tag: "v1"}))
		imageTagID := prof.ActivityTree.GetOrInsertImageTag("v1")

		processNode := &activity_tree.ProcessNode{}
		processNode.NodeBase = activity_tree.NewNodeBase()

		initialTime := time.Now().Add(-time.Hour)
		processNode.AppendImageTagID(imageTagID, initialTime)

		cookieMap.Add(uint64(1), sampleCookieEntry{
			profile:       prof,
			processNode:   processNode,
			eventNodeBase: nil,
			imageTag:      "v1",
		})

		m.HandleSampleRefresh(1)

		_, procLastSeen, ok := processNode.GetSeenTimes(imageTagID)
		assert.True(t, ok)
		assert.Greater(t, procLastSeen, initialTime.UnixNano())
	})

	t.Run("nil_process_node_removes_cookie", func(t *testing.T) {
		m, cookieMap := newTestManagerV2(t)
		prof := profile.New()

		cookieMap.Add(uint64(2), sampleCookieEntry{
			profile:     prof,
			processNode: nil,
			imageTag:    "v1",
		})

		m.HandleSampleRefresh(2)
		assert.False(t, cookieMap.Contains(uint64(2)))
	})

	// the image tag of the cookie left the tree (version evicted, or profile disabled), while its process node still
	// holds another image tag
	t.Run("image_tag_gone_from_tree_removes_cookie", func(t *testing.T) {
		m, cookieMap := newTestManagerV2(t)
		prof := profile.New(profile.WithWorkloadSelector(cgroupModel.WorkloadSelector{Image: "img", Tag: "v1"}))
		processNode := &activity_tree.ProcessNode{}
		processNode.NodeBase = activity_tree.NewNodeBase()
		processNode.AppendImageTagID(prof.ActivityTree.GetOrInsertImageTag("v2"), time.Now())

		cookieMap.Add(uint64(4), sampleCookieEntry{
			profile:     prof,
			processNode: processNode,
			imageTag:    "v1",
		})

		m.HandleSampleRefresh(4)
		assert.False(t, cookieMap.Contains(uint64(4)), "the cookie of an image tag gone from the tree is released")
	})

	t.Run("empty_seen_map_removes_cookie", func(t *testing.T) {
		m, cookieMap := newTestManagerV2(t)
		prof := profile.New()
		processNode := &activity_tree.ProcessNode{}
		processNode.NodeBase = activity_tree.NewNodeBase()

		cookieMap.Add(uint64(3), sampleCookieEntry{
			profile:     prof,
			processNode: processNode,
			imageTag:    "v1",
		})

		m.HandleSampleRefresh(3)
		assert.False(t, cookieMap.Contains(uint64(3)))
	})

	t.Run("cookie_retargeted_while_waiting_for_lock", func(t *testing.T) {
		m, cookieMap := newTestManagerV2(t)
		prof := profile.New(profile.WithWorkloadSelector(cgroupModel.WorkloadSelector{Image: "img", Tag: "v1"}))
		imageTagID := prof.ActivityTree.GetOrInsertImageTag("v1")

		processNode := &activity_tree.ProcessNode{}
		processNode.NodeBase = activity_tree.NewNodeBase()
		folded := activity_tree.NewNodeBase()
		survivor := activity_tree.NewNodeBase()
		initialTime := time.Now().Add(-time.Hour)
		for _, nb := range []*activity_tree.NodeBase{&processNode.NodeBase, &folded, &survivor} {
			nb.AppendImageTagID(imageTagID, initialTime)
		}
		cookieMap.Add(uint64(1), sampleCookieEntry{
			profile:       prof,
			processNode:   processNode,
			eventNodeBase: &folded,
			imageTag:      "v1",
		})

		prof.Lock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			m.HandleSampleRefresh(1)
		}()
		require.Eventually(t, func() bool { return m.sampleRefreshHits.Load() == 1 }, 5*time.Second, time.Millisecond)
		m.retargetSampleCookies(prof, map[*activity_tree.NodeBase]*activity_tree.NodeBase{&folded: &survivor})
		prof.Unlock()
		<-done

		_, survivorLastSeen, _ := survivor.GetSeenTimes(imageTagID)
		assert.Greater(t, survivorLastSeen, initialTime.UnixNano())
		_, foldedLastSeen, _ := folded.GetSeenTimes(imageTagID)
		assert.Equal(t, initialTime.UnixNano(), foldedLastSeen)
	})
}

// monotonicFieldHandlers mimics the eBPF field handler: Timestamp stays zero until
// ResolveEventTime converts TimestampRaw, an offset from boot.
type monotonicFieldHandlers struct {
	model.FakeFieldHandlers
	boot time.Time
}

func (fh *monotonicFieldHandlers) ResolveEventTime(ev *model.Event, _ *model.BaseEvent) time.Time {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = fh.boot.Add(time.Duration(ev.TimestampRaw))
	}
	return ev.Timestamp
}

// gaugeRecorder records the values and tags sent through Gauge and Count, keyed by metric name.
type gaugeRecorder struct {
	statsd.NoOpClient
	values    map[string][]float64
	tags      map[string][][]string
	countTags map[string][][]string
}

func (r *gaugeRecorder) Gauge(name string, value float64, tags []string, _ float64) error {
	r.values[name] = append(r.values[name], value)
	r.tags[name] = append(r.tags[name], tags)
	return nil
}

func (r *gaugeRecorder) Count(name string, value int64, tags []string, rate float64) error {
	if r.countTags == nil {
		r.countTags = map[string][][]string{}
	}
	r.countTags[name] = append(r.countTags[name], tags)
	return r.Gauge(name, float64(value), tags, rate)
}

func TestManagerV2_queueEventForTagResolution_resolvesTimestampFirst(t *testing.T) {
	recorder := &gaugeRecorder{values: map[string][]float64{}, tags: map[string][][]string{}}
	m := &ManagerV2{
		config: &config.Config{RuntimeSecurity: &config.RuntimeSecurityConfig{
			SecurityProfileV2TagResolutionMaxPendingEvents:          100,
			SecurityProfileV2TagResolutionMaxPendingEventsPerCgroup: 100,
		}},
		statsdClient:              recorder,
		profilePendingEvents:      make(map[containerutils.CGroupID]*pendingProfile),
		resolvedCgroups:           make(map[containerutils.CGroupID]struct{}),
		queueSize:                 atomic.NewUint64(0),
		pendingProfiles:           atomic.NewUint64(0),
		tagResolutionCappedCgroup: atomic.NewUint64(0),
		tagResolutionCappedTotal:  atomic.NewUint64(0),
	}

	const cgroupID = containerutils.CGroupID("test-cgroup")
	// Boot 5s ago, so the first event is about 5s old when its tags resolve.
	fh := &monotonicFieldHandlers{boot: time.Now().Add(-5 * time.Second)}
	newEvent := func(raw time.Duration) *model.Event {
		event := model.NewFakeEvent()
		event.FieldHandlers = fh
		event.TimestampRaw = uint64(raw)
		event.ProcessContext.Process.CGroup.CGroupID = cgroupID
		return event
	}

	first := newEvent(time.Millisecond)
	require.True(t, first.Timestamp.IsZero())
	m.queueEventForTagResolution(first, nil)

	pending := m.profilePendingEvents[cgroupID]
	require.NotNil(t, pending)
	assert.False(t, pending.firstSeen.IsZero(), "firstSeen must come from the resolved event time")
	assert.Equal(t, first.Timestamp, pending.firstSeen)
	assert.Equal(t, 1, pending.events.Len())
	assert.EqualValues(t, 1, m.queueSize.Load())

	// A second event for the same cgroup within 10s is queued, not dropped.
	m.queueEventForTagResolution(newEvent(2*time.Second), nil)
	assert.Equal(t, 2, pending.events.Len())
	assert.EqualValues(t, 2, m.queueSize.Load())

	// Resolving the tags dequeues everything and reports the latency since the first event.
	m.processEventWithResolvedTags(newEvent(3 * time.Second))
	assert.Empty(t, m.profilePendingEvents)
	assert.EqualValues(t, 0, m.queueSize.Load())

	latencies := recorder.values[metrics.MetricSecurityProfileV2TagResolutionLatency]
	require.Len(t, latencies, 1)
	assert.Greater(t, latencies[0], 4.0)
	assert.Less(t, latencies[0], 60.0)
}

const (
	testContainerID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testImageName   = "img"
)

var testSelector = cgroupModel.WorkloadSelector{Image: testImageName, Tag: "*"}

// fakeContainerTagger resolves the tags of the test container
type fakeContainerTagger struct {
	tags []string
}

func (f *fakeContainerTagger) Tag(entity types.EntityID, _ types.TagCardinality) ([]string, error) {
	if entity.GetID() != testContainerID {
		return nil, nil
	}
	return f.tags, nil
}

func (f *fakeContainerTagger) GlobalTags(_ types.TagCardinality) ([]string, error) {
	return nil, nil
}

// newInsertionTestManagerV2 builds a ManagerV2 able to insert events in profiles: profiles and anomaly
// detection are enabled, and anomalies are sent as soon as a profile starts. The returned slice collects the
// events sent as anomalies.
func newInsertionTestManagerV2(t testing.TB) (*ManagerV2, *[]*model.Event) {
	t.Helper()

	cgr, err := cgroup.NewResolver(&statsd.NoOpClient{}, nil, nil)
	require.NoError(t, err)
	// the profile only accepts the processes of the workloads linked to it, found in the cgroup cache
	require.NotNil(t, cgr.Add(model.CGroupContext{
		CGroupID:      containerutils.CGroupID("/docker/" + testContainerID),
		CGroupPathKey: model.PathKey{Inode: 4242, MountID: 1},
	}))
	timeResolver, err := ktime.NewResolver()
	require.NoError(t, err)
	localStorage, err := storage.NewDirectory(t.TempDir(), 100)
	require.NoError(t, err)
	cookieMap, err := lru.New[uint64, sampleCookieEntry](128)
	require.NoError(t, err)
	imgExcluder, err := newImageExcluder(nil)
	require.NoError(t, err)

	tagger := &fakeContainerTagger{tags: []string{"image_name:" + testImageName, "image_tag:v1"}}
	maxSize := 1 << 20

	var anomalies []*model.Event
	m := &ManagerV2{
		config: &config.Config{
			RuntimeSecurity: &config.RuntimeSecurityConfig{
				SecurityProfileEnabled:                                  true,
				SecurityProfileV2Enabled:                                true,
				SecurityProfileMaxImageTags:                             20,
				AnomalyDetectionEnabled:                                 true,
				SecurityProfileV2EventTypes:                             []model.EventType{model.ExecEventType, model.FileOpenEventType, model.DNSEventType, model.BindEventType, model.ConnectEventType},
				SecurityProfileV2MaxDumpSize:                            func() int { return maxSize },
				SecurityProfileV2ProfileReportingDelayTimeBased:         true,
				SecurityProfileV2AnomalyDetectionPerImageTag:            true,
				SecurityProfileDNSMatchMaxDepth:                         3,
				SecurityProfileCleanupDelay:                             time.Minute,
				SecurityProfileV2TagResolutionMaxPendingEvents:          100,
				SecurityProfileV2TagResolutionMaxPendingEventsPerCgroup: 100,
			},
		},
		statsdClient: &statsd.NoOpClient{},
		resolvers: &resolvers.EBPFResolvers{
			CGroupResolver: cgr,
			TagsResolver:   tags.NewResolver(0, tagger, cgr, nil),
			TimeResolver:   timeResolver,
			HashResolver:   &hash.Resolver{},
		},
		kernelVersion:             &kernel.Version{},
		pathsReducer:              activity_tree.NewPathsReducer(),
		profiles:                  make(map[cgroupModel.WorkloadSelector]*profile.Profile),
		profilePendingEvents:      make(map[containerutils.CGroupID]*pendingProfile),
		queueSize:                 atomic.NewUint64(0),
		pendingProfiles:           atomic.NewUint64(0),
		tagResolutionCappedCgroup: atomic.NewUint64(0),
		tagResolutionCappedTotal:  atomic.NewUint64(0),
		resolvedCgroups:           make(map[containerutils.CGroupID]struct{}),
		localStorage:              localStorage,
		eventFiltering:            make(map[eventFilteringEntry]*atomic.Uint64),
		insertionErrors:           make(map[insertionErrorKey]*atomic.Uint64),
		pendingProfileRemovals:    make(map[cgroupModel.WorkloadSelector]time.Time),
		sampleCookieMap:           cookieMap,
		sampleRefreshReceived:     atomic.NewUint64(0),
		sampleRefreshHits:         atomic.NewUint64(0),
		sampleRefreshMisses:       atomic.NewUint64(0),
		agentOpensSkipped:         atomic.NewUint64(0),
		imageExcluder:             imgExcluder,
		sendAnomalyDetection: func(event *model.Event) {
			anomalies = append(anomalies, event)
		},
	}
	m.initMetricsMap()
	return m, &anomalies
}

var testPorts = map[string]uint16{"known": 4251, "new": 4252}

// newTestEventV2 forges an event of the provided type, in the test container running the provided image tag.
// The same variant always produces the same activity, two variants produce two distinct profile entries.
func newTestEventV2(eventType model.EventType, imageTag string, variant string) *model.Event {
	event := model.NewFakeEvent()
	event.Type = uint32(eventType)
	event.Timestamp = time.Now()
	event.TimestampRaw = uint64(event.Timestamp.UnixNano())

	entry := model.NewPlaceholderProcessCacheEntry(42, 42, false)
	entry.ContainerContext.ContainerID = containerutils.ContainerID(testContainerID)
	entry.ContainerContext.Tags = []string{"image_name:" + testImageName, "image_tag:" + imageTag}
	entry.CGroup.CGroupID = containerutils.CGroupID("/docker/" + testContainerID)
	entry.CGroup.CGroupPathKey = model.PathKey{Inode: 4242, MountID: 1}
	entry.FileEvent.PathnameStr = "/usr/bin/proc"
	entry.FileEvent.BasenameStr = "proc"
	// a file with an inode but without mount ID would be seen as fileless
	entry.FileEvent.Inode = 42
	entry.FileEvent.MountID = 1
	entry.Ancestor = model.NewPlaceholderProcessCacheEntry(1, 1, false)
	entry.Ancestor.FileEvent.PathnameStr = "/usr/bin/containerd-shim-runc-v2"
	entry.Ancestor.FileEvent.BasenameStr = "containerd-shim-runc-v2"
	entry.Ancestor.FileEvent.Inode = 41
	entry.Ancestor.FileEvent.MountID = 1
	event.ProcessCacheEntry = entry
	event.ProcessContext = &entry.ProcessContext

	addr := model.IPPortContext{
		IPNet: net.IPNet{IP: net.IPv4zero.To4(), Mask: net.CIDRMask(32, 32)},
		Port:  testPorts[variant],
	}
	switch eventType {
	case model.ExecEventType:
		entry.FileEvent.PathnameStr = "/usr/bin/" + variant
		entry.FileEvent.BasenameStr = variant
		event.Exec.Process = &entry.Process
	case model.FileOpenEventType:
		event.Open.File.PathnameStr = "/tmp/" + variant
		event.Open.File.BasenameStr = variant
		event.Open.Flags = unix.O_RDONLY
	case model.DNSEventType:
		event.DNS.Question = model.DNSQuestion{Name: variant + "-domain.org", Type: 1, Class: 1, Size: 16, Count: 1}
	case model.BindEventType:
		event.Bind.Addr = addr
		event.Bind.AddrFamily = unix.AF_INET
		event.Bind.Protocol = unix.IPPROTO_UDP
	case model.ConnectEventType:
		event.Connect.Addr = addr
		event.Connect.AddrFamily = unix.AF_INET
		event.Connect.Protocol = unix.IPPROTO_UDP
	}
	return event
}

var testEventTypesV2 = []model.EventType{model.ExecEventType, model.FileOpenEventType, model.DNSEventType, model.BindEventType, model.ConnectEventType}

// findTestEventNode returns the profile node holding the activity of the variant, or nil
func findTestEventNode(p *profile.Profile, eventType model.EventType, variant string) *activity_tree.NodeBase {
	return findTestEventNodeIn(p.ActivityTree.ProcessNodes, eventType, variant)
}

// findTestEventNodeIn returns the node of one of the provided process nodes holding the activity of the variant, or nil
func findTestEventNodeIn(nodes []*activity_tree.ProcessNode, eventType model.EventType, variant string) *activity_tree.NodeBase {
	for _, pn := range nodes {
		switch eventType {
		case model.ExecEventType:
			if pn.Process.FileEvent.PathnameStr == "/usr/bin/"+variant {
				return &pn.NodeBase
			}
		case model.FileOpenEventType:
			if tmp, ok := pn.Files["tmp"]; ok {
				if file, ok := tmp.Children[variant]; ok {
					return &file.NodeBase
				}
			}
		case model.DNSEventType:
			if dns, ok := pn.DNSNames[variant+"-domain.org"]; ok && len(dns.Requests) > 0 {
				// the node of a DNS event is its request
				return &dns.Requests[0].NodeBase
			}
		case model.BindEventType, model.ConnectEventType:
			for _, sock := range pn.Sockets {
				if eventType == model.BindEventType {
					for _, bind := range sock.Bind {
						if bind.Port == testPorts[variant] {
							return &bind.NodeBase
						}
					}
				} else {
					for _, connect := range sock.Connect {
						if connect.Port == testPorts[variant] {
							return &connect.NodeBase
						}
					}
				}
			}
		}
	}
	return nil
}

func TestManagerV2_insertEventIntoProfile(t *testing.T) {
	for _, eventType := range testEventTypesV2 {
		t.Run(eventType.String(), func(t *testing.T) {
			m, _ := newInsertionTestManagerV2(t)

			p, inserted, _ := m.insertEventIntoProfile(newTestEventV2(eventType, "v1", "known"))
			require.NotNil(t, p)
			assert.True(t, inserted, "a first activity should create a new entry")
			assert.Equal(t, testSelector, *p.GetWorkloadSelector(), "the profile should be shared by all the tags of the image")
			node := findTestEventNode(p, eventType, "known")
			require.NotNil(t, node, "the %s node should be in the profile", eventType)
			_, _, ok := node.GetSeenTimes(p.ActivityTree.GetImageTagID("v1"))
			assert.True(t, ok, "the node should be tagged with v1")

			// the same activity under another tag of the image only adds the tag to the existing entry
			p2, inserted, _ := m.insertEventIntoProfile(newTestEventV2(eventType, "v2", "known"))
			require.Same(t, p, p2)
			assert.False(t, inserted, "a known activity under another tag shouldn't create a new entry")
			assert.ElementsMatch(t, []string{"v1", "v2"}, p.GetVersions())
			node = findTestEventNode(p, eventType, "known")
			require.NotNil(t, node)
			_, _, ok = node.GetSeenTimes(p.ActivityTree.GetImageTagID("v2"))
			assert.True(t, ok, "the existing node should be tagged with v2")

			_, inserted, _ = m.insertEventIntoProfile(newTestEventV2(eventType, "v2", "new"))
			assert.True(t, inserted, "a new activity should create a new entry")
			assert.NotNil(t, findTestEventNode(p, eventType, "new"))
		})
	}
}

func TestManagerV2_insertEventIntoProfile_maxImageTags(t *testing.T) {
	for _, limit := range []int{20, 3, 1, 0, -1} {
		t.Run(fmt.Sprintf("limit_%d", limit), func(t *testing.T) {
			m, _ := newInsertionTestManagerV2(t)
			m.config.RuntimeSecurity.SecurityProfileMaxImageTags = limit
			wantLimit := max(1, limit)

			for i := 0; i < wantLimit+5; i++ {
				tag := fmt.Sprintf("v%d", i)
				p, _, _ := m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, tag, "known"))
				require.NotNil(t, p)
				assert.Len(t, p.GetVersions(), min(i+1, wantLimit))
				assert.Contains(t, p.GetVersions(), tag, "the current version must not be evicted")
			}
		})
	}
}

func TestManagerV2_insertEventIntoProfile_evictsLeastRecentlySeenVersion(t *testing.T) {
	for _, eventType := range testEventTypesV2 {
		t.Run(eventType.String(), func(t *testing.T) {
			m, _ := newInsertionTestManagerV2(t)
			m.config.RuntimeSecurity.SecurityProfileMaxImageTags = 2

			p, _, _ := m.insertEventIntoProfile(newTestEventV2(eventType, "v1", "known"))
			require.NotNil(t, p)
			_, inserted, _ := m.insertEventIntoProfile(newTestEventV2(eventType, "v2", "new"))
			require.True(t, inserted)

			v1, ok := p.GetVersionContext("v1")
			require.True(t, ok)
			v2, ok := p.GetVersionContext("v2")
			require.True(t, ok)
			// Explicit timestamps make eviction order independent of clock resolution.
			v1.FirstSeenNano, v1.LastSeenNano = 1, 1
			v2.LastSeenNano = 2
			originalTags := append([]string(nil), v1.Tags...)

			event := newTestEventV2(eventType, "v1", "known")
			event.ProcessContext.Process.ContainerContext.Tags = append(event.ProcessContext.Process.ContainerContext.Tags, "service:another-container")
			_, inserted, _ = m.insertEventIntoProfile(event)
			require.False(t, inserted)
			assert.Greater(t, v1.LastSeenNano, uint64(2), "known activities must refresh the version's last seen time")
			assert.Equal(t, uint64(1), v1.FirstSeenNano)
			assert.Equal(t, append(originalTags, "service:another-container"), v1.Tags, "refreshing a version must add the tags it doesn't hold yet")

			_, inserted, _ = m.insertEventIntoProfile(newTestEventV2(eventType, "v3", "known"))
			assert.False(t, inserted, "activities shared with a retained version must stay learned")
			assert.ElementsMatch(t, []string{"v1", "v3"}, p.GetVersions())
			assert.ElementsMatch(t, []string{"image_name:" + testImageName, "image_tag:v1", "service:another-container", "image_tag:v3"}, p.GetDumpTags(), "only the tags of the retained versions must be sent with the profile")
			assert.Zero(t, p.ActivityTree.GetImageTagID("v2"))
			assert.Nil(t, findTestEventNode(p, eventType, "new"), "activities exclusive to the evicted version must be removed")

			node := findTestEventNode(p, eventType, "known")
			require.NotNil(t, node)
			assert.True(t, node.HasImageTag(p.ActivityTree.GetImageTagID("v1")))
			assert.True(t, node.HasImageTag(p.ActivityTree.GetImageTagID("v3")))
		})
	}
}

func TestManagerV2_versionEviction_freesSpaceBeforeSizeCheck(t *testing.T) {
	eventTypes := append(append([]model.EventType(nil), testEventTypesV2...), model.SyscallsEventType, model.CapabilitiesEventType)
	for _, eventType := range eventTypes {
		t.Run(eventType.String(), func(t *testing.T) {
			m, _ := newInsertionTestManagerV2(t)
			m.config.RuntimeSecurity.SecurityProfileMaxImageTags = 1
			m.config.RuntimeSecurity.SecurityProfileV2EventTypes = eventTypes

			makeEvent := func(tag string) *model.Event {
				evt := newTestEventV2(eventType, tag, "known")
				switch eventType {
				case model.SyscallsEventType:
					evt.Syscalls.Syscalls = []model.Syscall{unix.SYS_OPENAT}
				case model.CapabilitiesEventType:
					evt.CapabilitiesUsage.Attempted = 1 << unix.CAP_NET_ADMIN
				}
				return evt
			}

			p, inserted, _ := m.insertEventIntoProfile(makeEvent("v1"))
			require.NotNil(t, p)
			require.True(t, inserted)
			maxSize := int(p.ComputeHeapSize())
			require.Positive(t, maxSize)
			m.config.RuntimeSecurity.SecurityProfileV2MaxDumpSize = func() int { return maxSize }

			// Enough versions for any eviction drift to matter: the tracked size must never go negative.
			for i := 2; i < 55; i++ {
				p, inserted, _ = m.insertEventIntoProfile(makeEvent(fmt.Sprintf("v%d", i)))
				require.NotNil(t, p, "evicting the previous version must free room for the next one")
				require.True(t, inserted)
				assert.Len(t, p.GetVersions(), 1)
				assert.Positive(t, p.ComputeHeapSize())
				assert.GreaterOrEqual(t, p.ActivityTree.Stats.SizeBytes, int64(0))
			}
		})
	}
}

func TestManagerV2_insertEventIntoProfile_limitsPersistedVersions(t *testing.T) {
	m, _ := newInsertionTestManagerV2(t)
	var p *profile.Profile
	for i, tag := range []string{"v1", "v2", "v3"} {
		p, _, _ = m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, tag, "known"))
		require.NotNil(t, p)
		ctx, ok := p.GetVersionContext(tag)
		require.True(t, ok)
		// A saved profile can carry larger monotonic timestamps from a previous boot.
		ctx.LastSeenNano = ^uint64(0) - 2 + uint64(i)
	}
	encoded, err := p.Encode(config.Profile)
	require.NoError(t, err)
	require.NoError(t, m.localStorage.Persist(config.StorageRequest{Format: config.Profile}, p, encoded))
	delete(m.profiles, testSelector)
	m.config.RuntimeSecurity.SecurityProfileMaxImageTags = 2

	// The incoming tag already exists in the saved profile: it still needs trimming.
	reloaded, inserted, _ := m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "known"))
	require.NotNil(t, reloaded)
	require.NotSame(t, p, reloaded)
	assert.False(t, inserted)
	assert.ElementsMatch(t, []string{"v1", "v3"}, reloaded.GetVersions())
	assert.Zero(t, reloaded.ActivityTree.GetImageTagID("v2"))

	encoded, err = reloaded.Encode(config.Profile)
	require.NoError(t, err)
	roundtrip := profile.New()
	require.NoError(t, roundtrip.DecodeFromReader(encoded, config.Profile))
	assert.ElementsMatch(t, []string{"v1", "v3"}, roundtrip.GetVersions(), "evicted versions must not be persisted again")
}

func TestManagerV2_versionEviction_sampleRefresh(t *testing.T) {
	m, _ := newInsertionTestManagerV2(t)
	m.config.RuntimeSecurity.SecurityProfileMaxImageTags = 2

	for i, tag := range []string{"v1", "v2"} {
		event := newTestEventV2(model.FileOpenEventType, tag, "known")
		event.Open.SampleCookie = uint64(i + 1)
		p, _, _ := m.insertEventIntoProfile(event)
		require.NotNil(t, p)
		ctx, ok := p.GetVersionContext(tag)
		require.True(t, ok)
		ctx.LastSeenNano = uint64(i + 1)
	}
	p := m.profiles[testSelector]
	v1Cookie, ok := m.sampleCookieMap.Peek(1)
	require.True(t, ok)
	v2Cookie, ok := m.sampleCookieMap.Peek(2)
	require.True(t, ok)
	require.Same(t, v1Cookie.eventNodeBase, v2Cookie.eventNodeBase, "the cookies refresh a shared node")
	otherProfile := profile.New()
	m.sampleCookieMap.Add(3, sampleCookieEntry{profile: otherProfile, imageTag: "v2"})

	m.HandleSampleRefresh(1)
	v1, ok := p.GetVersionContext("v1")
	require.True(t, ok)
	assert.Greater(t, v1.LastSeenNano, uint64(2), "sample refreshes must count as version activity")

	_, _, _ = m.insertEventIntoProfile(newTestEventV2(model.FileOpenEventType, "v3", "known"))
	assert.ElementsMatch(t, []string{"v1", "v3"}, p.GetVersions())
	assert.True(t, m.sampleCookieMap.Contains(1), "cookies of retained versions must stay cached")
	assert.False(t, m.sampleCookieMap.Contains(2), "cookies of an evicted version must be purged even when their node is shared")
	assert.True(t, m.sampleCookieMap.Contains(3), "cookies belonging to another profile must not be purged")

	_, _, _ = m.insertEventIntoProfile(newTestEventV2(model.FileOpenEventType, "v2", "known"))
	assert.False(t, m.sampleCookieMap.Contains(2), "a returning version must not revive old cookies")
	m.HandleSampleRefresh(2)
	assert.Equal(t, uint64(1), m.sampleRefreshMisses.Load())
}

func TestManagerV2_onEventTagsResolved(t *testing.T) {
	for _, eventType := range testEventTypesV2 {
		t.Run(eventType.String(), func(t *testing.T) {
			t.Run("new entries trigger an anomaly as soon as the profile starts", func(t *testing.T) {
				m, anomalies := newInsertionTestManagerV2(t)

				m.onEventTagsResolved(newTestEventV2(eventType, "v1", "known"))
				require.Len(t, *anomalies, 1)
				assert.Equal(t, eventType, (*anomalies)[0].GetEventType())
				assert.True(t, (*anomalies)[0].IsAnomalyDetectionEvent(), "the anomaly should be flagged as such")

				m.onEventTagsResolved(newTestEventV2(eventType, "v1", "known"))
				assert.Len(t, *anomalies, 1, "a known activity shouldn't trigger an anomaly")

				m.onEventTagsResolved(newTestEventV2(eventType, "v1", "new"))
				assert.Len(t, *anomalies, 2, "a new activity should trigger an anomaly")
			})

			t.Run("no anomaly before the first persistence by default", func(t *testing.T) {
				m, anomalies := newInsertionTestManagerV2(t)
				m.config.RuntimeSecurity.SecurityProfileV2ProfileReportingDelayTimeBased = false

				m.onEventTagsResolved(newTestEventV2(eventType, "v1", "known"))
				assert.Empty(t, *anomalies, "no anomaly should be sent before the first persistence")
				p := m.profiles[testSelector]
				require.NotNil(t, p)
				assert.NotNil(t, findTestEventNode(p, eventType, "known"), "the activity should still be learned")

				p.MarkVersionsSent(p.VersionRefs("v1"))
				m.onEventTagsResolved(newTestEventV2(eventType, "v1", "known"))
				assert.Empty(t, *anomalies, "an activity learned before the first persistence shouldn't trigger an anomaly")
				m.onEventTagsResolved(newTestEventV2(eventType, "v1", "new"))
				assert.Len(t, *anomalies, 1, "a new activity should trigger an anomaly after the first persistence")
			})

			t.Run("no anomaly when anomaly detection is disabled", func(t *testing.T) {
				m, anomalies := newInsertionTestManagerV2(t)
				m.config.RuntimeSecurity.AnomalyDetectionEnabled = false

				m.onEventTagsResolved(newTestEventV2(eventType, "v1", "known"))
				assert.Empty(t, *anomalies)
				p := m.profiles[testSelector]
				require.NotNil(t, p)
				assert.NotNil(t, findTestEventNode(p, eventType, "known"), "the activity should still be learned")
			})

			t.Run("a known activity is sent again once the event cooldown has elapsed", func(t *testing.T) {
				m, anomalies := newInsertionTestManagerV2(t)
				m.config.RuntimeSecurity.AnomalyDetectionEventCooldown = time.Hour

				start := time.Now()
				first := newTestEventV2(eventType, "v1", "known")
				first.Timestamp = start
				m.onEventTagsResolved(first)
				require.Len(t, *anomalies, 1)

				p := m.profiles[testSelector]
				require.NotNil(t, p)
				node := findTestEventNode(p, eventType, "known")
				require.NotNil(t, node)
				lastSent, ok := node.GetLastAnomalySent()
				require.True(t, ok, "sending an anomaly should record lastAnomalySent")
				assert.True(t, lastSent.Equal(start))

				again := newTestEventV2(eventType, "v1", "known")
				again.Timestamp = start.Add(30 * time.Minute)
				m.onEventTagsResolved(again)
				assert.Len(t, *anomalies, 1, "an activity re-seen within the event cooldown shouldn't trigger an anomaly")
				lastSent, ok = node.GetLastAnomalySent()
				require.True(t, ok)
				assert.True(t, lastSent.Equal(start), "a suppressed occurrence shouldn't move lastAnomalySent")

				v1ID := p.ActivityTree.GetImageTagID("v1")
				otherTag := newTestEventV2(eventType, "v2", "known")
				otherTag.Timestamp = start.Add(30 * time.Minute)
				m.onEventTagsResolved(otherTag)
				assert.Len(t, *anomalies, 2, "v2 didn't have the activity yet: it reports its own anomaly, whatever the cooldown of v1")
				v2ID := p.ActivityTree.GetImageTagID("v2")
				require.NotZero(t, v2ID)
				lastSent, ok = node.GetLastAnomalySentForImageTag(v2ID)
				require.True(t, ok)
				assert.True(t, lastSent.Equal(otherTag.Timestamp))
				lastSent, ok = node.GetLastAnomalySentForImageTag(v1ID)
				require.True(t, ok)
				assert.True(t, lastSent.Equal(start), "the anomaly of v2 doesn't move the cooldown of v1")

				otherTagAgain := newTestEventV2(eventType, "v2", "known")
				otherTagAgain.Timestamp = start.Add(75 * time.Minute)
				m.onEventTagsResolved(otherTagAgain)
				assert.Len(t, *anomalies, 2, "the cooldown of v1 has elapsed, but v2 is within its own cooldown: no anomaly for v2")

				later := newTestEventV2(eventType, "v1", "known")
				later.Timestamp = start.Add(2 * time.Hour)
				m.onEventTagsResolved(later)
				assert.Len(t, *anomalies, 3, "an activity re-seen after the event cooldown should trigger an anomaly")
				lastSent, ok = node.GetLastAnomalySentForImageTag(v1ID)
				require.True(t, ok)
				assert.True(t, lastSent.Equal(later.Timestamp))
			})

			t.Run("per image name, an activity another image tag has is not new", func(t *testing.T) {
				m, anomalies := newInsertionTestManagerV2(t)
				m.config.RuntimeSecurity.SecurityProfileV2AnomalyDetectionPerImageTag = false
				m.config.RuntimeSecurity.AnomalyDetectionEventCooldown = time.Hour

				start := time.Now()
				first := newTestEventV2(eventType, "v1", "known")
				first.Timestamp = start
				m.onEventTagsResolved(first)
				require.Len(t, *anomalies, 1)

				otherTag := newTestEventV2(eventType, "v2", "known")
				otherTag.Timestamp = start.Add(30 * time.Minute)
				m.onEventTagsResolved(otherTag)
				assert.Len(t, *anomalies, 1, "the image already has the activity: it isn't new for v2")

				otherNew := newTestEventV2(eventType, "v2", "new")
				otherNew.Timestamp = start.Add(30 * time.Minute)
				m.onEventTagsResolved(otherNew)
				assert.Len(t, *anomalies, 2, "an activity no image tag had is new")
			})

			t.Run("each image tag has its own waiting period", func(t *testing.T) {
				m, anomalies := newInsertionTestManagerV2(t)
				m.config.RuntimeSecurity.SecurityProfileV2ProfileReportingDelayTimeBased = false

				m.onEventTagsResolved(newTestEventV2(eventType, "v1", "known"))
				p := m.profiles[testSelector]
				require.NotNil(t, p)
				p.MarkVersionsSent(p.VersionRefs("v1"))

				m.onEventTagsResolved(newTestEventV2(eventType, "v2", "new"))
				assert.Empty(t, *anomalies, "v2 is in its waiting period, although the one of v1 is over")
				m.onEventTagsResolved(newTestEventV2(eventType, "v1", "other"))
				assert.Len(t, *anomalies, 1, "v1 is out of its waiting period")

				p.MarkVersionsSent(p.VersionRefs("v2"))
				m.onEventTagsResolved(newTestEventV2(eventType, "v2", "known"))
				assert.Len(t, *anomalies, 2, "out of its waiting period, v2 reports the activity it didn't have yet")
				m.onEventTagsResolved(newTestEventV2(eventType, "v2", "new"))
				assert.Len(t, *anomalies, 2, "v2 learned the activity during its waiting period")
			})
		})
	}
}

// TestManagerV2_eventCooldownSurvivesReload persists a profile to local storage and reloads it in another manager,
// as after a restart. The reloaded activity keeps its emission history: an alerted one is held until the event
// cooldown elapses and is then sent once, an activity learned without an anomaly stays quiet.
func TestManagerV2_eventCooldownSurvivesReload(t *testing.T) {
	for _, eventType := range testEventTypesV2 {
		t.Run(eventType.String(), func(t *testing.T) {
			dir := t.TempDir()
			newManager := func() (*ManagerV2, *[]*model.Event) {
				m, anomalies := newInsertionTestManagerV2(t)
				m.config.RuntimeSecurity.AnomalyDetectionEventCooldown = time.Hour
				localStorage, err := storage.NewDirectory(dir, 100)
				require.NoError(t, err)
				m.localStorage = localStorage
				m.configuredStorageRequests = perFormatStorageRequests([]config.StorageRequest{
					config.NewStorageRequest(config.LocalStorage, config.Profile, false, dir),
				})
				return m, anomalies
			}
			at := func(variant string, timestamp time.Time) *model.Event {
				event := newTestEventV2(eventType, "v1", variant)
				event.Timestamp = timestamp
				return event
			}

			start := time.Now()
			before, sent := newManager()
			before.onEventTagsResolved(at("known", start))
			require.Len(t, *sent, 1)
			_, inserted, _ := before.insertEventIntoProfile(at("new", start))
			require.True(t, inserted, "the activity learned without an anomaly should be inserted")
			before.persistProfile(before.profiles[testSelector])

			after, anomalies := newManager()
			after.onEventTagsResolved(at("known", start.Add(30*time.Minute)))
			p := after.profiles[testSelector]
			require.NotNil(t, p)
			require.NotNil(t, findTestEventNode(p, eventType, "new"), "the profile should be reloaded from local storage")
			lastSent, ok := findTestEventNode(p, eventType, "known").GetLastAnomalySent()
			require.True(t, ok, "the reloaded activity should keep its last anomaly sent")
			assert.True(t, lastSent.Equal(start))
			_, ok = findTestEventNode(p, eventType, "new").GetLastAnomalySent()
			assert.False(t, ok, "the activity learned without an anomaly should reload without one")
			assert.Empty(t, *anomalies, "a reloaded activity re-seen within the event cooldown shouldn't trigger an anomaly")

			after.onEventTagsResolved(at("known", start.Add(2*time.Hour)))
			after.onEventTagsResolved(at("known", start.Add(2*time.Hour+time.Minute)))
			assert.Len(t, *anomalies, 1, "a reloaded activity re-seen after the event cooldown should trigger exactly one anomaly")

			after.onEventTagsResolved(at("new", start.Add(30*time.Minute)))
			after.onEventTagsResolved(at("new", start.Add(2*time.Hour)))
			assert.Len(t, *anomalies, 1, "a reloaded activity learned without an anomaly should stay quiet")
		})
	}
}

// TestManagerV2_eventCooldownFollowsMerges folds the node of an emitting event into the node of an activity
// learned without an anomaly, between the insertion of the event and the start of its cooldown, as a
// concurrent persistence would. The cooldown must run on the surviving node, which holds the sample cookies.
func TestManagerV2_eventCooldownFollowsMerges(t *testing.T) {
	const cooldown = time.Hour
	m, anomalies := newInsertionTestManagerV2(t)
	rs := m.config.RuntimeSecurity
	rs.AnomalyDetectionEventCooldown = cooldown
	patterns := activity_tree.DefaultPathPatternConfig()
	rs.SecurityProfileV2PathPatternsEnabled = true
	rs.SecurityProfileV2PathPatternsMaxChildren = patterns.MaxChildren
	rs.SecurityProfileV2PathPatternsMinGroupSizeOnInsert = patterns.MinGroupSizeOnInsert
	rs.SecurityProfileV2PathPatternsMinGroupSize = patterns.MinGroupSize
	rs.SecurityProfileV2PathPatternsMinDateGroupSize = patterns.MinDateGroupSize
	m.sampleMaps = map[model.EventType]*ebpf.Map{model.FileOpenEventType: nil}

	start := time.Now()
	nextCookie := uint64(0)
	open := func(dir string, timestamp time.Time) *model.Event {
		event := newTestEventV2(model.FileOpenEventType, "v1", "known")
		event.Open.File.PathnameStr = "/tmp/" + dir + "/file"
		event.Open.File.BasenameStr = "file"
		event.Timestamp = timestamp
		nextCookie++
		event.Open.SampleCookie = nextCookie
		return event
	}

	for _, dir := range []string{"sess-aaa", "sess-bbb"} {
		_, inserted, _ := m.insertEventIntoProfile(open(dir, start))
		require.True(t, inserted)
	}
	p := m.profiles[testSelector]
	require.NotNil(t, p)
	tmp := p.ActivityTree.ProcessNodes[0].Files["tmp"]
	require.NotNil(t, tmp)

	reached, release := make(chan struct{}), make(chan struct{})
	m.beforeAnomalyClaim = func() {
		close(reached)
		<-release
	}
	done := make(chan struct{})
	racing := open("sess-ccc", start)
	go func() {
		defer close(done)
		m.onEventTagsResolved(racing)
	}()
	<-reached
	folded := &tmp.Children["sess-ccc"].Children["file"].NodeBase
	m.persistProfile(p)
	m.beforeAnomalyClaim = nil
	close(release)
	<-done

	require.Len(t, *anomalies, 1, "a new activity folded before its claim should still trigger an anomaly")
	pattern, ok := tmp.Children["sess-<alpha>"]
	require.True(t, ok, "the persistence should fold the sibling directories into a pattern")
	survivor := &pattern.Children["file"].NodeBase
	require.NotSame(t, folded, survivor, "the node of the racing event should have been folded")
	lastSent, ok := survivor.GetLastAnomalySent()
	require.True(t, ok, "the cooldown should be recorded on the surviving node")
	assert.True(t, lastSent.Equal(start))
	assert.Contains(t, m.cooldownExpiries[survivor], "v1", "the cooldown expiry should be scheduled on the surviving node")
	_, tracked := m.cooldownExpiries[folded]
	assert.False(t, tracked)

	m.onEventTagsResolved(open("sess-ccc", start.Add(30*time.Minute)))
	assert.Len(t, *anomalies, 1, "the merged activity re-seen within the event cooldown shouldn't trigger an anomaly")

	m.expireCooldowns(start.Add(cooldown + time.Minute))
	assert.False(t, m.sampleCookieMap.Contains(racing.Open.SampleCookie), "the expiry should release the retargeted cookie of the racing event")
	_, tracked = m.cooldownExpiries[survivor]
	assert.False(t, tracked, "a node without any running cooldown leaves the expiries")

	m.onEventTagsResolved(open("sess-ccc", start.Add(2*time.Hour)))
	m.onEventTagsResolved(open("sess-aaa", start.Add(2*time.Hour+time.Minute)))
	assert.Len(t, *anomalies, 2, "the merged activity re-seen after the event cooldown should trigger exactly one anomaly")
}

func TestManagerV2_insertEventIntoProfile_maxSize(t *testing.T) {
	t.Run("a profile reaching the max size is disabled and stops learning", func(t *testing.T) {
		m, anomalies := newInsertionTestManagerV2(t)

		p, inserted, _ := m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "known"))
		require.NotNil(t, p)
		require.True(t, inserted)
		maxSize := int(p.ComputeHeapSize())
		require.Positive(t, maxSize)
		m.config.RuntimeSecurity.SecurityProfileV2MaxDumpSize = func() int { return maxSize }

		p, inserted, _ = m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "new"))
		assert.Nil(t, p)
		assert.False(t, inserted)

		disabled := m.profiles[testSelector]
		require.NotNil(t, disabled, "the profile should be kept, disabled")
		assert.False(t, disabled.IsEnabled())
		assert.True(t, disabled.ActivityTree.IsEmpty(), "a disabled profile drops its activity tree")
		assert.Zero(t, disabled.ComputeHeapSize())

		m.onEventTagsResolved(newTestEventV2(model.ExecEventType, "v1", "new"))
		assert.Empty(t, *anomalies, "a disabled profile shouldn't trigger anomalies")
		assert.True(t, disabled.ActivityTree.IsEmpty(), "a disabled profile shouldn't learn new activities")
		assert.Positive(t, m.eventFiltering[eventFilteringEntry{model.ExecEventType, model.ProfileAtMaxSize, NA}].Load())
	})

	t.Run("tags count toward the max size and disable the profile", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)

		p, inserted, _ := m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "known"))
		require.NotNil(t, p)
		require.True(t, inserted)
		baseSize := p.ComputeHeapSize()
		// Allow a small headroom above the initial tree+tags, then push over the limit using only tags.
		m.config.RuntimeSecurity.SecurityProfileV2MaxDumpSize = func() int { return int(baseSize) + 256 }

		ev := newTestEventV2(model.ExecEventType, "v1", "known")
		for i := range 20 {
			ev.ProcessCacheEntry.ContainerContext.Tags = append(ev.ProcessCacheEntry.ContainerContext.Tags,
				fmt.Sprintf("custom_label_%d:value-%s", i, strings.Repeat("x", 20)))
		}
		got, inserted, _ := m.insertEventIntoProfile(ev)
		assert.Nil(t, got, "tags pushing ComputeHeapSize over max_dump_size must disable the profile")
		assert.False(t, inserted)
		assert.False(t, p.IsEnabled())
		assert.Zero(t, p.ComputeHeapSize())
	})

	t.Run("a profile below the max size keeps learning", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)

		p, inserted, _ := m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "known"))
		require.NotNil(t, p)
		assert.True(t, inserted)
		assert.True(t, p.IsEnabled())
	})
}

func TestManagerV2_cleanupPendingProfiles(t *testing.T) {
	const cleanupDelay = time.Minute

	newInstance := func() *tags.Workload {
		cgce := cgroupModel.NewCacheEntry(model.ContainerContext{ContainerID: testContainerID}, model.CGroupContext{CGroupID: testContainerID}, 0)
		return &tags.Workload{GCroupCacheEntry: cgce, Selector: testSelector}
	}

	tests := []struct {
		name          string
		pendingSince  time.Duration
		hasInstance   bool
		expectRemoved bool
	}{
		{name: "removed once the cleanup delay is over", pendingSince: 2 * cleanupDelay, expectRemoved: true},
		{name: "kept until the cleanup delay is over", pendingSince: cleanupDelay / 2},
		{name: "kept when an instance came back", pendingSince: 2 * cleanupDelay, hasInstance: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, _ := newInsertionTestManagerV2(t)
			m.config.RuntimeSecurity.SecurityProfileCleanupDelay = cleanupDelay
			recorder := &gaugeRecorder{values: map[string][]float64{}, tags: map[string][][]string{}}
			m.statsdClient = recorder

			p := profile.New(profile.WithWorkloadSelector(testSelector))
			p.EnsureVersion("v1", nil, 10)
			p.EnsureVersion("v2", nil, 10)
			if tt.hasInstance {
				p.Instances = append(p.Instances, newInstance())
			}
			m.profiles[testSelector] = p
			m.pendingProfileRemovals[testSelector] = time.Now().Add(-tt.pendingSince)

			m.cleanupPendingProfiles()

			_, present := m.profiles[testSelector]
			assert.Equal(t, !tt.expectRemoved, present)
			if tt.expectRemoved {
				assert.NotContains(t, m.pendingProfileRemovals, testSelector)
				// One removal per workload profile, tagged with its image tag and the status of the removed profile
				// (enabled: profile.New default).
				assert.Equal(t, []float64{1, 1}, recorder.values[metrics.MetricWorkloadProfileRemoved])
				assert.ElementsMatch(t, [][]string{{
					"profile_image_name:" + testSelector.Image,
					"profile_image_tag:v1",
					"reason:cleanup",
					"status:enabled",
				}, {
					"profile_image_name:" + testSelector.Image,
					"profile_image_tag:v2",
					"reason:cleanup",
					"status:enabled",
				}}, recorder.tags[metrics.MetricWorkloadProfileRemoved])
			} else {
				assert.Empty(t, recorder.values[metrics.MetricWorkloadProfileRemoved])
			}
		})
	}

	t.Run("a new event of the workload cancels the pending removal", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		m.config.RuntimeSecurity.SecurityProfileCleanupDelay = cleanupDelay

		_, inserted, _ := m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "known"))
		require.True(t, inserted)
		m.pendingProfileRemovals[testSelector] = time.Now().Add(-2 * cleanupDelay)

		_, _, _ = m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "known"))
		assert.NotContains(t, m.pendingProfileRemovals, testSelector)

		m.cleanupPendingProfiles()
		assert.Contains(t, m.profiles, testSelector)
	})

	t.Run("cleanup after profile lookup does not detach revived profile", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		m.config.RuntimeSecurity.SecurityProfileCleanupDelay = cleanupDelay
		dir := t.TempDir()
		localStorage, err := storage.NewDirectory(dir, 100)
		require.NoError(t, err)
		m.localStorage = localStorage
		m.configuredStorageRequests = perFormatStorageRequests([]config.StorageRequest{
			config.NewStorageRequest(config.LocalStorage, config.Profile, false, dir),
		})

		p, inserted, _ := m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "known"))
		require.True(t, inserted)
		require.NotNil(t, p)

		cgce := m.resolvers.CGroupResolver.GetCacheEntryContainerID(containerutils.ContainerID(testContainerID))
		require.NotNil(t, cgce)
		m.onCGroupDeleted(cgce)
		require.Empty(t, p.Instances)
		m.pendingProfileRemovals[testSelector] = time.Now().Add(-2 * cleanupDelay)

		lookupDone := make(chan struct{})
		resumeInsertion := make(chan struct{})
		m.afterProfileLookup = func() {
			close(lookupDone)
			<-resumeInsertion
		}

		var resumedProfile *profile.Profile
		var resumedInserted bool
		insertDone := make(chan struct{})
		go func() {
			defer close(insertDone)
			resumedProfile, resumedInserted, _ = m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "new"))
		}()

		select {
		case <-lookupDone:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for profile lookup")
		}
		m.cleanupPendingProfiles()
		close(resumeInsertion)
		select {
		case <-insertDone:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for profile insertion")
		}

		require.True(t, resumedInserted)
		assert.Same(t, p, resumedProfile)
		assert.Same(t, p, m.profiles[testSelector])
		assert.NotContains(t, m.pendingProfileRemovals, testSelector)
		assert.Len(t, p.Instances, 1)
		assert.NotNil(t, findTestEventNode(m.profiles[testSelector], model.ExecEventType, "new"))

		m.persistAllProfiles()
		reloaded := profile.New(profile.WithWorkloadSelector(testSelector))
		ok, err := m.localStorage.Load(&testSelector, reloaded)
		require.NoError(t, err)
		require.True(t, ok)
		assert.NotNil(t, findTestEventNode(reloaded, model.ExecEventType, "new"))
	})
}

// TestManagerV2_onCGroupDeleted goes through the actual lifecycle of a workload, instead of queuing the removal
// by hand: the deletion of the cgroup of the only workload of a profile unlinks it, and the profile is removed
// once the cleanup delay is over.
func TestManagerV2_onCGroupDeleted(t *testing.T) {
	const cleanupDelay = time.Minute

	m, _ := newInsertionTestManagerV2(t)
	m.config.RuntimeSecurity.SecurityProfileCleanupDelay = cleanupDelay

	p, inserted, _ := m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "known"))
	require.True(t, inserted)
	require.Len(t, p.Instances, 1, "the workload of the event should be linked to the profile")

	cgce := m.resolvers.CGroupResolver.GetCacheEntryContainerID(containerutils.ContainerID(testContainerID))
	require.NotNil(t, cgce)
	m.onCGroupDeleted(cgce)

	assert.Empty(t, p.Instances, "the deleted workload should be unlinked from the profile")
	queuedAt, queued := m.pendingProfileRemovals[testSelector]
	require.True(t, queued, "a profile without workload should be queued for removal")

	m.pendingProfileRemovals[testSelector] = queuedAt.Add(-2 * cleanupDelay)
	m.cleanupPendingProfiles()
	assert.NotContains(t, m.profiles, testSelector, "the profile should be removed once the cleanup delay is over")

	t.Run("multi-cgroup container stays linked when a child cgroup is deleted", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		rootCGroupID := containerutils.CGroupID("/docker/" + testContainerID)
		childCGroup := model.CGroupContext{
			CGroupID:      containerutils.CGroupID("/docker/" + testContainerID + "/init.scope"),
			CGroupPathKey: model.PathKey{Inode: 4243, MountID: 1},
		}
		m.resolvedCgroups = map[containerutils.CGroupID]struct{}{
			rootCGroupID:         {},
			childCGroup.CGroupID: {},
		}
		require.NoError(t, m.resolvers.CGroupResolver.RegisterListener(cgroup.CGroupDeleted, m.onCGroupDeleted))
		require.NotNil(t, m.resolvers.CGroupResolver.Add(childCGroup))

		p, inserted, _ := m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "known"))
		require.True(t, inserted)
		require.Len(t, p.Instances, 1)

		m.resolvers.CGroupResolver.Delete(childCGroup.CGroupPathKey.Inode)
		assert.Len(t, p.Instances, 1)
		assert.NotContains(t, m.resolvedCgroups, childCGroup.CGroupID)
		assert.Contains(t, m.resolvedCgroups, rootCGroupID)
		assert.NotContains(t, m.pendingProfileRemovals, testSelector)

		nextEvent := newTestEventV2(model.DNSEventType, "v1", "new")
		nextEvent.ProcessCacheEntry.Pid = 99
		nextEvent.ProcessCacheEntry.FileEvent.Inode = 99
		nextEvent.ProcessCacheEntry.CGroup.CGroupPathKey.Inode = 4242
		_, inserted, _ = m.insertEventIntoProfile(nextEvent)
		assert.True(t, inserted)
		assert.Zero(t, m.insertionErrors[insertionErrorKey{eventType: model.DNSEventType, errorType: activity_tree.InsertionErrorProcessNodeNotCreated, outcome: insertionErrorDropped}].Load())

		m.resolvers.CGroupResolver.Delete(4242)
		assert.Empty(t, p.Instances)
		assert.Empty(t, m.resolvedCgroups)
		assert.Contains(t, m.pendingProfileRemovals, testSelector)
	})

	t.Run("inode fallback rejects deleted or mismatched cgroup entries", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)

		otherCGroup := model.CGroupContext{
			CGroupID:      "/docker/fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
			CGroupPathKey: model.PathKey{Inode: 9999, MountID: 1},
		}
		require.NotNil(t, m.resolvers.CGroupResolver.Add(otherCGroup))
		m.resolvers.CGroupResolver.Delete(4242)

		event := newTestEventV2(model.ExecEventType, "v1", "known")
		event.ProcessContext.Process.CGroup.CGroupPathKey.Inode = 4242
		assert.Nil(t, m.getOrCreateWorkload(event, testSelector, containerutils.ContainerID(testContainerID)))

		event.ProcessContext.Process.CGroup.CGroupPathKey.Inode = otherCGroup.CGroupPathKey.Inode
		assert.Nil(t, m.getOrCreateWorkload(event, testSelector, containerutils.ContainerID(testContainerID)))
	})
}

// TestManagerV2_ProcessEventWithoutCWS verifies that without CWS, whatever the profile flags,
// ProcessEvent returns before it records the cgroup or queues the event.
func TestManagerV2_ProcessEventWithoutCWS(t *testing.T) {
	m := &ManagerV2{
		config: &config.Config{RuntimeSecurity: &config.RuntimeSecurityConfig{
			SecurityProfileEnabled:      true,
			SecurityProfileV2Enabled:    true,
			SecurityProfileV2EventTypes: []model.EventType{model.ExecEventType},
		}},
		profilePendingEvents: make(map[containerutils.CGroupID]*pendingProfile),
		resolvedCgroups:      make(map[containerutils.CGroupID]struct{}),
	}

	event := model.NewFakeEvent()
	event.Type = uint32(model.ExecEventType)
	event.ProcessContext.Process.ContainerContext.ContainerID = "container"
	m.ProcessEvent(event)

	assert.Empty(t, m.profilePendingEvents)
	assert.Empty(t, m.resolvedCgroups)
}

// newTagResolutionTestManagerV2 builds a ManagerV2 whose ProcessEvent queues the events of the
// containers its tagger doesn't know.
func newTagResolutionTestManagerV2(t *testing.T, maxPendingPerCgroup, maxPending int) *ManagerV2 {
	t.Helper()

	m, _ := newInsertionTestManagerV2(t)
	m.config.RuntimeSecurity.RuntimeEnabled = true
	m.config.RuntimeSecurity.SecurityProfileV2TagResolutionMaxPendingEventsPerCgroup = maxPendingPerCgroup
	m.config.RuntimeSecurity.SecurityProfileV2TagResolutionMaxPendingEvents = maxPending
	m.profilePendingEvents = make(map[containerutils.CGroupID]*pendingProfile)
	m.resolvedCgroups = make(map[containerutils.CGroupID]struct{})
	m.queueSize = atomic.NewUint64(0)
	m.pendingProfiles = atomic.NewUint64(0)
	m.tagResolutionCappedCgroup = atomic.NewUint64(0)
	m.tagResolutionCappedTotal = atomic.NewUint64(0)
	m.initEventMetrics()
	return m
}

func untaggedTestCGroupID(i int) containerutils.CGroupID {
	return containerutils.CGroupID(fmt.Sprintf("/docker/%064x", i+1))
}

// newUntaggedTestEventV2 forges an open event in a container whose tags never resolve, like the
// containers started by a Docker-in-Docker daemon.
func newUntaggedTestEventV2(i int) *model.Event {
	event := newTestEventV2(model.FileOpenEventType, "v1", "new")
	cgroupID := untaggedTestCGroupID(i)
	event.ProcessContext.Process.ContainerContext.ContainerID = containerutils.FindContainerID(cgroupID)
	event.ProcessContext.Process.ContainerContext.Tags = nil
	event.ProcessContext.Process.CGroup.CGroupID = cgroupID
	return event
}

func TestManagerV2_ProcessEvent_capsPendingEventsPerCgroup(t *testing.T) {
	const maxPendingPerCgroup = 4
	m := newTagResolutionTestManagerV2(t, maxPendingPerCgroup, 100)

	for range maxPendingPerCgroup + 10 {
		m.ProcessEvent(newUntaggedTestEventV2(0))
	}
	m.ProcessEvent(newUntaggedTestEventV2(1))

	require.Contains(t, m.profilePendingEvents, untaggedTestCGroupID(0))
	require.Contains(t, m.profilePendingEvents, untaggedTestCGroupID(1))
	assert.Equal(t, maxPendingPerCgroup, m.profilePendingEvents[untaggedTestCGroupID(0)].events.Len())
	assert.Equal(t, 1, m.profilePendingEvents[untaggedTestCGroupID(1)].events.Len(), "a full cgroup shouldn't keep the others from queueing")
	assert.EqualValues(t, maxPendingPerCgroup+1, m.queueSize.Load())
	assert.EqualValues(t, 10, m.tagResolutionCappedCgroup.Load())
	assert.Zero(t, m.tagResolutionCappedTotal.Load())
}

// TestManagerV2_ProcessEvent_skipsAgentOpens checks that the opens that the scanners of the Agent
// make in its own pod or container, and that reach system-probe only for profiling, stay out of
// the profiles, while the opens that rules approve, their other events, and the opens of a binary
// at the path of the Agent in another container still reach them.
func TestManagerV2_ProcessEvent_skipsAgentOpens(t *testing.T) {
	agentPath := filepath.Join(defaultpaths.GetInstallPath(), "bin/agent/agent")
	atAgentPath := func(event *model.Event) *model.Event {
		event.ProcessContext.Process.FileEvent.PathnameStr = agentPath
		return event
	}
	sampled := func(event *model.Event) *model.Event {
		event.Open.SampleCookie = 1
		event.Flags |= model.EventFlagsSavedByAD
		return event
	}

	m := newTagResolutionTestManagerV2(t, 4, 100)
	agentOpen := sampled(atAgentPath(newUntaggedTestEventV2(0)))
	m.agentWorkload = newAgentWorkload("", agentOpen.ProcessContext.Process.ContainerContext.ContainerID)
	m.ProcessEvent(agentOpen)
	m.ProcessEvent(sampled(newUntaggedTestEventV2(1)))
	m.ProcessEvent(sampled(atAgentPath(newUntaggedTestEventV2(2))))

	assert.NotContains(t, m.profilePendingEvents, untaggedTestCGroupID(0))
	assert.Contains(t, m.profilePendingEvents, untaggedTestCGroupID(1))
	assert.Contains(t, m.profilePendingEvents, untaggedTestCGroupID(2))
	assert.EqualValues(t, 1, m.agentOpensSkipped.Load())

	m = newTagResolutionTestManagerV2(t, 4, 100)
	m.agentWorkload = newAgentWorkload(agentPodUID, "")
	for i, pod := range []string{agentPodUID, "0d1e2f3a-4b5c-6d7e-8f90-a1b2c3d4e5f6"} {
		event := sampled(atAgentPath(newUntaggedTestEventV2(i)))
		event.ProcessContext.Process.ContainerContext.PodUID = pod
		m.ProcessEvent(event)
	}

	assert.NotContains(t, m.profilePendingEvents, untaggedTestCGroupID(0), "a sampled open of the agent in its pod")
	assert.Contains(t, m.profilePendingEvents, untaggedTestCGroupID(1), "a sampled open at the path of the agent in another pod")

	m = newTagResolutionTestManagerV2(t, 4, 100)
	approvedOpen := atAgentPath(newUntaggedTestEventV2(0))
	m.agentWorkload = newAgentWorkload("", approvedOpen.ProcessContext.Process.ContainerContext.ContainerID)
	m.ProcessEvent(approvedOpen)

	assert.Contains(t, m.profilePendingEvents, untaggedTestCGroupID(0), "an open that a rule approved stays in the profile")

	m = newTagResolutionTestManagerV2(t, 4, 100)
	agentExec := newTestEventV2(model.ExecEventType, "v1", "new")
	agentExec.ProcessContext.Process.ContainerContext.ContainerID = containerutils.FindContainerID(untaggedTestCGroupID(0))
	agentExec.ProcessContext.Process.ContainerContext.Tags = nil
	agentExec.ProcessContext.Process.CGroup.CGroupID = untaggedTestCGroupID(0)
	agentExec = sampled(atAgentPath(agentExec))
	m.agentWorkload = newAgentWorkload("", agentExec.ProcessContext.Process.ContainerContext.ContainerID)
	m.ProcessEvent(agentExec)

	assert.Contains(t, m.profilePendingEvents, untaggedTestCGroupID(0), "an exec of the agent stays in its profile")
}

func TestManagerV2_ProcessEvent_capsPendingEventsTotal(t *testing.T) {
	const (
		maxPendingPerCgroup = 4
		maxPending          = 8
	)
	m := newTagResolutionTestManagerV2(t, maxPendingPerCgroup, maxPending)

	fullCgroups := maxPending / maxPendingPerCgroup
	for c := range fullCgroups {
		for range maxPendingPerCgroup {
			m.ProcessEvent(newUntaggedTestEventV2(c))
		}
	}
	require.EqualValues(t, maxPending, m.queueSize.Load())

	m.ProcessEvent(newUntaggedTestEventV2(fullCgroups))

	require.Contains(t, m.profilePendingEvents, untaggedTestCGroupID(fullCgroups))
	assert.Zero(t, m.profilePendingEvents[untaggedTestCGroupID(fullCgroups)].events.Len())
	assert.EqualValues(t, maxPending, m.queueSize.Load())
	assert.EqualValues(t, 1, m.tagResolutionCappedTotal.Load())
	assert.Zero(t, m.tagResolutionCappedCgroup.Load())
}

func TestManagerV2_eventsWithError(t *testing.T) {
	brokenLineage := &model.ErrProcessBrokenLineage{Err: errors.New("missing parent")}
	critical := &path.ErrPathResolution{Err: errors.New("dentry not found")}
	countOf := func(m *ManagerV2, eventType model.EventType, errorType string, outcome string) uint64 {
		return m.insertionErrors[insertionErrorKey{eventType: eventType, errorType: errorType, outcome: outcome}].Load()
	}
	total := func(m *ManagerV2) uint64 {
		var total uint64
		for _, count := range m.insertionErrors {
			total += count.Load()
		}
		return total
	}
	// breakLineage makes the lineage of the event stop at its parent, which is the container shim on a host cgroup
	// unless insideContainer is set
	breakLineage := func(event *model.Event, insideContainer bool) {
		event.ProcessCacheEntry.Ancestor.Pid = 41
		if insideContainer {
			event.ProcessCacheEntry.Ancestor.ContainerContext.ContainerID = testContainerID
		} else {
			event.ProcessCacheEntry.Ancestor.CGroup.CGroupID = "/system.slice/containerd.service"
			event.ProcessCacheEntry.Ancestor.CGroup.CGroupPathKey = model.PathKey{Inode: 4141, MountID: 1}
		}
		event.Error = brokenLineage
	}

	t.Run("dropped before insertion", func(t *testing.T) {
		m := newTagResolutionTestManagerV2(t, 10, 10)
		event := newTestEventV2(model.FileOpenEventType, "v1", "known")
		event.Error = errors.New("unknown")

		m.ProcessEvent(event)

		assert.EqualValues(t, 1, countOf(m, model.FileOpenEventType, activity_tree.InsertionErrorOther, insertionErrorDropped))
		assert.EqualValues(t, 1, total(m))
		assert.Empty(t, m.profiles)
		assert.Empty(t, m.resolvedCgroups)
		assert.Empty(t, m.profilePendingEvents)
	})

	t.Run("broken lineage goes through", func(t *testing.T) {
		m := newTagResolutionTestManagerV2(t, 10, 10)
		event := newUntaggedTestEventV2(0)
		event.Error = brokenLineage

		m.ProcessEvent(event)

		require.Contains(t, m.profilePendingEvents, untaggedTestCGroupID(0))
		assert.Equal(t, 1, m.profilePendingEvents[untaggedTestCGroupID(0)].events.Len())
		assert.Zero(t, total(m))
	})

	for _, tt := range []struct {
		name  string
		setup func(*model.Event)
	}{
		{"host process", func(e *model.Event) { e.ProcessContext.Process.ContainerContext.ContainerID = "" }},
		{"untraced event type", func(e *model.Event) { e.Type = uint32(model.FileChmodEventType) }},
		{"full DNS response with another error", func(e *model.Event) { e.Type = uint32(model.FullDNSResponseEventType) }},
	} {
		t.Run("not counted: "+tt.name, func(t *testing.T) {
			m := newTagResolutionTestManagerV2(t, 10, 10)
			event := newTestEventV2(model.FileOpenEventType, "v1", "known")
			event.Error = model.ErrNoProcessContext
			tt.setup(event)

			m.ProcessEvent(event)

			assert.Zero(t, total(m))
		})
	}

	t.Run("undecoded full DNS response counted as dns", func(t *testing.T) {
		m := newTagResolutionTestManagerV2(t, 10, 10)
		event := newTestEventV2(model.FullDNSResponseEventType, "v1", "known")
		event.Error = model.ErrFailedDNSPacketDecoding

		m.ProcessEvent(event)

		assert.EqualValues(t, 1, countOf(m, model.DNSEventType, activity_tree.InsertionErrorDNSDecoding, insertionErrorDropped))
		assert.EqualValues(t, 1, total(m))
	})

	t.Run("dropped during insertion", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		event := newTestEventV2(model.FileOpenEventType, "v1", "known")
		event.SetPathResolutionError(&event.Open.File, critical)

		_, inserted, _ := m.insertEventIntoProfile(event)

		assert.False(t, inserted)
		assert.EqualValues(t, 1, countOf(m, model.FileOpenEventType, activity_tree.InsertionErrorPathResolution, insertionErrorDropped))
		assert.EqualValues(t, 1, total(m))
	})

	t.Run("path errors that leave the activity intact are kept", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		kernelMount := newTestEventV2(model.FileOpenEventType, "v1", "known")
		kernelMount.SetPathResolutionError(&kernelMount.Open.File, &path.ErrPathResolutionNotCritical{Err: errors.New("kernel mount")})
		otherFile := newTestEventV2(model.FileOpenEventType, "v1", "new")
		otherFile.SetPathResolutionError(&otherFile.ProcessCacheEntry.LinuxBinprm.FileEvent, critical)

		_, inserted, _ := m.insertEventIntoProfile(kernelMount)
		assert.True(t, inserted)
		p, inserted, _ := m.insertEventIntoProfile(otherFile)
		assert.True(t, inserted)

		require.NotNil(t, p)
		assert.NotNil(t, findTestEventNode(p, model.FileOpenEventType, "known"))
		assert.NotNil(t, findTestEventNode(p, model.FileOpenEventType, "new"))
		assert.EqualValues(t, 1, countOf(m, model.FileOpenEventType, activity_tree.InsertionErrorPathResolutionNotCritical, insertionErrorKept))
		assert.EqualValues(t, 1, countOf(m, model.FileOpenEventType, activity_tree.InsertionErrorPathResolution, insertionErrorKept))
	})

	t.Run("a path error hides the decoding failure of a dns packet", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		event := newTestEventV2(model.DNSEventType, "v1", "known")
		event.SetPathResolutionError(&event.ProcessCacheEntry.LinuxBinprm.FileEvent, critical)

		_, inserted, _ := m.insertEventIntoProfile(event)

		assert.False(t, inserted)
		assert.EqualValues(t, 1, countOf(m, model.DNSEventType, activity_tree.InsertionErrorPathResolution, insertionErrorDropped))
	})

	t.Run("an exec whose binary path couldn't be resolved is dropped despite its broken lineage", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		event := newTestEventV2(model.ExecEventType, "v1", "known")
		event.SetPathResolutionError(&event.ProcessCacheEntry.FileEvent, critical)
		breakLineage(event, false)

		p, inserted, _ := m.insertEventIntoProfile(event)

		assert.False(t, inserted)
		assert.Nil(t, p)
		require.Contains(t, m.profiles, testSelector)
		assert.Empty(t, m.profiles[testSelector].ActivityTree.ProcessNodes)
		assert.EqualValues(t, 1, countOf(m, model.ExecEventType, activity_tree.InsertionErrorPathResolution, insertionErrorDropped))
		assert.Zero(t, countOf(m, model.ExecEventType, activity_tree.InsertionErrorBrokenLineage, insertionErrorDropped))
	})

	t.Run("broken lineage outside of the container is kept", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		event := newTestEventV2(model.FileOpenEventType, "v1", "known")
		breakLineage(event, false)

		p, inserted, _ := m.insertEventIntoProfile(event)

		require.NotNil(t, p)
		assert.True(t, inserted)
		assert.NotNil(t, findTestEventNode(p, model.FileOpenEventType, "known"))
		assert.EqualValues(t, 1, countOf(m, model.FileOpenEventType, activity_tree.InsertionErrorBrokenLineage, insertionErrorKept))
		assert.Zero(t, countOf(m, model.FileOpenEventType, activity_tree.InsertionErrorBrokenLineage, insertionErrorDropped))
	})

	t.Run("broken lineage inside of the container is unattributed", func(t *testing.T) {
		for _, eventType := range []model.EventType{model.FileOpenEventType, model.DNSEventType, model.BindEventType, model.ConnectEventType} {
			t.Run(eventType.String(), func(t *testing.T) {
				m, anomalies := newInsertionTestManagerV2(t)
				event := newTestEventV2(eventType, "v1", "known")
				breakLineage(event, true)

				m.onEventTagsResolved(event)

				p := m.profiles[testSelector]
				require.NotNil(t, p)
				assert.Empty(t, *anomalies, "what is new to the unattributed activity may not be new to the workload")
				assert.Empty(t, p.ActivityTree.ProcessNodes)
				require.NotNil(t, p.ActivityTree.UnattributedActivity)
				assert.NotNil(t, findTestEventNodeIn([]*activity_tree.ProcessNode{p.ActivityTree.UnattributedActivity}, eventType, "known"))
				assert.EqualValues(t, 1, countOf(m, eventType, activity_tree.InsertionErrorBrokenLineage, insertionErrorUnattributed))
				assert.Zero(t, countOf(m, eventType, activity_tree.InsertionErrorBrokenLineage, insertionErrorKept))
				assert.Zero(t, countOf(m, eventType, activity_tree.InsertionErrorBrokenLineage, insertionErrorDropped))
				assert.EqualValues(t, 1, total(m))
			})
		}
	})

	t.Run("broken lineage found by the activity tree only is unattributed", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		event := newTestEventV2(model.FileOpenEventType, "v1", "known")
		breakLineage(event, true)
		event.Error = nil

		p, inserted, _ := m.insertEventIntoProfile(event)

		assert.False(t, inserted)
		require.NotNil(t, p)
		require.NotNil(t, p.ActivityTree.UnattributedActivity)
		assert.EqualValues(t, 1, countOf(m, model.FileOpenEventType, activity_tree.InsertionErrorBrokenLineage, insertionErrorUnattributed))
		assert.EqualValues(t, 1, total(m))
	})

	t.Run("no process context in the container is unattributed", func(t *testing.T) {
		for _, eventType := range []model.EventType{model.FileOpenEventType, model.DNSEventType, model.BindEventType, model.ConnectEventType} {
			t.Run(eventType.String(), func(t *testing.T) {
				m, anomalies := newInsertionTestManagerV2(t)
				event := newTestEventV2(eventType, "v1", "known")
				placeholder := model.NewPlaceholderProcessCacheEntry(42, 42, false)
				placeholder.ContainerContext = event.ProcessCacheEntry.ContainerContext
				event.ProcessCacheEntry = placeholder
				event.ProcessContext = &placeholder.ProcessContext
				event.Error = model.ErrNoProcessContext

				m.onEventTagsResolved(event)

				p := m.profiles[testSelector]
				require.NotNil(t, p)
				assert.Empty(t, *anomalies)
				assert.Empty(t, p.ActivityTree.ProcessNodes)
				require.NotNil(t, p.ActivityTree.UnattributedActivity)
				assert.NotNil(t, findTestEventNodeIn([]*activity_tree.ProcessNode{p.ActivityTree.UnattributedActivity}, eventType, "known"))
				assert.EqualValues(t, 1, countOf(m, eventType, activity_tree.InsertionErrorNoProcessContext, insertionErrorUnattributed))
				assert.EqualValues(t, 1, total(m))
			})
		}
	})

	t.Run("no process context in the container is dropped for an exec", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		event := newTestEventV2(model.ExecEventType, "v1", "known")
		placeholder := model.NewPlaceholderProcessCacheEntry(42, 42, false)
		placeholder.ContainerContext = event.ProcessCacheEntry.ContainerContext
		event.ProcessCacheEntry = placeholder
		event.ProcessContext = &placeholder.ProcessContext
		event.Error = model.ErrNoProcessContext

		_, inserted, _ := m.insertEventIntoProfile(event)

		assert.False(t, inserted)
		assert.EqualValues(t, 1, countOf(m, model.ExecEventType, activity_tree.InsertionErrorNoProcessContext, insertionErrorDropped))
		assert.EqualValues(t, 1, total(m))
	})

	t.Run("broken lineage inside of the container is dropped for an exec", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		event := newTestEventV2(model.ExecEventType, "v1", "known")
		breakLineage(event, true)

		_, inserted, _ := m.insertEventIntoProfile(event)

		assert.False(t, inserted)
		assert.EqualValues(t, 1, countOf(m, model.ExecEventType, activity_tree.InsertionErrorBrokenLineage, insertionErrorDropped))
		assert.EqualValues(t, 1, total(m))
	})

	t.Run("insertion failure unrelated to the error of the event", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		event := newTestEventV2(model.ExecEventType, "v1", "known")
		event.Error = &path.ErrPathResolution{Err: errors.New("dentry not found")}
		event.ProcessCacheEntry.Ancestor = nil

		_, inserted, _ := m.insertEventIntoProfile(event)

		assert.False(t, inserted)
		assert.EqualValues(t, 1, countOf(m, model.ExecEventType, activity_tree.InsertionErrorBrokenLineage, insertionErrorDropped))
		assert.EqualValues(t, 1, total(m))
	})

	t.Run("undecoded full DNS response failing insertion counted as dns", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		event := newTestEventV2(model.FullDNSResponseEventType, "v1", "known")
		event.Error = model.ErrFailedDNSPacketDecoding

		_, inserted, _ := m.insertEventIntoProfile(event)

		assert.False(t, inserted)
		assert.EqualValues(t, 1, countOf(m, model.DNSEventType, activity_tree.InsertionErrorDNSDecoding, insertionErrorDropped))
		assert.EqualValues(t, 1, total(m))
	})

	t.Run("broken lineage inside of the container is kept for a known process", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		execTime := time.Now()
		known := newTestEventV2(model.FileOpenEventType, "v1", "known")
		known.ProcessCacheEntry.Cookie = 42
		known.ProcessCacheEntry.ExecTime = execTime
		_, inserted, _ := m.insertEventIntoProfile(known)
		require.True(t, inserted)

		event := newTestEventV2(model.FileOpenEventType, "v1", "new")
		event.ProcessCacheEntry.Cookie = 42
		event.ProcessCacheEntry.ExecTime = execTime
		breakLineage(event, true)

		p, inserted, _ := m.insertEventIntoProfile(event)

		require.NotNil(t, p)
		assert.True(t, inserted)
		assert.NotNil(t, findTestEventNode(p, model.FileOpenEventType, "new"))
		assert.EqualValues(t, 1, countOf(m, model.FileOpenEventType, activity_tree.InsertionErrorBrokenLineage, insertionErrorKept))
		assert.Zero(t, countOf(m, model.FileOpenEventType, activity_tree.InsertionErrorBrokenLineage, insertionErrorDropped))
	})
}

func TestManagerV2_seedMountsForWorkload(t *testing.T) {
	t.Run("skips seeding when mount event type is disabled", func(t *testing.T) {
		const baseNs = uint32(4026531840)

		m, _ := newInsertionTestManagerV2(t)
		mr, err := mount.NewResolver(nil, nil, mount.ResolverOpts{})
		require.NoError(t, err)
		m.resolvers.MountResolver = mr

		require.NoError(t, mr.Insert(model.Mount{
			MountID:        10,
			NamespaceInode: baseNs,
			Path:           "/",
			RootStr:        "/",
			FSType:         "overlay",
		}))

		ev := newTestEventV2(model.FileOpenEventType, "v1", "known")
		ev.ProcessCacheEntry.Process.MntNS = baseNs

		p, inserted, _ := m.insertEventIntoProfile(ev)
		require.NotNil(t, p)
		require.True(t, inserted)
		assert.Empty(t, p.ActivityTree.Mounts)
	})

	t.Run("seeds cached base and foreign namespaces", func(t *testing.T) {
		const (
			baseNs    = uint32(4026531840)
			foreignNs = uint32(4026531841)
		)

		m, _ := newInsertionTestManagerV2(t)
		m.config.RuntimeSecurity.SecurityProfileV2EventTypes = append(m.config.RuntimeSecurity.SecurityProfileV2EventTypes, model.FileMountEventType)
		mr, err := mount.NewResolver(nil, nil, mount.ResolverOpts{})
		require.NoError(t, err)
		m.resolvers.MountResolver = mr

		require.NoError(t, mr.Insert(model.Mount{
			MountID:        10,
			NamespaceInode: baseNs,
			Path:           "/",
			RootStr:        "/",
			FSType:         "overlay",
		}))
		require.NoError(t, mr.Insert(model.Mount{
			MountID:        20,
			NamespaceInode: foreignNs,
			Path:           "/host-etc",
			RootStr:        "/etc",
			FSType:         "ext4",
		}))

		ev := newTestEventV2(model.FileOpenEventType, "v1", "known")
		rootEntry := ev.ProcessCacheEntry
		rootEntry.Process.MntNS = baseNs

		childEntry := model.NewPlaceholderProcessCacheEntry(43, 43, false)
		childEntry.ContainerContext = rootEntry.ContainerContext
		childEntry.FileEvent = rootEntry.FileEvent
		childEntry.Process.MntNS = foreignNs
		childEntry.Ancestor = rootEntry
		ev.ProcessCacheEntry = childEntry
		ev.ProcessContext = &childEntry.ProcessContext

		p, inserted, _ := m.insertEventIntoProfile(ev)
		require.NotNil(t, p)
		require.True(t, inserted)

		tagID := p.ActivityTree.GetImageTagID("v1")
		require.NotZero(t, tagID)

		mountsByPath := make(map[string]*activity_tree.MountNode, len(p.ActivityTree.Mounts))
		for _, mn := range p.ActivityTree.Mounts {
			mountsByPath[mn.MountPoint] = mn
		}

		require.Contains(t, mountsByPath, "/")
		assert.True(t, mountsByPath["/"].InBaseNamespace,
			"pre-existing mounts from the root process namespace must be seeded with base_namespace=true")
		assert.True(t, mountsByPath["/"].HasImageTag(tagID))

		require.Contains(t, mountsByPath, "/host-etc")
		assert.False(t, mountsByPath["/host-etc"].InBaseNamespace,
			"pre-existing mounts from a foreign namespace entered via setns must be seeded with base_namespace=false")
		assert.True(t, mountsByPath["/host-etc"].HasImageTag(tagID))
	})

	t.Run("syncs uncached cloned mount namespace from procfs on exec event", func(t *testing.T) {
		var st unix.Stat_t
		require.NoError(t, unix.Stat("/proc/self/ns/mnt", &st))
		clonedNs := uint32(st.Ino)
		require.NotZero(t, clonedNs)
		baseNs := clonedNs ^ 1

		m, _ := newInsertionTestManagerV2(t)
		m.config.RuntimeSecurity.SecurityProfileV2EventTypes = append(m.config.RuntimeSecurity.SecurityProfileV2EventTypes, model.FileMountEventType)
		mr, err := mount.NewResolver(nil, nil, mount.ResolverOpts{UseProcFS: true})
		require.NoError(t, err)
		m.resolvers.MountResolver = mr

		require.NoError(t, mr.Insert(model.Mount{
			MountID:        1,
			NamespaceInode: baseNs,
			Path:           "/container-base",
			RootStr:        "/",
			FSType:         "overlay",
		}))

		ev := newTestEventV2(model.ExecEventType, "v1", "known")
		rootEntry := ev.ProcessCacheEntry
		rootEntry.Process.MntNS = baseNs

		selfPid := uint32(os.Getpid())
		childEntry := model.NewPlaceholderProcessCacheEntry(selfPid, selfPid, false)
		childEntry.ContainerContext = rootEntry.ContainerContext
		childEntry.FileEvent = rootEntry.FileEvent
		childEntry.Process.MntNS = clonedNs
		childEntry.Ancestor = rootEntry
		ev.ProcessCacheEntry = childEntry
		ev.ProcessContext = &childEntry.ProcessContext

		p, inserted, _ := m.insertEventIntoProfile(ev)
		require.NotNil(t, p)
		require.True(t, inserted)

		var foundBase, foundSyncedCloned bool
		for _, mn := range p.ActivityTree.Mounts {
			if mn.MountPoint == "/container-base" && mn.InBaseNamespace {
				foundBase = true
			}
			if mn.MountPoint == "/proc" && !mn.InBaseNamespace {
				foundSyncedCloned = true
			}
		}
		assert.True(t, foundBase, "base namespace mount should be seeded with base_namespace=true")
		assert.True(t, foundSyncedCloned, "uncached cloned namespace should be synced from /proc/<pid>/mountinfo on exec and seeded with base_namespace=false")
	})

	t.Run("retries foreign namespace seed after failed sync and keeps live mount event as runtime", func(t *testing.T) {
		var st unix.Stat_t
		require.NoError(t, unix.Stat("/proc/self/ns/mnt", &st))
		clonedNs := uint32(st.Ino)
		require.NotZero(t, clonedNs)
		baseNs := clonedNs ^ 1

		m, _ := newInsertionTestManagerV2(t)
		m.config.RuntimeSecurity.SecurityProfileV2EventTypes = append(m.config.RuntimeSecurity.SecurityProfileV2EventTypes, model.FileMountEventType)
		mr, err := mount.NewResolver(nil, nil, mount.ResolverOpts{UseProcFS: true})
		require.NoError(t, err)
		m.resolvers.MountResolver = mr

		require.NoError(t, mr.Insert(model.Mount{
			MountID:        1,
			NamespaceInode: baseNs,
			Path:           "/container-base",
			RootStr:        "/",
			FSType:         "overlay",
		}))

		// First event in clonedNs uses an exited PID (0xffffffff), so procfs sync fails and yields 0 mounts.
		evDead := newTestEventV2(model.FileOpenEventType, "v1", "known")
		rootEntry := evDead.ProcessCacheEntry
		rootEntry.Process.MntNS = baseNs

		deadChild := model.NewPlaceholderProcessCacheEntry(0x7fffffff, 0x7fffffff, false)
		deadChild.ContainerContext = rootEntry.ContainerContext
		deadChild.FileEvent = rootEntry.FileEvent
		deadChild.Process.MntNS = clonedNs
		deadChild.Ancestor = rootEntry
		evDead.ProcessCacheEntry = deadChild
		evDead.ProcessContext = &deadChild.ProcessContext

		p, inserted, _ := m.insertEventIntoProfile(evDead)
		require.NotNil(t, p)
		require.True(t, inserted)

		// Next event is a live FileMountEventType from a live PID in clonedNs whose mount was already inserted into MountResolver.
		liveMount := model.Mount{
			MountID:        99999,
			NamespaceInode: clonedNs,
			Path:           "/mnt/live-mount",
			RootStr:        "/",
			FSType:         "tmpfs",
			Origin:         model.MountOriginEvent,
		}
		require.NoError(t, mr.Insert(liveMount))

		selfPid := uint32(os.Getpid())
		evMount := newTestEventV2(model.FileMountEventType, "v1", "known")
		evMount.Mount.Mount = liveMount
		liveChild := model.NewPlaceholderProcessCacheEntry(selfPid, selfPid, false)
		liveChild.ContainerContext = rootEntry.ContainerContext
		liveChild.FileEvent = rootEntry.FileEvent
		liveChild.Process.MntNS = clonedNs
		liveChild.Ancestor = rootEntry
		evMount.ProcessCacheEntry = liveChild
		evMount.ProcessContext = &liveChild.ProcessContext

		p, inserted, _ = m.insertEventIntoProfile(evMount)
		require.NotNil(t, p)
		assert.True(t, inserted, "live mount event must not be pre-inserted as Snapshot during seeding")

		var foundProcSnapshot, foundLiveRuntime bool
		for _, mn := range p.ActivityTree.Mounts {
			if mn.MountPoint == "/proc" && !mn.InBaseNamespace && mn.GenerationType == activity_tree.Snapshot {
				foundProcSnapshot = true
			}
			if mn.MountPoint == "/mnt/live-mount" && !mn.InBaseNamespace && mn.GenerationType == activity_tree.Runtime {
				foundLiveRuntime = true
			}
		}
		assert.True(t, foundProcSnapshot, "pre-existing mounts in clonedNs must be synced and seeded as Snapshot")
		assert.True(t, foundLiveRuntime, "triggering live mount event must be inserted as Runtime")
	})
}

func TestManagerV2_seedMountsForWorkload_maxSize(t *testing.T) {
	const (
		baseNs     = uint32(4026531840)
		foreignNs  = uint32(4026531841)
		mountCount = 50
	)

	// newSeedingTest returns a profile and workload ready to be seeded with mountCount mounts in the base
	// namespace, plus mountCount mounts in a foreign namespace entered by the event's process if withForeign is set.
	newSeedingTest := func(t *testing.T, maxSize int, withForeign bool) (*ManagerV2, *profile.Profile, *tags.Workload, *model.Event) {
		t.Helper()

		m, _ := newInsertionTestManagerV2(t)
		m.config.RuntimeSecurity.SecurityProfileV2EventTypes = append(m.config.RuntimeSecurity.SecurityProfileV2EventTypes, model.FileMountEventType)
		m.config.RuntimeSecurity.SecurityProfileV2MaxDumpSize = func() int { return maxSize }
		mr, err := mount.NewResolver(nil, nil, mount.ResolverOpts{})
		require.NoError(t, err)
		m.resolvers.MountResolver = mr

		for i := range mountCount {
			require.NoError(t, mr.Insert(model.Mount{
				MountID:        uint32(100 + i),
				NamespaceInode: baseNs,
				Path:           fmt.Sprintf("/base/m%02d", i),
				RootStr:        "/",
				FSType:         "overlay",
			}))
			require.NoError(t, mr.Insert(model.Mount{
				MountID:        uint32(200 + i),
				NamespaceInode: foreignNs,
				Path:           fmt.Sprintf("/frgn/m%02d", i),
				RootStr:        "/",
				FSType:         "overlay",
			}))
		}

		ev := newTestEventV2(model.FileOpenEventType, "v1", "known")
		rootEntry := ev.ProcessCacheEntry
		rootEntry.Process.MntNS = baseNs
		if withForeign {
			childEntry := model.NewPlaceholderProcessCacheEntry(43, 43, false)
			childEntry.ContainerContext = rootEntry.ContainerContext
			childEntry.FileEvent = rootEntry.FileEvent
			childEntry.Process.MntNS = foreignNs
			childEntry.Ancestor = rootEntry
			ev.ProcessCacheEntry = childEntry
			ev.ProcessContext = &childEntry.ProcessContext
		}

		selector, err := m.buildWorkloadSelector(ev)
		require.NoError(t, err)
		workload := m.getOrCreateWorkload(ev, selector, getWorkloadIDFromEvent(ev))
		require.NotNil(t, workload)
		p, err := m.getOrCreateProfile(selector, ev, workload)
		require.NoError(t, err)
		return m, p, workload, ev
	}

	// fullBaseSize is the profile size once every base namespace mount is seeded
	refManager, ref, refWorkload, refEv := newSeedingTest(t, 1<<30, false)
	refManager.seedMountsForWorkload(ref, refWorkload, refEv, wpEventImageTag(refEv))
	require.Len(t, ref.ActivityTree.Mounts, mountCount)
	fullBaseSize := ref.ComputeHeapSize()

	t.Run("base namespace seeding stops at the max size and the profile is disabled", func(t *testing.T) {
		maxSize := int(fullBaseSize / 2)
		m, p, workload, ev := newSeedingTest(t, maxSize, false)

		m.seedMountsForWorkload(p, workload, ev, wpEventImageTag(ev))
		assert.Greater(t, len(p.ActivityTree.Mounts), 1)
		assert.Less(t, len(p.ActivityTree.Mounts), mountCount, "seeding should stop once the profile reaches the max size")
		assert.GreaterOrEqual(t, p.ComputeHeapSize(), int64(maxSize))

		got, inserted, _ := m.insertEventIntoProfile(ev)
		assert.Nil(t, got)
		assert.False(t, inserted)
		assert.False(t, p.IsEnabled())
		assert.True(t, p.ActivityTree.IsEmpty(), "a disabled profile drops its activity tree")
		assert.Empty(t, p.ActivityTree.Mounts)
		assert.Zero(t, p.ComputeHeapSize())
		assert.Positive(t, m.eventFiltering[eventFilteringEntry{model.FileOpenEventType, model.ProfileAtMaxSize, NA}].Load())
	})

	t.Run("foreign namespace is not seeded once the base namespace reached the max size", func(t *testing.T) {
		m, p, workload, ev := newSeedingTest(t, int(fullBaseSize), true)

		m.seedMountsForWorkload(p, workload, ev, wpEventImageTag(ev))
		assert.Len(t, p.ActivityTree.Mounts, mountCount)
		for _, mn := range p.ActivityTree.Mounts {
			assert.True(t, mn.InBaseNamespace, "no foreign namespace mount should be seeded past the max size: %s", mn.MountPoint)
		}

		got, inserted, _ := m.insertEventIntoProfile(ev)
		assert.Nil(t, got)
		assert.False(t, inserted)
		assert.False(t, p.IsEnabled())
		assert.True(t, p.ActivityTree.IsEmpty(), "a disabled profile drops its activity tree")
		assert.Zero(t, p.ComputeHeapSize())
	})
}

type subscribableFakeTagger struct {
	tags map[types.EntityID][]string
	ch   chan []types.EntityEvent
}

type fakeSubscription struct {
	ch chan []types.EntityEvent
}

func (s *fakeSubscription) EventsChan() chan []types.EntityEvent { return s.ch }
func (s *fakeSubscription) ID() string                           { return "test" }
func (s *fakeSubscription) Unsubscribe()                         {}

func (f *subscribableFakeTagger) Tag(id types.EntityID, _ types.TagCardinality) ([]string, error) {
	return f.tags[id], nil
}

func (f *subscribableFakeTagger) GlobalTags(types.TagCardinality) ([]string, error) {
	return nil, nil
}

func (f *subscribableFakeTagger) Subscribe(_ string, _ *types.Filter) (types.Subscription, error) {
	return &fakeSubscription{ch: f.ch}, nil
}

func TestManagerV2_SubscriptionDrainsShortLivedContainerPendingEvents(t *testing.T) {
	m, anomalies := newInsertionTestManagerV2(t)
	m.config.RuntimeSecurity.RuntimeEnabled = true

	tagger := &subscribableFakeTagger{
		tags: make(map[types.EntityID][]string),
		ch:   make(chan []types.EntityEvent, 4),
	}
	m.resolvers.TagsResolver = tags.NewResolver(0, tagger, m.resolvers.CGroupResolver, nil)

	nopTriggered := make(chan struct{}, 4)
	var failFirstNop atomic.Bool
	failFirstNop.Store(true)
	m.triggerNopEvent = func() error {
		nopTriggered <- struct{}{}
		if failFirstNop.CompareAndSwap(true, false) {
			return assert.AnError
		}
		return nil
	}

	ctx := t.Context()
	require.NoError(t, m.resolvers.TagsResolver.SubscribeContainerTags(ctx, "security-profile-v2", m.onTagsUpdated))

	ev := newTestEventV2(model.ExecEventType, "v1", "known")
	ev.ProcessContext.Process.ContainerContext.Tags = nil
	m.ProcessEvent(ev)

	require.Equal(t, uint64(1), m.queueSize.Load())
	require.Equal(t, uint64(1), m.pendingProfiles.Load())
	assert.Empty(t, m.profiles)

	containerEntityID := types.NewEntityID(types.ContainerID, testContainerID)
	imageEntityID := types.NewEntityID(types.ContainerImageMetadata, "sha256:testimage")

	tagger.tags[containerEntityID] = []string{"image_name:" + testImageName, "image_id:sha256:testimage"}
	tagger.ch <- []types.EntityEvent{{
		EventType: types.EventTypeAdded,
		Entity:    types.Entity{ID: containerEntityID},
	}}

	waitForNop := func() {
		t.Helper()
		select {
		case <-nopTriggered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for nop wakeup")
		}
	}

	waitForNop()
	tagger.ch <- []types.EntityEvent{{
		EventType: types.EventTypeModified,
		Entity:    types.Entity{ID: containerEntityID},
	}}
	waitForNop()
	m.DrainPendingEvents()
	require.Equal(t, uint64(1), m.queueSize.Load(), "events must remain queued until image_tag is available")

	m.nopWakeupPending.Store(true)
	m.DrainPendingEvents()
	assert.False(t, m.nopWakeupPending.Load())

	cgce := m.resolvers.CGroupResolver.GetCacheEntryContainerID(containerutils.ContainerID(testContainerID))
	require.NotNil(t, cgce)
	m.resolvers.CGroupResolver.Delete(cgce.GetCGroupInode())
	m.onCGroupDeleted(cgce)

	tagger.tags[imageEntityID] = []string{"image_tag:v1"}
	tagger.ch <- []types.EntityEvent{{
		EventType: types.EventTypeAdded,
		Entity:    types.Entity{ID: imageEntityID},
	}}

	waitForNop()
	m.DrainPendingEvents()

	require.Equal(t, uint64(0), m.queueSize.Load())
	require.Equal(t, uint64(0), m.pendingProfiles.Load())
	assert.Empty(t, m.resolvedCgroups)

	p := m.profiles[testSelector]
	require.NotNil(t, p)
	assert.Empty(t, p.Instances)
	assert.Contains(t, m.pendingProfileRemovals, testSelector)
	assert.NotNil(t, findTestEventNode(p, model.ExecEventType, "known"))
	require.Len(t, *anomalies, 1)
	assert.Equal(t, p.Metadata.Name, (*anomalies)[0].SecurityProfileContext.Name)
	assert.Contains(t, (*anomalies)[0].SecurityProfileContext.Tags, "image_tag:v1")
}

type lateFirstLookupTagger struct {
	calls int
	tags  []string
}

func (f *lateFirstLookupTagger) Tag(types.EntityID, types.TagCardinality) ([]string, error) {
	f.calls++
	if f.calls == 1 {
		return nil, nil
	}
	return f.tags, nil
}

func (f *lateFirstLookupTagger) GlobalTags(types.TagCardinality) ([]string, error) {
	return nil, nil
}

func TestManagerV2_ProcessEventDrainsWhenTagsResolveDuringInitialQueue(t *testing.T) {
	m, _ := newInsertionTestManagerV2(t)
	m.config.RuntimeSecurity.RuntimeEnabled = true

	tagger := &lateFirstLookupTagger{
		tags: []string{"image_name:" + testImageName, "image_tag:v1"},
	}
	m.resolvers.TagsResolver = tags.NewResolver(0, tagger, m.resolvers.CGroupResolver, nil)

	ev := newTestEventV2(model.ExecEventType, "v1", "known")
	ev.ProcessContext.Process.ContainerContext.Tags = nil
	m.ProcessEvent(ev)

	assert.Equal(t, uint64(0), m.queueSize.Load())
	assert.Equal(t, uint64(0), m.pendingProfiles.Load())
	assert.Contains(t, m.resolvedCgroups, ev.ProcessContext.Process.CGroup.CGroupID)
	p := m.profiles[testSelector]
	require.NotNil(t, p)
	assert.NotNil(t, findTestEventNode(p, model.ExecEventType, "known"))
}

type fakeActivityDumpHandler struct {
	err       error
	persisted int
}

func (f *fakeActivityDumpHandler) HandleActivityDump(_ string, _ string, _ []byte, _ []byte) error {
	if f.err != nil {
		return f.err
	}
	f.persisted++
	return nil
}

func TestManagerV2_ActivityDumpCLI(t *testing.T) {
	t.Run("list and stop by container ID, cgroup ID, and name", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		dir := t.TempDir()
		localStorage, err := storage.NewDirectory(dir, 100)
		require.NoError(t, err)
		m.localStorage = localStorage
		m.config.RuntimeSecurity.ActivityDumpCgroupDumpTimeout = 30 * time.Minute
		m.configuredStorageRequests = perFormatStorageRequests([]config.StorageRequest{
			config.NewStorageRequest(config.LocalStorage, config.Profile, false, dir),
			config.NewStorageRequest(config.LocalStorage, config.JSON, false, dir),
		})

		secondContainerID := "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
		secondCGroupID := "/docker/" + secondContainerID
		secondEntry := m.resolvers.CGroupResolver.Add(model.CGroupContext{
			CGroupID:      containerutils.CGroupID(secondCGroupID),
			CGroupPathKey: model.PathKey{Inode: 4243, MountID: 1},
		})
		require.NotNil(t, secondEntry)

		p, inserted, _ := m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "known"))
		require.True(t, inserted)
		require.NotNil(t, p)

		secondEvent := newTestEventV2(model.ExecEventType, "v1", "new")
		secondEvent.ProcessCacheEntry.ContainerContext.ContainerID = containerutils.ContainerID(secondContainerID)
		_, inserted, _ = m.insertEventIntoProfile(secondEvent)
		require.True(t, inserted)

		listMsg, err := m.ListActivityDumps(&api.ActivityDumpListParams{})
		require.NoError(t, err)
		require.Len(t, listMsg.GetDumps(), 1)
		assert.Equal(t, p.Metadata.Name, listMsg.GetDumps()[0].GetMetadata().GetName())
		assert.Equal(t, secondContainerID, listMsg.GetDumps()[0].GetMetadata().GetContainerID())

		for _, stopParams := range []*api.ActivityDumpStopParams{
			{ContainerID: testContainerID},
			{ContainerID: secondContainerID},
			{CGroupID: "/docker/" + testContainerID},
			{CGroupID: secondCGroupID},
			{Name: p.Metadata.Name},
		} {
			stopMsg, err := m.StopActivityDump(stopParams)
			require.NoError(t, err)
			assert.Empty(t, stopMsg.GetError())
		}
		assert.False(t, p.HasAlreadyBeenSent(), "on-demand stop flush must not open the anomaly reporting window")

		m.onCGroupDeleted(secondEntry)
		listMsg, err = m.ListActivityDumps(&api.ActivityDumpListParams{})
		require.NoError(t, err)
		require.Len(t, listMsg.GetDumps(), 1)
		assert.Equal(t, testContainerID, listMsg.GetDumps()[0].GetMetadata().GetContainerID())

		_, err = m.StopActivityDump(&api.ActivityDumpStopParams{ContainerID: secondContainerID})
		require.Error(t, err, "exited container must not match while another container of the image is active")

		firstEntry := m.resolvers.CGroupResolver.GetCacheEntryContainerID(containerutils.ContainerID(testContainerID))
		require.NotNil(t, firstEntry)
		m.onCGroupDeleted(firstEntry)
		stopMsg, err := m.StopActivityDump(&api.ActivityDumpStopParams{ContainerID: testContainerID})
		require.NoError(t, err, "last exited container must still match during the cleanup grace window")
		assert.Empty(t, stopMsg.GetError())

		profilePath := filepath.Join(dir, p.Metadata.Name+"."+config.Profile.String())
		jsonPath := filepath.Join(dir, p.Metadata.Name+"."+config.JSON.String())
		_, err = os.Stat(profilePath)
		require.NoError(t, err)
		_, err = os.Stat(jsonPath)
		require.NoError(t, err)
	})

	t.Run("validation, disabled manager, and partial storage errors", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		p, inserted, _ := m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "known"))
		require.True(t, inserted)
		require.NotNil(t, p)

		stopMsg, err := m.StopActivityDump(&api.ActivityDumpStopParams{})
		require.Error(t, err)
		assert.Contains(t, stopMsg.GetError(), "you must specify one selector")

		stopMsg, err = m.StopActivityDump(&api.ActivityDumpStopParams{ContainerID: "missing"})
		require.Error(t, err)
		assert.Contains(t, stopMsg.GetError(), "missing")

		brokenDir := filepath.Join(t.TempDir(), "profiles")
		localStorage, err := storage.NewDirectory(brokenDir, 100)
		require.NoError(t, err)
		require.NoError(t, os.Remove(brokenDir))
		require.NoError(t, os.WriteFile(brokenDir, []byte("not-a-dir"), 0600))

		remoteHandler := &fakeActivityDumpHandler{err: errors.New("remote down")}
		remoteStorage, err := storage.NewActivityDumpRemoteStorageForwarder(remoteHandler)
		require.NoError(t, err)

		m.localStorage = localStorage
		m.remoteStorage = remoteStorage
		m.configuredStorageRequests = perFormatStorageRequests([]config.StorageRequest{
			config.NewStorageRequest(config.LocalStorage, config.JSON, false, brokenDir),
			config.NewStorageRequest(config.RemoteStorage, config.Profile, true, ""),
		})

		require.Error(t, m.persistProfile(p))
		assert.False(t, p.HasAlreadyBeenSent(), "profile must not be marked sent when all storage backends fail")

		remoteHandler.err = nil
		stopMsg, err = m.StopActivityDump(&api.ActivityDumpStopParams{Name: p.Metadata.Name})
		require.Error(t, err)
		assert.NotEmpty(t, stopMsg.GetError())
		assert.Equal(t, 1, remoteHandler.persisted, "remote storage must still be attempted when local storage fails")
		assert.False(t, p.HasAlreadyBeenSent(), "on-demand stop must not mark profile as sent")

		require.Error(t, m.persistProfile(p))
		assert.Equal(t, 2, remoteHandler.persisted)
		assert.True(t, p.HasAlreadyBeenSent(), "periodic persist marks profile sent when at least one backend succeeds")

		m.config.RuntimeSecurity.SecurityProfileV2Enabled = false
		_, err = m.ListActivityDumps(&api.ActivityDumpListParams{})
		assert.ErrorIs(t, err, ErrSecurityProfileManagerDisabled)
		_, err = m.StopActivityDump(&api.ActivityDumpStopParams{Name: p.Metadata.Name})
		assert.ErrorIs(t, err, ErrSecurityProfileManagerDisabled)
	})

	t.Run("shutdown flushes local storage without remote upload", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		m.config.RuntimeSecurity.ActivityDumpCgroupDumpTimeout = 30 * time.Minute
		dir := t.TempDir()
		localStorage, err := storage.NewDirectory(dir, 100)
		require.NoError(t, err)
		remoteHandler := &fakeActivityDumpHandler{}
		remoteStorage, err := storage.NewActivityDumpRemoteStorageForwarder(remoteHandler)
		require.NoError(t, err)

		m.localStorage = localStorage
		m.remoteStorage = remoteStorage
		m.configuredStorageRequests = perFormatStorageRequests([]config.StorageRequest{
			config.NewStorageRequest(config.LocalStorage, config.Profile, false, dir),
			config.NewStorageRequest(config.RemoteStorage, config.Profile, true, ""),
		})

		p, inserted, _ := m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "known"))
		require.True(t, inserted)
		require.NotNil(t, p)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		m.Start(ctx)

		_, err = os.Stat(filepath.Join(dir, p.Metadata.Name+"."+config.Profile.String()))
		require.NoError(t, err)
		assert.Equal(t, 0, remoteHandler.persisted)
		assert.False(t, p.HasAlreadyBeenSent())
	})

	t.Run("concurrent insert, list, and stop", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		dir := t.TempDir()
		localStorage, err := storage.NewDirectory(dir, 100)
		require.NoError(t, err)
		m.localStorage = localStorage
		m.configuredStorageRequests = perFormatStorageRequests([]config.StorageRequest{
			config.NewStorageRequest(config.LocalStorage, config.Profile, false, dir),
		})

		secondContainerID := "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
		require.NotNil(t, m.resolvers.CGroupResolver.Add(model.CGroupContext{
			CGroupID:      containerutils.CGroupID("/docker/" + secondContainerID),
			CGroupPathKey: model.PathKey{Inode: 4244, MountID: 1},
		}))

		p, inserted, _ := m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "known"))
		require.True(t, inserted)
		require.NotNil(t, p)

		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			for i := range 20 {
				ev := newTestEventV2(model.ExecEventType, "v1", "known")
				if i%2 == 1 {
					ev.ProcessCacheEntry.ContainerContext.ContainerID = containerutils.ContainerID(secondContainerID)
				}
				m.insertEventIntoProfile(ev)
			}
		}()
		go func() {
			defer wg.Done()
			for range 20 {
				_, err := m.ListActivityDumps(&api.ActivityDumpListParams{})
				assert.NoError(t, err)
			}
		}()
		go func() {
			defer wg.Done()
			for range 10 {
				_, err := m.StopActivityDump(&api.ActivityDumpStopParams{ContainerID: testContainerID})
				assert.NoError(t, err)
			}
		}()
		wg.Wait()
	})
}
func TestManagerV2_cooldownExpiryHeap(t *testing.T) {
	const cooldown = time.Minute
	t0 := time.Now()

	newManager := func(t *testing.T) (*ManagerV2, *lru.Cache[uint64, sampleCookieEntry]) {
		t.Helper()
		m, cookieMap := newTestManagerV2(t)
		m.config = &config.Config{
			RuntimeSecurity: &config.RuntimeSecurityConfig{
				AnomalyDetectionEventCooldown: cooldown,
			},
		}
		m.sampleMaps = map[model.EventType]*ebpf.Map{
			model.FileOpenEventType: nil,
		}
		m.cooldownExpiries = make(map[*activity_tree.NodeBase]map[string]*cooldownExpiry)
		return m, cookieMap
	}

	newNode := func(sentAt time.Time, cookie uint64, cookieMap *lru.Cache[uint64, sampleCookieEntry]) *activity_tree.NodeBase {
		nb := activity_tree.NewNodeBase()
		nb.RecordAnomalySent(sentAt)
		cookieMap.Add(cookie, sampleCookieEntry{eventNodeBase: &nb})
		return &nb
	}

	t.Run("pops expired nodes in order and updates rescheduled nodes", func(t *testing.T) {
		m, cookieMap := newManager(t)
		n1 := newNode(t0.Add(10*time.Second), 1, cookieMap)
		n2 := newNode(t0, 2, cookieMap)
		n3 := newNode(t0.Add(20*time.Second), 3, cookieMap)

		m.scheduleCooldownExpiry(model.FileOpenEventType, "", 0, []*activity_tree.NodeBase{n1, n2, n3}, t0)
		require.Len(t, m.cooldownExpiryHeap, 3)

		// Reschedule n2 after n3
		n2.RecordAnomalySent(t0.Add(30 * time.Second))
		m.scheduleCooldownExpiry(model.FileOpenEventType, "", 0, []*activity_tree.NodeBase{n2}, t0.Add(30*time.Second))
		require.Len(t, m.cooldownExpiryHeap, 3)
		assert.Same(t, n1, m.cooldownExpiryHeap[0].node)

		// Before any expiry: nothing is popped
		m.expireCooldowns(t0.Add(cooldown + 5*time.Second))
		assert.Len(t, m.cooldownExpiryHeap, 3)
		assert.True(t, cookieMap.Contains(1))

		// n1 expires first
		m.expireCooldowns(t0.Add(cooldown + 15*time.Second))
		assert.Len(t, m.cooldownExpiryHeap, 2)
		assert.False(t, cookieMap.Contains(1))
		assert.True(t, cookieMap.Contains(2))
		assert.True(t, cookieMap.Contains(3))

		// n3 expires before the rescheduled n2
		m.expireCooldowns(t0.Add(cooldown + 25*time.Second))
		assert.Len(t, m.cooldownExpiryHeap, 1)
		assert.False(t, cookieMap.Contains(3))
		assert.True(t, cookieMap.Contains(2))

		// Rescheduled n2 expires last
		m.expireCooldowns(t0.Add(cooldown + 35*time.Second))
		assert.Empty(t, m.cooldownExpiryHeap)
		assert.Empty(t, m.cooldownExpiries)
		assert.False(t, cookieMap.Contains(2))
	})

	t.Run("retargets folded nodes in the heap", func(t *testing.T) {
		m, cookieMap := newManager(t)
		prof := profile.New()
		from := newNode(t0, 1, cookieMap)
		to := activity_tree.NewNodeBase()
		to.RecordAnomalySent(t0.Add(20 * time.Second))
		other := newNode(t0.Add(10*time.Second), 2, cookieMap)
		cookieMap.Add(1, sampleCookieEntry{profile: prof, eventNodeBase: from})

		m.scheduleCooldownExpiry(model.FileOpenEventType, "", 0, []*activity_tree.NodeBase{from, other}, t0)
		m.retargetSampleCookies(prof, map[*activity_tree.NodeBase]*activity_tree.NodeBase{from: &to})

		_, tracked := m.cooldownExpiries[from]
		assert.False(t, tracked)
		assert.Contains(t, m.cooldownExpiries[&to], "")
		require.Len(t, m.cooldownExpiryHeap, 2)
		assert.Same(t, other, m.cooldownExpiryHeap[0].node)
	})

	t.Run("retargets every image tag of a folded node", func(t *testing.T) {
		m, cookieMap := newManager(t)
		prof := profile.New()
		require.Equal(t, uint64(1), prof.ActivityTree.GetOrInsertImageTag("v1"))
		require.Equal(t, uint64(2), prof.ActivityTree.GetOrInsertImageTag("v2"))
		from := activity_tree.NewNodeBase()
		from.AppendImageTagID(1, t0)
		from.AppendImageTagID(2, t0)
		from.RecordAnomalySentForImageTag(1, t0)
		from.RecordAnomalySentForImageTag(2, t0.Add(10*time.Second))
		to := activity_tree.NewNodeBase()
		to.AppendImageTagID(1, t0)
		to.AppendImageTagID(2, t0)
		to.RecordAnomalySentForImageTag(1, t0)
		to.RecordAnomalySentForImageTag(2, t0.Add(10*time.Second))
		other := newNode(t0, 3, cookieMap)

		m.scheduleCooldownExpiry(model.FileOpenEventType, "v1", 1, []*activity_tree.NodeBase{&from}, t0)
		m.scheduleCooldownExpiry(model.FileOpenEventType, "v2", 2, []*activity_tree.NodeBase{&from}, t0)
		m.scheduleCooldownExpiry(model.FileOpenEventType, "", 0, []*activity_tree.NodeBase{other}, t0)
		require.Len(t, m.cooldownExpiries[&from], 2)

		m.retargetCooldownExpiries(prof, map[*activity_tree.NodeBase]*activity_tree.NodeBase{&from: &to})

		_, tracked := m.cooldownExpiries[&from]
		assert.False(t, tracked, "the folded node leaves the expiries")
		assert.Len(t, m.cooldownExpiries[&to], 2, "both image tags move to the absorbing node")
		assert.Contains(t, m.cooldownExpiries[other], "", "the expiry of another node is untouched")
		assert.Len(t, m.cooldownExpiryHeap, 3)
	})
}

// wpEventImageTag returns the image tag of an event, with the latest fallback.
func wpEventImageTag(event *model.Event) string {
	imageTag, _ := eventImageTag(event)
	return imageTag
}

func TestManagerV2_WorkloadProfileNodesEvicted(t *testing.T) {
	// A process node holding the given image tags, last seen at the given time.
	addNode := func(p *profile.Profile, seen time.Time, imageTags ...string) {
		pn := &activity_tree.ProcessNode{NodeBase: activity_tree.NewNodeBase()}
		pn.Process.FileEvent.PathnameStr = "/bin/app"
		for _, tag := range imageTags {
			pn.AppendImageTagID(p.ActivityTree.GetOrInsertImageTag(tag), seen)
		}
		p.ActivityTree.ProcessNodes = append(p.ActivityTree.ProcessNodes, pn)
	}

	t.Run("timeout counts (node, tag) entries", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		recorder := &gaugeRecorder{values: map[string][]float64{}, tags: map[string][][]string{}}
		m.statsdClient = recorder
		m.config.RuntimeSecurity.SecurityProfileNodeEvictionTimeout = time.Hour
		m.evictionRuns = atomic.NewUint64(0)

		selector := cgroupModel.WorkloadSelector{Image: "gcr.io/org/app", Tag: "*"}
		p := profile.New(profile.WithWorkloadSelector(selector))
		// one node holding two image tags, both last seen two hours ago: one entry per workload profile
		addNode(p, time.Now().Add(-2*time.Hour), "v1", "v2")
		m.profiles[selector] = p

		m.evictUnusedNodes()

		assert.Equal(t, []float64{1, 1}, recorder.values[metrics.MetricWorkloadProfileNodesEvicted])
		assert.ElementsMatch(t, [][]string{{
			"profile_image_name:gcr.io/org/app",
			"profile_image_tag:v1",
			"reason:timeout",
		}, {
			"profile_image_name:gcr.io/org/app",
			"profile_image_tag:v2",
			"reason:timeout",
		}}, recorder.tags[metrics.MetricWorkloadProfileNodesEvicted])
	})

	t.Run("too_many_tags counts evicted tag entries", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		recorder := &gaugeRecorder{values: map[string][]float64{}, tags: map[string][][]string{}}
		m.statsdClient = recorder
		m.config.RuntimeSecurity.SecurityProfileMaxImageTags = 2

		selector := cgroupModel.WorkloadSelector{Image: "gcr.io/org/app", Tag: "*"}
		p := profile.New(profile.WithWorkloadSelector(selector))
		p.PrepareNewVersion("v1", nil, 2, 1)
		p.PrepareNewVersion("v2", nil, 2, 2)
		// one node holding both tags: v1 is the least recently seen version, so its one entry is evicted
		addNode(p, time.Now(), "v1", "v2")

		m.ensureVersionContext(p, selector, "v3", nil)

		assert.Equal(t, []float64{1}, recorder.values[metrics.MetricWorkloadProfileNodesEvicted])
		assert.Equal(t, [][]string{{
			"profile_image_name:gcr.io/org/app",
			"profile_image_tag:v1",
			"reason:too_many_tags",
		}}, recorder.tags[metrics.MetricWorkloadProfileNodesEvicted])
		// the workload profile of v1 leaves, the one of v3 arrives
		assert.Equal(t, [][]string{{
			"profile_image_name:gcr.io/org/app",
			"profile_image_tag:v1",
			"reason:max_image_tags",
			"status:enabled",
		}}, recorder.tags[metrics.MetricWorkloadProfileRemoved])
		assert.Equal(t, [][]string{{
			"profile_image_name:gcr.io/org/app",
			"profile_image_tag:v3",
			"source:runtime",
			"status:enabled",
		}}, recorder.tags[metrics.MetricWorkloadProfileCreated])

		recorder.tags = map[string][][]string{}
		m.ensureVersionContext(p, selector, "v3", nil)
		assert.Empty(t, recorder.tags, "a version already tracked is neither created nor evicting again")
	})
}

func TestManagerV2_SendStats_eventsDroppedReasons(t *testing.T) {
	m, _ := newTestManagerV2WithLocalStorage(t)
	recorder := &gaugeRecorder{values: map[string][]float64{}, tags: map[string][][]string{}}
	m.statsdClient = recorder
	m.config = &config.Config{
		RuntimeSecurity: &config.RuntimeSecurityConfig{
			SecurityProfileV2EventTypes:                             []model.EventType{model.FileOpenEventType},
			SecurityProfileV2TagResolutionMaxPendingEventsPerCgroup: 100,
			SecurityProfileV2TagResolutionMaxPendingEvents:          1000,
		},
	}
	m.profilePendingEvents = make(map[containerutils.CGroupID]*pendingProfile)
	m.queueSize = atomic.NewUint64(0)
	m.pendingProfiles = atomic.NewUint64(0)
	m.sampleRefreshReceived = atomic.NewUint64(0)
	m.sampleRefreshHits = atomic.NewUint64(0)
	m.sampleRefreshMisses = atomic.NewUint64(0)
	m.agentOpensSkipped = atomic.NewUint64(0)
	m.tagResolutionEventsDropped = atomic.NewUint64(0)
	m.tagResolutionCgroupsExpired = atomic.NewUint64(0)
	m.tagResolutionCappedCgroup = atomic.NewUint64(0)
	m.tagResolutionCappedTotal = atomic.NewUint64(0)
	m.evictionRuns = atomic.NewUint64(0)
	m.initEventMetrics()

	em := m.eventMetrics[metricSourceRuntime][model.FileOpenEventType]
	t0 := time.Now()
	newEvt := func(cg containerutils.CGroupID, ts time.Time) *model.Event {
		ev := model.NewFakeEvent()
		ev.Type = uint32(model.FileOpenEventType)
		ev.Timestamp = ts
		ev.ProcessContext.Process.CGroup.CGroupID = cg
		return ev
	}

	// stale_timeout: 2 queued + 1 triggering (at +11s) + 1 subsequent (at +12s) = 4
	m.queueEventForTagResolution(newEvt("cg-stale", t0), em)
	m.queueEventForTagResolution(newEvt("cg-stale", t0.Add(time.Second)), em)
	m.queueEventForTagResolution(newEvt("cg-stale", t0.Add(11*time.Second)), em)
	m.queueEventForTagResolution(newEvt("cg-stale", t0.Add(12*time.Second)), em)

	// cgroup_expired: 2 queued, purged at +61s
	m.queueEventForTagResolution(newEvt("cg-expired", t0), em)
	m.queueEventForTagResolution(newEvt("cg-expired", t0.Add(time.Second)), em)
	m.purgeStalePendingEvents(t0.Add(61 * time.Second))

	require.NoError(t, m.SendStats())

	got := map[string]float64{}
	for i, tags := range recorder.tags[metrics.MetricSecurityProfileV2TagResolutionEventsDropped] {
		got[strings.Join(tags, ",")] = recorder.values[metrics.MetricSecurityProfileV2TagResolutionEventsDropped][i]
	}
	assert.Equal(t, map[string]float64{
		"source:runtime,event_type:open,reason:stale_timeout": 4,
		"reason:cgroup_expired":                               2,
	}, got)
}

func TestManagerV2_SendStats_eventsReceivedResolution(t *testing.T) {
	m, _ := newTestManagerV2WithLocalStorage(t)
	recorder := &gaugeRecorder{values: map[string][]float64{}, tags: map[string][][]string{}}
	m.statsdClient = recorder
	m.config = &config.Config{
		RuntimeSecurity: &config.RuntimeSecurityConfig{
			SecurityProfileV2EventTypes: []model.EventType{model.FileOpenEventType},
		},
	}
	m.queueSize = atomic.NewUint64(0)
	m.pendingProfiles = atomic.NewUint64(0)
	m.sampleRefreshReceived = atomic.NewUint64(0)
	m.sampleRefreshHits = atomic.NewUint64(0)
	m.sampleRefreshMisses = atomic.NewUint64(0)
	m.agentOpensSkipped = atomic.NewUint64(0)
	m.tagResolutionEventsDropped = atomic.NewUint64(0)
	m.tagResolutionCgroupsExpired = atomic.NewUint64(0)
	m.tagResolutionCappedCgroup = atomic.NewUint64(0)
	m.tagResolutionCappedTotal = atomic.NewUint64(0)
	m.evictionRuns = atomic.NewUint64(0)
	m.initEventMetrics()

	em := m.eventMetrics[metricSourceRuntime][model.FileOpenEventType]
	em.eventsImmediate.Add(3)
	em.eventsDelayed.Add(2)

	require.NoError(t, m.SendStats())

	got := map[string]float64{}
	for i, tags := range recorder.tags[metrics.MetricSecurityProfileV2EventsReceived] {
		got[strings.Join(tags, ",")] = recorder.values[metrics.MetricSecurityProfileV2EventsReceived][i]
	}
	assert.Equal(t, map[string]float64{
		"source:runtime,event_type:open,resolution:immediate": 3,
		"source:runtime,event_type:open,resolution:delayed":   2,
	}, got)
}

// The workload profile of an image tag is counted once in workload_profile.created when its version is created:
// source:runtime when the first event of the image tag creates it, source:disk for each version of a security profile
// reloaded from the local storage. A version already tracked isn't counted again.
func TestManagerV2_createdWorkloadProfilesMetric(t *testing.T) {
	m, _ := newInsertionTestManagerV2(t)
	recorder := &gaugeRecorder{values: map[string][]float64{}, tags: map[string][][]string{}}
	m.statsdClient = recorder
	metric := metrics.MetricWorkloadProfileCreated
	created := func() []string {
		var got []string
		for _, tags := range recorder.tags[metric] {
			var imageTag, source string
			for _, tag := range tags {
				if v, ok := strings.CutPrefix(tag, "profile_image_tag:"); ok {
					imageTag = v
				}
				if v, ok := strings.CutPrefix(tag, "source:"); ok {
					source = v
				}
			}
			assert.Contains(t, tags, "profile_image_name:"+testImageName)
			got = append(got, imageTag+"/"+source)
		}
		return got
	}

	first := newTestEventV2(model.ExecEventType, "v1", "known")
	first.ProcessCacheEntry.ContainerContext.Tags = append(first.ProcessCacheEntry.ContainerContext.Tags, "short_image:app")
	p, inserted, _ := m.insertEventIntoProfile(first)
	require.True(t, inserted)
	require.NotNil(t, p)
	assert.Equal(t, []string{"v1/runtime"}, created(), "the first event of v1 creates its workload profile")
	assert.Contains(t, recorder.tags[metric][0], "profile_short_image:app", "the short image of the first event is known when its workload profile is created")

	_, _, _ = m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "new"))
	assert.Equal(t, []string{"v1/runtime"}, created(), "a workload profile already tracked isn't counted again")

	_, _, _ = m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v2", "known"))
	assert.Equal(t, []string{"v1/runtime", "v2/runtime"}, created(), "a new image tag of the same image is a new workload profile")

	encoded, err := p.Encode(config.Profile)
	require.NoError(t, err)
	require.NoError(t, m.localStorage.Persist(config.StorageRequest{Format: config.Profile}, p, encoded))
	delete(m.profiles, testSelector)
	recorder.tags = map[string][][]string{}

	reloaded, _, _ := m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "known"))
	require.NotNil(t, reloaded)
	require.NotSame(t, p, reloaded)
	assert.ElementsMatch(t, []string{"v1/disk", "v2/disk"}, created(), "each version reloaded from the local storage is counted as disk")
}

func TestCapabilitiesMonitored(t *testing.T) {
	newManager := func(enabled, hostUserNS bool, eventTypes ...model.EventType) *ManagerV2 {
		return &ManagerV2{config: &config.Config{
			Probe: &pconfig.Config{
				CapabilitiesMonitoringEnabled:           enabled,
				CapabilitiesMonitoringHostUserNSEnabled: hostUserNS,
			},
			RuntimeSecurity: &config.RuntimeSecurityConfig{
				SecurityProfileV2Enabled:    true,
				SecurityProfileV2EventTypes: eventTypes,
			},
		}}
	}

	assert.True(t, newManager(true, true, model.CapabilitiesEventType).capabilitiesMonitored())
	assert.False(t, newManager(false, true, model.CapabilitiesEventType).capabilitiesMonitored(), "monitoring disabled or unsupported")
	assert.False(t, newManager(true, false, model.CapabilitiesEventType).capabilitiesMonitored(), "capable or netlink_capable can't be hooked")
	assert.False(t, newManager(true, true, model.ExecEventType).capabilitiesMonitored(), "capabilities not profiled")
	assert.False(t, (&ManagerV2{}).capabilitiesMonitored(), "no config")
}

func TestManagerV2_ConcurrentTagsAccessNoRace(t *testing.T) {
	m, _ := newInsertionTestManagerV2(t)
	var anomalyMu sync.Mutex
	m.sendAnomalyDetection = func(event *model.Event) {
		anomalyMu.Lock()
		defer anomalyMu.Unlock()
		// Read every tag to expose any concurrent mutation of the underlying slice.
		for _, tag := range event.SecurityProfileContext.Tags {
			_ = len(tag)
		}
	}

	makeContainerEvent := func(cid string, inode uint64, imageTag, suffix string, extraTags ...string) (*model.Event, *cgroupModel.CacheEntry) {
		cgce := m.resolvers.CGroupResolver.Add(model.CGroupContext{
			CGroupID:      containerutils.CGroupID("/docker/" + cid),
			CGroupPathKey: model.PathKey{Inode: inode, MountID: 1},
		})
		ev := newTestEventV2(model.FileOpenEventType, imageTag, suffix)
		ev.ProcessCacheEntry.ContainerContext.ContainerID = containerutils.ContainerID(cid)
		ev.ProcessCacheEntry.CGroup = cgce.GetCGroupContext()
		ev.ProcessCacheEntry.ContainerContext.Tags = append(ev.ProcessCacheEntry.ContainerContext.Tags, extraTags...)
		return ev, cgce
	}

	seedEvent, _ := makeContainerEvent(testContainerID, 4242, "v1", "seed", "pod_name:seed-pod", "container_id:"+testContainerID)
	p, _, _ := m.insertEventIntoProfile(seedEvent)
	require.NotNil(t, p)

	var wg sync.WaitGroup
	// Concurrent event ingestion + anomaly emission (reads GetVersionContextTags) + version/instance tag updates
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 100 {
			cid := fmt.Sprintf("%064x", 10+i%5)
			ev, _ := makeContainerEvent(cid, uint64(5000+i%5), "v1", fmt.Sprintf("file-%d", i),
				fmt.Sprintf("pod_name:pod-%d", i%5),
				"container_id:"+cid,
				fmt.Sprintf("pod_phase:phase-%d", i%2),
				fmt.Sprintf("custom_tag:%d", i%20),
			)
			m.onEventTagsResolved(ev)
		}
	}()

	// Concurrent FillProfileContextFromWorkloadID (verifies no lock-order inversion deadlock or race)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 100 {
			var ctx model.SecurityProfileContext
			m.FillProfileContextFromWorkloadID(containerutils.ContainerID(fmt.Sprintf("%064x", 10+i%5)), &ctx, "v1")
			for _, tag := range ctx.Tags {
				_ = len(tag)
			}
		}
	}()

	// Concurrent dump encoding, gRPC message serialization, tag reading, and heap size evaluation
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 50 {
			_, _ = p.EncodeImageTagDumps(config.Protobuf, false)
			msg := p.ToSecurityProfileMessage(m.resolvers.TimeResolver)
			for _, inst := range msg.Instances {
				for _, tag := range inst.Tags {
					_ = len(tag)
				}
			}
			for _, ctx := range msg.ProfileContexts {
				for _, tag := range ctx.Tags {
					_ = len(tag)
				}
			}
			_ = p.GetDumpTags()
			_ = p.ComputeHeapSize()
		}
	}()

	// Concurrent cgroup deletion unlinking instances while tags are being read and merged
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 20 {
			cid := fmt.Sprintf("%064x", 100+i)
			ev, cgce := makeContainerEvent(cid, uint64(6000+i), "v1", fmt.Sprintf("ephemeral-%d", i),
				fmt.Sprintf("pod_name:ephemeral-%d", i),
				"container_id:"+cid,
			)
			m.onEventTagsResolved(ev)
			m.onCGroupDeleted(cgce)
		}
	}()

	wg.Wait()
}

func BenchmarkManagerV2_insertEventIntoProfile_ManyInstances(b *testing.B) {
	const numInstances = 50
	m, _ := newInsertionTestManagerV2(b)

	events := make([]*model.Event, numInstances)
	for i := range numInstances {
		cid := fmt.Sprintf("%064x", 1000+i)
		cgce := m.resolvers.CGroupResolver.Add(model.CGroupContext{
			CGroupID:      containerutils.CGroupID("/docker/" + cid),
			CGroupPathKey: model.PathKey{Inode: uint64(10000 + i), MountID: 1},
		})
		ev := newTestEventV2(model.FileOpenEventType, "v1", "known")
		ev.ProcessCacheEntry.ContainerContext.ContainerID = containerutils.ContainerID(cid)
		ev.ProcessCacheEntry.CGroup = cgce.GetCGroupContext()
		ev.ProcessCacheEntry.ContainerContext.Tags = append(ev.ProcessCacheEntry.ContainerContext.Tags,
			"service:web",
			"env:prod",
			"kube_namespace:default",
			"kube_deployment:web",
			fmt.Sprintf("pod_name:web-pod-%d", i),
			"container_id:"+cid,
			"container_name:web",
			"pod_phase:running",
			"kube_replica_set:web-rs-1",
		)
		events[i] = ev
		// Warm up profile, instances, and activity tree so the benchmark measures steady-state events.
		p, _, _ := m.insertEventIntoProfile(ev)
		require.NotNil(b, p)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		m.insertEventIntoProfile(events[i%numInstances])
	}
}

type fakeExclusionMap struct {
	mu      sync.Mutex
	entries map[uint64]uint8
	puts    int
	deletes int
}

func newFakeExclusionMap() *fakeExclusionMap {
	return &fakeExclusionMap{entries: make(map[uint64]uint8)}
}

func fakeMapKey(key any) uint64 {
	switch v := key.(type) {
	case uint64:
		return v
	case uint32:
		return uint64(v)
	default:
		panic(v)
	}
}

func (f *fakeExclusionMap) Put(key, value any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries[fakeMapKey(key)] = value.(uint8)
	f.puts++
	return nil
}

func (f *fakeExclusionMap) Delete(key any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes++
	k := fakeMapKey(key)
	if _, ok := f.entries[k]; !ok {
		return ebpf.ErrKeyNotExist
	}
	delete(f.entries, k)
	return nil
}

type fakeSyscallUsageMap struct {
	mu      sync.Mutex
	entries map[uint32][syscallUsageValueSize]byte
}

func newFakeSyscallUsageMap() *fakeSyscallUsageMap {
	return &fakeSyscallUsageMap{entries: make(map[uint32][syscallUsageValueSize]byte)}
}

func (f *fakeSyscallUsageMap) put(pid, excluded uint32, periodByte uint8) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var val [syscallUsageValueSize]byte
	binary.NativeEndian.PutUint32(val[:4], excluded)
	val[8] = periodByte
	f.entries[pid] = val
}

func (f *fakeSyscallUsageMap) Lookup(key, valueOut any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	val, ok := f.entries[key.(uint32)]
	if !ok {
		return ebpf.ErrKeyNotExist
	}
	*(valueOut.(*[syscallUsageValueSize]byte)) = val
	return nil
}

func (f *fakeSyscallUsageMap) Delete(key any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	pid := key.(uint32)
	if _, ok := f.entries[pid]; !ok {
		return ebpf.ErrKeyNotExist
	}
	delete(f.entries, pid)
	return nil
}

type fakeFilterBundle struct {
	excluded bool
	match    func(workloadfilter.Filterable) bool
}

func (f fakeFilterBundle) IsExcluded(obj workloadfilter.Filterable) bool {
	if f.match != nil {
		return f.match(obj)
	}
	return f.excluded
}
func (f fakeFilterBundle) GetResult(obj workloadfilter.Filterable) workloadfilter.Result {
	if f.IsExcluded(obj) {
		return workloadfilter.Excluded
	}
	return workloadfilter.Included
}
func (f fakeFilterBundle) GetErrors() []error { return nil }

func TestManagerV2_ExcludedCgroups_HostLifecycleAndFallback(t *testing.T) {
	m, _ := newInsertionTestManagerV2(t)
	m.config.RuntimeSecurity.EventSamplingOpenEnabled = true
	m.config.RuntimeSecurity.EventSamplingConnectEnabled = true
	m.config.RuntimeSecurity.EventSamplingBindEnabled = true
	m.config.RuntimeSecurity.SecurityProfileV2EventTypes = append(m.config.RuntimeSecurity.SecurityProfileV2EventTypes, model.SyscallsEventType)
	excl := newFakeExclusionMap()
	m.excludedCgroupsMap = excl

	hostEntry := m.resolvers.CGroupResolver.Add(model.CGroupContext{
		CGroupID:      "/system.slice/sshd.service",
		CGroupPathKey: model.PathKey{Inode: 9001, MountID: 1},
	})
	require.NotNil(t, hostEntry)

	m.onCGroupCreated(hostEntry)
	assert.Equal(t, config.ExcludedCgroupHost, excl.entries[9001])
	assert.Equal(t, 1, excl.puts)

	m.onCGroupDeleted(hostEntry)
	assert.NotContains(t, excl.entries, uint64(9001))

	execEvt := newTestEventV2(model.ExecEventType, "v1", "known")
	execEvt.ProcessContext.Process.ContainerContext.ContainerID = ""
	execEvt.ProcessContext.Process.CGroup.CGroupPathKey.Inode = 9002
	m.ProcessEvent(execEvt)
	assert.NotContains(t, excl.entries, uint64(9002))

	m.startTimeMono = int64(time.Hour)
	m.config.RuntimeSecurity.SecurityProfileV2ProfilingStartupDelay = time.Minute
	connectEvt := newTestEventV2(model.ConnectEventType, "v1", "known")
	connectEvt.TimestampRaw = uint64(m.startTimeMono)
	connectEvt.ProcessContext.Process.ContainerContext.ContainerID = ""
	connectEvt.ProcessContext.Process.CGroup.CGroupPathKey.Inode = 9003
	connectEvt.Connect.SampleCookie = 77
	m.ProcessEvent(connectEvt)
	assert.Equal(t, config.ExcludedCgroupHost, excl.entries[9003])

	m.config.RuntimeSecurity.SBOMResolverUsageEnabled = true
	m.config.RuntimeSecurity.SBOMUsageHostEnabled = true
	openEvt := newTestEventV2(model.FileOpenEventType, "v1", "known")
	openEvt.TimestampRaw = uint64(m.startTimeMono)
	openEvt.ProcessContext.Process.ContainerContext.ContainerID = ""
	openEvt.ProcessContext.Process.CGroup.CGroupPathKey.Inode = 9004
	openEvt.Open.SampleCookie = 88
	m.ProcessEvent(openEvt)
	assert.NotContains(t, excl.entries, uint64(9004))
}

func TestManagerV2_ExcludedCgroups_ExcludedWorkloads(t *testing.T) {
	t.Run("image_excluder_and_dedup", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		m.config.RuntimeSecurity.EventSamplingOpenEnabled = true
		imgExcluder, err := newImageExcluder([]string{testImageName + ":*"})
		require.NoError(t, err)
		m.imageExcluder = imgExcluder
		excl := newFakeExclusionMap()
		m.excludedCgroupsMap = excl

		evt := newTestEventV2(model.FileOpenEventType, "v1", "known")
		evt.Open.SampleCookie = 1
		p, inserted, _ := m.insertEventIntoProfile(evt)
		assert.Nil(t, p)
		assert.False(t, inserted)
		assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[4242])
		assert.Equal(t, 1, excl.puts)

		m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "known"))
		m.insertEventIntoProfile(evt)
		assert.Equal(t, 1, excl.puts)

		entry, ok := m.excludedCgroupsCache.Peek(4242)
		require.True(t, ok)
		m.excludedCgroupsCache.Add(4242, excludedCgroupEntry{
			flags:     entry.flags,
			updatedAt: time.Now().Add(-2 * excludedCgroupRefreshInterval),
		})
		m.insertEventIntoProfile(evt)
		assert.Equal(t, 2, excl.puts)

		cgce := m.resolvers.CGroupResolver.GetCacheEntryContainerID(containerutils.ContainerID(testContainerID))
		require.NotNil(t, cgce)
		m.resolvers.CGroupResolver.Delete(4242)
		m.onCGroupDeleted(cgce)
		assert.NotContains(t, excl.entries, uint64(4242))

		m.insertEventIntoProfile(evt)
		assert.NotContains(t, excl.entries, uint64(4242))
	})

	t.Run("container_filter", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		m.containerFilters = fakeFilterBundle{excluded: true}
		excl := newFakeExclusionMap()
		m.excludedCgroupsMap = excl

		p, inserted, _ := m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "known"))
		assert.Nil(t, p)
		assert.False(t, inserted)
		assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[4242])
	})

	t.Run("shared_image_excluded_tag_and_namespace", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		imgExcluder, err := newImageExcluder([]string{testImageName + ":debug"})
		require.NoError(t, err)
		m.imageExcluder = imgExcluder
		m.containerFilters = fakeFilterBundle{
			match: func(obj workloadfilter.Filterable) bool {
				c, ok := obj.(*workloadfilter.Container)
				return ok && c.GetPod() != nil && c.GetPod().GetNamespace() == "kube-system"
			},
		}
		excl := newFakeExclusionMap()
		m.excludedCgroupsMap = excl

		p, inserted, _ := m.insertEventIntoProfile(newTestEventV2(model.ExecEventType, "v1", "known"))
		require.NotNil(t, p)
		require.True(t, inserted)
		assert.NotContains(t, excl.entries, uint64(4242))

		const excludedTagContainerID = "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567893"
		tagCG := m.resolvers.CGroupResolver.Add(model.CGroupContext{
			CGroupID:      containerutils.CGroupID("/docker/" + excludedTagContainerID),
			CGroupPathKey: model.PathKey{Inode: 7171, MountID: 1},
		})
		require.NotNil(t, tagCG)
		tagEvt := newTestEventV2(model.ExecEventType, "debug", "new")
		tagEvt.ProcessContext.Process.ContainerContext.ContainerID = excludedTagContainerID
		tagEvt.ProcessContext.Process.CGroup.CGroupID = tagCG.GetCGroupID()
		tagEvt.ProcessContext.Process.CGroup.CGroupPathKey.Inode = 7171
		got, inserted, _ := m.insertEventIntoProfile(tagEvt)
		assert.Nil(t, got)
		assert.False(t, inserted)
		assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[7171])
		assert.Equal(t, []string{"v1"}, p.GetVersions())

		const excludedNSContainerID = "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567894"
		nsCG := m.resolvers.CGroupResolver.Add(model.CGroupContext{
			CGroupID:      containerutils.CGroupID("/docker/" + excludedNSContainerID),
			CGroupPathKey: model.PathKey{Inode: 7272, MountID: 1},
		})
		require.NotNil(t, nsCG)
		nsEvt := newTestEventV2(model.ExecEventType, "v1", "new")
		nsEvt.ProcessContext.Process.ContainerContext.ContainerID = excludedNSContainerID
		nsEvt.ProcessContext.Process.ContainerContext.Tags = append(nsEvt.ProcessContext.Process.ContainerContext.Tags, "kube_namespace:kube-system")
		nsEvt.ProcessContext.Process.CGroup.CGroupID = nsCG.GetCGroupID()
		nsEvt.ProcessContext.Process.CGroup.CGroupPathKey.Inode = 7272
		got, inserted, _ = m.insertEventIntoProfile(nsEvt)
		assert.Nil(t, got)
		assert.False(t, inserted)
		assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[7272])
		assert.Len(t, p.Instances, 1)
	})

	t.Run("alias_cgroup_cleanup_on_delete", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		m.containerFilters = fakeFilterBundle{excluded: true}
		excl := newFakeExclusionMap()
		m.excludedCgroupsMap = excl

		m.resolvers.CGroupResolver.Add(model.CGroupContext{
			CGroupID:      containerutils.CGroupID("/docker/" + testContainerID),
			CGroupPathKey: model.PathKey{Inode: 4243, MountID: 1},
		})
		m.resolvers.CGroupResolver.Add(model.CGroupContext{
			CGroupID:      containerutils.CGroupID("/docker/" + testContainerID),
			CGroupPathKey: model.PathKey{Inode: 4244, MountID: 1},
		})
		subCG := m.resolvers.CGroupResolver.Add(model.CGroupContext{
			CGroupID:      containerutils.CGroupID("/docker/" + testContainerID + "/sub"),
			CGroupPathKey: model.PathKey{Inode: 4245, MountID: 1},
		})
		require.NotNil(t, subCG)

		evt := newTestEventV2(model.ExecEventType, "v1", "known")
		p, inserted, _ := m.insertEventIntoProfile(evt)
		assert.Nil(t, p)
		assert.False(t, inserted)
		assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[4242])
		assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[4243])
		assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[4244])
		assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[4245])

		m.resolvers.CGroupResolver.Delete(4245)
		m.onCGroupDeleted(subCG)
		assert.NotContains(t, excl.entries, uint64(4245))
		assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[4242])
		assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[4243])
		assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[4244])

		cgce := m.resolvers.CGroupResolver.GetCacheEntryContainerID(containerutils.ContainerID(testContainerID))
		require.NotNil(t, cgce)
		m.resolvers.CGroupResolver.Delete(4242)
		m.onCGroupDeleted(cgce)
		assert.NotContains(t, excl.entries, uint64(4242))
		assert.NotContains(t, excl.entries, uint64(4243))
		assert.NotContains(t, excl.entries, uint64(4244))
	})

	t.Run("late_namespace_include_clears_exclusion", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		m.containerFilters = fakeFilterBundle{
			match: func(obj workloadfilter.Filterable) bool {
				c, ok := obj.(*workloadfilter.Container)
				return !ok || c.GetPod() == nil || c.GetPod().GetNamespace() != "allowed-ns"
			},
		}
		excl := newFakeExclusionMap()
		usageMap := newFakeSyscallUsageMap()
		usageMap.put(42, 1, 0)
		usageMap.put(43, 1, 0)
		usageMap.put(44, 0, 0x7f)
		m.excludedCgroupsMap = excl
		m.syscallUsageMap = usageMap
		cgce := m.resolvers.CGroupResolver.GetCacheEntryContainerID(containerutils.ContainerID(testContainerID))
		require.NotNil(t, cgce)
		cgce.AddPID(42)
		cgce.AddPID(44)

		aliasCG := m.resolvers.CGroupResolver.Add(model.CGroupContext{
			CGroupID:      containerutils.CGroupID("/docker/" + testContainerID),
			CGroupPathKey: model.PathKey{Inode: 4243, MountID: 1},
		})
		require.NotNil(t, aliasCG)
		aliasCG.AddPID(43)
		aliasCG.AddPID(42)

		earlyEvt := newTestEventV2(model.ExecEventType, "v1", "known")
		earlyEvt.ProcessContext.Process.CGroup.CGroupPathKey.Inode = 4243
		p, inserted, _ := m.insertEventIntoProfile(earlyEvt)
		assert.Nil(t, p)
		assert.False(t, inserted)
		assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[4242])
		assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[4243])

		m.excludedCgroupsCache.Purge()

		lateEvt := newTestEventV2(model.ExecEventType, "v1", "known")
		lateEvt.ProcessContext.Process.ContainerContext.Tags = append(lateEvt.ProcessContext.Process.ContainerContext.Tags, "kube_namespace:allowed-ns")
		p, inserted, _ = m.insertEventIntoProfile(lateEvt)
		require.NotNil(t, p)
		assert.True(t, inserted)
		assert.NotContains(t, excl.entries, uint64(4242))
		assert.NotContains(t, excl.entries, uint64(4243))
		assert.NotContains(t, usageMap.entries, uint32(42))
		assert.NotContains(t, usageMap.entries, uint32(43))
		require.Contains(t, usageMap.entries, uint32(44))
		assert.Equal(t, uint8(0x7f), usageMap.entries[44][8])
	})

	t.Run("startup_replay_does_not_deadlock", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		m.config.RuntimeSecurity.ActivityDumpCgroupDumpTimeout = 30 * time.Minute
		m.config.RuntimeSecurity.SecurityProfileV2EventTypes = append(m.config.RuntimeSecurity.SecurityProfileV2EventTypes, model.SyscallsEventType)
		excl := newFakeExclusionMap()
		require.NoError(t, excl.Put(uint64(4242), config.ExcludedCgroupHost))
		usageMap := newFakeSyscallUsageMap()
		usageMap.put(101, 1, 0)
		usageMap.put(102, 0, 0x33)
		m.excludedCgroupsMap = excl
		m.syscallUsageMap = usageMap

		hostCG := m.resolvers.CGroupResolver.Add(model.CGroupContext{
			CGroupID:      "/system.slice/sshd.service",
			CGroupPathKey: model.PathKey{Inode: 9191, MountID: 1},
		})
		require.NotNil(t, hostCG)

		cgce := m.resolvers.CGroupResolver.GetCacheEntryContainerID(containerutils.ContainerID(testContainerID))
		require.NotNil(t, cgce)
		cgce.AddPID(101)
		cgce.AddPID(102)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		m.Start(ctx)

		assert.Equal(t, config.ExcludedCgroupHost, excl.entries[9191])
		assert.NotContains(t, excl.entries, uint64(4242))
		assert.NotContains(t, usageMap.entries, uint32(101))
		require.Contains(t, usageMap.entries, uint32(102))
		assert.Equal(t, uint8(0x33), usageMap.entries[102][8])
	})

	t.Run("pod_pending_namespace_defers_kernel_exclusion", func(t *testing.T) {
		m, _ := newInsertionTestManagerV2(t)
		imgExcluder, err := newImageExcluder([]string{testImageName + ":debug"})
		require.NoError(t, err)
		m.imageExcluder = imgExcluder
		m.containerFilters = fakeFilterBundle{
			match: func(obj workloadfilter.Filterable) bool {
				c, ok := obj.(*workloadfilter.Container)
				return !ok || c.GetPod() == nil || c.GetPod().GetNamespace() != "allowed-ns"
			},
		}
		excl := newFakeExclusionMap()
		m.excludedCgroupsMap = excl

		const (
			podUID           = "48d25824-cbe2-4fdc-9928-5bb49e05473d"
			allowedContainer = "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567895"
			deniedContainer  = "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567896"
			imgExclContainer = "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567897"
		)
		allowedCG := m.resolvers.CGroupResolver.Add(model.CGroupContext{
			CGroupID:      containerutils.CGroupID("/kubepods/besteffort/pod" + podUID + "/" + allowedContainer),
			CGroupPathKey: model.PathKey{Inode: 7373, MountID: 1},
		})
		require.NotNil(t, allowedCG)
		require.Equal(t, podUID, allowedCG.GetContainerContext().PodUID)

		earlyExec := newTestEventV2(model.ExecEventType, "v1", "known")
		earlyExec.ProcessContext.Process.ContainerContext.ContainerID = allowedContainer
		earlyExec.ProcessContext.Process.ContainerContext.PodUID = podUID
		earlyExec.ProcessContext.Process.CGroup.CGroupID = allowedCG.GetCGroupID()
		earlyExec.ProcessContext.Process.CGroup.CGroupPathKey.Inode = 7373
		p, inserted, _ := m.insertEventIntoProfile(earlyExec)
		assert.Nil(t, p)
		assert.False(t, inserted)
		assert.NotContains(t, excl.entries, uint64(7373))

		sampledBind := newTestEventV2(model.BindEventType, "v1", "known")
		sampledBind.ProcessContext.Process.ContainerContext.ContainerID = allowedContainer
		sampledBind.ProcessContext.Process.ContainerContext.PodUID = podUID
		sampledBind.ProcessContext.Process.ContainerContext.Tags = append(sampledBind.ProcessContext.Process.ContainerContext.Tags, "kube_namespace:allowed-ns")
		sampledBind.ProcessContext.Process.CGroup.CGroupID = allowedCG.GetCGroupID()
		sampledBind.ProcessContext.Process.CGroup.CGroupPathKey.Inode = 7373
		sampledBind.Bind.SampleCookie = 101
		p, inserted, _ = m.insertEventIntoProfile(sampledBind)
		require.NotNil(t, p)
		assert.True(t, inserted)
		assert.NotContains(t, excl.entries, uint64(7373))

		deniedCG := m.resolvers.CGroupResolver.Add(model.CGroupContext{
			CGroupID:      containerutils.CGroupID("/kubepods/besteffort/pod" + podUID + "/" + deniedContainer),
			CGroupPathKey: model.PathKey{Inode: 7474, MountID: 1},
		})
		require.NotNil(t, deniedCG)
		deniedEvt := newTestEventV2(model.ExecEventType, "v1", "known")
		deniedEvt.ProcessContext.Process.ContainerContext.ContainerID = deniedContainer
		deniedEvt.ProcessContext.Process.ContainerContext.PodUID = podUID
		deniedEvt.ProcessContext.Process.ContainerContext.Tags = append(deniedEvt.ProcessContext.Process.ContainerContext.Tags, "kube_namespace:kube-system")
		deniedEvt.ProcessContext.Process.CGroup.CGroupID = deniedCG.GetCGroupID()
		deniedEvt.ProcessContext.Process.CGroup.CGroupPathKey.Inode = 7474
		p, inserted, _ = m.insertEventIntoProfile(deniedEvt)
		assert.Nil(t, p)
		assert.False(t, inserted)
		assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[7474])

		imgExclCG := m.resolvers.CGroupResolver.Add(model.CGroupContext{
			CGroupID:      containerutils.CGroupID("/kubepods/besteffort/pod" + podUID + "/" + imgExclContainer),
			CGroupPathKey: model.PathKey{Inode: 7575, MountID: 1},
		})
		require.NotNil(t, imgExclCG)
		imgExclEvt := newTestEventV2(model.ExecEventType, "debug", "known")
		imgExclEvt.ProcessContext.Process.ContainerContext.ContainerID = imgExclContainer
		imgExclEvt.ProcessContext.Process.ContainerContext.PodUID = podUID
		imgExclEvt.ProcessContext.Process.CGroup.CGroupID = imgExclCG.GetCGroupID()
		imgExclEvt.ProcessContext.Process.CGroup.CGroupPathKey.Inode = 7575
		p, inserted, _ = m.insertEventIntoProfile(imgExclEvt)
		assert.Nil(t, p)
		assert.False(t, inserted)
		assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[7575])
	})
}

func TestManagerV2_ExcludedCgroups_DisabledProfileAtMaxSize(t *testing.T) {
	m, _ := newInsertionTestManagerV2(t)
	excl := newFakeExclusionMap()
	m.excludedCgroupsMap = excl

	const secondContainerID = "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567891"
	secondCG := m.resolvers.CGroupResolver.Add(model.CGroupContext{
		CGroupID:      containerutils.CGroupID("/docker/" + secondContainerID),
		CGroupPathKey: model.PathKey{Inode: 5252, MountID: 1},
	})
	require.NotNil(t, secondCG)

	firstEvt := newTestEventV2(model.ExecEventType, "v1", "known")
	p, inserted, _ := m.insertEventIntoProfile(firstEvt)
	require.True(t, inserted)
	require.NotNil(t, p)

	secondEvt := newTestEventV2(model.ExecEventType, "v1", "other")
	secondEvt.ProcessContext.Process.ContainerContext.ContainerID = secondContainerID
	secondEvt.ProcessContext.Process.CGroup.CGroupID = secondCG.GetCGroupID()
	secondEvt.ProcessContext.Process.CGroup.CGroupPathKey.Inode = 5252
	_, inserted, _ = m.insertEventIntoProfile(secondEvt)
	require.True(t, inserted)
	require.Len(t, p.Instances, 2)

	m.config.RuntimeSecurity.SecurityProfileV2MaxDumpSize = func() int { return 1 }
	_, inserted, _ = m.insertEventIntoProfile(newTestEventV2(model.FileOpenEventType, "v1", "known"))
	assert.False(t, inserted)
	assert.False(t, p.IsEnabled())
	assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[4242])
	assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[5252])

	const thirdContainerID = "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567892"
	thirdCG := m.resolvers.CGroupResolver.Add(model.CGroupContext{
		CGroupID:      containerutils.CGroupID("/docker/" + thirdContainerID),
		CGroupPathKey: model.PathKey{Inode: 6262, MountID: 1},
	})
	require.NotNil(t, thirdCG)
	thirdEvt := newTestEventV2(model.ExecEventType, "v1", "known")
	thirdEvt.ProcessContext.Process.ContainerContext.ContainerID = thirdContainerID
	thirdEvt.ProcessContext.Process.CGroup.CGroupID = thirdCG.GetCGroupID()
	thirdEvt.ProcessContext.Process.CGroup.CGroupPathKey.Inode = 6262
	_, inserted, _ = m.insertEventIntoProfile(thirdEvt)
	assert.False(t, inserted)
	assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[6262])

	m.config.RuntimeSecurity.SecurityProfileCleanupDelay = time.Minute
	firstCG := m.resolvers.CGroupResolver.GetCacheEntryByInode(4242)
	require.NotNil(t, firstCG)
	m.resolvers.CGroupResolver.Delete(4242)
	m.onCGroupDeleted(firstCG)
	m.resolvers.CGroupResolver.Delete(5252)
	m.onCGroupDeleted(secondCG)
	assert.NotContains(t, excl.entries, uint64(4242))
	assert.NotContains(t, excl.entries, uint64(5252))
	assert.Equal(t, config.ExcludedCgroupProfile, excl.entries[6262])
	assert.NotContains(t, m.pendingProfileRemovals, testSelector)

	m.cleanupPendingProfiles()
	assert.Contains(t, m.profiles, testSelector)

	m.resolvers.CGroupResolver.Delete(6262)
	m.onCGroupDeleted(thirdCG)
	assert.NotContains(t, excl.entries, uint64(6262))
	queuedAt, queued := m.pendingProfileRemovals[testSelector]
	require.True(t, queued)
	m.pendingProfileRemovals[testSelector] = queuedAt.Add(-2 * time.Minute)
	m.cleanupPendingProfiles()
	assert.NotContains(t, m.profiles, testSelector)
}

func TestManagerV2_MountWritten(t *testing.T) {
	const baseNs = uint32(4026531840)

	newMountWrittenTestManager := func(t *testing.T) (*ManagerV2, *mount.Resolver, *[]*model.Event) {
		t.Helper()
		m, anomalies := newInsertionTestManagerV2(t)
		m.config.RuntimeSecurity.SecurityProfileV2EventTypes = append(m.config.RuntimeSecurity.SecurityProfileV2EventTypes, model.FileMountEventType)
		m.config.RuntimeSecurity.SecurityProfileV2ProfileReportingDelayDuration = 0
		mr, err := mount.NewResolver(nil, nil, mount.ResolverOpts{})
		require.NoError(t, err)
		m.resolvers.MountResolver = mr

		require.NoError(t, mr.Insert(model.Mount{
			MountID:        10,
			NamespaceInode: baseNs,
			Path:           "/",
			RootStr:        "/",
			FSType:         "overlay",
		}))
		require.NoError(t, mr.Insert(model.Mount{
			MountID:        20,
			NamespaceInode: baseNs,
			Path:           "/data",
			RootStr:        "/",
			FSType:         "ext4",
		}))
		return m, mr, anomalies
	}

	t.Run("marks seeded mount as written without sending anomaly detection", func(t *testing.T) {
		m, mr, anomalies := newMountWrittenTestManager(t)

		execEv := newTestEventV2(model.ExecEventType, "v1", "known")
		execEv.ProcessCacheEntry.Process.MntNS = baseNs
		m.processEventWithResolvedTags(execEv)

		p := m.profiles[testSelector]
		require.NotNil(t, p)
		p.MarkVersionsSent(p.VersionRefs("v1"))
		*anomalies = nil

		mWrite, _, _, err := mr.ResolveMount(20, execEv.ProcessCacheEntry.Process.Pid)
		require.NoError(t, err)

		writeEv := newTestEventV2(model.MountWrittenEventType, "v1", "known")
		writeEv.ProcessCacheEntry.Process.MntNS = baseNs
		writeEv.MountWritten.Mount = *mWrite
		m.processEventWithResolvedTags(writeEv)

		assert.Empty(t, *anomalies, "MountWrittenEventType is profiling-only and must never emit anomaly detection events")

		mountsByPath := make(map[string]*activity_tree.MountNode, len(p.ActivityTree.Mounts))
		for _, mn := range p.ActivityTree.Mounts {
			mountsByPath[mn.MountPoint] = mn
		}
		require.Len(t, p.ActivityTree.Mounts, 2)
		require.Contains(t, mountsByPath, "/")
		assert.False(t, mountsByPath["/"].Written)
		require.Contains(t, mountsByPath, "/data")
		assert.True(t, mountsByPath["/data"].Written)
		assert.Equal(t, activity_tree.Snapshot, mountsByPath["/data"].GenerationType)
		assert.True(t, mountsByPath["/data"].InBaseNamespace)
	})

	t.Run("records broken-lineage workload write while ignoring container runtime write", func(t *testing.T) {
		m, mr, _ := newMountWrittenTestManager(t)

		execEv := newTestEventV2(model.ExecEventType, "v1", "known")
		execEv.ProcessCacheEntry.Process.MntNS = baseNs
		p, inserted, _ := m.insertEventIntoProfile(execEv)
		require.NotNil(t, p)
		require.True(t, inserted)

		mRoot, _, _, err := mr.ResolveMount(10, execEv.ProcessCacheEntry.Process.Pid)
		require.NoError(t, err)
		mData, _, _, err := mr.ResolveMount(20, execEv.ProcessCacheEntry.Process.Pid)
		require.NoError(t, err)

		// Container runtime (runc) setup writes must be ignored.
		runcEv := newTestEventV2(model.MountWrittenEventType, "v1", "known")
		runcEv.ProcessCacheEntry.FileEvent.PathnameStr = "/usr/bin/runc"
		runcEv.ProcessCacheEntry.FileEvent.BasenameStr = "runc"
		runcEv.ProcessCacheEntry.Process.MntNS = baseNs
		runcEv.ProcessCacheEntry.Ancestor = nil
		runcEv.MountWritten.Mount = *mRoot
		_, inserted, _ = m.insertEventIntoProfile(runcEv)
		assert.False(t, inserted)

		// Workload process with broken lineage (Ancestor == nil) must still mark the target mount Written=true.
		v1Ctx, ok := p.GetVersionContext("v1")
		require.True(t, ok)
		prevHeaderLastSeen := v1Ctx.LastSeenNano

		brokenEv := newTestEventV2(model.MountWrittenEventType, "v1", "known")
		brokenEv.Timestamp = time.Now().Add(time.Minute)
		brokenEv.TimestampRaw = uint64(brokenEv.Timestamp.UnixNano())
		brokenEv.ProcessCacheEntry.FileEvent.PathnameStr = "/app/worker"
		brokenEv.ProcessCacheEntry.FileEvent.BasenameStr = "worker"
		brokenEv.ProcessCacheEntry.Process.MntNS = baseNs
		brokenEv.ProcessCacheEntry.Ancestor = nil
		brokenEv.MountWritten.Mount = *mData
		_, inserted, _ = m.insertEventIntoProfile(brokenEv)
		assert.True(t, inserted)

		mountsByPath := make(map[string]*activity_tree.MountNode, len(p.ActivityTree.Mounts))
		for _, mn := range p.ActivityTree.Mounts {
			mountsByPath[mn.MountPoint] = mn
		}
		require.Contains(t, mountsByPath, "/")
		require.Contains(t, mountsByPath, "/data")
		assert.False(t, mountsByPath["/"].Written, "runc write must not mark / as written")
		assert.True(t, mountsByPath["/data"].Written, "broken-lineage workload write must mark /data as written")
		assert.Greater(t, v1Ctx.LastSeenNano, prevHeaderLastSeen, "broken-lineage mount write must advance version LastSeenNano")
	})
}
