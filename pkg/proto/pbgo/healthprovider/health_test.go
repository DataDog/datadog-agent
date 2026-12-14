// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package healthprovider

import (
	"testing"

	"github.com/DataDog/agent-payload/v5/healthplatform"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestHealthPlatformProviderGeneratedTypes(t *testing.T) {
	require.Implements(t, (*HealthPlatformProviderServer)(nil), UnimplementedHealthPlatformProviderServer{})
	require.Implements(t, (*HealthPlatformProviderClient)(nil), NewHealthPlatformProviderClient(nil))
	require.IsType(t, []*healthplatform.Issue(nil), (&GetHealthIssuesResponse{}).Issues)
}

func TestHealthPlatformProviderMessageDescriptors(t *testing.T) {
	request := (&GetHealthIssuesRequest{}).ProtoReflect().Descriptor()
	require.Zero(t, request.Fields().Len())

	response := (&GetHealthIssuesResponse{}).ProtoReflect().Descriptor()
	require.Equal(t, 1, response.Fields().Len())
	issues := response.Fields().ByNumber(1)
	require.NotNil(t, issues)
	require.Equal(t, protoreflect.Name("issues"), issues.Name())
	require.Equal(t, protoreflect.Repeated, issues.Cardinality())
	require.Equal(t, protoreflect.MessageKind, issues.Kind())
	require.Equal(t, protoreflect.FullName("datadog.healthplatform.Issue"), issues.Message().FullName())
}

func TestHealthPlatformProviderServiceDescriptor(t *testing.T) {
	const serviceName = "datadog.remoteagent.health.v1.HealthPlatformProvider"
	require.Equal(t, serviceName, HealthPlatformProvider_ServiceDesc.ServiceName)

	service := File_datadog_remoteagent_health_health_proto.Services().ByName("HealthPlatformProvider")
	require.NotNil(t, service)
	require.Equal(t, protoreflect.FullName(serviceName), service.FullName())
	require.Equal(t, 1, service.Methods().Len())
	method := service.Methods().ByName("GetHealthIssues")
	require.NotNil(t, method)
	require.Equal(t, (&GetHealthIssuesRequest{}).ProtoReflect().Descriptor(), method.Input())
	require.Equal(t, (&GetHealthIssuesResponse{}).ProtoReflect().Descriptor(), method.Output())
	require.False(t, method.IsStreamingClient())
	require.False(t, method.IsStreamingServer())
}
