// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package remoteagentregistry provides an integration point for remote agents to register and be able to report their
// status and emit flare data
package remoteagentregistry

import (
	"context"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

// team: agent-runtimes

// Component is the component type.
type Component interface {
	RegisterRemoteAgent(req *RegistrationData) (sessionID string, recommendedRefreshIntervalSecs uint32, err error)
	RefreshRemoteAgent(sessionID string) bool
	ReportRemoteAgentEvent(sessionID string, events []RemoteAgentEvent) error
	GetRegisteredAgents() []RegisteredAgent
	GetRegisteredAgentStatuses() []StatusData
	GetRegisteredAgentHealth() []HealthData
	GetHealthStatuses() []HealthStatus

	// ListCommands queries the active command provider for each registered command name.
	ListCommands(ctx context.Context) []*pb.CommandProvider

	// ExecuteCommand routes a command execution request and forwards each ordered output frame to send.
	ExecuteCommand(ctx context.Context, req *pb.ExecuteCommandRequest, send func(*pb.ExecuteCommandResponse) error) error
}
