// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && ebpf_bindata

// Package tests holds tests related files
package tests

import (
	"testing"

	"github.com/safchain/baloum/pkg/baloum"
)

func TestSyscallUsageRecord(t *testing.T) {
	var ctx baloum.StdContext
	code, err := newVM(t).RunProgram(&ctx, "test/syscall_usage_record")
	if err != nil || code != 1 {
		t.Errorf("unexpected error: %v, %d", err, code)
	}
}

func TestSyscallUsageRecordBlocked(t *testing.T) {
	var ctx baloum.StdContext
	code, err := newVM(t).RunProgram(&ctx, "test/syscall_usage_record_blocked")
	if err != nil || code != 1 {
		t.Errorf("unexpected error: %v, %d", err, code)
	}
}

func TestSyscallUsageExcluded(t *testing.T) {
	var ctx baloum.StdContext
	code, err := newVM(t).RunProgram(&ctx, "test/syscall_usage_excluded")
	if err != nil || code != 1 {
		t.Errorf("unexpected error: %v, %d", err, code)
	}
}
