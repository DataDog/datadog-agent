// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build unix

package remote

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

type socketHandler struct {
	nopHandler
	path string
}

func (h socketHandler) SocketPath() string { return h.path }

func TestDialHonoursSocketPathProvider(t *testing.T) {
	dir, err := os.MkdirTemp("", "wmsock")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "cmd.socket")
	ln, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	defer ln.Close()
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer tcp.Close()

	cfg := configmock.New(t)

	// A handler with a socket path dials it even though the target is host:port.
	c := &GenericCollector{StreamHandler: socketHandler{path: socketPath}, Config: cfg}
	conn, err := c.dial(context.Background(), tcp.Addr().String())
	require.NoError(t, err)
	assert.Equal(t, "unix", conn.RemoteAddr().Network())
	conn.Close()

	// An empty path, or a handler without the interface (process collector), stays on TCP.
	for _, h := range []StreamHandler{socketHandler{}, nopHandler{}} {
		c := &GenericCollector{StreamHandler: h, Config: cfg}
		conn, err := c.dial(context.Background(), tcp.Addr().String())
		require.NoError(t, err)
		assert.Equal(t, "tcp", conn.RemoteAddr().Network())
		conn.Close()
	}

	// Absolute-path targets (SBOM collector on the CWS socket) still dial that path.
	conn, err = (&GenericCollector{StreamHandler: nopHandler{}, Config: cfg}).dial(context.Background(), socketPath)
	require.NoError(t, err)
	assert.Equal(t, "unix", conn.RemoteAddr().Network())
	conn.Close()
}
