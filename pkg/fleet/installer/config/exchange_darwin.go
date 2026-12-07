// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build darwin

package config

import (
	"errors"

	"golang.org/x/sys/unix"
)

// exchangeDirectoriesImpl swaps a and b in one step.
func exchangeDirectoriesImpl(a, b string) error {
	err := unix.RenamexNp(a, b, unix.RENAME_SWAP)
	// ENOTSUP: a volume that cannot swap entries, such as one an admin moved the install onto.
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EINVAL) {
		return errors.ErrUnsupported
	}
	return err
}

func isMountPointImpl(path string) (bool, error) {
	return isOnOtherDevice(path)
}
