// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !linux

package allowedpaths

import (
	"io/fs"
	"os"
)

func rootProcFSStatus(_ *os.Root) procFSStatus {
	return procFSNo
}

func isProcFSMagicLink(_ *root, _ string, _ fs.FileInfo, _ string) bool {
	return false
}

// IsProcFSMagicLink always returns false on non-Linux platforms.
func (s *Sandbox) IsProcFSMagicLink(_, _ string) bool {
	return false
}
