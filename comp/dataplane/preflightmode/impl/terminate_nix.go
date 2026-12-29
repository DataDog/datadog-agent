// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || darwin

package preflightmodeimpl

import (
	"os"
	"syscall"
)

// requestStop asks ADP to shut down gracefully.
//
// SIGINT, because every ADP version handles it. ADP 1.6.0 and later handle SIGTERM as well, and
// both signals start the same graceful shutdown (wait_for_shutdown_signal in saluki's
// lib/saluki-app/src/util.rs). ADP 1.5.x and earlier handle only SIGINT: there SIGTERM falls
// through to the default disposition and kills the process outright, which loses the graceful
// shutdown the pre-flight exists to exercise.
func requestStop(p *os.Process) error {
	return p.Signal(syscall.SIGINT)
}
