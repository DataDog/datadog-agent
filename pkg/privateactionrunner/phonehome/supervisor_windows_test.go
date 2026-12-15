// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test && windows

package phonehome

import (
	"context"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/procmgr"
)

type pipeSupervisor struct {
	pb.UnimplementedProcessManagerServer
}

func (pipeSupervisor) Describe(_ context.Context, r *pb.DescribeRequest) (*pb.DescribeResponse, error) {
	return &pb.DescribeResponse{Detail: &pb.ProcessDetail{Uuid: "uuid-" + r.NameOrUuid}}, nil
}

func TestSupervisorSocketWindows(t *testing.T) {
	t.Setenv("DD_PM_SOCKET_PATH", "")
	require.Equal(t, `\\.\pipe\datadog-procmgrd`, supervisorSocketPath())
	require.True(t, validSupervisorSocket(`\\.\pipe\x`))
	require.False(t, validSupervisorSocket(`C:\ProgramData\x.sock`))
	require.False(t, validSupervisorSocket(`pipe\x`))
}

func TestDialSupervisorOverNamedPipe(t *testing.T) {
	name := `\\.\pipe\dd-par-phonehome-test-` + time.Now().Format("150405.000000000")
	l, err := winio.ListenPipe(name, nil)
	require.NoError(t, err)
	srv := grpc.NewServer()
	pb.RegisterProcessManagerServer(srv, pipeSupervisor{})
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(srv.Stop)

	conn, err := dialSupervisor(name)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := pb.NewProcessManagerClient(conn).Describe(ctx, &pb.DescribeRequest{NameOrUuid: controlProcess})
	require.NoError(t, err)
	require.Equal(t, "uuid-"+controlProcess, resp.Detail.Uuid)
}
