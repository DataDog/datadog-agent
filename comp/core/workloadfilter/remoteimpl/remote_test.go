// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package remoteimpl

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	nooptelemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/impl/noops"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

type hostnameServer struct {
	pb.UnimplementedAgentServer
}

func (hostnameServer) GetHostname(context.Context, *pb.HostnameRequest) (*pb.HostnameReply, error) {
	return &pb.HostnameReply{Hostname: strings.Repeat("a", 2048)}, nil
}

func TestMaxMessageSize(t *testing.T) {
	for name, tc := range map[string]struct {
		maxMessageSize int
		expected       codes.Code
	}{
		"above message size": {4096, codes.OK},
		"below message size": {1024, codes.ResourceExhausted},
	} {
		t.Run(name, func(t *testing.T) {
			ipcComp := ipcmock.New(t)
			server := grpc.NewServer(grpc.Creds(credentials.NewTLS(ipcComp.GetTLSServerConfig())))
			pb.RegisterAgentServer(server, hostnameServer{})
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			go func() { _ = server.Serve(lis) }()
			t.Cleanup(server.Stop)

			cfg := configmock.New(t)
			cfg.SetInTest("agent_ipc.grpc_metadata_max_message_size", tc.maxMessageSize)

			filter := newFilter(cfg, logmock.New(t), nooptelemetry.GetCompatComponent(), ipcComp)
			filter.target = lis.Addr().String()
			require.NoError(t, filter.start(t.Context()))
			t.Cleanup(func() { _ = filter.stop(context.Background()) })
			conn := filter.conn

			_, err = pb.NewAgentClient(conn).GetHostname(t.Context(), &pb.HostnameRequest{})
			require.Equal(t, tc.expected, status.Code(err), "%v", err)
		})
	}
}
