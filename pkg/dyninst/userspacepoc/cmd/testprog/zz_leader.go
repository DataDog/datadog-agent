// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package main

import (
	"os"
	"syscall"
)

// With TESTPROG_EXIT_LEADER set, the thread group leader exits and main runs
// on another thread. Until the process exits, the leader stays in
// /proc/self/task as a zombie, which the runtime's signal-based stop of the
// world must skip. This file's name puts its init last in the package:
// package main's init holds the leader, so main runs from a goroutine once
// the leader is gone.
func init() {
	if os.Getenv("TESTPROG_EXIT_LEADER") == "" {
		return
	}
	go func() {
		main()
		os.Exit(0)
	}()
	// A plain exit, not exit_group: only this thread ends. syscall.Syscall
	// gives up the P, so the rest of the program goes on.
	syscall.Syscall(syscall.SYS_EXIT, 0, 0, 0)
}
