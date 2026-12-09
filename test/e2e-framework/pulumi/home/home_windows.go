// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package home

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// realPath resolves junctions too, unlike filepath.EvalSymlinks.
func realPath(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(windows.Handle(f.Fd()), &buf[0], uint32(len(buf)), 0)
	if err != nil {
		return "", err
	}
	if n >= uint32(len(buf)) {
		return "", fmt.Errorf("final path of %s: got %d characters, want at most %d", path, n, len(buf)) // NUL included
	}
	return windows.UTF16ToString(buf[:n]), nil
}
