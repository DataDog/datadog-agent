// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package healthplatform

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	healthplatformpayload "github.com/DataDog/agent-payload/v5/healthplatform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnamemock "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	remoteagentregistry "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/def"
	remoteagentregistryfx "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/fx"
	remoteagentregistryimpl "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/impl"
	schemanoopfx "github.com/DataDog/datadog-agent/comp/core/schema/fx-noop"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/invalidconfig"
	storedef "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"
	fakeintakeserver "github.com/DataDog/datadog-agent/test/fakeintake/server"
)

const (
	remoteHealthOwner    = "health-integration-agent"
	remoteHealthHostname = "health-integration-host"
	remoteHealthWait     = 10 * time.Second
	remoteHealthTick     = 20 * time.Millisecond
)

type remoteHealthProducer struct {
	pb.UnimplementedHealthPlatformProviderServer
	mu        sync.Mutex
	sessionID string
	response  *pb.GetHealthIssuesResponse
	err       error
	failures  int
	endpoint  string
	server    *grpc.Server
}

func newRemoteHealthProducer(t *testing.T, ipcComp ipc.Component) *remoteHealthProducer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	producer := &remoteHealthProducer{
		response: &pb.GetHealthIssuesResponse{},
		endpoint: "https://" + listener.Addr().String(),
	}
	producer.server = grpc.NewServer(grpc.Creds(credentials.NewTLS(ipcComp.GetTLSServerConfig())))
	pb.RegisterHealthPlatformProviderServer(producer.server, producer)
	served := make(chan error, 1)
	go func() { served <- producer.server.Serve(listener) }()
	t.Cleanup(func() {
		producer.server.Stop()
		require.NoError(t, <-served)
	})
	return producer
}

func (p *remoteHealthProducer) GetHealthIssues(ctx context.Context, _ *pb.GetHealthIssuesRequest) (*pb.GetHealthIssuesResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := grpc.SetHeader(ctx, metadata.Pairs("session_id", p.sessionID)); err != nil {
		return nil, err
	}
	if p.err != nil {
		p.failures++
		return nil, p.err
	}
	return proto.Clone(p.response).(*pb.GetHealthIssuesResponse), nil
}

func (p *remoteHealthProducer) failureCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failures
}

func (p *remoteHealthProducer) setSnapshot(err error, active ...*healthplatformpayload.Issue) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err = err
	p.response = proto.Clone(&pb.GetHealthIssuesResponse{Issues: active}).(*pb.GetHealthIssuesResponse)
}

func (p *remoteHealthProducer) register(t *testing.T, registry remoteagentregistry.Component, instance string) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	sessionID, _, err := registry.RegisterRemoteAgent(&remoteagentregistry.RegistrationData{
		AgentFlavor:       remoteHealthOwner,
		AgentDisplayName:  "Health Producer " + instance,
		AgentPID:          instance,
		ProcessInstanceID: "process-" + instance,
		APIEndpointURI:    p.endpoint,
		Services:          []string{remoteagentregistryimpl.HealthProviderServiceName},
	})
	require.NoError(t, err)
	p.sessionID = sessionID
}

type remoteHealthCore struct {
	fx.In
	Store    storedef.Component
	Registry remoteagentregistry.Component
}

func remoteHealthIntake(t *testing.T) (*fakeintakeclient.Client, string) {
	t.Helper()
	ready := make(chan bool, 1)
	fi := fakeintakeserver.NewServer(fakeintakeserver.WithAddress("127.0.0.1:0"), fakeintakeserver.WithReadyChannel(ready))
	fi.Start()
	require.True(t, <-ready)
	t.Cleanup(func() { require.NoError(t, fi.Stop()) })
	return fakeintakeclient.NewClient(fi.URL()), fi.URL()
}

func startRemoteHealthCore(t *testing.T, ipcComp ipc.Component, runPath, intakeURL, hostname string) (remoteHealthCore, func()) {
	t.Helper()
	app, core, err := fxutil.TestApp[remoteHealthCore](fx.Options(
		Bundle(),
		remoteagentregistryfx.Module(),
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() ipc.Component { return ipcComp }),
		fx.Provide(func() secrets.Component { return secretsmock.New(t) }),
		fx.Provide(func() config.Component {
			cfg := config.NewMock(t)
			cfg.SetInTest("api_key", "0000001")
			cfg.SetInTest("run_path", runPath)
			cfg.SetInTest("health_platform.enabled", true)
			cfg.SetInTest("health_platform.invalidconfig_check.enabled", false)
			cfg.SetInTest("health_platform.persist_on_kubernetes", true)
			cfg.SetInTest("health_platform.forwarder.dd_url", intakeURL)
			cfg.SetInTest("health_platform.forwarder.interval", "50ms")
			cfg.SetInTest("remote_agent.registry.enabled", true)
			cfg.SetInTest("remote_agent.registry.health_poll_interval", "100ms")
			cfg.SetInTest("remote_agent.registry.query_timeout", "1s")
			cfg.SetInTest("remote_agent.registry.idle_timeout", "1m")
			return cfg
		}),
		telemetrymock.Module(),
		schemanoopfx.Module(),
		hostnamemock.MockModule(),
		fx.Replace(hostnamemock.MockHostname(hostname)),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	require.NoError(t, err)
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			ctx, cancel := context.WithTimeout(context.Background(), remoteHealthWait)
			defer cancel()
			require.NoError(t, app.Stop(ctx))
		}
	}
	t.Cleanup(stop)
	return core, stop
}

func remoteHealthIssue(name, producerID string) *healthplatformpayload.Issue {
	return &healthplatformpayload.Issue{
		Id:        producerID,
		IssueName: name,
		IssueType: "remote_health_integration",
		Source:    "producer-claimed-source",
		Title:     "Health integration issue on " + producerID,
		PersistedIssue: &healthplatformpayload.PersistedIssue{
			State:      healthplatformpayload.IssueState_ISSUE_STATE_RESOLVED,
			FirstSeen:  "2000-01-01T00:00:00Z",
			LastSeen:   "2000-01-01T00:00:00Z",
			ResolvedAt: proto.String("2000-01-01T00:00:00Z"),
		},
	}
}

func awaitRemoteHealthIssue(t *testing.T, client *fakeintakeclient.Client, id string, state healthplatformpayload.IssueState, title ...string) *healthplatformpayload.Issue {
	t.Helper()
	var latest *healthplatformpayload.Issue
	require.Eventually(t, func() bool {
		reports, err := client.GetAgentHealth()
		if err != nil {
			return false
		}
		latest = nil
		var latestAt time.Time
		for _, report := range reports {
			if issue := report.Issues[id]; issue != nil && (latest == nil || report.GetCollectedTime().After(latestAt)) {
				latest = issue
				latestAt = report.GetCollectedTime()
			}
		}
		return latest != nil && issueState(latest) == state && (len(title) == 0 || latest.Title == title[0])
	}, remoteHealthWait, remoteHealthTick, "issue %s did not reach fakeintake in state %s", id, state)
	return latest
}

func awaitRemoteHealthFailure(t *testing.T, registry remoteagentregistry.Component, after time.Time) remoteagentregistry.HealthStatus {
	t.Helper()
	var result remoteagentregistry.HealthStatus
	require.Eventually(t, func() bool {
		for _, status := range registry.GetHealthStatuses() {
			if status.Owner == remoteHealthOwner && status.Stale && strings.HasPrefix(status.FailureReason, "Failed to query health:") && status.LastAttempt.After(after) {
				result = status
				return true
			}
		}
		return false
	}, remoteHealthWait, remoteHealthTick, "failed pull did not update cached health status")
	return result
}

// Real TLS sockets exercise the production registry dialer, so these tests wait for observable state outside synctest.
func TestRemoteAgentHealthSnapshotsReachIntake(t *testing.T) {
	initProcessGlobals()
	setScenarioEnv(t, "")
	ipcComp := ipcmock.New(t)
	client, intakeURL := remoteHealthIntake(t)
	core, _ := startRemoteHealthCore(t, ipcComp, t.TempDir(), intakeURL, remoteHealthHostname)
	producer := newRemoteHealthProducer(t, ipcComp)
	first := remoteHealthIssue("Remote First Issue", "producer-first")
	second := remoteHealthIssue("Remote Second Issue", "producer-second")
	firstID := issues.RemoteHealthIssueID(first.IssueName, remoteHealthOwner, core.Store.IssueDiscriminator(remoteHealthHostname))
	secondID := issues.RemoteHealthIssueID(second.IssueName, remoteHealthOwner, core.Store.IssueDiscriminator(remoteHealthHostname))
	producer.setSnapshot(nil, first, second)
	producer.register(t, core.Registry, "101")
	local := remoteHealthIssue(first.IssueName, "local-issue")
	require.NoError(t, core.Store.ReportIssue(local))

	received := awaitRemoteHealthIssue(t, client, firstID, healthplatformpayload.IssueState_ISSUE_STATE_ACTIVE)
	awaitRemoteHealthIssue(t, client, secondID, healthplatformpayload.IssueState_ISSUE_STATE_ACTIVE)
	assert.Equal(t, remoteHealthOwner, received.Source)
	assert.Equal(t, first.IssueType, received.IssueType)
	assert.NotEqual(t, first.PersistedIssue.FirstSeen, received.PersistedIssue.FirstSeen)
	assert.Empty(t, received.PersistedIssue.ResolvedAt)
	assert.Nil(t, core.Store.GetIssue(first.Id), "the producer's claimed ID must not become a store key")

	producer.setSnapshot(grpcstatus.Error(codes.Unavailable, "producer unavailable"))
	failed := awaitRemoteHealthFailure(t, core.Registry, time.Time{})
	retained := core.Store.GetIssue(firstID)
	require.NotNil(t, retained)
	awaitRemoteHealthFailure(t, core.Registry, failed.LastAttempt)
	stillRetained := core.Store.GetIssue(firstID)
	require.NotNil(t, stillRetained)
	assert.Equal(t, retained.PersistedIssue.LastSeen, stillRetained.PersistedIssue.LastSeen, "failed pulls must not refresh LastSeen")
	assert.Equal(t, retained.PersistedIssue.FirstSeen, stillRetained.PersistedIssue.FirstSeen)
	lastConfirmed := retained.GetExtra().GetFields()["last_confirmed"].GetStringValue()
	require.NotEmpty(t, lastConfirmed)
	assert.Equal(t, lastConfirmed, stillRetained.GetExtra().GetFields()["last_confirmed"].GetStringValue())
	assert.NotNil(t, core.Store.GetIssue(secondID), "a failed snapshot cannot clear an omitted issue")

	producer.setSnapshot(nil, first)
	resolved := awaitRemoteHealthIssue(t, client, secondID, healthplatformpayload.IssueState_ISSUE_STATE_RESOLVED)
	assert.NotEmpty(t, resolved.PersistedIssue.ResolvedAt)
	assert.NotNil(t, core.Store.GetIssue(firstID))
	assert.NotNil(t, core.Store.GetIssue(local.Id), "snapshot reconciliation must preserve local issues with the same name")

	producer.setSnapshot(nil)
	resolved = awaitRemoteHealthIssue(t, client, firstID, healthplatformpayload.IssueState_ISSUE_STATE_RESOLVED)
	assert.Equal(t, received.PersistedIssue.FirstSeen, resolved.PersistedIssue.FirstSeen)
	assert.Empty(t, core.Store.GetActiveIssueIDsByPrefix(issues.RemoteHealthOwnerPrefix(remoteHealthOwner)))
	assert.NotNil(t, core.Store.GetIssue(local.Id))
}

func TestRemoteAgentHealthIdentitySurvivesRestarts(t *testing.T) {
	for _, clearAfterRestart := range []bool{false, true} {
		name := "active snapshot after Core restart"
		if clearAfterRestart {
			name = "empty snapshot after Core restart"
		}
		t.Run(name, func(t *testing.T) {
			initProcessGlobals()
			setScenarioEnv(t, "")
			ipcComp := ipcmock.New(t)
			client, intakeURL := remoteHealthIntake(t)
			runPath := t.TempDir()
			core, stop := startRemoteHealthCore(t, ipcComp, runPath, intakeURL, remoteHealthHostname)
			firstProducer := newRemoteHealthProducer(t, ipcComp)
			issue := remoteHealthIssue(invalidconfig.IssueName, "old-producer-id")
			id := issues.RemoteHealthIssueID(issue.IssueName, remoteHealthOwner, core.Store.IssueDiscriminator(remoteHealthHostname))
			firstProducer.setSnapshot(nil, issue)
			firstProducer.register(t, core.Registry, "201")
			original := awaitRemoteHealthIssue(t, client, id, healthplatformpayload.IssueState_ISSUE_STATE_ACTIVE)

			firstProducer.server.Stop()
			awaitRemoteHealthFailure(t, core.Registry, time.Time{})
			replacement := newRemoteHealthProducer(t, ipcComp)
			issue = remoteHealthIssue(issue.IssueName, "replacement-producer-id")
			issue.Source = "replacement-claimed-source"
			replacement.setSnapshot(nil, issue)
			replacement.register(t, core.Registry, "202")
			require.Eventually(t, func() bool {
				current := core.Store.GetIssue(id)
				return current != nil && current.Title == issue.Title
			}, remoteHealthWait, remoteHealthTick)
			assert.Equal(t, original.PersistedIssue.FirstSeen, core.Store.GetIssue(id).PersistedIssue.FirstSeen)
			assert.Equal(t, []string{id}, core.Store.GetActiveIssueIDsByPrefix(issues.RemoteHealthOwnerPrefix(remoteHealthOwner)))
			awaitRemoteHealthIssue(t, client, id, healthplatformpayload.IssueState_ISSUE_STATE_ACTIVE, issue.Title)
			stop()
			sentBeforeRestart := len(receivedIssues(t, client, id))

			core, _ = startRemoteHealthCore(t, ipcComp, runPath, intakeURL, "changed-core-hostname")
			assert.Nil(t, core.Store.GetIssue(id), "persistence restores lifecycle state without reconstructing active payloads")
			require.Equal(t, []string{id}, core.Store.GetActiveIssueIDsByPrefix(issues.RemoteHealthOwnerPrefix(remoteHealthOwner)))
			replacement.setSnapshot(grpcstatus.Error(codes.Unavailable, "producer unavailable after Core restart"))
			replacement.register(t, core.Registry, "203")
			failed := awaitRemoteHealthFailure(t, core.Registry, time.Time{})
			awaitRemoteHealthFailure(t, core.Registry, failed.LastAttempt)
			require.Eventually(t, func() bool { return replacement.failureCount() >= 2 }, remoteHealthWait, remoteHealthTick)
			assert.Nil(t, core.Store.GetIssue(id), "failed pulls must not reconstruct or refresh the restored active payload")
			assert.Equal(t, []string{id}, core.Store.GetActiveIssueIDsByPrefix(issues.RemoteHealthOwnerPrefix(remoteHealthOwner)))
			versions := receivedIssues(t, client, id)
			assert.Len(t, versions, sentBeforeRestart, "an absent payload must not be resent or resolved after failed pulls")
			for _, version := range versions {
				assert.Equal(t, healthplatformpayload.IssueState_ISSUE_STATE_ACTIVE, issueState(version))
			}
			if clearAfterRestart {
				replacement.setSnapshot(nil)
			} else {
				issue.Title = "Producer snapshot after Core restart"
				replacement.setSnapshot(nil, issue)
			}
			if clearAfterRestart {
				resolved := awaitRemoteHealthIssue(t, client, id, healthplatformpayload.IssueState_ISSUE_STATE_RESOLVED)
				assert.Equal(t, original.PersistedIssue.FirstSeen, resolved.PersistedIssue.FirstSeen)
				assert.Empty(t, core.Store.GetActiveIssueIDsByPrefix(issues.RemoteHealthOwnerPrefix(remoteHealthOwner)))
			} else {
				require.Eventually(t, func() bool {
					current := core.Store.GetIssue(id)
					return current != nil && current.Title == issue.Title
				}, remoteHealthWait, remoteHealthTick)
				restored := core.Store.GetIssue(id)
				assert.Equal(t, original.PersistedIssue.FirstSeen, restored.PersistedIssue.FirstSeen)
				assert.Equal(t, healthplatformpayload.IssueState_ISSUE_STATE_ACTIVE, issueState(restored))
				assert.Equal(t, []string{id}, core.Store.GetActiveIssueIDsByPrefix(issues.RemoteHealthOwnerPrefix(remoteHealthOwner)))
				forwarded := awaitRemoteHealthIssue(t, client, id, healthplatformpayload.IssueState_ISSUE_STATE_ACTIVE, issue.Title)
				assert.Equal(t, original.PersistedIssue.FirstSeen, forwarded.PersistedIssue.FirstSeen)
			}
		})
	}
}
