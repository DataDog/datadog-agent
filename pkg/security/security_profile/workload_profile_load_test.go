// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package securityprofile

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	adprotov1 "github.com/DataDog/agent-payload/v5/cws/dumpsv1"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/storage"
)

// wpPersistedProfile returns the persisted form of a workload profile holding every kind of node:
//
//	header 7.2, header 7.4
//	* /usr/bin/proc             7.2  7.4
//	├─ / tmp                    7.2
//	│  └─ / known               7.2
//	├─ ? known                  (groups its requests)
//	│  └─ A                     7.2
//	├─ & AF_INET                (groups its bind and connect nodes)
//	│  ├─ > bind                7.2
//	│  └─ < connect             7.4
//	├─ # openat                 7.4
//	└─ ^ CAP_NET_ADMIN          7.4
//	~ /data                     7.2
func wpPersistedProfile(t *testing.T) *adprotov1.SecurityProfile {
	t.Helper()
	m, _ := newWPManager(t)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := wpInsert(t, m, wpEvent(model.FileOpenEventType, wpTag1, at))
	wpInsert(t, m, wpEvent(model.DNSEventType, wpTag1, at))
	wpInsert(t, m, wpEvent(model.BindEventType, wpTag1, at))
	wpInsert(t, m, wpMount(wpTag1, at, "/data"))
	wpInsert(t, m, wpEvent(model.ConnectEventType, wpTag2, at))
	syscalls := wpEvent(model.SyscallsEventType, wpTag2, at)
	syscalls.Syscalls.Syscalls = []model.Syscall{unix.SYS_OPENAT}
	wpInsert(t, m, syscalls)
	capabilities := wpEvent(model.CapabilitiesEventType, wpTag2, at)
	capabilities.CapabilitiesUsage.Attempted = 1 << unix.CAP_NET_ADMIN
	wpInsert(t, m, capabilities)

	buf, err := p.Encode(config.Profile)
	require.NoError(t, err)
	persisted := &adprotov1.SecurityProfile{}
	require.NoError(t, persisted.UnmarshalVT(buf.Bytes()))
	return persisted
}

// wpLoad decodes a persisted workload profile as the manager loads it from the local storage.
func wpLoad(t *testing.T, persisted *adprotov1.SecurityProfile) (*profile.Profile, error) {
	t.Helper()
	raw, err := persisted.MarshalVT()
	require.NoError(t, err)
	loaded := profile.New(profile.WithObservedRollups(), profile.WithUnattributedActivity())
	return loaded, loaded.DecodeSecurityProfileProtobuf(bytes.NewReader(raw))
}

// A workload profile written in the current format is loaded whole.
func TestWorkloadProfile_LoadKeepsTheCurrentFormat(t *testing.T) {
	persisted := wpPersistedProfile(t)
	loaded, err := wpLoad(t, persisted)
	require.NoError(t, err)

	encoded, err := loaded.Encode(config.Profile)
	require.NoError(t, err)
	reloaded := &adprotov1.SecurityProfile{}
	require.NoError(t, reloaded.UnmarshalVT(encoded.Bytes()))
	assert.Len(t, reloaded.GetProfileContexts(), 2)
	require.Len(t, reloaded.GetTree(), 1)
	assert.Equal(t, persisted.GetTree()[0].SizeVT(), reloaded.GetTree()[0].SizeVT(), "the tree is loaded whole")
	assert.Len(t, reloaded.GetMounts(), 1)
}

// The header of a version that saw no event yet is unset: it is loaded, since no node holds its image tag.
func TestWorkloadProfile_LoadKeepsAnUnsetHeaderWithoutNode(t *testing.T) {
	persisted := wpPersistedProfile(t)
	persisted.ProfileContexts["7.9"] = &adprotov1.ProfileContext{}
	loaded, err := wpLoad(t, persisted)
	require.NoError(t, err)
	assert.Contains(t, loaded.GetVersions(), "7.9")
}

// A workload profile that misses an element of the current format, or holds an invalid one, is not loaded: the
// profile is learned again from scratch.
func TestWorkloadProfile_LoadDropsAnOlderFormat(t *testing.T) {
	process := func(sp *adprotov1.SecurityProfile) *adprotov1.ProcessActivityNode { return sp.GetTree()[0] }
	for name, corrupt := range map[string]func(*adprotov1.SecurityProfile){
		"process without seen": func(sp *adprotov1.SecurityProfile) { process(sp).NodeBase = nil },
		"directory without seen": func(sp *adprotov1.SecurityProfile) {
			process(sp).GetFiles()[0].NodeBase = nil
		},
		"file without seen": func(sp *adprotov1.SecurityProfile) {
			process(sp).GetFiles()[0].GetChildren()[0].NodeBase = nil
		},
		"DNS request without seen": func(sp *adprotov1.SecurityProfile) {
			process(sp).GetDnsNames()[0].GetRequests()[0].NodeBase = nil
		},
		"DNS node without request": func(sp *adprotov1.SecurityProfile) {
			process(sp).GetDnsNames()[0].Requests = nil
		},
		"bind without seen": func(sp *adprotov1.SecurityProfile) {
			process(sp).GetSockets()[0].GetBind()[0].NodeBase = nil
		},
		"connect without seen": func(sp *adprotov1.SecurityProfile) {
			process(sp).GetSockets()[0].GetConnect()[0].NodeBase = nil
		},
		"socket without bind or connect": func(sp *adprotov1.SecurityProfile) {
			process(sp).GetSockets()[0].Bind = nil
			process(sp).GetSockets()[0].Connect = nil
		},
		"syscall without seen":    func(sp *adprotov1.SecurityProfile) { process(sp).GetSyscallNodes()[0].NodeBase = nil },
		"capability without seen": func(sp *adprotov1.SecurityProfile) { process(sp).GetCapabilityNodes()[0].NodeBase = nil },
		"mount without seen":      func(sp *adprotov1.SecurityProfile) { sp.GetMounts()[0].NodeBase = nil },
		"unattributed activity without seen": func(sp *adprotov1.SecurityProfile) {
			sp.UnattributedActivity = &adprotov1.UnattributedActivity{}
		},
		"unattributed activity seen with an image tag without header": func(sp *adprotov1.SecurityProfile) {
			sp.UnattributedActivity = &adprotov1.UnattributedActivity{NodeBase: &adprotov1.NodeBase{
				Seen: map[string]*adprotov1.ImageTagTimes{"unknown": {}},
			}}
		},
		"node seen with an image tag without header": func(sp *adprotov1.SecurityProfile) {
			delete(sp.ProfileContexts, wpTag2)
		},
		"monotonic first seen in a header": func(sp *adprotov1.SecurityProfile) {
			sp.ProfileContexts[wpTag1].FirstSeen = uint64(5 * time.Hour)
		},
		"monotonic last seen in a header": func(sp *adprotov1.SecurityProfile) {
			sp.ProfileContexts[wpTag1].LastSeen = uint64(5 * time.Hour)
		},
		"header with only its first seen set": func(sp *adprotov1.SecurityProfile) {
			sp.ProfileContexts[wpTag1].LastSeen = 0
		},
		"header with only its last seen set": func(sp *adprotov1.SecurityProfile) {
			sp.ProfileContexts[wpTag1].FirstSeen = 0
		},
		"header with a first seen after its last seen": func(sp *adprotov1.SecurityProfile) {
			header := sp.ProfileContexts[wpTag1]
			header.FirstSeen = header.LastSeen + 1
		},
		"unset header of an image tag held by nodes": func(sp *adprotov1.SecurityProfile) {
			sp.ProfileContexts[wpTag1].FirstSeen = 0
			sp.ProfileContexts[wpTag1].LastSeen = 0
		},
		"syscall missing from its header": func(sp *adprotov1.SecurityProfile) {
			sp.ProfileContexts[wpTag2].Syscalls = nil
		},
		"last anomaly sent that isn't per image tag": func(sp *adprotov1.SecurityProfile) {
			process(sp).NodeBase.LastAnomalySent = uint64(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
		},
	} {
		t.Run(name, func(t *testing.T) {
			persisted := wpPersistedProfile(t)
			corrupt(persisted)
			_, err := wpLoad(t, persisted)
			require.Error(t, err)
			assert.True(t, errors.Is(err, profile.ErrIncompatibleProfile), "the profile is dropped: %v", err)
		})
	}
}

// A profile file of an older format is removed from the local storage when the manager loads it: the profile is
// learned again, its new file is the only one left, and it is the one loaded after a restart.
func TestWorkloadProfile_LoadRemovesAnOlderFormatFromTheDisk(t *testing.T) {
	dir := t.TempDir()
	old := wpPersistedProfile(t)
	old.GetTree()[0].NodeBase = nil
	raw, err := old.MarshalVT()
	require.NoError(t, err)
	oldFile := filepath.Join(dir, old.GetMetadata().GetName()+"."+config.Profile.String())
	require.NoError(t, os.WriteFile(oldFile, raw, 0400))

	// the agent starts with the old file on the disk
	m, _ := newWPManager(t)
	m.localStorage, err = storage.NewDirectory(dir, 100)
	require.NoError(t, err)
	m.configuredStorageRequests = perFormatStorageRequests([]config.StorageRequest{
		config.NewStorageRequest(config.LocalStorage, config.Profile, false, dir),
	})

	p := wpInsert(t, m, wpEvent(model.FileOpenEventType, wpTag1, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)))
	assert.NoFileExists(t, oldFile, "the file of the older format is removed")
	assert.NotEqual(t, old.GetMetadata().GetName(), p.Metadata.Name, "the profile is learned again")

	recorder := &gaugeRecorder{values: map[string][]float64{}, tags: map[string][][]string{}}
	m.localStorage.SendDeletedTelemetry(recorder, metrics.MetricSecurityProfileV2LocalStorageProfilesDeleted)
	require.Len(t, recorder.countTags[metrics.MetricSecurityProfileV2LocalStorageProfilesDeleted], 1)
	assert.Contains(t, recorder.countTags[metrics.MetricSecurityProfileV2LocalStorageProfilesDeleted][0], "reason:incompatible_format", "the deletion carries its reason")
	assert.Contains(t, recorder.countTags[metrics.MetricSecurityProfileV2LocalStorageProfilesDeleted][0], "profile_image_name:"+p.GetWorkloadSelector().Image)

	require.NoError(t, m.persistProfile(p))
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1, "the new file is the only one left")

	// after a restart, the new file is loaded
	restarted, err := storage.NewDirectory(dir, 100)
	require.NoError(t, err)
	selector := p.GetWorkloadSelector()
	require.NotNil(t, selector)
	reloaded := profile.New(profile.WithObservedRollups(), profile.WithUnattributedActivity())
	ok, err := restarted.Load(selector, reloaded)
	require.NoError(t, err)
	require.True(t, ok, "the new file is loaded")
	assert.Equal(t, p.Metadata.Name, reloaded.Metadata.Name)
}
