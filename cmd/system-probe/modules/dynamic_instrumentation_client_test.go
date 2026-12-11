// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package modules

import (
	"context"
	"net"
	"testing"
	"time"

	grpc_auth "github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/auth"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	pbgo "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	ddgrpc "github.com/DataDog/datadog-agent/pkg/util/grpc"
)

func TestDISubscriptionClientAuthentication(t *testing.T) {
	t.Setenv("DD_VSOCK_ADDR", "")
	localIPC := ipcmock.New(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	server := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(localIPC.GetTLSServerConfig())),
		grpc.StreamInterceptor(grpc_auth.StreamServerInterceptor(ddgrpc.StaticAuthInterceptor(localIPC.GetAuthToken()))),
	)
	pbgo.RegisterAgentSecureServer(server, &subscriptionHeaderServer{})
	done := make(chan struct{})
	go func() { defer close(done); _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); <-done })
	address, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)

	for _, tc := range []struct {
		name     string
		token    string
		wantCode codes.Code
	}{
		{name: "valid credentials", token: localIPC.GetAuthToken(), wantCode: codes.OK},
		{name: "missing token", wantCode: codes.Unauthenticated},
		{name: "incorrect token", token: "not-the-agent-token", wantCode: codes.Unauthenticated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			client, conn, err := newDISubscriptionClient(ctx, address, port, &subscriptionTestCredentials{Component: localIPC, token: tc.token})
			require.NoError(t, err)
			defer func() { require.NoError(t, conn.Close()) }()
			stream, err := client.CreateConfigSubscription(ctx)
			require.NoError(t, err)
			headers, err := stream.Header()
			if tc.wantCode == codes.OK {
				require.NoError(t, err)
				require.Equal(t, []string{"ready"}, headers.Get("subscription-status"), "the authenticated subscription must reach the server handler")
			} else {
				// A trailers-only rejection may be surfaced by Recv rather
				// than Header, depending on the gRPC transport.
				if err == nil {
					_, err = stream.Recv()
				}
				require.Error(t, err)
				require.Equal(t, tc.wantCode, status.Code(err))
			}
		})
	}
}

type subscriptionTestCredentials struct {
	ipc.Component
	token string
}

func (c *subscriptionTestCredentials) GetAuthToken() string { return c.token }

type subscriptionHeaderServer struct {
	pbgo.UnimplementedAgentSecureServer
}

func (*subscriptionHeaderServer) CreateConfigSubscription(stream pbgo.AgentSecure_CreateConfigSubscriptionServer) error {
	if err := stream.SendHeader(metadata.Pairs("subscription-status", "ready")); err != nil {
		return err
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}
