// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package grpc

import (
	"context"
	"crypto/tls"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/connectivity"
)

func TestGetDDAgentSecureClientWithConn(t *testing.T) {
	t.Setenv("DD_VSOCK_ADDR", "")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	client, conn, err := GetDDAgentSecureClientWithConn(ctx, "127.0.0.1", "1", &tls.Config{})
	require.NoError(t, err, "an unavailable Agent must not block dialing")
	t.Cleanup(func() { _ = conn.Close() })
	require.NotNil(t, client)
	require.NoError(t, conn.Close())
	require.Equal(t, connectivity.Shutdown, conn.GetState())
}

func TestGetDDAgentSecureClientWithConnDisabled(t *testing.T) {
	client, conn, err := GetDDAgentSecureClientWithConn(context.Background(), "127.0.0.1", "-1", &tls.Config{})
	require.ErrorContains(t, err, "disabled")
	require.Nil(t, client)
	require.Nil(t, conn)
}
