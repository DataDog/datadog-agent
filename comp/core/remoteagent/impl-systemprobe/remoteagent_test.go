// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package systemprobeimpl

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/healthprovider"
	"github.com/DataDog/datadog-agent/pkg/system-probe/api/module"
)

func TestNewComponentRegistersHealthProvider(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("remote_agent.registry.enabled", true)
	cfg.SetInTest("cmd_host", "127.0.0.1")
	cfg.SetInTest("cmd_port", 0)
	lifecycle := compdef.NewTestLifecycle(t)
	provided, err := NewComponent(Requires{
		Lifecycle: lifecycle,
		Log:       logmock.New(t),
		IPC:       ipcmock.New(t),
		Config:    cfg,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lifecycle.Stop(context.Background())) })
	impl := provided.Comp.(*remoteagentImpl)
	services := impl.remoteAgentServer.GetGRPCServer().GetServiceInfo()
	require.Contains(t, services, healthprovider.Provider_ServiceDesc.ServiceName)
	require.Len(t, services[healthprovider.Provider_ServiceDesc.ServiceName].Methods, 1)
	require.Equal(t, "GetHealthIssues", services[healthprovider.Provider_ServiceDesc.ServiceName].Methods[0].Name)
	response, err := impl.GetHealthIssues(t.Context(), &healthprovider.GetHealthIssuesRequest{})
	require.NoError(t, err)
	require.Empty(t, response.Reports)
}

func TestGetHealthIssuesReports(t *testing.T) {
	for _, reports := range [][]module.HealthReport{
		nil,
		{},
		{{IssueName: "Example Issue", Context: map[string]string{"error": "failed, with punctuation"}, Tags: []string{"example"}}, {IssueName: "Another Issue"}},
	} {
		t.Run(fmt.Sprintf("reports=%d/nil=%t", len(reports), reports == nil), func(t *testing.T) {
			impl := &remoteagentImpl{healthReports: func(now time.Time) []module.HealthReport {
				require.False(t, now.IsZero())
				return reports
			}}
			response, err := impl.GetHealthIssues(t.Context(), &healthprovider.GetHealthIssuesRequest{})
			require.NoError(t, err)
			require.Len(t, response.Reports, len(reports))
			for i, report := range reports {
				require.Equal(t, report.IssueName, response.Reports[i].IssueName)
				require.Equal(t, report.Context, response.Reports[i].Context)
				require.Equal(t, report.Tags, response.Reports[i].Tags)
			}
		})
	}
}

func TestGetHealthIssuesReturnsIndependentReports(t *testing.T) {
	reports := []module.HealthReport{{IssueName: "Example Issue", Context: map[string]string{"error": "failed"}, Tags: []string{"example"}}}
	impl := &remoteagentImpl{healthReports: func(time.Time) []module.HealthReport { return reports }}
	type result struct {
		response *healthprovider.GetHealthIssuesResponse
		err      error
	}
	const calls = 8
	results := make(chan result, calls)
	for range calls {
		go func() {
			response, err := impl.GetHealthIssues(t.Context(), &healthprovider.GetHealthIssuesRequest{})
			results <- result{response, err}
		}()
	}
	for range calls {
		result := <-results
		require.NoError(t, result.err)
		require.Len(t, result.response.Reports, 1)
		report := result.response.Reports[0]
		require.Equal(t, "Example Issue", report.IssueName)
		require.Equal(t, "failed", report.Context["error"])
		require.Equal(t, []string{"example"}, report.Tags)
		report.IssueName = "changed"
		report.Context["error"] = "changed"
		report.Tags[0] = "changed"
		result.response.Reports[0] = nil
	}
	require.Equal(t, "Example Issue", reports[0].IssueName)
	require.Equal(t, "failed", reports[0].Context["error"])
	require.Equal(t, []string{"example"}, reports[0].Tags)
}
