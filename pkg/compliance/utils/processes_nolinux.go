// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !linux

package utils

import (
	"errors"

	"github.com/moby/sys/mountinfo"
)

// ContainerID wraps a string representing a container identifier.
type ContainerID string

// GetProcessContainerID returns the container ID associated with the given
// process ID. Returns an empty string if no container found.
func GetProcessContainerID(_ int32) (ContainerID, bool) {
	return "", false
}

// GetProcessRootPath returns the process root path of the given PID.
func GetProcessRootPath(_ int32) (string, bool) {
	return "", false
}

// GetContainerOverlayPath tries to extract the directory mounted as root
// mountpoint of the given process.
func GetContainerOverlayPath(_ int32) (string, error) {
	return "", errors.New("not implemented")
}

// GetProcessMounts returns the mounts of the given PID. It returns nil on this
// platform, where the loaders read files at the paths processes name.
func GetProcessMounts(_ int32) ([]*mountinfo.Info, error) {
	return nil, nil
}

// GetSelfMounts returns the mounts of the calling process. It returns nil on
// this platform.
func GetSelfMounts() ([]*mountinfo.Info, error) {
	return nil, nil
}
