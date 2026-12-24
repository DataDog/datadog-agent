// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package utils

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// openHandle is the flag that opens a file for its metadata alone.
const openHandle = unix.O_PATH

// reopen opens for reading the regular file of the handle p.
func reopen(p *os.File) (*os.File, error) {
	return os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", p.Fd()), os.O_RDONLY|unix.O_NONBLOCK, 0)
}
