// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package checks

func GetTestGroupID(groupID int32) func() int32 {
	return func() int32 {
		return groupID
	}
}

// GetChunkingOption returns chunking and no chunking RunOptions
func GetChunkingOption(noChunking bool) *RunOptions {
	return &RunOptions{RunStandard: true, NoChunking: noChunking}
}
