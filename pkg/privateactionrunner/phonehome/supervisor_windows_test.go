// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test && windows

package phonehome

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	phonehomedef "github.com/DataDog/datadog-agent/comp/privateactionrunner/phonehome/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/procmgr"
)

// pipeSupervisor mimics dd-procmgrd's Windows registrations: both PAR children are
// registered, stopped and not auto-started.
type pipeSupervisor struct {
	pb.UnimplementedProcessManagerServer
	starts atomic.Int32
}

func (*pipeSupervisor) Describe(_ context.Context, r *pb.DescribeRequest) (*pb.DescribeResponse, error) {
	switch r.NameOrUuid {
	case controlProcess, "control-uuid":
		return &pb.DescribeResponse{Detail: &pb.ProcessDetail{Uuid: "control-uuid", State: pb.ProcessState_SKIPPED, RestartPolicy: "on-failure"}}, nil
	case executorProcess, "executor-uuid":
		return &pb.DescribeResponse{Detail: &pb.ProcessDetail{Uuid: "executor-uuid", State: pb.ProcessState_SKIPPED, RestartPolicy: "never"}}, nil
	}
	return nil, grpcstatus.Error(codes.NotFound, "registration not found")
}

func (s *pipeSupervisor) Start(context.Context, *pb.StartRequest) (*pb.StartResponse, error) {
	s.starts.Add(1)
	return &pb.StartResponse{}, nil
}

type readySource struct{}

func (readySource) Read(time.Time) Observation {
	return Observation{Ready: true, Reason: phonehomedef.ReasonRCReady}
}
func (readySource) Release() {}

func listenSupervisor(t *testing.T) (string, *pipeSupervisor) {
	t.Helper()
	name := `\\.\pipe\dd-par-phonehome-test-` + time.Now().Format("150405.000000000")
	l, err := winio.ListenPipe(name, nil)
	require.NoError(t, err)
	sup := &pipeSupervisor{}
	srv := grpc.NewServer()
	pb.RegisterProcessManagerServer(srv, sup)
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(srv.Stop)
	return name, sup
}

func TestSupervisorSocketWindows(t *testing.T) {
	t.Setenv("DD_PM_SOCKET_PATH", "")
	require.Equal(t, `\\.\pipe\datadog-procmgrd`, supervisorSocketPath())
	require.True(t, validSupervisorSocket(`\\.\pipe\x`))
	require.False(t, validSupervisorSocket(`C:\ProgramData\x.sock`))
	require.False(t, validSupervisorSocket(`pipe\x`))
}

func TestDialSupervisorOverNamedPipe(t *testing.T) {
	name, _ := listenSupervisor(t)
	conn, err := dialSupervisor(name)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := pb.NewProcessManagerClient(conn).Describe(ctx, &pb.DescribeRequest{NameOrUuid: controlProcess})
	require.NoError(t, err)
	require.Equal(t, "control-uuid", resp.Detail.Uuid)
}

// TestStartupGateStartsParControlOverNamedPipe is the Windows happy path: with RC ready, the
// controller reads both registrations through the named pipe and asks the supervisor to start
// par-control exactly once.
func TestStartupGateStartsParControlOverNamedPipe(t *testing.T) {
	name, sup := listenSupervisor(t)
	conn, err := dialSupervisor(name)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	cfg := configmock.New(t)
	cfg.SetInTest(par.Enabled, true)
	cfg.SetInTest(par.IdentityFilePath, filepath.Join(t.TempDir(), "identity.json"))
	var state State
	c := &controller{cfg: cfg, source: readySource{}, pm: pb.NewProcessManagerClient(conn), now: time.Now,
		emit: newStateEmitter(func(s State) { state = s }, newStateLogger(false))}

	require.Equal(t, pollInterval, c.step(context.Background()))
	require.Equal(t, int32(1), sup.starts.Load())
	require.Equal(t, phonehomedef.StateHandedOff, state.State)
	require.Equal(t, phonehomedef.ReasonSupervisorStartAcknowledged, state.Reason)
	c.step(context.Background())
	require.Equal(t, int32(1), sup.starts.Load(), "a handed-off lifecycle must not be started again")
}
