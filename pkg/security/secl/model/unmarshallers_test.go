// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package model holds model related files
package model

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

const (
	syscallsEventByteCount = 64
	// syscallsEventWireBytes is the total tail size of syscall_monitor_event_t on the wire:
	// event_reason (8) + syscalls bitmap (64) + blocked syscalls bitmap (64).
	syscallsEventWireBytes = 8 + 2*syscallsEventByteCount
)

func syscallListEqual(t *testing.T, a, b []Syscall) bool {
mainLoop:
	for _, elemA := range a {
		for _, elemB := range b {
			if elemA == elemB {
				continue mainLoop
			}
		}
		t.Logf("syscall %s is missing", elemA)
		return false
	}
	return true
}

func allSyscallsTest() syscallsEventTest {
	all := syscallsEventTest{
		name: "all_syscalls",
		args: make([]byte, syscallsEventWireBytes),
	}

	for i := 0; i < syscallsEventByteCount*8; i++ {
		all.want = append(all.want, Syscall(i))

		// should be tested in eBPF...
		index := i / 8
		bit := byte(1 << (i % 8))
		all.args[index+8] |= bit
	}

	return all
}

func oneSyscallTest(s Syscall) syscallsEventTest {
	one := syscallsEventTest{
		name: s.String(),
		args: make([]byte, syscallsEventWireBytes),
	}

	// should be tested in eBPF ...
	index := s / 8
	bit := byte(1 << (s % 8))
	one.args[index+8] |= bit

	one.want = []Syscall{s}
	return one
}

type syscallsEventTest struct {
	name    string
	args    []byte
	want    []Syscall
	wantErr error
}

func TestSyscallsEvent_UnmarshalBinary(t *testing.T) {
	tests := []syscallsEventTest{
		{
			name:    "nil_array",
			wantErr: ErrNotEnoughData,
		},
		{
			name: "no_syscall",
			args: make([]byte, syscallsEventWireBytes),
		},
		allSyscallsTest(),
	}

	// add single syscall tests
	for i := 0; i < syscallsEventByteCount*8; i++ {
		tests = append(tests, oneSyscallTest(Syscall(i)))
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &SyscallsEvent{}
			_, err := e.UnmarshalBinary(tt.args)
			if err != nil {
				if err == tt.wantErr {
					return
				}
				assert.Equal(t, nil, err, "expected normal unmarshalling")
			}
			assert.Equal(t, true, syscallListEqual(t, tt.want, e.Syscalls), "invalid list of syscalls: %s, expected: %s", e.Syscalls, tt.want)
			assert.Empty(t, e.BlockedSyscalls, "no syscall should be blocked")
		})
	}
}

func TestSyscallsEvent_UnmarshalBinaryBlockedSyscalls(t *testing.T) {
	data := make([]byte, syscallsEventWireBytes)
	setSyscallBit := func(bitmapOffset int, s Syscall) {
		data[bitmapOffset+int(s)/8] |= byte(1 << (s % 8))
	}
	setSyscallBit(8, SysOpenat)
	setSyscallBit(8, SysClone)
	// clone is both used and blocked, for example when the seccomp filters only block some of its flags
	setSyscallBit(8+syscallsEventByteCount, SysClone)
	setSyscallBit(8+syscallsEventByteCount, SysMount)

	e := &SyscallsEvent{}
	n, err := e.UnmarshalBinary(data)
	assert.NoError(t, err)
	assert.Equal(t, syscallsEventWireBytes, n)
	assert.ElementsMatch(t, []Syscall{SysOpenat, SysClone}, e.Syscalls)
	assert.ElementsMatch(t, []Syscall{SysClone, SysMount}, e.BlockedSyscalls)

	_, err = (&SyscallsEvent{}).UnmarshalBinary(data[:syscallsEventWireBytes-1])
	assert.ErrorIs(t, err, ErrNotEnoughData)
}
