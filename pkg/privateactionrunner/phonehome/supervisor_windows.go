// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package phonehome

import (
	"context"
	"net"
	"strings"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// Matches dd-procmgrd's Windows default in pkg/procmgr/rust/client/src/lib.rs.
const defaultSupervisorSocket = `\\.\pipe\datadog-procmgrd`

// pipeClientAccess is the only access dd-procmgrd's pipe ACL grants the Agent account
// (see pkg/procmgr/rust/src/platform/windows/pipe_security.rs). FILE_GENERIC_WRITE would be denied.
const pipeClientAccess = windows.FILE_GENERIC_READ | windows.FILE_WRITE_DATA

func validSupervisorSocket(socket string) bool {
	return strings.HasPrefix(strings.ToLower(socket), `\\.\pipe\`)
}

func dialSupervisor(socket string) (*grpc.ClientConn, error) {
	return grpc.NewClient("passthrough:///dd-procmgrd",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			// Identification level: the supervisor can read our identity but not act as us.
			return winio.DialPipeAccessImpLevel(ctx, socket, pipeClientAccess, winio.PipeImpLevelIdentification)
		}))
}
