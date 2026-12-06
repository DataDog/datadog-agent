// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build unix

package helper

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pbcore "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

// TestRemoteAgentOverUnixSockets covers the split system-probe layout: the core agent is only
// reachable on cmd_socket_path, and the remote agent advertises remote_agent.server.listen_uri.
func TestRemoteAgentOverUnixSockets(t *testing.T) {
	dir := shortUDSDir(t)
	cmdSocket := filepath.Join(dir, "cmd.socket")
	listenURI := "unix://" + filepath.Join(dir, "remote.sock")

	ipcComp := ipcmock.New(t)
	registered := make(chan *pbcore.RegisterRemoteAgentRequest, 1)
	mock := &mockCoreAgentServer{
		registerFunc: func(_ context.Context, req *pbcore.RegisterRemoteAgentRequest) (*pbcore.RegisterRemoteAgentResponse, error) {
			select {
			case registered <- req:
			default:
			}
			return &pbcore.RegisterRemoteAgentResponse{SessionId: "s", RecommendedRefreshIntervalSecs: 60}, nil
		},
	}
	ln, err := net.Listen("unix", cmdSocket)
	require.NoError(t, err)
	mock.server = grpc.NewServer(grpc.Creds(credentials.NewTLS(ipcComp.GetTLSServerConfig())))
	pbcore.RegisterRemoteAgentServer(mock.server, mock)
	go func() { _ = mock.server.Serve(ln) }()
	t.Cleanup(mock.stop)

	cfg := configmock.New(t)
	cfg.SetInTest("cmd_socket_path", cmdSocket)
	cfg.SetInTest("remote_agent.server.listen_uri", listenURI)

	lc := compdef.NewTestLifecycle(t)
	// Nothing listens on this TCP address: the dial must go to cmdSocket. The address is
	// still the gRPC target, so TLS verifies the core agent as "localhost".
	server, err := NewUnimplementedRemoteAgentServer(ipcComp, logmock.New(t), cfg, lc, "localhost:1", "test-agent", "Test Agent")
	require.NoError(t, err)
	server.Start()
	t.Cleanup(func() { _ = lc.Stop(context.Background()) })

	select {
	case req := <-registered:
		assert.Equal(t, listenURI, req.ApiEndpointUri)
	case <-time.After(10 * time.Second):
		t.Fatal("remote agent never registered over cmd_socket_path")
	}

	info, err := os.Stat(filepath.Join(dir, "remote.sock"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0700)|os.ModeSocket, info.Mode(), "callback socket must be owner-only")
}

func TestRemoteAgentListenURIDefault(t *testing.T) {
	ipcComp := ipcmock.New(t)
	mockCoreAgent := newMockCoreAgentServer(t, ipcComp, nil, nil)
	server, err := NewUnimplementedRemoteAgentServer(ipcComp, logmock.New(t), configmock.New(t), compdef.NewTestLifecycle(t), mockCoreAgent.address, "test-agent", "Test Agent")
	require.NoError(t, err)
	t.Cleanup(func() { _ = server.listener.Close() })
	assert.Equal(t, "tcp", server.listener.Addr().Network())
	assert.Equal(t, "127.0.0.1", server.listener.Addr().(*net.TCPAddr).IP.String())
}
