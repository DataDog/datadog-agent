// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build unix

package api

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/system-probe/api/server"
)

// TestSocketBeforeCreation verifies that no connections can
// be accepted on the Unix socket until the listener is explicitly created.
// This mirrors the ordering fix in StartServer: module registration runs before
// server.NewListener, so callers receive an immediate connection error while
// modules load rather than queuing in the kernel backlog.
func TestSocketBeforeCreation(t *testing.T) {
	socketPath := t.TempDir() + "/sysprobe.sock"

	// Before the listener is created the socket file does not exist; a dial
	// must fail immediately with an OS-level error (no hanging, no kernel backlog).
	_, err := net.DialTimeout("unix", socketPath, 0)
	assert.Error(t, err, "dial must fail before the listener is created")

	// Create the listener (simulating the point after module.Register returns).
	l, err := server.NewListener(socketPath)
	require.NoError(t, err)
	defer l.Close()

	// Accept connections in the background so the dial handshake can complete.
	go func() {
		c, _ := l.Accept()
		if c != nil {
			c.Close()
		}
	}()

	// After the listener is created, a dial must succeed.
	conn, err := net.DialTimeout("unix", socketPath, 5e9) // 5 s
	require.NoError(t, err, "dial must succeed after the listener is created")
	conn.Close()
}
