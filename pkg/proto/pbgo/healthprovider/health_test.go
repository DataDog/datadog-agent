// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package healthprovider

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func TestProviderGeneratedTypes(t *testing.T) {
	require.Implements(t, (*ProviderServer)(nil), UnimplementedProviderServer{})
	require.Implements(t, (*ProviderClient)(nil), NewProviderClient(nil))
	require.IsType(t, []*HealthIssueReport(nil), (&GetHealthIssuesResponse{}).Reports)
}

func TestProviderMessageDescriptors(t *testing.T) {
	request := (&GetHealthIssuesRequest{}).ProtoReflect().Descriptor()
	require.Zero(t, request.Fields().Len())

	response := (&GetHealthIssuesResponse{}).ProtoReflect().Descriptor()
	require.Equal(t, 1, response.Fields().Len())
	reports := response.Fields().ByNumber(1)
	require.NotNil(t, reports)
	require.Equal(t, protoreflect.Name("reports"), reports.Name())
	require.Equal(t, protoreflect.Repeated, reports.Cardinality())
	require.Equal(t, protoreflect.FullName("datadog.remoteagent.health.v1.HealthIssueReport"), reports.Message().FullName())

	report := (&HealthIssueReport{}).ProtoReflect().Descriptor()
	require.Equal(t, 3, report.Fields().Len())
	require.Equal(t, protoreflect.Name("issue_name"), report.Fields().ByNumber(1).Name())
	require.True(t, report.Fields().ByNumber(2).IsMap())
	require.Equal(t, protoreflect.Name("context"), report.Fields().ByNumber(2).Name())
	require.Equal(t, protoreflect.Name("tags"), report.Fields().ByNumber(3).Name())
	require.Equal(t, protoreflect.Repeated, report.Fields().ByNumber(3).Cardinality())
}

func TestProviderServiceDescriptor(t *testing.T) {
	const serviceName = "datadog.remoteagent.health.v1.Provider"
	require.Equal(t, serviceName, Provider_ServiceDesc.ServiceName)

	service := File_datadog_remoteagent_health_health_proto.Services().ByName("Provider")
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
