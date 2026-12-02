// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package grpc

import (
	"context"
	"crypto/tls"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

func TestMain(m *testing.M) {
	log.SetupLogger(log.Default(), "trace")
	os.Exit(m.Run())
}

func TestGetDDAgentClientTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	// Port 0 is use to avoid to bind to a running Agent
	_, err := GetDDAgentClient(ctx, "127.0.0.1", "0", &tls.Config{})
	assert.Equal(t, context.DeadlineExceeded, err)
}

func TestGetDDAgentClientWithCmdPort0(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	_, err := GetDDAgentClient(ctx, "127.0.0.1", "-1", &tls.Config{})
	assert.NotNil(t, err)
	assert.Equal(t, "grpc client disabled via cmd_port: -1", err.Error())
}

func TestGetDDAgentClientDialsCMDSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "cmdsock")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "cmd.socket")

	ln, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	defer ln.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		accepted <- struct{}{}
		conn.Close()
	}()

	pkgconfigsetup.Datadog().SetInTest("cmd_socket_path", socketPath)
	t.Cleanup(func() { pkgconfigsetup.Datadog().SetInTest("cmd_socket_path", "") })

	// The TCP port is unused: the connection must go to the unix socket instead.
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, _ = GetDDAgentClient(ctx, "localhost", "1", &tls.Config{})

	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the client did not dial cmd_socket_path")
	}
}
