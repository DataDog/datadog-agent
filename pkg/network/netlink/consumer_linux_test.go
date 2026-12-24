// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package netlink

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSocketErrorClosedFile(t *testing.T) {
	// Go 1.28 returns os.ErrClosed from a raw read interrupted by File.Close.
	require.ErrorIs(t, socketError(os.NewSyscallError("recvmsg", os.ErrClosed)), errEOF)
}
