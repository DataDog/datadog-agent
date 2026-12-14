// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package securityprofile holds security profiles related files
package securityprofile

// This file holds the functional tests of the workload profiles, driven through the security profile manager.

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/mount"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
)

const (
	wpTag1 = "7.2"
	wpTag2 = "7.4"
	wpHost = "wp-host"
)

// newWPManager returns a manager tracking every event type of a workload profile, and the anomalies it sends.
func newWPManager(t *testing.T) (*ManagerV2, *[]*model.Event) {
	t.Helper()
	m, anomalies := newInsertionTestManagerV2(t)
	m.config.RuntimeSecurity.SecurityProfileV2EventTypes = []model.EventType{
		model.ExecEventType, model.FileOpenEventType, model.DNSEventType, model.BindEventType, model.ConnectEventType,
		model.SyscallsEventType, model.CapabilitiesEventType, model.FileMountEventType,
	}
	m.config.RuntimeSecurity.SecurityProfileNodeEvictionTimeout = time.Hour
	m.config.RuntimeSecurity.AnomalyDetectionEventCooldown = time.Minute
	m.config.RuntimeSecurity.SecurityProfileV2ProfileReportingDelayTimeBased = true
	m.config.RuntimeSecurity.SecurityProfileV2ProfileReportingDelayDuration = 0
	m.hostname = wpHost
	if m.evictionRuns == nil {
		m.evictionRuns = atomic.NewUint64(0)
	}
	if m.evictionNodesEvicted == nil {
		m.evictionNodesEvicted = atomic.NewUint64(0)
	}

	mr, err := mount.NewResolver(nil, nil, mount.ResolverOpts{})
	require.NoError(t, err)
	m.resolvers.MountResolver = mr

	return m, anomalies
}

// wpEvent returns an event of the test container running the image tag, at the provided time.
func wpEvent(eventType model.EventType, imageTag string, at time.Time, extraTags ...string) *model.Event {
	event := newTestEventV2(eventType, imageTag, "known")
	event.Timestamp = at
	event.TimestampRaw = uint64(at.UnixNano())
	event.ProcessCacheEntry.ContainerContext.Tags = append(event.ProcessCacheEntry.ContainerContext.Tags, extraTags...)
	event.ProcessCacheEntry.Process.ExecTime = at
	return event
}

func wpOpen(imageTag string, at time.Time, path string, extraTags ...string) *model.Event {
	event := wpEvent(model.FileOpenEventType, imageTag, at, extraTags...)
	event.Open.File.PathnameStr = path
	event.Open.File.BasenameStr = filepath.Base(path)
	return event
}

func wpMount(imageTag string, at time.Time, mountPoint string) *model.Event {
	event := wpEvent(model.FileMountEventType, imageTag, at)
	event.Mount.Mount.Path = mountPoint
	event.Mount.Mount.RootStr = "/"
	event.Mount.Mount.FSType = "ext4"
	return event
}

func wpInsert(t *testing.T, m *ManagerV2, event *model.Event) *profile.Profile {
	t.Helper()
	p, _, _ := m.insertEventIntoProfile(event)
	require.NotNil(t, p, "the event should be inserted")
	return p
}

func wpHeader(t *testing.T, p *profile.Profile, tag string) *profile.VersionContext {
	t.Helper()
	ctx, ok := p.GetVersionContext(tag)
	require.True(t, ok, "the security profile should hold the header of %s", tag)
	return ctx
}

// The comment at the start of a test draws the security profile it builds: its headers, one per image tag, and its tree, shared
// by the image tags, one node per line below its parent (* process, / file or directory, ? DNS name, & socket family,
// > bind, < connect, # syscall, ^ capability, ~ mount). The processes of the test container are /usr/bin/proc, or the
// binary of the variant of an exec, below the container shim.

// --- One profile per image name x image tag, one security profile per image name ---

// The security profile is one per image name: it holds one header per image tag, and the profile of each tag.
func TestWorkloadProfile_OneSecurityProfilePerImageName(t *testing.T) {
	//	security profile of the image
	//	├─ header 7.2
	//	├─ header 7.4
	//	└─ tree, shared by 7.2 and 7.4
	//	   └─ * /usr/bin/known      7.2 7.4

	m, _ := newWPManager(t)
	now := time.Now()
	p1 := wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, now))
	p2 := wpInsert(t, m, wpEvent(model.ExecEventType, wpTag2, now))
	require.Same(t, p1, p2, "the profiles of the tags of an image live in one security profile")
	assert.Len(t, m.profiles, 1)
	assert.ElementsMatch(t, []string{wpTag1, wpTag2}, p1.GetVersions(), "one header per image tag")
	imageName, _ := p1.GetImageNameTag()
	assert.Equal(t, testImageName, imageName)
}

// A workload image that carries no tag is stored under latest.
func TestWorkloadProfile_HeaderImageTagDefaultsToLatest(t *testing.T) {
	//	security profile of the image
	//	├─ header latest
	//	└─ tree
	//	   └─ * /usr/bin/known      latest

	m, _ := newWPManager(t)
	event := wpEvent(model.ExecEventType, wpTag1, time.Now())
	event.ProcessCacheEntry.ContainerContext.Tags = []string{"image_name:" + testImageName}
	p := wpInsert(t, m, event)
	assert.Equal(t, []string{"latest"}, p.GetVersions())
}

// The tags of a header are the tags of the workloads that ran this profile. A string already present is not added
// again, two values of the same name are both kept, and short_image is one of these tags.
func TestWorkloadProfile_HeaderTags(t *testing.T) {
	//	security profile of the image
	//	├─ header 7.2               image_name, image_tag:7.2, short_image:redis, env:prod, env:staging
	//	├─ header 7.4               image_name, image_tag:7.4, short_image:redis, env:dev
	//	└─ tree
	//	   └─ * /usr/bin/known      7.2 7.4

	m, _ := newWPManager(t)
	now := time.Now()
	p := wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, now, "short_image:redis", "env:prod"))
	wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, now, "short_image:redis", "env:prod"))
	wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, now, "short_image:redis", "env:staging"))
	wpInsert(t, m, wpEvent(model.ExecEventType, wpTag2, now, "short_image:redis", "env:dev"))

	tags := wpHeader(t, p, wpTag1).Tags
	assert.ElementsMatch(t, []string{"image_name:" + testImageName, "image_tag:" + wpTag1, "short_image:redis", "env:prod", "env:staging"}, tags)
	assert.NotContains(t, tags, "env:dev", "a header only holds the tags of the workloads of its tag")
}

// --- Eviction tick ---

// The eviction tick removes the nodes too old for a tag, keeps the others, and never evicts mount nodes.
func TestWorkloadProfile_EvictionTick(t *testing.T) {
	// The tick runs 2 hours after the old events:
	//
	//	* /usr/bin/proc
	//	└─ / tmp
	//	   ├─ / old                 7.2[old-old]                   evicted
	//	   └─ / new                 7.2[now-now] 7.4[old-old]      → 7.2[now-now]
	//	~ /data                     7.2[old-old]                   a mount is never evicted

	m, _ := newWPManager(t)
	old := time.Now().Add(-2 * time.Hour)
	now := time.Now()
	p := wpInsert(t, m, wpOpen(wpTag1, old, "/tmp/old"))
	wpInsert(t, m, wpOpen(wpTag1, now, "/tmp/new"))
	wpInsert(t, m, wpOpen(wpTag2, old, "/tmp/new"))
	wpInsert(t, m, wpMount(wpTag1, old, "/data"))

	m.evictUnusedNodes()
	tag1, tag2 := p.ActivityTree.GetImageTagID(wpTag1), p.ActivityTree.GetImageTagID(wpTag2)
	var files []string
	for _, root := range p.ActivityTree.ProcessNodes {
		if tmp, ok := root.Files["tmp"]; ok {
			for name, file := range tmp.Children {
				files = append(files, name)
				if name == "new" {
					assert.True(t, file.HasImageTag(tag1), "/tmp/new is recent for %s", wpTag1)
					assert.False(t, file.HasImageTag(tag2), "/tmp/new is too old for %s", wpTag2)
				}
			}
		}
	}
	assert.Equal(t, []string{"new"}, files)
	require.Len(t, p.ActivityTree.Mounts, 1, "a mount node is never evicted by the tick")
	assert.True(t, p.ActivityTree.Mounts[0].HasImageTag(tag1))
}

// The persisted profiles and the dumps are encoded from a tree that holds the invariants: the encoding syncs the
// last seen of the nodes, under the same lock.
func TestWorkloadProfile_EncodingSyncsLastSeen(t *testing.T) {
	// The file is refreshed alone at 100s, as the kernel sampling does:
	//
	//	* /usr/bin/proc             7.2[1s-1s]     → 7.2[1s-100s] once encoded
	//	└─ / tmp
	//	   └─ / known               7.2[1s-100s]

	for _, format := range []config.StorageFormat{config.Profile, config.Protobuf, config.JSON} {
		t.Run(format.String(), func(t *testing.T) {
			m, _ := newWPManager(t)
			p := wpInsert(t, m, wpEvent(model.FileOpenEventType, wpTag1, time.Unix(1, 0)))

			// the file is refreshed alone, as the kernel sampling does: its process lags behind until the next sync
			p.Lock()
			leaf := findTestEventNode(p, model.FileOpenEventType, "known")
			require.NotNil(t, leaf)
			tagID := p.ActivityTree.GetImageTagID(wpTag1)
			leaf.AppendImageTagID(tagID, time.Unix(100, 0))
			root := &p.ActivityTree.ProcessNodes[0].NodeBase
			_, lastSeen, _ := root.GetSeenTimes(tagID)
			p.Unlock()
			require.Less(t, lastSeen, time.Unix(100, 0).UnixNano())

			_, err := p.Encode(format)
			require.NoError(t, err)

			p.Lock()
			defer p.Unlock()
			_, lastSeen, _ = root.GetSeenTimes(tagID)
			assert.Equal(t, time.Unix(100, 0).UnixNano(), lastSeen, "the encoding should sync the last seen of the process")
		})
	}
}
