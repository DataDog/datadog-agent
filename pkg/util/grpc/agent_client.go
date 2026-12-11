// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package grpc implements helper functions to interact with grpc
package grpc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials"

	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/system/socket"

	"github.com/mdlayher/vsock"
)

var defaultBackoffConfig = backoff.Config{
	BaseDelay:  1.0 * time.Second,
	Multiplier: 1.1,
	Jitter:     0.2,
	MaxDelay:   2 * time.Second,
}

func getGRPCClientConn(ctx context.Context, ipcAddress string, cmdPort string, tlsConfig *tls.Config, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
	if cmdPort == "-1" {
		return nil, errors.New("grpc client disabled via cmd_port: -1")
	}

	cred := credentials.NewTLS(tlsConfig)

	opts = append(opts, grpc.WithTransportCredentials(cred))

	if vsockAddr := pkgconfigsetup.Datadog().GetString("vsock_addr"); vsockAddr != "" {
		cid, err := socket.ParseVSockAddress(vsockAddr)
		if err != nil {
			return nil, err
		}

		port, err := strconv.ParseUint(cmdPort, 10, 16)
		if err != nil {
			return nil, fmt.Errorf("invalid cmd_port %s", cmdPort)
		}

		opts = append(opts, grpc.WithContextDialer(func(_ context.Context, _ string) (net.Conn, error) {
			log.Debugf("dialing vsock address with CID %d and port %d", cid, port)
			return vsock.Dial(cid, uint32(port), &vsock.Config{})
		}))
	}

	target := net.JoinHostPort(ipcAddress, cmdPort)
	log.Debugf("attempting to create grpc agent client connection to: %s", target)
	return grpc.DialContext(ctx, target, opts...) //nolint:staticcheck // TODO (ASC) fix grpc.DialContext is deprecated
}

// defaultAgentClientDialOpts default dial options to the main agent which blocks and retries based on the backoffConfig
var defaultAgentClientDialOpts = []grpc.DialOption{
	grpc.WithConnectParams(grpc.ConnectParams{Backoff: defaultBackoffConfig}),
	grpc.WithBlock(), //nolint:staticcheck // TODO (ASC) fix grpc.WithBlock is deprecated
}

// GetDDAgentClient creates a pb.AgentClient for IPC with the main agent via gRPC. This call is blocking by default, so
// it is up to the caller to supply a context with appropriate timeout/cancel options
func GetDDAgentClient(ctx context.Context, ipcAddress string, cmdPort string, tlsConfig *tls.Config, opts ...grpc.DialOption) (pb.AgentClient, error) {
	if len(opts) == 0 {
		opts = defaultAgentClientDialOpts
	}
	conn, err := getGRPCClientConn(ctx, ipcAddress, cmdPort, tlsConfig, opts...)
	if err != nil {
		return nil, err
	}

	log.Debug("grpc agent client created")
	return pb.NewAgentClient(conn), nil
}

// GetDDAgentSecureClient creates a pb.AgentSecureClient for IPC with the main agent via gRPC. This call is blocking by default, so
// it is up to the caller to supply a context with appropriate timeout/cancel options
func GetDDAgentSecureClient(ctx context.Context, ipcAddress string, cmdPort string, tlsConfig *tls.Config, opts ...grpc.DialOption) (pb.AgentSecureClient, error) {
	client, _, err := GetDDAgentSecureClientWithConn(ctx, ipcAddress, cmdPort, tlsConfig, opts...)
	return client, err
}

// GetDDAgentSecureClientWithConn is GetDDAgentSecureClient with an explicitly
// owned connection. The caller must close the connection, including when a
// later initialization step fails. Dialing is nonblocking unless opts requests otherwise.
func GetDDAgentSecureClientWithConn(ctx context.Context, ipcAddress string, cmdPort string, tlsConfig *tls.Config, opts ...grpc.DialOption) (pb.AgentSecureClient, *grpc.ClientConn, error) {
	conn, err := getGRPCClientConn(ctx, ipcAddress, cmdPort, tlsConfig, opts...)
	if err != nil {
		return nil, nil, err
	}

	log.Debug("grpc agent secure client created")
	return pb.NewAgentSecureClient(conn), conn, nil
}
