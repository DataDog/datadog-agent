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

	"github.com/DataDog/datadog-agent/comp/core/workloadfilter/baseimpl"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

func TestDialCMDSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "wfsock")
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
	r := &remoteFilterStore{BaseFilterStore: &baseimpl.BaseFilterStore{Config: cfg}}

	// default: TCP
	conn, err := r.dial(context.Background(), tcp.Addr().String())
	require.NoError(t, err)
	assert.Equal(t, "tcp", conn.RemoteAddr().Network())
	conn.Close()

	cfg.SetInTest("cmd_socket_path", socketPath)
	conn, err = r.dial(context.Background(), tcp.Addr().String())
	require.NoError(t, err)
	assert.Equal(t, "unix", conn.RemoteAddr().Network())
	conn.Close()
}
