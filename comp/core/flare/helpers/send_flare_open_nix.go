// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !windows

package helpers

import "os"

// openArchive has no deadline: a stalled open(2) keeps the upload goroutine, then the descriptor, until the
// filesystem responds, after SendTo has returned.
func openArchive(path string) (*os.File, error) {
	return os.Open(path)
}
