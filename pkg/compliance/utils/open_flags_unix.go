// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !windows

package utils

import "syscall"

// openFlags keeps opening a FIFO from waiting for a writer and a terminal from
// becoming the controlling terminal.
const openFlags = syscall.O_NONBLOCK | syscall.O_NOCTTY
