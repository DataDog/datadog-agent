// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !windows

package allowedpaths

import (
	"errors"
	"os"
)

// openPinned is Windows-only. It refuses before touching the filesystem, so
// no path is opened or resolved on other platforms.
func (s *Sandbox) openPinned(path, _ string) (PinnedFile, error) {
	return nil, &os.PathError{Op: "pin", Path: path, Err: errors.ErrUnsupported}
}
