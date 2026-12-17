// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package windows

import (
	"errors"
	"fmt"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"

	"github.com/DataDog/datadog-agent/pkg/vdi/model"
	"github.com/DataDog/datadog-agent/pkg/vdi/provider/avd"
)

type fakeWTS struct {
	sessions     []model.WindowsSession
	enumerateErr error
	info         map[uint32]wtsInfo
	protocols    map[uint32]uint16
	queryErrors  map[uint32]error
}

func (f fakeWTS) enumerateSessions() ([]model.WindowsSession, error) {
	return f.sessions, f.enumerateErr
}

func (f fakeWTS) queryInfo(sessionID uint32) (wtsInfo, error) {
	if err := f.queryErrors[wtsSessionInfoClass]; err != nil {
		return wtsInfo{}, err
	}
	value, ok := f.info[sessionID]
	if !ok {
		return wtsInfo{}, errors.New("information unavailable")
	}
	return value, nil
}

func TestEnumerateSessions(t *testing.T) {
	windowsEpoch := int64(116444736000000000)
	sessions, err := enumerateSessions(fakeWTS{
		sessions: []model.WindowsSession{
			{WindowsSessionID: 4, State: "active", User: "alice", Domain: "EXAMPLE", Name: "rdp-tcp#4"},
			{WindowsSessionID: 5, State: "disconnected"},
		},
		protocols: map[uint32]uint16{4: 2, 5: 0},
		info: map[uint32]wtsInfo{
			4: {
				LogonTime:     windowsEpoch + int64(5*time.Second/(100*time.Nanosecond)),
				LastInputTime: windowsEpoch + int64(10*time.Second/(100*time.Nanosecond)),
			},
		},
	})

	require.NoError(t, err)
	require.Len(t, sessions, 2)
	require.Equal(t, uint32(4), sessions[0].WindowsSessionID)
	require.Equal(t, "alice", sessions[0].User)
	require.Equal(t, "EXAMPLE", sessions[0].Domain)
	require.Equal(t, "rdp-tcp#4", sessions[0].Name)
	require.Equal(t, "active", sessions[0].State)
	require.Equal(t, "rdp", sessions[0].Protocol)
	require.Equal(t, "console", sessions[1].Protocol)
	require.Equal(t, time.Unix(5, 0).UTC(), *sessions[0].LogonAt)
	require.Equal(t, time.Unix(10, 0).UTC(), *sessions[0].LastInputAt)
	require.Equal(t, uint32(5), sessions[1].WindowsSessionID)
	require.Equal(t, "disconnected", sessions[1].State)
	require.Empty(t, sessions[1].User)
	require.Nil(t, sessions[1].LogonAt)
}

func TestEnumerateSessionsReturnsEnumerationError(t *testing.T) {
	_, err := enumerateSessions(fakeWTS{enumerateErr: errors.New("enumeration failed")})
	require.EqualError(t, err, "enumeration failed")
}

func TestSessionsThatLogOffDuringEnrichmentAreSkipped(t *testing.T) {
	for _, state := range []string{"active", "disconnected"} {
		for _, infoClass := range []uint32{wtsSessionInfoClass, wtsClientProtocolType} {
			t.Run(fmt.Sprintf("state=%s/class=%d", state, infoClass), func(t *testing.T) {
				sessions, err := enumerateSessions(fakeWTS{
					sessions:    []model.WindowsSession{{WindowsSessionID: 3, State: state, User: "alice", Domain: "EXAMPLE", Name: "rdp-tcp#3"}},
					info:        map[uint32]wtsInfo{3: {}},
					protocols:   map[uint32]uint16{3: 2},
					queryErrors: map[uint32]error{infoClass: fmt.Errorf("session query: %w", windows.ERROR_CTX_WINSTATION_NOT_FOUND)},
				})
				require.NoError(t, err)
				require.Empty(t, sessions)
			})
		}
	}
}

func TestDisconnectedSessionQueryFailuresMakeInventoryPartial(t *testing.T) {
	sessions, err := enumerateSessions(fakeWTS{
		sessions: []model.WindowsSession{{WindowsSessionID: 3, State: "disconnected"}},
	})
	require.NoError(t, err)
	require.Len(t, sessions, 1)

	inventory := avd.FromWindowsInventory(model.WindowsInventory{
		SourceStatus: model.SourceStatus{Status: model.StatusOK},
		Sessions:     sessions,
	})
	require.Equal(t, model.StatusPartial, inventory.Status)
	require.Empty(t, inventory.Sessions)
}

func TestStateName(t *testing.T) {
	require.Equal(t, "active", stateName(windows.WTSActive))
	require.Equal(t, "disconnected", stateName(windows.WTSDisconnected))
	require.Equal(t, "unknown_99", stateName(99))
}

func TestWindowsTimestamp(t *testing.T) {
	require.Nil(t, windowsTimestamp(0))
	windowsEpoch := int64(116444736000000000)
	result := windowsTimestamp(windowsEpoch + int64(5*time.Second/(100*time.Nanosecond)))
	require.NotNil(t, result)
	require.Equal(t, time.Unix(5, 0).UTC(), *result)
}

func TestWTSInfoLayout(t *testing.T) {
	var info wtsInfo
	require.Equal(t, uintptr(216), unsafe.Sizeof(info))
	require.Equal(t, uintptr(176), unsafe.Offsetof(info.ConnectTime))
}

func TestWTSSessionInfo1Layout(t *testing.T) {
	var info wtsSessionInfo1
	if unsafe.Sizeof(uintptr(0)) == 8 {
		require.Equal(t, uintptr(56), unsafe.Sizeof(info))
		require.Equal(t, uintptr(16), unsafe.Offsetof(info.SessionName))
	} else {
		require.Equal(t, uintptr(32), unsafe.Sizeof(info))
		require.Equal(t, uintptr(12), unsafe.Offsetof(info.SessionName))
	}
	require.Equal(t, uintptr(8), unsafe.Offsetof(info.SessionID))
}

func TestCopySessionInfoOwnsEnumerationStrings(t *testing.T) {
	name, err := windows.UTF16FromString("RDP-Tcp#4")
	require.NoError(t, err)
	user, err := windows.UTF16FromString("André")
	require.NoError(t, err)
	domain, err := windows.UTF16FromString("EXAMPLE")
	require.NoError(t, err)
	sessions := copySessionInfo([]wtsSessionInfo1{
		{SessionID: 4, State: windows.WTSActive, SessionName: &name[0], UserName: &user[0], DomainName: &domain[0]},
		{SessionID: 5, State: windows.WTSDisconnected},
	})
	// WTS owns these buffers and releases them as soon as enumeration returns.
	for _, buffer := range [][]uint16{name, user, domain} {
		clear(buffer)
	}
	require.Equal(t, []model.WindowsSession{
		{WindowsSessionID: 4, State: "active", Name: "RDP-Tcp#4", User: "André", Domain: "EXAMPLE"},
		{WindowsSessionID: 5, State: "disconnected"},
	}, sessions)
}

func (f fakeWTS) queryProtocol(sessionID uint32) (uint16, error) {
	if err := f.queryErrors[wtsClientProtocolType]; err != nil {
		return 0, err
	}
	protocol, ok := f.protocols[sessionID]
	if !ok {
		return 0, errors.New("protocol unavailable")
	}
	return protocol, nil
}
