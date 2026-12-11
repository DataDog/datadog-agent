// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package modules

import (
	"context"

	"google.golang.org/grpc"

	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	pbgo "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	ddgrpc "github.com/DataDog/datadog-agent/pkg/util/grpc"
)

// Keep the production subscription connection independently testable without
// constructing the BPF module. The caller owns the returned connection.
func newDISubscriptionClient(ctx context.Context, address, port string, credentials ipc.Component) (pbgo.AgentSecureClient, *grpc.ClientConn, error) {
	return ddgrpc.GetDDAgentSecureClientWithConn(ctx, address, port,
		credentials.GetTLSClientConfig().Clone(),
		grpc.WithPerRPCCredentials(ddgrpc.NewBearerTokenAuth(credentials.GetAuthToken())),
	)
}
