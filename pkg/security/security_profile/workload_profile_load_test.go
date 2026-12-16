// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package securityprofile

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	adprotov1 "github.com/DataDog/agent-payload/v5/cws/dumpsv1"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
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
	at := time.Unix(1000, 0)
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
		"node seen with an image tag without header": func(sp *adprotov1.SecurityProfile) {
			delete(sp.ProfileContexts, wpTag2)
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
