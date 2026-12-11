// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package securityprofile holds security profiles related files
package securityprofile

// This file holds the functional tests of the workload profile contract, the "Workload Profiles"
// specification, driven through the security profile manager: one profile per image name x image tag
// with its header, one security profile per image name holding every profile of the image, the
// eviction tick, the per tag anomaly cooldown, and the activity dumps sent to the backend, one per
// profile.

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	adproto "github.com/DataDog/agent-payload/v5/cws/dumpsv1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/mount"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/storage"
)

const (
	wpTag1 = "7.2"
	wpTag2 = "7.4"
	wpHost = "spec-host"
)

// wpDump is an activity dump the manager sent to the backend.
type wpDump struct {
	imageName string
	imageTag  string
	header    map[string]any
	dump      *adproto.SecDump
}

type wpDumpHandler struct {
	t     *testing.T
	dumps []wpDump
}

func (h *wpDumpHandler) HandleActivityDump(imageName string, imageTag string, header []byte, data []byte) error {
	dump := &adproto.SecDump{}
	require.NoError(h.t, dump.UnmarshalVT(data))
	var decodedHeader map[string]any
	require.NoError(h.t, json.Unmarshal(header, &decodedHeader))
	h.dumps = append(h.dumps, wpDump{imageName: imageName, imageTag: imageTag, header: decodedHeader, dump: dump})
	return nil
}

// newWPManager returns a manager tracking every event type of the specification, that sends its dumps to the
// returned handler.
func newWPManager(t *testing.T) (*ManagerV2, *wpDumpHandler, *[]*model.Event) {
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

	handler := &wpDumpHandler{t: t}
	remote, err := storage.NewActivityDumpRemoteStorageForwarder(handler)
	require.NoError(t, err)
	m.remoteStorage = remote
	m.configuredStorageRequests = perFormatStorageRequests([]config.StorageRequest{
		config.NewStorageRequest(config.RemoteStorage, config.Protobuf, false, ""),
	})
	return m, handler, anomalies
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

// --- One profile per image name x image tag, one security profile per image name ---

// The security profile is one per image name: it holds one header per image tag, and the profile of each tag.
func TestWorkloadProfileSpec_OneSecurityProfilePerImageName(t *testing.T) {
	m, _, _ := newWPManager(t)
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
func TestWorkloadProfileSpec_HeaderImageTagDefaultsToLatest(t *testing.T) {
	m, _, _ := newWPManager(t)
	event := wpEvent(model.ExecEventType, wpTag1, time.Now())
	event.ProcessCacheEntry.ContainerContext.Tags = []string{"image_name:" + testImageName}
	p := wpInsert(t, m, event)
	assert.Equal(t, []string{"latest"}, p.GetVersions())
}

// The tags of a header are the tags of the workloads that ran this profile. A string already present is not added
// again, two values of the same name are both kept, and short_image is one of these tags.
func TestWorkloadProfileSpec_HeaderTags(t *testing.T) {
	m, _, _ := newWPManager(t)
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
func TestWorkloadProfileSpec_EvictionTick(t *testing.T) {
	m, _, _ := newWPManager(t)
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

// --- Last anomaly sent, per image tag ---

// --- What we send to the backend ---

// --- Syscalls of the header come from the syscall nodes only ---

// --- The example of the specification ---
