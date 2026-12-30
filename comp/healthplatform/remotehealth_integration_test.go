// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package healthplatform

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/agent-payload/v5/healthplatform"
	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnamemock "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/comp/core/remoteagent/helper"
	remoteagentregistry "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/def"
	registryfx "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/fx"
	schemanoopfx "github.com/DataDog/datadog-agent/comp/core/schema/fx-noop"
	secretsfx "github.com/DataDog/datadog-agent/comp/core/secrets/fx-noop"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/gpuenvironment"
	remotehealth "github.com/DataDog/datadog-agent/comp/healthplatform/remotehealth/def"
	healthstore "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
	configenv "github.com/DataDog/datadog-agent/pkg/config/env"
	pbcore "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/healthprovider"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

type healthSnapshotProvider struct {
	healthprovider.UnimplementedProviderServer
	mu       sync.Mutex
	snapshot healthprovider.GetHealthIssuesResponse
}

func (p *healthSnapshotProvider) setReports(reports ...*healthprovider.HealthIssueReport) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.snapshot.Reports = reports
}

func (p *healthSnapshotProvider) GetHealthIssues(context.Context, *healthprovider.GetHealthIssuesRequest) (*healthprovider.GetHealthIssuesResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return proto.Clone(&p.snapshot).(*healthprovider.GetHealthIssuesResponse), nil
}

// pollCounter is an extra remote health provider that counts the polls remotehealth makes.
type pollCounter struct {
	polls atomic.Uint64
}

func (p *pollCounter) collect(context.Context) []remotehealth.Snapshot {
	p.polls.Add(1)
	return nil
}

// registrationServer adapts the helper's registration RPCs to the real registry.
type registrationServer struct {
	pbcore.UnimplementedRemoteAgentServer
	registry remoteagentregistry.Component
}

func (s *registrationServer) RegisterRemoteAgent(_ context.Context, req *pbcore.RegisterRemoteAgentRequest) (*pbcore.RegisterRemoteAgentResponse, error) {
	session, refresh, err := s.registry.RegisterRemoteAgent(&remoteagentregistry.RegistrationData{
		AgentFlavor: req.Flavor, AgentDisplayName: req.DisplayName, APIEndpointURI: req.ApiEndpointUri, Services: req.Services,
	})
	if err != nil {
		return nil, err
	}
	return &pbcore.RegisterRemoteAgentResponse{SessionId: session, RecommendedRefreshIntervalSecs: refresh}, nil
}

func (s *registrationServer) RefreshRemoteAgent(_ context.Context, req *pbcore.RefreshRemoteAgentRequest) (*pbcore.RefreshRemoteAgentResponse, error) {
	if !s.registry.RefreshRemoteAgent(req.SessionId) {
		return nil, status.Error(codes.NotFound, "remote agent session expired")
	}
	return &pbcore.RefreshRemoteAgentResponse{}, nil
}

func TestRemoteHealthRegistryIntegration(t *testing.T) {
	const hostname = "remote-health-integration-host"
	const timeout = 10 * time.Second
	const tick = 10 * time.Millisecond
	configenv.SetFeatures(t)
	intake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(intake.Close)
	cfg := config.NewMockWithOverrides(t, map[string]interface{}{
		"health_platform.enabled":                            true,
		"health_platform.forwarder.dd_url":                   intake.URL,
		"health_platform.remote_poll_interval":               100 * time.Millisecond,
		"remote_agent.registry.enabled":                      true,
		"remote_agent.registry.query_timeout":                200 * time.Millisecond,
		"remote_agent.registry.idle_timeout":                 2 * time.Second,
		"remote_agent.registry.recommended_refresh_interval": time.Second,
		"run_path": t.TempDir(),
	})
	ipcComp := ipcmock.New(t)
	logger := logmock.New(t)
	counter := &pollCounter{}
	deps := fxutil.Test[struct {
		fx.In
		RemoteHealth remotehealth.Component
		Registry     remoteagentregistry.Component
		Store        healthstore.Component
	}](t,
		Bundle(),
		registryfx.Module(),
		secretsfx.Module(),
		telemetrymock.Module(),
		schemanoopfx.Module(),
		hostnamemock.MockModule(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
		fx.Replace(hostnamemock.MockHostname(hostname)),
		fx.Provide(func() config.Component { return cfg }),
		fx.Provide(func() ipc.Component { return ipcComp }),
		fx.Provide(func() log.Component { return logger }),
		fx.Provide(fx.Annotate(func() remotehealth.Provider { return remotehealth.Provider{Collect: counter.collect} },
			fx.ResultTags(`group:"healthplatform_remote_provider"`))),
	)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	serverTLS := ipcComp.GetTLSServerConfig()
	serverTLS.ClientAuth = tls.RequireAndVerifyClientCert
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(serverTLS)))
	pbcore.RegisterRemoteAgentServer(server, &registrationServer{registry: deps.Registry})
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, <-serveDone)
	})
	startAgent := func(provider *healthSnapshotProvider) (string, func()) {
		t.Helper()
		lc := compdef.NewTestLifecycle(t)
		agent, err := helper.NewUnimplementedRemoteAgentServer(ipcComp, logger, cfg, lc, listener.Addr().String(), flavor.SystemProbe, "health integration agent")
		require.NoError(t, err)
		healthprovider.RegisterProviderServer(agent.GetGRPCServer(), provider)
		agent.Start()
		stop := sync.OnceFunc(func() { require.NoError(t, lc.Stop(context.Background())) })
		t.Cleanup(stop)
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		session, err := agent.WaitSessionID(ctx)
		require.NoError(t, err)
		return session, stop
	}

	failures := []gpuenvironment.SystemProbeSourceFailure{
		{Source: gpuenvironment.SystemProbeSourceEBPF, ErrorClass: gpuenvironment.SystemProbeErrorSourceUnavailable, Error: "eBPF initialization failed"},
		{Source: gpuenvironment.SystemProbeSourcePRM, ErrorClass: gpuenvironment.SystemProbeErrorSourceDisabled, Error: "PRM counters disabled"},
	}
	report := &healthprovider.HealthIssueReport{
		IssueName: gpuenvironment.SystemProbeDataIssueName,
		Context:   gpuenvironment.EncodeSourceFailures(failures),
	}
	expected, err := gpuenvironment.NewSystemProbeDataIssue().BuildIssueFromFailures(failures)
	require.NoError(t, err)
	expected.Id = issues.RemoteIssueID(gpuenvironment.SystemProbeDataIssueID, flavor.SystemProbe, hostname)
	expected.Impact = expected.Extra.Fields["impact"].GetStringValue()
	attributes := proto.CloneOf(expected.Extra)
	delete(attributes.Fields, "impact")
	expected.Metadata = &healthplatform.Issue_Attributes{Attributes: attributes}
	resolved := make(chan *healthplatform.Issue, 2)
	deps.Store.RegisterIssuesObserver(healthstore.IssuesObserver{ResolvedCh: resolved})

	// The real helper opens TCP listeners, so network progress requires wall-clock polling outside synctest.
	waitForIssue := func() {
		t.Helper()
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			actual := deps.Store.GetIssue(expected.Id)
			require.NotNil(c, actual)
			require.Equal(c, healthplatform.IssueState_ISSUE_STATE_ACTIVE, actual.GetPersistedIssue().GetState())
			actual.PersistedIssue = nil
			actual.DetectedAt = ""
			require.True(c, proto.Equal(expected, actual), "want: %v\ngot: %v", expected, actual)
		}, timeout, tick, "remote snapshot must reach the store with the remote ID and full template content")
	}
	waitForResolution := func() {
		t.Helper()
		var issue *healthplatform.Issue
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			select {
			case issue = <-resolved:
			default:
			}
			require.NotNil(c, issue)
			require.Equal(c, expected.Id, issue.Id)
			require.Equal(c, healthplatform.IssueState_ISSUE_STATE_RESOLVED, issue.GetPersistedIssue().GetState())
			require.Nil(c, deps.Store.GetIssue(expected.Id))
		}, timeout, tick, "an empty snapshot must resolve the previously reported issue")
	}

	t.Log("reporting a remote snapshot through RaR into the health store")
	provider := &healthSnapshotProvider{}
	provider.setReports(report)
	session, stopAgent := startAgent(provider)
	waitForIssue()
	t.Log("resolving the issue from an empty snapshot")
	provider.setReports()
	waitForResolution()

	t.Log("preserving ownership across a registration gap and resolving from a new session")
	provider.setReports(report)
	waitForIssue()
	stopAgent()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		require.Empty(c, deps.Registry.GetRegisteredAgents())
	}, timeout, tick, "the stopped agent must leave the real registry")
	polls := counter.polls.Load()
	// Two observations ensure the sequential poller completed at least one poll during the registration gap.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		require.GreaterOrEqual(c, counter.polls.Load(), polls+2)
	}, timeout, tick, "remotehealth must poll while no session is registered")
	waitForIssue()

	newSession, _ := startAgent(&healthSnapshotProvider{})
	require.NotEqual(t, session, newSession)
	waitForResolution()
}
