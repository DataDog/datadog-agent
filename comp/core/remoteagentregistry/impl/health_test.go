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
	"google.golang.org/protobuf/proto"

	remoteagentregistry "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/def"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/healthprovider"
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

func TestCollectHealth(t *testing.T) {
	provides, _, _, _, _ := buildComponent(t)
	registry := provides.Comp.(*remoteAgentRegistry)
	report := &healthprovider.HealthIssueReport{IssueName: "Test issue", Context: map[string]string{"key": "value"}, Tags: []string{"tag"}}
	client := addHealthTestAgent(t, registry, "test-agent", report)
	unsupported := addHealthTestAgent(t, registry, "unsupported-agent", report)
	registry.agentMap[unsupported.session].services = nil

	require.NotNil(t, provides.HealthProvider.Collect)
	results := provides.HealthProvider.Collect(context.Background())
	require.Len(t, results, 1)
	require.Equal(t, "test-agent", results[0].Owner)
	require.False(t, results[0].Failed)
	require.Len(t, results[0].Reports, 1)
	require.True(t, proto.Equal(report, results[0].Reports[0]))
	require.Zero(t, unsupported.calls.Load(), "only health providers are queried")

	results[0].Reports[0].Context["key"] = "changed"
	results[0].Reports[0].Tags[0] = "changed"
	results[0].Reports[0].IssueName = "changed"
	require.Equal(t, "value", report.Context["key"])
	require.Equal(t, []string{"tag"}, report.Tags)
	require.Equal(t, "Test issue", report.IssueName)
	client.response.Reports = nil
	results = registry.collectHealth(context.Background())
	require.Len(t, results, 1)
	require.Empty(t, results[0].Reports, "each query fetches current reports")
	require.EqualValues(t, 2, client.calls.Load())
}

func TestCollectHealthFailures(t *testing.T) {
	for _, scenario := range []string{"RPC unavailable", "invalid session", "missing session", "cancelled", "timeout"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				provides, _, cfg, _, _ := buildComponent(t)
				registry := provides.Comp.(*remoteAgentRegistry)
				cfg.SetInTest("remote_agent.registry.query_timeout", time.Second)
				client := addHealthTestAgent(t, registry, "test-agent", &healthprovider.HealthIssueReport{IssueName: "ignored on failure"})
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				switch scenario {
				case "RPC unavailable":
					client.err = errors.New("RPC unavailable")
				case "invalid session":
					client.session = "wrong-session"
				case "missing session":
					client.header = &metadata.MD{}
				case "cancelled", "timeout":
					client.call = func(ctx context.Context) (*healthprovider.GetHealthIssuesResponse, error) {
						if scenario == "cancelled" {
							cancel()
						}
						<-ctx.Done()
						return nil, ctx.Err()
					}
				}
				results := registry.collectHealth(ctx)
				require.Len(t, results, 1)
				require.True(t, results[0].Failed)
				require.Empty(t, results[0].Reports)
			})
		})
	}
}

func TestCollectHealthUnlocksBeforeRPC(t *testing.T) {
	provides, _, _, _, _ := buildComponent(t)
	registry := provides.Comp.(*remoteAgentRegistry)
	client := addHealthTestAgent(t, registry, "test-agent")
	client.call = func(context.Context) (*healthprovider.GetHealthIssuesResponse, error) {
		if registry.agentMapMu.TryLock() {
			registry.agentMapMu.Unlock()
		} else {
			t.Error("registry lock held during RPC")
		}
		return &healthprovider.GetHealthIssuesResponse{}, nil
	}
	results := registry.collectHealth(context.Background())
	require.Len(t, results, 1)
	require.False(t, results[0].Failed)
}

func TestCollectHealthFoldsSessionsByFlavor(t *testing.T) {
	provides, _, _, _, _ := buildComponent(t)
	registry := provides.Comp.(*remoteAgentRegistry)
	first := &healthprovider.HealthIssueReport{IssueName: "first"}
	second := &healthprovider.HealthIssueReport{IssueName: "second"}
	addHealthTestAgent(t, registry, "test-agent", first)
	addHealthTestAgent(t, registry, "test-agent", second)
	failed := addHealthTestAgent(t, registry, "test-agent", &healthprovider.HealthIssueReport{IssueName: "ignored"})
	failed.err = errors.New("RPC unavailable")
	addHealthTestAgent(t, registry, "other-agent")
	results := registry.collectHealth(context.Background())
	require.Len(t, results, 2)
	for _, snapshot := range results {
		if snapshot.Owner == "other-agent" {
			require.False(t, snapshot.Failed)
			require.Empty(t, snapshot.Reports)
			continue
		}
		require.Equal(t, "test-agent", snapshot.Owner)
		require.True(t, snapshot.Failed)
		require.Len(t, snapshot.Reports, 2)
		names := []string{snapshot.Reports[0].GetIssueName(), snapshot.Reports[1].GetIssueName()}
		require.ElementsMatch(t, []string{"first", "second"}, names)
	}
}

func TestCollectHealthDiscardsChangedRegistrations(t *testing.T) {
	for _, change := range []string{"unregistered", "different flavor"} {
		t.Run(change, func(t *testing.T) {
			provides, _, _, _, _ := buildComponent(t)
			registry := provides.Comp.(*remoteAgentRegistry)
			client := addHealthTestAgent(t, registry, "test-agent", &healthprovider.HealthIssueReport{IssueName: "stale"})
			client.call = func(context.Context) (*healthprovider.GetHealthIssuesResponse, error) {
				registry.agentMapMu.Lock()
				defer registry.agentMapMu.Unlock()
				if change == "unregistered" {
					delete(registry.agentMap, client.session)
				} else {
					registry.agentMap[client.session].RegisteredAgent.Flavor = "changed"
				}
				return client.response, nil
			}
			require.Empty(t, registry.collectHealth(context.Background()))
		})
	}
}
