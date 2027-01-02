// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

// Package windows collects local Windows desktop sessions through WTS.
package windows

import (
	"errors"
	"fmt"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	vdimodel "github.com/DataDog/datadog-agent/pkg/vdi/model"
)

const (
	wtsSessionInfoClass      = 24
	wtsClientProtocolType    = 16
	wtsTypeSessionInfoLevel1 = 2
)

var (
	wtsapi32                       = windows.NewLazySystemDLL("wtsapi32.dll")
	procWTSQuerySessionInformation = wtsapi32.NewProc("WTSQuerySessionInformationW")
	procWTSEnumerateSessionsEx     = wtsapi32.NewProc("WTSEnumerateSessionsExW")
	procWTSFreeMemoryEx            = wtsapi32.NewProc("WTSFreeMemoryExW")
)

// wtsSessionInfo1 matches WTS_SESSION_INFO_1W. Its strings belong to the WTS allocation.
type wtsSessionInfo1 struct {
	ExecEnvID   uint32
	State       uint32
	SessionID   uint32
	SessionName *uint16
	HostName    *uint16
	UserName    *uint16
	DomainName  *uint16
	FarmName    *uint16
}

type wtsInfo struct {
	State              uint32
	SessionID          uint32
	IncomingBytes      uint32
	OutgoingBytes      uint32
	IncomingFrames     uint32
	OutgoingFrames     uint32
	IncomingCompressed uint32
	OutgoingCompressed uint32
	WinStationName     [32]uint16
	Domain             [17]uint16
	UserName           [21]uint16
	ConnectTime        int64
	DisconnectTime     int64
	LastInputTime      int64
	LogonTime          int64
	CurrentTime        int64
}

type wtsAPI interface {
	enumerateSessions() ([]vdimodel.WindowsSession, error)
	queryProtocol(sessionID uint32) (uint16, error)
	queryInfo(sessionID uint32) (wtsInfo, error)
}

type nativeWTS struct{}

// EnumerateSessions returns the current local Windows desktop sessions.
func EnumerateSessions() ([]vdimodel.WindowsSession, error) {
	return enumerateSessions(nativeWTS{})
}

func enumerateSessions(api wtsAPI) ([]vdimodel.WindowsSession, error) {
	raw, err := api.enumerateSessions()
	if err != nil {
		return nil, err
	}

	sessions := make([]vdimodel.WindowsSession, 0, len(raw))
	for _, session := range raw {
		info, infoErr := api.queryInfo(session.WindowsSessionID)
		protocol, protocolErr := api.queryProtocol(session.WindowsSessionID)
		// A logoff between enumeration and enrichment is normal. Other query
		// failures must retain the session so eligibility can remain partial.
		if errors.Is(errors.Join(infoErr, protocolErr), windows.ERROR_CTX_WINSTATION_NOT_FOUND) {
			continue
		}
		if infoErr == nil {
			session.LogonAt = windowsTimestamp(info.LogonTime)
			session.LastInputAt = windowsTimestamp(info.LastInputTime)
		}
		if protocolErr == nil {
			switch protocol {
			case 0:
				session.Protocol = "console"
			case 2:
				session.Protocol = vdimodel.ProtocolRDP
			default:
				session.Protocol = fmt.Sprintf("unknown_%d", protocol)
			}
		}
		sessions = append(sessions, session)
	}
	return sessions, nil
}

func (nativeWTS) enumerateSessions() (sessions []vdimodel.WindowsSession, err error) {
	var buffer *wtsSessionInfo1
	var count uint32
	level := uint32(1)
	success, _, callErr := procWTSEnumerateSessionsEx.Call(
		0,
		uintptr(unsafe.Pointer(&level)),
		0,
		uintptr(unsafe.Pointer(&buffer)),
		uintptr(unsafe.Pointer(&count)),
	)
	if success == 0 {
		return nil, fmt.Errorf("WTSEnumerateSessionsExW failed: %w", normalizeCallError(callErr))
	}
	if buffer != nil {
		defer func() {
			success, _, callErr := procWTSFreeMemoryEx.Call(wtsTypeSessionInfoLevel1, uintptr(unsafe.Pointer(buffer)), uintptr(count))
			if success == 0 {
				sessions = nil
				err = fmt.Errorf("WTSFreeMemoryExW failed: %w", normalizeCallError(callErr))
			}
		}()
	}
	if count == 0 {
		return nil, nil
	}
	if buffer == nil {
		return nil, errors.New("WTSEnumerateSessionsExW returned an empty response")
	}
	return copySessionInfo(unsafe.Slice(buffer, count)), nil
}

func copySessionInfo(raw []wtsSessionInfo1) []vdimodel.WindowsSession {
	sessions := make([]vdimodel.WindowsSession, len(raw))
	for i, session := range raw {
		// Copy all strings before WTSFreeMemoryExW releases the enumeration.
		sessions[i] = vdimodel.WindowsSession{
			WindowsSessionID: session.SessionID,
			State:            stateName(session.State),
			Name:             windows.UTF16PtrToString(session.SessionName),
			User:             windows.UTF16PtrToString(session.UserName),
			Domain:           windows.UTF16PtrToString(session.DomainName),
		}
	}
	return sessions
}

func (nativeWTS) queryInfo(sessionID uint32) (wtsInfo, error) {
	var buffer *wtsInfo
	var bytesReturned uint32
	success, _, callErr := procWTSQuerySessionInformation.Call(
		0,
		uintptr(sessionID),
		wtsSessionInfoClass,
		uintptr(unsafe.Pointer(&buffer)),
		uintptr(unsafe.Pointer(&bytesReturned)),
	)
	if success == 0 {
		return wtsInfo{}, normalizeCallError(callErr)
	}
	if buffer == nil {
		return wtsInfo{}, errors.New("WTSSessionInfo returned an empty response")
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(buffer)))
	if bytesReturned < uint32(unsafe.Sizeof(wtsInfo{})) {
		return wtsInfo{}, errors.New("WTSSessionInfo response was truncated")
	}
	return *buffer, nil
}

func windowsTimestamp(value int64) *time.Time {
	if value <= 0 {
		return nil
	}
	const windowsToUnix100ns = int64(116444736000000000)
	unix100ns := value - windowsToUnix100ns
	if unix100ns <= 0 {
		return nil
	}
	timestamp := time.Unix(unix100ns/10_000_000, (unix100ns%10_000_000)*100).UTC()
	return &timestamp
}

func stateName(state uint32) string {
	names := [...]string{
		windows.WTSActive:       "active",
		windows.WTSConnected:    "connected",
		windows.WTSConnectQuery: "connect_query",
		windows.WTSShadow:       "shadow",
		windows.WTSDisconnected: "disconnected",
		windows.WTSIdle:         "idle",
		windows.WTSListen:       "listen",
		windows.WTSReset:        "reset",
		windows.WTSDown:         "down",
		windows.WTSInit:         "init",
	}
	if int(state) < len(names) {
		return names[state]
	}
	return fmt.Sprintf("unknown_%d", state)
}

func normalizeCallError(err error) error {
	if err == nil || errors.Is(err, syscall.Errno(0)) {
		return syscall.EINVAL
	}
	return err
}

func (nativeWTS) queryProtocol(sessionID uint32) (uint16, error) {
	var buffer *uint16
	var bytesReturned uint32
	success, _, callErr := procWTSQuerySessionInformation.Call(
		0, uintptr(sessionID), uintptr(wtsClientProtocolType),
		uintptr(unsafe.Pointer(&buffer)), uintptr(unsafe.Pointer(&bytesReturned)),
	)
	if success == 0 {
		return 0, normalizeCallError(callErr)
	}
	if buffer == nil {
		return 0, errors.New("WTSClientProtocolType returned an empty response")
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(buffer)))
	if bytesReturned < 2 {
		return 0, errors.New("WTSClientProtocolType response was truncated")
	}
	return *buffer, nil
}
