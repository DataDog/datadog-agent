// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package usersessions holds model related to the user sessions resolver
package usersessions

import (
	"errors"
	"strings"
	"testing"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model/usersession"
)

func Test_parseSSHLogLine(t *testing.T) {
	tests := []struct {
		name               string
		logLine            string
		expectedIP         string
		expectedPort       string
		expectedAuthMethod int
		expectedPublicKey  string
		expectedSSHDPid    string
		shouldAddToLRU     bool
	}{
		{
			name:               "ISO 8601 timestamp format with sshd",
			logLine:            "2025-11-05T10:00:25.279861+01:00 lima-dev sshd[1234]: Accepted publickey for lima from 192.168.5.2 port 38835 ssh2: ED25519 SHA256:J3I5W45pnQtan5u0m27HWzyqAMZfTbG+nRet/pzzylU",
			expectedIP:         "192.168.5.2",
			expectedPort:       "38835",
			expectedAuthMethod: int(usersession.SSHAuthMethodPublicKey),
			expectedPublicKey:  "J3I5W45pnQtan5u0m27HWzyqAMZfTbG+nRet/pzzylU",
			expectedSSHDPid:    "1234",
			shouldAddToLRU:     true,
		},
		{
			name:               "Traditional syslog timestamp format with sshd",
			logLine:            "Nov  5 09:59:44 lima-centos7-9-x64 sshd[5678]: Accepted publickey for lima from 192.168.5.2 port 38835 ssh2: ED25519 SHA256:J3I5W45pnQtan5u0m27HWzyqAMZfTbG+nRet/pzzylU",
			expectedIP:         "192.168.5.2",
			expectedPort:       "38835",
			expectedAuthMethod: int(usersession.SSHAuthMethodPublicKey),
			expectedPublicKey:  "J3I5W45pnQtan5u0m27HWzyqAMZfTbG+nRet/pzzylU",
			expectedSSHDPid:    "5678",
			shouldAddToLRU:     true,
		},
		{
			name:               "Password authentication",
			logLine:            "Nov  5 09:59:44 lima-centos7-9-x64 sshd[5678]: Accepted password for testuser from 10.0.0.1 port 12345 ssh2",
			expectedIP:         "10.0.0.1",
			expectedPort:       "12345",
			expectedAuthMethod: int(usersession.SSHAuthMethodPassword),
			expectedPublicKey:  "",
			expectedSSHDPid:    "5678",
			shouldAddToLRU:     true,
		},
		{
			name:           "Invalid log line - not sshd",
			logLine:        "Nov  5 09:59:44 lima-centos7-9-x64 sudo: Accepted publickey for lima from 192.168.5.2 port 38835 ssh2: ED25519 SHA256:J3I5W45pnQtan5u0m27HWzyqAMZfTbG+nRet/pzzylU",
			shouldAddToLRU: false,
		},
		{
			name:           "Invalid log line - too short",
			logLine:        "Nov  5 09:59:44",
			shouldAddToLRU: false,
		},
		{
			name:           "Invalid log line - not an Accepted event",
			logLine:        "Nov  5 09:59:44 lima-centos7-9-x64 sshd[5678]: Failed password for invalid user admin from 192.168.5.2 port 38835 ssh2",
			shouldAddToLRU: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sshSessionParsed, err := lru.New[SSHSessionKey, SSHSessionValue](100)
			require.NoError(t, err)

			parseSSHLogLine(tt.logLine, sshSessionParsed)

			if tt.shouldAddToLRU {
				key := SSHSessionKey{
					SSHDPid: tt.expectedSSHDPid,
					IP:      tt.expectedIP,
					Port:    tt.expectedPort,
				}

				value, found := sshSessionParsed.Get(key)
				assert.True(t, found, "SSH Session must be in LRU")

				if found {
					assert.Equal(t, tt.expectedAuthMethod, value.AuthenticationMethod, "Authentication method must match")
					assert.Equal(t, tt.expectedPublicKey, value.PublicKey, "Public key must match")
				}
			} else {
				assert.Equal(t, 0, sshSessionParsed.Len(), "LRU must be empty")
			}
		})
	}
}

func Test_SSHSessionsResolvable(t *testing.T) {
	resolver, err := NewResolver(64, true)
	require.NoError(t, err)

	// no auth log tailer started, nothing will ever populate the session cache
	assert.False(t, resolver.SSHSessionsResolvable())

	resolver.sshLogReader = &incrementalFileReader{path: "/var/log/auth.log"}
	assert.True(t, resolver.SSHSessionsResolvable())
}

func Test_SSHSessionUnresolved(t *testing.T) {
	key := SSHSessionKey{SSHDPid: "4242", IP: "127.0.0.1", Port: "38835"}

	t.Run("ssh disabled", func(t *testing.T) {
		resolver, err := NewResolver(64, false)
		require.NoError(t, err)

		// must not panic nor report anything when the ssh cache is not initialized
		resolver.MarkSSHSessionUnresolved(key)
		assert.False(t, resolver.IsSSHSessionUnresolved(key))
	})

	t.Run("ssh enabled", func(t *testing.T) {
		resolver, err := NewResolver(64, true)
		require.NoError(t, err)

		assert.False(t, resolver.IsSSHSessionUnresolved(key), "session must not be flagged yet")

		resolver.MarkSSHSessionUnresolved(key)
		assert.True(t, resolver.IsSSHSessionUnresolved(key), "session must be flagged")
		_, ok := resolver.GetSSHSession(key)
		assert.False(t, ok, "a flagged session must not be reported as resolved")

		other := SSHSessionKey{SSHDPid: "4243", IP: "127.0.0.1", Port: "38835"}
		assert.False(t, resolver.IsSSHSessionUnresolved(other), "other sessions must not be flagged")

		// the auth log line eventually shows up
		resolver.sshSessionParsed.Add(key, SSHSessionValue{AuthenticationMethod: 1})
		assert.False(t, resolver.IsSSHSessionUnresolved(key), "a parsed session must not be flagged anymore")
		_, ok = resolver.GetSSHSession(key)
		assert.True(t, ok, "a parsed session must be resolved")
	})
}

var errSegmentNotFound = errors.New("segment not found")

// fakeSessionsMap mimics the user_sessions eBPF map and records the cursors read
type fakeSessionsMap struct {
	segments map[UserSessionKey][]byte
	cursors  []byte
}

func newFakeSessionsMap() *fakeSessionsMap {
	return &fakeSessionsMap{segments: make(map[UserSessionKey][]byte)}
}

func (m *fakeSessionsMap) add(id uint64, cursor byte, payload string) {
	data := make([]byte, 256)
	data[0] = byte(usersession.UserSessionTypeK8S)
	copy(data[1:240], payload)
	m.segments[UserSessionKey{ID: id, Cursor: cursor}] = data
}

func (m *fakeSessionsMap) Lookup(key, valueOut interface{}) error {
	// keep the test finite if the reader never stops on its own
	if len(m.cursors) >= 1024 {
		return errSegmentNotFound
	}
	k := *key.(*UserSessionKey)
	m.cursors = append(m.cursors, k.Cursor)
	data, ok := m.segments[k]
	if !ok {
		return errSegmentNotFound
	}
	return valueOut.(*UserSessionData).UnmarshalBinary(data)
}

func newTestK8SResolver(t *testing.T, m *fakeSessionsMap) *Resolver {
	resolver, err := NewResolver(64, false)
	require.NoError(t, err)
	resolver.userSessionsMap = m
	return resolver
}

func Test_ResolveK8SUserSession(t *testing.T) {
	const id = uint64(42)

	t.Run("segments are concatenated", func(t *testing.T) {
		m := newFakeSessionsMap()
		m.add(id, 1, `{"username":"ali`)
		m.add(id, 2, `ce","uid":"1234","gro`)
		m.add(id, 3, `ups":["dev","ops"]}`)
		resolver := newTestK8SResolver(t, m)

		ctx := resolver.ResolveK8SUserSession(id)
		require.NotNil(t, ctx)
		assert.Equal(t, "alice", ctx.K8SUsername)
		assert.Equal(t, "1234", ctx.K8SUID)
		assert.Equal(t, []string{"dev", "ops"}, ctx.K8SGroups)
		assert.True(t, ctx.K8SResolved)
		assert.Equal(t, []byte{1, 2, 3, 4}, m.cursors)

		assert.Same(t, ctx, resolver.ResolveK8SUserSession(id), "resolved session must be cached")
		assert.Len(t, m.cursors, 4, "cached session must not be read again")
	})

	t.Run("unknown session", func(t *testing.T) {
		m := newFakeSessionsMap()
		resolver := newTestK8SResolver(t, m)

		assert.Nil(t, resolver.ResolveK8SUserSession(id))
		assert.Equal(t, []byte{1}, m.cursors)
	})

	t.Run("every cursor value present", func(t *testing.T) {
		m := newFakeSessionsMap()
		for cursor := 0; cursor <= 255; cursor++ {
			m.add(id, byte(cursor), strings.Repeat("A", 239))
		}
		resolver := newTestK8SResolver(t, m)

		assert.Nil(t, resolver.ResolveK8SUserSession(id))
		assert.Len(t, m.cursors, 255, "each cursor from 1 to 255 must be read once")
		assert.NotContains(t, m.cursors, byte(0))
	})

	t.Run("last segment at cursor 255", func(t *testing.T) {
		m := newFakeSessionsMap()
		m.add(id, 0, `"unexpected"`)
		for cursor := 1; cursor < 255; cursor++ {
			m.add(id, byte(cursor), " ")
		}
		m.add(id, 255, `{"username":"alice"}`)
		resolver := newTestK8SResolver(t, m)

		ctx := resolver.ResolveK8SUserSession(id)
		require.NotNil(t, ctx)
		assert.Equal(t, "alice", ctx.K8SUsername)
		assert.Len(t, m.cursors, 255)
	})
}

func Test_HandleSSHUserSessionFromPCE(t *testing.T) {
	t.Run("nil pce does not panic", func(t *testing.T) {
		resolver, err := NewResolver(64, true)
		require.NoError(t, err)

		assert.NotPanics(t, func() {
			resolver.HandleSSHUserSessionFromPCE(nil)
		})
	})

	t.Run("nil envs entry does not panic", func(t *testing.T) {
		resolver, err := NewResolver(64, true)
		require.NoError(t, err)

		parent := model.NewProcessCacheEntry()
		parent.Pid = 100
		parent.Comm = "sshd"

		child := model.NewProcessCacheEntry()
		child.Pid = 200
		child.Comm = "bash"
		child.SetForkParent(parent)
		require.Nil(t, child.EnvsEntry)

		resolver.HandleSSHUserSessionFromPCE(child)
		assert.NotZero(t, child.UserSession.SSHSessionID)
		assert.Zero(t, child.UserSession.SSHClientPort)
		assert.Zero(t, child.UserSession.SSHDPid)
	})

	t.Run("extracts ssh client from envs entry", func(t *testing.T) {
		resolver, err := NewResolver(64, true)
		require.NoError(t, err)

		sshdRoot := model.NewProcessCacheEntry()
		sshdRoot.Pid = 100
		sshdRoot.Comm = "sshd"

		sshdChild := model.NewProcessCacheEntry()
		sshdChild.Pid = 101
		sshdChild.Comm = "sshd-session"
		sshdChild.SetExecParent(sshdRoot)

		shell := model.NewProcessCacheEntry()
		shell.Pid = 200
		shell.Comm = "bash"
		shell.EnvsEntry = &model.EnvsEntry{
			Values: []string{"PATH=/usr/bin", "SSH_CLIENT=192.168.5.2 38835 22"},
		}
		shell.SetExecParent(sshdChild)

		resolver.HandleSSHUserSessionFromPCE(shell)
		assert.NotZero(t, shell.UserSession.SSHSessionID)
		assert.Equal(t, "192.168.5.2", shell.UserSession.SSHClientIP.IP.String())
		assert.Equal(t, 38835, shell.UserSession.SSHClientPort)
		assert.Equal(t, uint32(100), shell.UserSession.SSHDPid)
	})

	t.Run("sshd parent without ancestor does not panic", func(t *testing.T) {
		resolver, err := NewResolver(64, true)
		require.NoError(t, err)

		shell := model.NewProcessCacheEntry()
		shell.Pid = 200
		shell.Comm = "bash"
		shell.Parent = &model.Process{Comm: "sshd"}
		shell.EnvsEntry = &model.EnvsEntry{
			Values: []string{"SSH_CLIENT=192.168.5.2 38835 22"},
		}

		resolver.HandleSSHUserSessionFromPCE(shell)
		assert.NotZero(t, shell.UserSession.SSHSessionID)
		assert.Equal(t, "192.168.5.2", shell.UserSession.SSHClientIP.IP.String())
		assert.Equal(t, 38835, shell.UserSession.SSHClientPort)
		assert.Zero(t, shell.UserSession.SSHDPid)
	})
}
