// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package serializers

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

type syscallsTestPayload struct {
	Syscalls        []SyscallSerializer `json:"syscalls"`
	BlockedSyscalls []SyscallSerializer `json:"blocked_syscalls"`
	Process         struct {
		Syscalls        []SyscallSerializer `json:"syscalls"`
		BlockedSyscalls []SyscallSerializer `json:"blocked_syscalls"`
	} `json:"process"`
}

func marshalSyscallsTestEvent(t *testing.T, syscalls model.SyscallsEvent) (syscallsTestPayload, map[string]json.RawMessage) {
	t.Helper()
	event := newFileCapabilitiesTestEvent()
	event.Type = uint32(model.SyscallsEventType)
	event.Syscalls = syscalls

	data, err := MarshalEvent(event, nil, newTestScrubber(t))
	require.NoError(t, err)

	var payload syscallsTestPayload
	require.NoError(t, json.Unmarshal(data, &payload))
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &fields))
	return payload, fields
}

func TestSyscallsEventSerializationBlockedSyscalls(t *testing.T) {
	payload, _ := marshalSyscallsTestEvent(t, model.SyscallsEvent{
		Syscalls:        []model.Syscall{model.SysOpenat},
		BlockedSyscalls: []model.Syscall{model.SysMount},
	})

	openat := []SyscallSerializer{{ID: int(model.SysOpenat), Name: model.SysOpenat.String()}}
	mount := []SyscallSerializer{{ID: int(model.SysMount), Name: model.SysMount.String()}}
	assert.Equal(t, openat, payload.Syscalls)
	assert.Equal(t, mount, payload.BlockedSyscalls)
	assert.Equal(t, openat, payload.Process.Syscalls)
	assert.Equal(t, mount, payload.Process.BlockedSyscalls)
}

func TestSyscallsEventSerializationNoBlockedSyscalls(t *testing.T) {
	payload, fields := marshalSyscallsTestEvent(t, model.SyscallsEvent{
		Syscalls: []model.Syscall{model.SysOpenat},
	})

	assert.NotContains(t, fields, "blocked_syscalls", "the field must be omitted when no syscall was blocked")
	assert.Nil(t, payload.Process.BlockedSyscalls)
	assert.Len(t, payload.Syscalls, 1)
}
