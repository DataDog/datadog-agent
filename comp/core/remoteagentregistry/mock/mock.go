// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build test

// Package mock provides a mock for the remoteagentregistry component
package mock

import (
	"context"
	"testing"

	remoteagentregistry "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/def"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

// Mock returns a mock for remoteagentregistry component.
func Mock(_ *testing.T) remoteagentregistry.Component {
	return &Registry{}
}

// Registry is a no-op remoteagentregistry.Component; embed it in test fakes and override only the methods needed.
type Registry struct{}

var _ remoteagentregistry.Component = (*Registry)(nil)

// RegisterRemoteAgent does nothing and returns zero values.
func (m *Registry) RegisterRemoteAgent(_ *remoteagentregistry.RegistrationData) (string, uint32, error) {
	return "", 0, nil
}

// RefreshRemoteAgent always returns false.
func (m *Registry) RefreshRemoteAgent(_ string) bool { return false }

// ReportRemoteAgentEvent does nothing and returns nil.
func (m *Registry) ReportRemoteAgentEvent(_ string, _ []remoteagentregistry.RemoteAgentEvent) error {
	return nil
}

// GetRegisteredAgents returns nil.
func (m *Registry) GetRegisteredAgents() []remoteagentregistry.RegisteredAgent { return nil }

// GetRegisteredAgentStatuses returns nil.
func (m *Registry) GetRegisteredAgentStatuses() []remoteagentregistry.StatusData { return nil }

// ListCommands returns nil.
func (m *Registry) ListCommands(_ context.Context) []*pb.CommandProvider {
	return nil
}

// ExecuteCommand does nothing and returns nil.
func (m *Registry) ExecuteCommand(_ context.Context, _ *pb.ExecuteCommandRequest, _ func(*pb.ExecuteCommandResponse) error) error {
	return nil
}
