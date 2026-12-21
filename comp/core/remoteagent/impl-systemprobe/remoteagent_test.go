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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pbcore "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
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

func TestGetTelemetryForwardsInjectorCrashMetrics(t *testing.T) {
	tel := telemetrymock.New(t)
	tel.NewGauge("injector", "crashes_during_injection", []string{"ddinjector_version"}, "").
		WithValues("1.0.0.0").Set(5)
	tel.NewGauge("injector", "crashes_during_injection_by_exit_class", []string{"ddinjector_version", "exit_class"}, "").
		WithValues("1.0.0.0", "other").Set(3)
	tel.NewGauge("injector", "not_forwarded", nil, "").WithValues().Set(1)
	r := &remoteagentImpl{telemetry: tel}

	resp, err := r.GetTelemetry(t.Context(), &pbcore.GetTelemetryRequest{})
	require.NoError(t, err)

	text := resp.GetPromText()
	assert.Contains(t, text, `injector__crashes_during_injection{ddinjector_version="1.0.0.0"} 5`)
	assert.Contains(t, text, `injector__crashes_during_injection_by_exit_class{ddinjector_version="1.0.0.0",exit_class="other"} 3`)
	assert.NotContains(t, text, "injector__not_forwarded")
}
