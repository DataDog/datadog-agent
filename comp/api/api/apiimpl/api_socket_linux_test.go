// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package apiimpl

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	grpc "github.com/DataDog/datadog-agent/comp/api/grpcserver/def"
)

// shortSocketPath returns a socket path short enough for sun_path (t.TempDir can exceed it).
func shortSocketPath(t *testing.T) string {
	dir, err := os.MkdirTemp("", "cmdsock")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "cmd.socket")
}

func TestCMDServerUnixSocket(t *testing.T) {
	socketPath := shortSocketPath(t)
	deps := getAPIServer(t, map[string]interface{}{
		"cmd_port":        0,
		"agent_ipc.port":  0,
		"cmd_socket_path": socketPath,
	}, fx.Replace(fx.Annotate(&grpcServer{grpcServer: true}, fx.As(new(grpc.Component)))))

	info, err := os.Stat(socketPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0770|os.ModeSocket), info.Mode())

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: deps.IPC.GetTLSClientConfig(),
		Protocols:       protocols,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
		},
	}}
	// The host is only used for TLS verification and :authority, as gRPC clients do.
	const base = "https://localhost:5001"

	t.Run("grpc", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, base, nil)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/grpc")
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "GRPC SERVER OK", string(body))
	})

	t.Run("http requires the token", func(t *testing.T) {
		resp, err := client.Get(base + "/agent/this_does_not_exist")
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

		req, err := http.NewRequest(http.MethodGet, base+"/agent/this_does_not_exist", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+deps.IPC.GetAuthToken())
		resp, err = client.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	})

	t.Run("tcp handshake error is logged without racing the socket server", func(t *testing.T) {
		// A failed TLS handshake makes the TCP server read srv.ErrorLog; with -race this
		// catches a second listener setup writing it concurrently.
		conn, err := net.Dial("tcp", deps.API.CMDServerAddress().String())
		require.NoError(t, err)
		_, _ = conn.Write([]byte("not a TLS client hello\r\n\r\n"))
		_, _ = io.ReadAll(conn)
		conn.Close()
	})

	t.Run("tcp listener still serves", func(t *testing.T) {
		require.NotNil(t, deps.API.CMDServerAddress())
		assert.Equal(t, "tcp", deps.API.CMDServerAddress().Network())
	})
}

func TestCMDServerNoUnixSocketByDefault(t *testing.T) {
	socketPath := shortSocketPath(t)
	deps := getAPIServer(t, map[string]interface{}{
		"cmd_port":       0,
		"agent_ipc.port": 0,
	})
	require.NotNil(t, deps.API.CMDServerAddress())
	_, err := os.Stat(socketPath)
	assert.True(t, os.IsNotExist(err), "no CMD socket unless cmd_socket_path is set")
	// Nothing else to listen on: only the TCP server runs.
	assert.Equal(t, "tcp", deps.API.CMDServerAddress().Network())
}
