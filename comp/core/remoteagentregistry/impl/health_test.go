// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package remoteagentregistryimpl

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	healthplatform "github.com/DataDog/agent-payload/v5/healthplatform"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	remoteagentregistry "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/def"
	registrystatus "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/status"
	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues"
	healthstore "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

type healthTestHostname struct {
	hostnameinterface.Component
}

func (healthTestHostname) GetSafe(context.Context) string { return "test-host" }

type healthTestStore struct {
	healthstore.Component
	mu                sync.Mutex
	active            map[string]*healthplatform.Issue
	queued            []func()
	hold              bool
	reportErr         error
	resolveErr        error
	reports           int
	resolutions       []string
	discriminator     string
	discriminatorCall func()
}

func (s *healthTestStore) ReportIssue(issue *healthplatform.Issue) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reports++
	if s.reportErr != nil {
		return s.reportErr
	}
	clone := proto.Clone(issue).(*healthplatform.Issue)
	s.enqueue(func() { s.active[clone.Id] = clone })
	return nil
}

func (s *healthTestStore) ResolveIssue(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resolutions = append(s.resolutions, id)
	if s.resolveErr != nil {
		return s.resolveErr
	}
	s.enqueue(func() { delete(s.active, id) })
	return nil
}

func (s *healthTestStore) enqueue(operation func()) {
	if s.hold {
		s.queued = append(s.queued, operation)
	} else {
		operation()
	}
}

func (s *healthTestStore) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, operation := range s.queued {
		operation()
	}
	s.queued = nil
}

func (s *healthTestStore) GetActiveIssueIDsByPrefix(prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for id := range s.active {
		if strings.HasPrefix(id, prefix) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (s *healthTestStore) IssueDiscriminator(string) string {
	if s.discriminatorCall != nil {
		s.discriminatorCall()
	}
	return s.discriminator
}

type healthTestClient struct {
	response *pb.GetHealthIssuesResponse
	err      error
	session  string
	header   *metadata.MD
	call     func(context.Context) (*pb.GetHealthIssuesResponse, error)
	calls    atomic.Int64
}

func (c *healthTestClient) GetHealthIssues(ctx context.Context, _ *pb.GetHealthIssuesRequest, opts ...grpc.CallOption) (*pb.GetHealthIssuesResponse, error) {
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

func newHealthTestRegistry(t *testing.T) (*remoteAgentRegistry, *healthTestStore, *compdef.TestLifecycle, config.Component) {
	t.Helper()
	cfg := config.NewMock(t)
	cfg.SetInTest("remote_agent.registry.enabled", true)
	cfg.SetInTest("health_platform.enabled", true)
	lifecycle := compdef.NewTestLifecycle(t)
	store := &healthTestStore{active: make(map[string]*healthplatform.Issue), discriminator: "test-host"}
	registry := NewComponent(Requires{
		Config: cfg, Ipc: ipcmock.New(t), Lifecycle: lifecycle,
		Telemetry: telemetryimpl.NewMock(t), Secrets: secretsmock.New(t),
		HealthStore: store, Hostname: healthTestHostname{},
	}).Comp.(*remoteAgentRegistry)
	t.Cleanup(registry.cancel)
	return registry, store, lifecycle, cfg
}

func addHealthTestAgent(t *testing.T, registry *remoteAgentRegistry, owner string, snapshot ...*healthplatform.Issue) *healthTestClient {
	t.Helper()
	session, _, err := registry.RegisterRemoteAgent(&remoteagentregistry.RegistrationData{
		AgentFlavor: owner, AgentDisplayName: owner + " display", APIEndpointURI: "127.0.0.1:0",
		Services: []string{HealthProviderServiceName},
	})
	require.NoError(t, err)
	client := &healthTestClient{session: session, response: &pb.GetHealthIssuesResponse{Issues: snapshot}}
	registry.agentMapMu.Lock()
	agent := registry.agentMap[session]
	agent.HealthPlatformProviderClient = client
	registry.agentMapMu.Unlock()
	t.Cleanup(func() { _ = agent.close() })
	return client
}

func healthTestIssue(name string) *healthplatform.Issue {
	return &healthplatform.Issue{IssueName: name, Title: "actionable " + name, IssueType: "test_issue"}
}

func TestHealthPollIntervalDefault(t *testing.T) {
	cfg := config.NewMock(t)
	require.Equal(t, defaultHealthPollInterval, cfg.GetDuration("remote_agent.registry.health_poll_interval"))
	for _, interval := range []time.Duration{0, -time.Second} {
		t.Run(interval.String(), func(t *testing.T) {
			cfg.SetInTest("remote_agent.registry.enabled", true)
			cfg.SetInTest("remote_agent.registry.health_poll_interval", interval)
			registry := newRegistry(Requires{Config: cfg, Lifecycle: compdef.NewTestLifecycle(t), Telemetry: telemetryimpl.NewMock(t)})
			t.Cleanup(registry.cancel)
			require.Equal(t, defaultHealthPollInterval, registry.healthPollInterval)
		})
	}
}

func TestHealthSnapshotCanonicalOwnershipAndCachedStatus(t *testing.T) {
	registry, store, _, _ := newHealthTestRegistry(t)
	issue := healthTestIssue("Shared Failure")
	issue.Id, issue.Source, issue.DetectedAt = "local-issue", "forged", "2000-01-01"
	issue.PersistedIssue = &healthplatform.PersistedIssue{FirstSeen: "2000-01-01", State: healthplatform.IssueState_ISSUE_STATE_RESOLVED}
	issue.Extra = &structpb.Struct{Fields: map[string]*structpb.Value{"detail": structpb.NewStringValue("original"), "last_confirmed": structpb.NewStringValue("forged")}}
	first := addHealthTestAgent(t, registry, "first", issue, proto.Clone(issue).(*healthplatform.Issue))
	second := addHealthTestAgent(t, registry, "second", healthTestIssue("Shared Failure"))
	store.active["local-issue"] = healthTestIssue("Shared Failure")
	registry.pollHealth(context.Background())
	require.Len(t, store.active, 3)
	canonicalID := issues.RemoteHealthIssueID(issue.IssueName, "first", "test-host")
	canonical := store.active[canonicalID]
	require.NotNil(t, canonical)
	require.Equal(t, "first", canonical.Source)
	require.Nil(t, canonical.PersistedIssue)
	require.Empty(t, canonical.DetectedAt)
	require.Equal(t, first.session, canonical.Extra.Fields["remote_agent_session_id"].GetStringValue())
	require.NotEqual(t, "forged", canonical.Extra.Fields["last_confirmed"].GetStringValue())
	require.Equal(t, "local-issue", issue.Id)
	require.Equal(t, "forged", issue.Source)
	require.Equal(t, 2, store.reports, "identical duplicate identities are reported once")

	for range 2 {
		statuses := registry.GetHealthStatuses()
		require.Len(t, statuses, 2)
		require.False(t, statuses[0].Stale)
		require.False(t, statuses[0].LastSuccess.IsZero())
		statuses[0].Owner = "mutated copy"
	}
	provider := registrystatus.GetProvider(registry)
	jsonStatus := map[string]interface{}{}
	require.NoError(t, provider.JSON(false, jsonStatus))
	require.Contains(t, jsonStatus, "remoteAgentHealth")
	require.Equal(t, registry.GetHealthStatuses(), jsonStatus["remoteAgentHealth"])
	var text, html bytes.Buffer
	require.NoError(t, provider.Text(false, &text))
	require.NoError(t, provider.HTML(false, &html))
	require.Contains(t, text.String(), "Owner: first")
	require.Contains(t, html.String(), "Owner: second")
	status := registry.GetHealthStatuses()[0]
	require.Contains(t, text.String(), "Last attempt: "+status.LastAttempt.UTC().Format(time.RFC3339))
	require.Contains(t, html.String(), "Last complete snapshot: "+status.LastSuccess.UTC().Format(time.RFC3339))
	require.Equal(t, int64(1), first.calls.Load())
	require.Equal(t, int64(1), second.calls.Load())
	require.Equal(t, 2, store.reports)

	first.response.Issues = nil
	registry.pollHealth(context.Background())
	require.NotContains(t, store.active, canonicalID)
	require.Contains(t, store.active, issues.RemoteHealthIssueID(issue.IssueName, "second", "test-host"))
	require.Contains(t, store.active, "local-issue")
	require.Equal(t, []string{canonicalID}, store.resolutions)
}

func TestHealthCachedStatusBeforeFirstSnapshot(t *testing.T) {
	registry, store, _, _ := newHealthTestRegistry(t)
	client := addHealthTestAgent(t, registry, "owner")
	provider := registrystatus.GetProvider(registry)
	var text, html bytes.Buffer
	require.NoError(t, provider.Text(false, &text))
	require.NoError(t, provider.HTML(false, &html))
	for _, rendered := range []string{text.String(), html.String()} {
		require.Contains(t, rendered, "Last attempt: never")
		require.Contains(t, rendered, "Last complete snapshot: never")
		require.Contains(t, rendered, "Stale: true")
	}
	jsonStatus := make(map[string]interface{})
	require.NoError(t, provider.JSON(false, jsonStatus))
	require.Equal(t, registry.GetHealthStatuses(), jsonStatus["remoteAgentHealth"])
	require.Zero(t, client.calls.Load())
	require.Zero(t, store.reports)
	require.Empty(t, store.resolutions)
}

func TestHealthFailedSnapshotsHoldPreviousState(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*healthTestClient)
	}{
		{"rpc error", func(c *healthTestClient) { c.err = errors.New("unreachable") }},
		{"nil response", func(c *healthTestClient) { c.response = nil }},
		{"nil issue", func(c *healthTestClient) {
			c.response.Issues = []*healthplatform.Issue{healthTestIssue("New Failure"), nil}
		}},
		{"empty name", func(c *healthTestClient) { c.response.Issues = []*healthplatform.Issue{{IssueName: " "}} }},
		{"conflicting duplicate", func(c *healthTestClient) {
			c.response.Issues = []*healthplatform.Issue{healthTestIssue("New Failure"), {IssueName: "New Failure", Title: "conflicting"}}
		}},
		{"invalid structured value", func(c *healthTestClient) {
			c.response.Issues = []*healthplatform.Issue{healthTestIssue("New Failure"), {
				IssueName: "Malformed Failure",
				Extra:     &structpb.Struct{Fields: map[string]*structpb.Value{"broken": {}}},
			}}
		}},
		{"invalid nested structured value", func(c *healthTestClient) {
			c.response.Issues = []*healthplatform.Issue{healthTestIssue("New Failure"), {
				IssueName: "Malformed Failure",
				Extra: &structpb.Struct{Fields: map[string]*structpb.Value{
					"nested": structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{{}}}),
				}},
			}}
		}},
		{"missing session", func(c *healthTestClient) { md := metadata.MD{}; c.header = &md }},
		{"mismatched session", func(c *healthTestClient) { c.session = "wrong-session" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry, store, _, _ := newHealthTestRegistry(t)
			client := addHealthTestAgent(t, registry, "owner", healthTestIssue("Old Failure"))
			registry.pollHealth(context.Background())
			beforeStatus := registry.GetHealthStatuses()[0]
			id := issues.RemoteHealthIssueID("Old Failure", "owner", "test-host")
			beforeIssue := proto.Clone(store.active[id])
			test.change(client)
			registry.pollHealth(context.Background())
			require.Len(t, store.active, 1)
			require.True(t, proto.Equal(beforeIssue, store.active[id]), "failure must not refresh last_confirmed or issue lifecycle")
			require.Equal(t, 1, store.reports)
			require.Empty(t, store.resolutions)
			status := registry.GetHealthStatuses()[0]
			require.True(t, status.Stale)
			require.NotEmpty(t, status.FailureReason)
			require.Equal(t, beforeStatus.LastSuccess, status.LastSuccess)
			require.False(t, status.LastAttempt.Before(beforeStatus.LastAttempt))
		})
	}
}

func TestHealthPullFiltersCapabilitiesWithoutReconciling(t *testing.T) {
	registry, store, _, _ := newHealthTestRegistry(t)
	healthClient := addHealthTestAgent(t, registry, "health", healthTestIssue("Failure"))
	session, _, err := registry.RegisterRemoteAgent(&remoteagentregistry.RegistrationData{
		AgentFlavor: "status", AgentDisplayName: "status only", APIEndpointURI: "127.0.0.1:0", Services: []string{StatusServiceName},
	})
	require.NoError(t, err)
	nonHealthClient := &healthTestClient{session: session, response: &pb.GetHealthIssuesResponse{}}
	registry.agentMapMu.Lock()
	agent := registry.agentMap[session]
	agent.HealthPlatformProviderClient = nonHealthClient
	registry.agentMapMu.Unlock()
	t.Cleanup(func() { _ = agent.close() })
	results := registry.GetRegisteredAgentHealth()
	require.Len(t, results, 1)
	require.Equal(t, "health", results[0].Flavor)
	require.Empty(t, results[0].FailureReason)
	require.Equal(t, int64(1), healthClient.calls.Load())
	require.Zero(t, nonHealthClient.calls.Load())
	require.Empty(t, store.active, "the RPC wrapper must not reconcile on demand")
	require.Zero(t, store.reports)
	require.Empty(t, store.resolutions)
}

func TestHealthQueueFullRetriesPresenceAndResolution(t *testing.T) {
	registry, store, _, _ := newHealthTestRegistry(t)
	client := addHealthTestAgent(t, registry, "owner", healthTestIssue("Failure"))
	id := issues.RemoteHealthIssueID("Failure", "owner", "test-host")
	store.reportErr = healthstore.ErrQueueFull
	registry.pollHealth(context.Background())
	require.Empty(t, store.active)
	require.Contains(t, registry.healthOwners["owner"].owned, id)
	require.True(t, registry.GetHealthStatuses()[0].Stale)
	require.Contains(t, registry.GetHealthStatuses()[0].FailureReason, "queue is full")

	store.reportErr = nil
	client.response.Issues[0].Title = "latest payload"
	registry.pollHealth(context.Background())
	require.Equal(t, "latest payload", store.active[id].Title)
	require.False(t, registry.GetHealthStatuses()[0].Stale)
	client.response.Issues = nil
	store.resolveErr = healthstore.ErrQueueFull
	registry.pollHealth(context.Background())
	require.Contains(t, store.active, id)
	require.Contains(t, registry.healthOwners["owner"].owned, id)
	store.resolveErr = nil
	registry.pollHealth(context.Background())
	require.Empty(t, store.active)
	require.Contains(t, registry.healthOwners["owner"].owned, id, "keep ownership until a later query confirms disappearance")
	registry.pollHealth(context.Background())
	require.Empty(t, registry.healthOwners["owner"].owned)
	require.Equal(t, []string{id, id}, store.resolutions)
}

func TestHealthInvisibleQueuedReportStillNeedsResolution(t *testing.T) {
	registry, store, _, _ := newHealthTestRegistry(t)
	client := addHealthTestAgent(t, registry, "owner", healthTestIssue("Failure"))
	id := issues.RemoteHealthIssueID("Failure", "owner", "test-host")
	store.hold = true
	registry.pollHealth(context.Background())
	require.Empty(t, store.active)
	client.response.Issues = nil
	store.resolveErr = healthstore.ErrQueueFull
	registry.pollHealth(context.Background())
	require.Contains(t, registry.healthOwners["owner"].owned, id, "an invisible accepted report can still become active")
	store.flush()
	require.Contains(t, store.active, id)
	store.resolveErr = nil
	registry.pollHealth(context.Background())
	require.Contains(t, store.active, id, "accepted resolution is still queued")
	registry.pollHealth(context.Background())
	require.Contains(t, registry.healthOwners["owner"].owned, id)
	store.flush()
	require.Empty(t, store.active)
	registry.pollHealth(context.Background())
	require.Empty(t, registry.healthOwners["owner"].owned)
}

func TestHealthRestartAndSeededDiscriminator(t *testing.T) {
	registry, store, _, _ := newHealthTestRegistry(t)
	id := issues.RemoteHealthIssueID("Persisted Failure", "owner", "persisted-host")
	unregisteredID := issues.RemoteHealthIssueID("Other Failure", "unregistered", "other-host")
	store.active[id] = healthTestIssue("Persisted Failure")
	store.active[unregisteredID] = healthTestIssue("Other Failure")
	store.active["remote-health:v1:invalid"] = healthTestIssue("Invalid")
	registry.seedHealthOwners()
	require.Len(t, registry.GetHealthStatuses(), 2)
	client := addHealthTestAgent(t, registry, "owner", healthTestIssue("Persisted Failure"))
	registry.pollHealth(context.Background())
	require.Len(t, store.active, 3)
	require.Contains(t, store.active, id)
	store.discriminator = "late-daemonset"
	registry.pollHealth(context.Background())
	require.Len(t, store.active, 3, "late resource discovery must not replace a pinned identity")
	client.err = errors.New("outage after restart")
	registry.pollHealth(context.Background())
	require.Empty(t, store.resolutions)
	client.err = nil
	client.response.Issues = nil
	registry.pollHealth(context.Background())
	require.NotContains(t, store.active, id)
	require.Contains(t, store.active, unregisteredID)
	require.Contains(t, store.active, "remote-health:v1:invalid")
}

func TestHealthNewestRegistrationRetainsAuthorityAfterReap(t *testing.T) {
	registry, store, _, _ := newHealthTestRegistry(t)
	old := addHealthTestAgent(t, registry, "owner", healthTestIssue("Failure"))
	registry.pollHealth(context.Background())
	newest := addHealthTestAgent(t, registry, "owner", healthTestIssue("New Failure"))
	newest.err = errors.New("new process unavailable")
	registry.pollHealth(context.Background())
	require.Equal(t, int64(1), old.calls.Load(), "superseded sessions must never be polled")
	require.Empty(t, store.resolutions)
	registry.agentMapMu.Lock()
	registry.markHealthOwnerUnavailable(registry.agentMap[newest.session])
	delete(registry.agentMap, newest.session)
	registry.agentMapMu.Unlock()
	old.response.Issues = nil
	registry.pollHealth(context.Background())
	require.Equal(t, int64(1), old.calls.Load(), "reaping the newest session must not revive its predecessor")
	require.Len(t, store.active, 1)
	restarted := addHealthTestAgent(t, registry, "owner")
	registry.pollHealth(context.Background())
	require.Equal(t, int64(1), restarted.calls.Load())
	require.Empty(t, store.active, "a new session may resolve the owner's retained issues")
}

func TestHealthSupersededInflightResultIsDiscarded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		registry, store, _, _ := newHealthTestRegistry(t)
		old := addHealthTestAgent(t, registry, "owner", healthTestIssue("Failure"))
		registry.pollHealth(context.Background())
		release := make(chan struct{})
		old.call = func(context.Context) (*pb.GetHealthIssuesResponse, error) {
			<-release
			return &pb.GetHealthIssuesResponse{}, nil
		}
		done := make(chan struct{})
		go func() { registry.pollHealth(context.Background()); close(done) }()
		synctest.Wait()
		addHealthTestAgent(t, registry, "owner", healthTestIssue("Failure"))
		close(release)
		<-done
		require.Len(t, store.active, 1)
		require.Empty(t, store.resolutions)
		require.True(t, registry.GetHealthStatuses()[0].Stale)
	})
}

func TestHealthPollGateAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		registry, store, _, _ := newHealthTestRegistry(t)
		client := addHealthTestAgent(t, registry, "owner", healthTestIssue("Failure"))
		registry.pollHealth(context.Background())
		client.call = func(ctx context.Context) (*pb.GetHealthIssuesResponse, error) {
			<-ctx.Done()
			return &pb.GetHealthIssuesResponse{}, nil
		}
		now := time.Now()
		registry.pollHealthIfDue(now)
		synctest.Wait()
		registry.pollHealthIfDue(now.Add(2 * registry.healthPollInterval))
		require.Equal(t, int64(2), client.calls.Load(), "a running poll suppresses overlap")
		registry.cancel()
		synctest.Wait()
		require.Len(t, store.active, 1, "a successful response racing with cancellation must be discarded")
		require.Empty(t, store.resolutions)
		require.True(t, registry.healthPollMu.TryLock(), "shutdown must release the poll gate")
		registry.healthPollMu.Unlock()
		registry.pollHealthIfDue(now.Add(3 * registry.healthPollInterval))
		require.Equal(t, int64(2), client.calls.Load())
	})
}

func TestHealthPollTimeoutHoldsSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		registry, store, _, _ := newHealthTestRegistry(t)
		client := addHealthTestAgent(t, registry, "owner", healthTestIssue("Failure"))
		registry.pollHealth(context.Background())
		client.call = func(ctx context.Context) (*pb.GetHealthIssuesResponse, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		registry.pollHealth(context.Background())
		require.Len(t, store.active, 1)
		require.Empty(t, store.resolutions)
		require.True(t, registry.GetHealthStatuses()[0].Stale)
		require.Contains(t, registry.GetHealthStatuses()[0].FailureReason, "deadline exceeded")
	})
}

func TestHealthLifecyclePollsOnHeartbeatAndStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		registry, store, lifecycle, cfg := newHealthTestRegistry(t)
		cfg.SetInTest("remote_agent.registry.idle_timeout", time.Hour)
		registry.healthPollInterval = 3 * time.Second
		client := addHealthTestAgent(t, registry, "owner", healthTestIssue("Failure"))
		client.call = func(ctx context.Context) (*pb.GetHealthIssuesResponse, error) {
			if client.calls.Load() == 1 {
				return client.response, nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		require.NoError(t, lifecycle.Start(context.Background()))
		stop := sync.OnceFunc(func() { require.NoError(t, lifecycle.Stop(context.Background())) })
		t.Cleanup(stop)
		synctest.Wait()
		<-time.After(time.Second)
		synctest.Wait()
		require.Equal(t, int64(1), client.calls.Load())
		<-time.After(2 * time.Second)
		synctest.Wait()
		require.Equal(t, int64(1), client.calls.Load(), "heartbeat ticks before the interval must not poll")
		<-time.After(time.Second)
		synctest.Wait()
		require.Equal(t, int64(2), client.calls.Load())
		stop()
		require.Len(t, store.active, 1)
		require.Empty(t, store.resolutions)
	})
}

func TestHealthReaperKeepsCachedOwnership(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		registry, store, lifecycle, cfg := newHealthTestRegistry(t)
		cfg.SetInTest("remote_agent.registry.idle_timeout", time.Second)
		client := addHealthTestAgent(t, registry, "owner", healthTestIssue("Failure"))
		registry.pollHealth(context.Background())
		registry.agentMapMu.Lock()
		registry.agentMap[client.session].LastSeen = time.Now().Add(-time.Minute)
		registry.agentMapMu.Unlock()
		require.NoError(t, lifecycle.Start(context.Background()))
		stop := sync.OnceFunc(func() { require.NoError(t, lifecycle.Stop(context.Background())) })
		t.Cleanup(stop)
		synctest.Wait()
		<-time.After(time.Second)
		synctest.Wait()
		require.Empty(t, registry.GetRegisteredAgents())
		require.Len(t, store.active, 1)
		require.Empty(t, store.resolutions)
		status := registry.GetHealthStatuses()[0]
		require.True(t, status.Stale)
		require.Contains(t, status.FailureReason, "no longer registered")
		require.False(t, status.LastSuccess.IsZero())
		require.Len(t, registry.healthOwners["owner"].owned, 1)
		stop()
	})
}

func TestHealthOptionalDependenciesAndDisabledConfig(t *testing.T) {
	for _, missing := range []string{"store", "hostname", "health disabled", "registry disabled"} {
		t.Run(missing, func(t *testing.T) {
			registry, store, _, cfg := newHealthTestRegistry(t)
			client := addHealthTestAgent(t, registry, "owner", healthTestIssue("Failure"))
			switch missing {
			case "store":
				registry.healthStore = nil
			case "hostname":
				registry.hostname = nil
			case "health disabled":
				cfg.SetInTest("health_platform.enabled", false)
			case "registry disabled":
				cfg.SetInTest("remote_agent.registry.enabled", false)
			}
			registry.pollHealth(context.Background())
			registry.pollHealthIfDue(time.Now())
			require.Zero(t, client.calls.Load())
			require.Empty(t, store.active)
		})
	}
}

func TestHealthDiscriminatorResolutionDoesNotHoldRegistryLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		registry, store, _, _ := newHealthTestRegistry(t)
		client := addHealthTestAgent(t, registry, "owner", healthTestIssue("Failure"))
		release := make(chan struct{})
		store.discriminatorCall = func() { <-release }
		done := make(chan struct{})
		go func() { registry.pollHealth(registry.ctx); close(done) }()
		synctest.Wait()
		require.Len(t, registry.GetRegisteredAgents(), 1)
		require.Len(t, registry.GetHealthStatuses(), 1)
		require.True(t, registry.RefreshRemoteAgent(client.session))
		registry.cancel()
		close(release)
		<-done
		require.Zero(t, client.calls.Load(), "cancellation during identity lookup must prevent the RPC")
		require.Empty(t, store.active)
	})
}
