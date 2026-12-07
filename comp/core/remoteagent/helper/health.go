// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package helper

import (
	"context"
	"errors"

	"github.com/DataDog/agent-payload/v5/healthplatform"

	pbcore "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

// RegisterHealthPlatformProvider opts into health snapshots before Start; cb must support concurrent calls and return immutable snapshots.
func (s *UnimplementedRemoteAgentServer) RegisterHealthPlatformProvider(cb func(context.Context) ([]*healthplatform.Issue, error)) error {
	if cb == nil {
		return errors.New("health platform provider callback is required")
	}

	s.startMutex.Lock()
	defer s.startMutex.Unlock()
	if s.started {
		return errors.New("health platform provider must be registered before Start")
	}
	if _, exists := s.GetGRPCServer().GetServiceInfo()[pbcore.HealthPlatformProvider_ServiceDesc.ServiceName]; exists {
		return errors.New("health platform provider is already registered")
	}

	pbcore.RegisterHealthPlatformProviderServer(s.GetGRPCServer(), &healthPlatformProviderServer{callback: cb})
	return nil
}

type healthPlatformProviderServer struct {
	pbcore.UnimplementedHealthPlatformProviderServer
	callback func(context.Context) ([]*healthplatform.Issue, error)
}

func (s *healthPlatformProviderServer) GetHealthIssues(ctx context.Context, _ *pbcore.GetHealthIssuesRequest) (*pbcore.GetHealthIssuesResponse, error) {
	issues, err := s.callback(ctx)
	if err != nil {
		return nil, err
	}
	return &pbcore.GetHealthIssuesResponse{Issues: issues}, nil
}
