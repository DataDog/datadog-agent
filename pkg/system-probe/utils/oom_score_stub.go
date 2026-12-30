// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !linux

package utils

import "errors"

// GetOOMScoreAdj is not supported outside of Linux.
func GetOOMScoreAdj() (int, error) {
	return 0, errors.New("oom_score_adj is only supported on linux")
}

// SetOOMScoreAdj is not supported outside of Linux.
func SetOOMScoreAdj(_ int) error {
	return errors.New("oom_score_adj is only supported on linux")
}
