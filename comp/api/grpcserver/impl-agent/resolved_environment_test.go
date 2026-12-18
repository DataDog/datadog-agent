// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package agentimpl

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	resolvedenvmock "github.com/DataDog/datadog-agent/comp/core/resolvedenv/mock"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

func TestGetResolvedEnvironment(t *testing.T) {
	want := &pb.ResolvedEnvironment{
		Host: &pb.HostEnvironment{
			// A sidecar's hostname is present and empty.
			Hostname:         proto.String(""),
			HostnameProvider: proto.String("fargate"),
		},
		Kubernetes: &pb.KubernetesEnvironment{
			ClusterName: proto.String("my-cluster"),
			// The cluster ID is absent.
		},
		Deployment: &pb.DeploymentEnvironment{
			DetectedFeatures: []string{"eksfargate", "kubernetes"},
			IsSidecar:        proto.Bool(true),
		},
		Agent: &pb.AgentIdentity{
			Version: proto.String("7.99.0"),
			Flavor:  proto.String("agent"),
		},
		Install: &pb.InstallInfo{
			InstallId:   proto.String("0b6c2a1e-6f3c-4c55-9d7e-8a3f8f2f0c11"),
			InstallType: proto.String("docker_manual"),
			InstallTime: proto.Int64(1700000000),
		},
		StaticTags: []string{"kube_cluster_name:my-cluster", "kube_distribution:eks"},
	}
	server := &serverSecure{resolvedEnv: resolvedenvmock.New(t, want)}

	got, err := server.GetResolvedEnvironment(context.Background(), &pb.ResolvedEnvironmentRequest{})
	require.NoError(t, err)
	assert.True(t, proto.Equal(want, got), "got %v, want %v", got, want)

	// The wire format keeps the difference between an absent field and a present empty field.
	data, err := proto.Marshal(got)
	require.NoError(t, err)
	decoded := &pb.ResolvedEnvironment{}
	require.NoError(t, proto.Unmarshal(data, decoded))
	require.NotNil(t, decoded.Host.Hostname)
	assert.Equal(t, "", decoded.Host.GetHostname())
	assert.Nil(t, decoded.Kubernetes.ClusterId)
	assert.Equal(t, int64(1700000000), decoded.Install.GetInstallTime())
	assert.Equal(t, []string{"kube_cluster_name:my-cluster", "kube_distribution:eks"}, decoded.GetStaticTags())
}
