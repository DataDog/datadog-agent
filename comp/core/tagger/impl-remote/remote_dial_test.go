// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build unix

package remoteimpl

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

func TestDialUsesCMDSocketForDefaultTarget(t *testing.T) {
	dir, err := os.MkdirTemp("", "tagsock")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "cmd.socket")
	ln, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	defer ln.Close()

	cfg := configmock.New(t)
	cfg.SetInTest("cmd_port", 5001)
	cfg.SetInTest("cmd_socket_path", socketPath)
	rt := &remoteTagger{cfg: cfg}

	conn, err := rt.dial(context.Background(), ":5001")
	require.NoError(t, err)
	defer conn.Close()
	assert.Equal(t, "unix", conn.RemoteAddr().Network())

	// An overridden target (cluster agent) never goes to the core agent socket.
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer tcp.Close()
	conn2, err := rt.dial(context.Background(), tcp.Addr().String())
	require.NoError(t, err)
	defer conn2.Close()
	assert.Equal(t, "tcp", conn2.RemoteAddr().Network())
}

func TestDialDefaultsToTCP(t *testing.T) {
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer tcp.Close()
	rt := &remoteTagger{cfg: configmock.New(t)}
	conn, err := rt.dial(context.Background(), tcp.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	assert.Equal(t, "tcp", conn.RemoteAddr().Network())
}
