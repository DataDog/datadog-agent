// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package remoteagentregistryimpl

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	healthplatform "github.com/DataDog/agent-payload/v5/healthplatform"
	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnamemock "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	remoteagentregistry "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/def"
	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	registrymock "github.com/DataDog/datadog-agent/comp/healthplatform/issueregistry/mock"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/gpuenvironment"
	storemock "github.com/DataDog/datadog-agent/comp/healthplatform/store/mock"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/healthprovider"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"google.golang.org/protobuf/proto"
)

type healthTestClient struct {
	response *healthprovider.GetHealthIssuesResponse
	err      error
	session  string
	header   *metadata.MD
	call     func(context.Context) (*healthprovider.GetHealthIssuesResponse, error)
	calls    atomic.Int64
}

func (c *healthTestClient) GetHealthIssues(ctx context.Context, _ *healthprovider.GetHealthIssuesRequest, opts ...grpc.CallOption) (*healthprovider.GetHealthIssuesResponse, error) {
	c.calls.Add(1)
	for _, option := range opts {
		if header, ok := option.(grpc.HeaderCallOption); ok {
			*header.HeaderAddr = metadata.Pairs("session_id", c.session)
			if c.header != nil {
				*header.HeaderAddr = *c.header
			}
		}
	}
	if c.call != nil {
		return c.call(ctx)
	}
	return c.response, c.err
}

func newHealthTestRegistry(t *testing.T, opts ...storemock.Option) (*remoteAgentRegistry, *storemock.Mock, *compdef.TestLifecycle, config.Component) {
	t.Helper()
	cfg := config.NewMock(t)
	cfg.SetInTest("remote_agent.registry.enabled", true)
	cfg.SetInTest("health_platform.enabled", true)
	lc := compdef.NewTestLifecycle(t)
	store := storemock.New(t, opts...)
	hostname, _ := hostnamemock.NewMock("test-host")
	registry := NewComponent(Requires{
		Config: cfg, Ipc: ipcmock.New(t), Lifecycle: lc,
		Telemetry: telemetryimpl.NewMock(t), Secrets: secretsmock.New(t),
		HealthStore: store, Hostname: hostname,
		IssueRegistry: registrymock.New(t, registrymock.WithTemplate(gpuenvironment.SystemProbeDataIssueName, gpuenvironment.NewSystemProbeDataIssue())),
	}).Comp.(*remoteAgentRegistry)
	t.Cleanup(registry.cancel)
	return registry, store, lc, cfg
}

func addHealthTestAgent(t *testing.T, registry *remoteAgentRegistry, owner string, reports ...*healthprovider.HealthIssueReport) *healthTestClient {
	t.Helper()
	session, _, err := registry.RegisterRemoteAgent(&remoteagentregistry.RegistrationData{
		AgentFlavor: owner, AgentDisplayName: owner + " display", APIEndpointURI: "127.0.0.1:0", Services: []string{HealthProviderServiceName},
	})
	require.NoError(t, err)
	client := &healthTestClient{session: session, response: &healthprovider.GetHealthIssuesResponse{Reports: reports}}
	registry.agentMapMu.Lock()
	agent := registry.agentMap[session]
	agent.ProviderClient = client
	registry.agentMapMu.Unlock()
	t.Cleanup(func() { _ = agent.close() })
	return client
}

func healthTestReport() *healthprovider.HealthIssueReport {
	return &healthprovider.HealthIssueReport{
		IssueName: gpuenvironment.SystemProbeDataIssueName,
		Context: gpuenvironment.EncodeSourceFailures([]gpuenvironment.SystemProbeSourceFailure{{
			Source: gpuenvironment.SystemProbeSourceEBPF, ErrorClass: gpuenvironment.SystemProbeErrorSourceUnavailable, Error: "probe failed",
		}}),
		Tags: []string{"remote-tag", "remote-tag", "gpu"},
	}
}

func TestHealthPollReportsAndResolvesOnlyPreviouslyReported(t *testing.T) {
	registry, store, _, _ := newHealthTestRegistry(t)
	report := healthTestReport()
	client := addHealthTestAgent(t, registry, flavor.SystemProbe, report)
	id := issues.HostScopedIssueID(gpuenvironment.SystemProbeDataIssueID, "test-host")
	for _, otherID := range []string{gpuenvironment.SystemProbeDataIssueID, "another-host"} {
		require.NoError(t, store.ReportIssue(&healthplatform.Issue{Id: otherID, IssueName: report.IssueName}))
	}

	registry.pollHealth(context.Background())
	want, err := gpuenvironment.NewSystemProbeDataIssue().BuildIssue(report.Context)
	require.NoError(t, err)
	want.Id = id
	want.Tags = append(want.Tags, "remote-tag")
	require.True(t, proto.Equal(want, store.GetIssue(id)), "report must preserve template content and deduplicate tags")
	require.Empty(t, store.ResolvedIDs())

	client.err = errors.New("RPC unavailable")
	registry.pollHealth(context.Background())
	require.True(t, proto.Equal(want, store.GetIssue(id)))
	require.Contains(t, registry.healthReported[flavor.SystemProbe], id)
	require.Empty(t, store.ResolvedIDs())

	client.err = nil
	client.response.Reports = nil
	registry.pollHealth(context.Background())
	require.Nil(t, store.GetIssue(id))
	require.Equal(t, []string{id}, store.ResolvedIDs())
	count, _ := store.GetAllIssues()
	require.Equal(t, 2, count)
	registry.pollHealth(context.Background())
	require.Equal(t, []string{id}, store.ResolvedIDs())
}

func TestHealthPollSkipsInvalidReports(t *testing.T) {
	for _, scenario := range []string{"unknown name", "invalid context", "missing template", "no service"} {
		t.Run(scenario, func(t *testing.T) {
			registry, store, _, _ := newHealthTestRegistry(t)
			report := healthTestReport()
			owner := flavor.SystemProbe
			switch scenario {
			case "unknown name":
				report.IssueName = gpuenvironment.DRACDIIssueName
			case "invalid context":
				report.Context = nil
			case "missing template":
				registry.issueRegistry = registrymock.New(t)
			}
			client := addHealthTestAgent(t, registry, owner, report)
			if scenario == "no service" {
				registry.agentMap[client.session].services = nil
			}
			registry.pollHealth(context.Background())
			count, _ := store.GetAllIssues()
			require.Zero(t, count)
			require.Empty(t, store.ResolvedIDs())
			if scenario == "no service" {
				require.Zero(t, client.calls.Load())
			}
		})
	}
}

func TestHealthPollKeepsOwnershipAcrossRegistrationGaps(t *testing.T) {
	registry, store, _, _ := newHealthTestRegistry(t)
	client := addHealthTestAgent(t, registry, flavor.SystemProbe, healthTestReport())
	id := issues.HostScopedIssueID(gpuenvironment.SystemProbeDataIssueID, "test-host")
	registry.pollHealth(context.Background())
	delete(registry.agentMap, client.session)
	registry.pollHealth(context.Background())
	require.Contains(t, registry.healthReported[flavor.SystemProbe], id, "disconnecting is not a recovery")
	require.Empty(t, store.ResolvedIDs())
	require.NotNil(t, store.GetIssue(id))

	addHealthTestAgent(t, registry, flavor.SystemProbe)
	registry.pollHealth(context.Background())
	require.Equal(t, []string{id}, store.ResolvedIDs(), "a healthy reconnected session resolves the issue reported before the gap")
}

func TestHealthPollDisabledGates(t *testing.T) {
	for _, gate := range []string{"store", "templates", "hostname", "remote_agent.registry.enabled", "health_platform.enabled"} {
		t.Run(gate, func(t *testing.T) {
			registry, store, _, cfg := newHealthTestRegistry(t)
			client := addHealthTestAgent(t, registry, flavor.SystemProbe, healthTestReport())
			switch gate {
			case "store":
				registry.healthStore = nil
			case "templates":
				registry.issueRegistry = nil
			case "hostname":
				registry.hostname = nil
			default:
				cfg.SetInTest(gate, false)
			}
			registry.pollHealthIfDue(time.Now())
			registry.pollHealth(context.Background())
			require.Zero(t, client.calls.Load())
			count, _ := store.GetAllIssues()
			require.Zero(t, count)
		})
	}
}

func TestHealthPollIntervalAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		registry, store, lc, cfg := newHealthTestRegistry(t)
		require.Equal(t, 30*time.Second, cfg.GetDuration("remote_agent.registry.health_poll_interval"))
		client := addHealthTestAgent(t, registry, flavor.SystemProbe, healthTestReport())
		now := time.Now()
		registry.pollHealthIfDue(now)
		synctest.Wait()
		require.EqualValues(t, 1, client.calls.Load())
		registry.pollHealthIfDue(now.Add(registry.healthPollInterval - time.Nanosecond))
		synctest.Wait()
		require.EqualValues(t, 1, client.calls.Load())

		client.call = func(ctx context.Context) (*healthprovider.GetHealthIssuesResponse, error) {
			if registry.agentMapMu.TryLock() {
				registry.agentMapMu.Unlock()
			} else {
				t.Error("registry lock held during RPC")
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		require.NoError(t, lc.Start(context.Background()))
		registry.pollHealthIfDue(now.Add(registry.healthPollInterval))
		synctest.Wait()
		require.EqualValues(t, 2, client.calls.Load())
		registry.pollHealthIfDue(now.Add(2 * registry.healthPollInterval))
		synctest.Wait()
		require.EqualValues(t, 2, client.calls.Load(), "polls must not overlap")
		require.NoError(t, lc.Stop(context.Background()))
		require.True(t, registry.healthPollMu.TryLock(), "OnStop must wait for the health poll")
		registry.healthPollMu.Unlock()
		require.Empty(t, store.ResolvedIDs())
		registry.pollHealthIfDue(now.Add(3 * registry.healthPollInterval))
		synctest.Wait()
		require.EqualValues(t, 2, client.calls.Load())
	})
}

func TestHealthPollDoesNotOwnRejectedReport(t *testing.T) {
	id := issues.HostScopedIssueID(gpuenvironment.SystemProbeDataIssueID, "test-host")
	registry, store, _, _ := newHealthTestRegistry(t,
		storemock.WithIssue(&healthplatform.Issue{Id: id, IssueName: gpuenvironment.SystemProbeDataIssueName}),
		storemock.WithReportIssueError(id, errors.New("report rejected")),
	)
	client := addHealthTestAgent(t, registry, flavor.SystemProbe, healthTestReport())
	registry.pollHealth(context.Background())
	client.response.Reports = nil
	registry.pollHealth(context.Background())
	require.NotNil(t, store.GetIssue(id))
	require.Empty(t, store.ResolvedIDs())
}

func TestHealthPollAggregatesSessionsOfAFlavor(t *testing.T) {
	registry, store, _, _ := newHealthTestRegistry(t)
	report := healthTestReport()
	reporting := addHealthTestAgent(t, registry, flavor.SystemProbe, report)
	empty := addHealthTestAgent(t, registry, flavor.SystemProbe)
	id := issues.HostScopedIssueID(gpuenvironment.SystemProbeDataIssueID, "test-host")

	for range 3 {
		registry.pollHealth(context.Background())
		require.NotNil(t, store.GetIssue(id), "an empty session must not resolve an issue another session of the flavor reports")
		require.Empty(t, store.ResolvedIDs())
	}

	reporting.err = errors.New("RPC unavailable")
	registry.pollHealth(context.Background())
	require.NotNil(t, store.GetIssue(id), "a failed session keeps the flavor's owned issues")
	require.Empty(t, store.ResolvedIDs())

	reporting.err = nil
	reporting.response.Reports = nil
	_ = empty
	registry.pollHealth(context.Background())
	require.Equal(t, []string{id}, store.ResolvedIDs())
}

func TestHealthPollKeepsOwnedIssueWhenReportCannotBeBuilt(t *testing.T) {
	registry, store, _, _ := newHealthTestRegistry(t)
	client := addHealthTestAgent(t, registry, flavor.SystemProbe, healthTestReport())
	id := issues.HostScopedIssueID(gpuenvironment.SystemProbeDataIssueID, "test-host")
	registry.pollHealth(context.Background())
	require.NotNil(t, store.GetIssue(id))

	client.response.Reports[0].Context = nil
	registry.pollHealth(context.Background())
	require.NotNil(t, store.GetIssue(id), "an unbuildable report is not a recovery")
	require.Empty(t, store.ResolvedIDs())
	require.Contains(t, registry.healthReported[flavor.SystemProbe], id)
}
