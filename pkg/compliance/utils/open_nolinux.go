// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !linux

package utils

import (
	"os"
	"syscall"
)

const openHandle = os.O_RDONLY | syscall.O_NONBLOCK

func reopen(p *os.File) (*os.File, error) { return p, nil }
