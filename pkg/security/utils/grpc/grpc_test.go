// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package grpc

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUnixServerCreatesSocketDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets are not used on Windows")
	}

	// keep the path short, unix socket paths are limited to ~108 bytes
	root, err := os.MkdirTemp("", "cws")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(root) })

	socketPath := filepath.Join(root, "run", "cmd.sock")

	server, err := NewServer("unix", socketPath, nil)
	require.NoError(t, err)
	require.NoError(t, server.Start())
	t.Cleanup(server.Stop)

	_, err = os.Stat(socketPath)
	require.NoError(t, err)
}
