// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build aix

// Package user provides helpers to change the user of the process.
package user

import (
	"errors"
	"syscall"
)

// ErrRootRequired is the error returned when an operation requires root privileges.
var ErrRootRequired = errors.New("operation requires root privileges")

// IsRoot returns true if the process is running as root.
func IsRoot() bool {
	return syscall.Getuid() == 0
}

// RootToDatadogAgent is a noop on AIX: the daemon runs as root there, like on
// Windows and macOS. It restarts SRC subsystems and flips symlinks in /etc,
// and running unprivileged brings no security win worth the extra AIX
// specifics (SRC environment handling, saved-uid semantics).
func RootToDatadogAgent() error {
	return nil
}

// DatadogAgentToRoot is a noop on AIX, see RootToDatadogAgent.
func DatadogAgentToRoot() error {
	return nil
}
