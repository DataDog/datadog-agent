// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !windows && !linux && !darwin

package config

import "errors"

// exchangeDirectoriesImpl reports that this platform has no single-step exchange, so the promote
// falls back to two renames.
func exchangeDirectoriesImpl(string, string) error {
	return errors.ErrUnsupported
}

func isMountPointImpl(path string) (bool, error) {
	return isOnOtherDevice(path)
}
