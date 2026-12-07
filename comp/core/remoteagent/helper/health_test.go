// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package helper

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/DataDog/agent-payload/v5/healthplatform"

	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pbcore "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	grpcutil "github.com/DataDog/datadog-agent/pkg/util/grpc"
)

func TestRegisterHealthPlatformProvider(t *testing.T) {
	cb := func(context.Context) ([]*healthplatform.Issue, error) { return nil, nil }

	t.Run("nil callback", func(t *testing.T) {
		server := &UnimplementedRemoteAgentServer{grpcServer: grpc.NewServer()}
		require.ErrorContains(t, server.RegisterHealthPlatformProvider(nil), "callback is required")
		assert.Empty(t, server.GetGRPCServer().GetServiceInfo())
		require.NoError(t, server.RegisterHealthPlatformProvider(cb))
	})

	t.Run("duplicate callback", func(t *testing.T) {
		server := &UnimplementedRemoteAgentServer{grpcServer: grpc.NewServer()}
		require.NoError(t, server.RegisterHealthPlatformProvider(cb))
		require.ErrorContains(t, server.RegisterHealthPlatformProvider(cb), "already registered")
		assert.Len(t, server.GetGRPCServer().GetServiceInfo(), 1)
	})

	t.Run("existing grpc service", func(t *testing.T) {
		server := &UnimplementedRemoteAgentServer{grpcServer: grpc.NewServer()}
		pbcore.RegisterHealthPlatformProviderServer(server.GetGRPCServer(), pbcore.UnimplementedHealthPlatformProviderServer{})
		require.ErrorContains(t, server.RegisterHealthPlatformProvider(cb), "already registered")
	})

	t.Run("after start", func(t *testing.T) {
		server := newHealthTestServer(t)
		server.Start()
		require.ErrorContains(t, server.RegisterHealthPlatformProvider(cb), "before Start")
		assert.NotContains(t, server.GetGRPCServer().GetServiceInfo(), pbcore.HealthPlatformProvider_ServiceDesc.ServiceName)
	})

	t.Run("concurrent start", func(t *testing.T) {
		server := newHealthTestServer(t)
		ready := make(chan struct{})
		started := make(chan struct{})
		registered := make(chan error, 1)
		go func() {
			<-ready
			server.Start()
			close(started)
		}()
		go func() {
			<-ready
			registered <- server.RegisterHealthPlatformProvider(cb)
		}()
		close(ready)
		err := <-registered
		<-started
		if err != nil {
			require.ErrorContains(t, err, "before Start")
			assert.NotContains(t, server.services, pbcore.HealthPlatformProvider_ServiceDesc.ServiceName)
		} else {
			assert.Contains(t, server.services, pbcore.HealthPlatformProvider_ServiceDesc.ServiceName)
		}
	})
}

func TestHealthPlatformProviderFullSnapshot(t *testing.T) {
	server := newHealthTestServer(t)
	expected := &pbcore.GetHealthIssuesResponse{Issues: []*healthplatform.Issue{fullHealthIssue(t), {Id: "second-issue"}}}
	var calls atomic.Int32
	require.NoError(t, server.RegisterHealthPlatformProvider(func(context.Context) ([]*healthplatform.Issue, error) {
		calls.Add(1)
		return proto.Clone(expected).(*pbcore.GetHealthIssuesResponse).Issues, nil
	}))
	server.Start()
	client := newHealthTestClient(t, server, server.ipcComp.GetAuthToken())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var header metadata.MD
	response, err := client.GetHealthIssues(ctx, &pbcore.GetHealthIssuesRequest{}, grpc.Header(&header))
	require.NoError(t, err)
	assert.True(t, proto.Equal(expected, response), "full health payload must survive the RPC: %v", response)
	assert.Equal(t, int32(1), calls.Load())
	assert.Equal(t, []string{"health-session"}, header.Get("session_id"))

	unauthorized := newHealthTestClient(t, server, "invalid-token")
	_, err = unauthorized.GetHealthIssues(ctx, &pbcore.GetHealthIssuesRequest{})
	assert.Equal(t, codes.Unauthenticated, status.Code(err))
	assert.Equal(t, int32(1), calls.Load(), "authentication must reject the request before invoking the callback")
}

func TestHealthPlatformProviderEmptySnapshot(t *testing.T) {
	for _, issues := range [][]*healthplatform.Issue{nil, {}} {
		server := newHealthTestServer(t)
		require.NoError(t, server.RegisterHealthPlatformProvider(func(context.Context) ([]*healthplatform.Issue, error) {
			return issues, nil
		}))
		server.Start()
		client := newHealthTestClient(t, server, server.ipcComp.GetAuthToken())
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		response, err := client.GetHealthIssues(ctx, &pbcore.GetHealthIssuesRequest{})
		cancel()
		require.NoError(t, err)
		require.NotNil(t, response)
		assert.Empty(t, response.Issues)
	}
}

func TestHealthPlatformProviderUnimplementedByDefault(t *testing.T) {
	server := newHealthTestServer(t)
	server.Start()
	client := newHealthTestClient(t, server, server.ipcComp.GetAuthToken())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := client.GetHealthIssues(ctx, &pbcore.GetHealthIssuesRequest{})
	assert.Equal(t, codes.Unimplemented, status.Code(err))
}

func TestHealthPlatformProviderErrors(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		code codes.Code
	}{
		{"plain error", errors.New("snapshot unavailable"), codes.Unknown},
		{"grpc status", status.Error(codes.Unavailable, "producer unavailable"), codes.Unavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			callback := func(context.Context) ([]*healthplatform.Issue, error) {
				return []*healthplatform.Issue{{Id: "partial-snapshot"}}, tt.err
			}
			adapter := &healthPlatformProviderServer{callback: callback}
			response, err := adapter.GetHealthIssues(t.Context(), &pbcore.GetHealthIssuesRequest{})
			require.ErrorIs(t, err, tt.err)
			assert.Nil(t, response)

			server := newHealthTestServer(t)
			require.NoError(t, server.RegisterHealthPlatformProvider(callback))
			server.Start()
			client := newHealthTestClient(t, server, server.ipcComp.GetAuthToken())
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			response, err = client.GetHealthIssues(ctx, &pbcore.GetHealthIssuesRequest{})
			assert.Equal(t, tt.code, status.Code(err))
			assert.Equal(t, status.Convert(tt.err).Message(), status.Convert(err).Message())
			assert.Nil(t, response)
		})
	}
}

func TestHealthPlatformProviderContext(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			entered := make(chan context.Context, 1)
			result := make(chan error, 1)
			adapter := &healthPlatformProviderServer{callback: func(ctx context.Context) ([]*healthplatform.Issue, error) {
				entered <- ctx
				<-ctx.Done()
				return nil, ctx.Err()
			}}
			go func() {
				_, err := adapter.GetHealthIssues(ctx, &pbcore.GetHealthIssuesRequest{})
				result <- err
			}()
			require.Same(t, ctx, <-entered)
			if deadline {
				require.ErrorIs(t, <-result, context.DeadlineExceeded)
			} else {
				cancel()
				require.ErrorIs(t, <-result, context.Canceled)
			}
		})
	}
}

func TestHealthPlatformProviderRPCCancellation(t *testing.T) {
	server := newHealthTestServer(t)
	entered := make(chan struct{})
	callbackResult := make(chan error, 1)
	require.NoError(t, server.RegisterHealthPlatformProvider(func(ctx context.Context) ([]*healthplatform.Issue, error) {
		close(entered)
		<-ctx.Done()
		callbackResult <- ctx.Err()
		return nil, ctx.Err()
	}))
	server.Start()
	client := newHealthTestClient(t, server, server.ipcComp.GetAuthToken())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := client.GetHealthIssues(ctx, &pbcore.GetHealthIssuesRequest{})
		result <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("health callback was not invoked")
	}
	cancel()
	assert.Equal(t, codes.Canceled, status.Code(<-result))
	callbackCtx, cancelCallback := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelCallback()
	select {
	case err := <-callbackResult:
		require.ErrorIs(t, err, context.Canceled)
	case <-callbackCtx.Done():
		t.Fatal("health callback did not observe cancellation")
	}
}

func TestHealthPlatformProviderConcurrentSnapshots(t *testing.T) {
	expected := fullHealthIssue(t)
	synctest.Test(t, func(t *testing.T) {
		const requests = 8
		entered := make(chan struct{}, requests)
		release := make(chan struct{})
		type result struct {
			response *pbcore.GetHealthIssuesResponse
			err      error
		}
		results := make(chan result, requests)
		adapter := &healthPlatformProviderServer{callback: func(context.Context) ([]*healthplatform.Issue, error) {
			entered <- struct{}{}
			<-release
			return []*healthplatform.Issue{proto.Clone(expected).(*healthplatform.Issue)}, nil
		}}
		for range requests {
			go func() {
				response, err := adapter.GetHealthIssues(t.Context(), &pbcore.GetHealthIssuesRequest{})
				results <- result{response, err}
			}()
		}
		for range requests {
			<-entered
		}
		close(release)
		for range requests {
			result := <-results
			require.NoError(t, result.err)
			require.Len(t, result.response.Issues, 1)
			issue := result.response.Issues[0]
			require.True(t, proto.Equal(expected, issue))
			issue.Tags[0] = "modified"
			issue.Remediation.Steps[0].Text = "modified"
			result.response.Issues[0] = nil
		}
	})
}

func newHealthTestServer(t *testing.T) *UnimplementedRemoteAgentServer {
	t.Helper()
	server, err := NewUnimplementedRemoteAgentServer(ipcmock.New(t), logmock.New(t), configmock.New(t), compdef.NewTestLifecycle(t), "test.invalid", "test-agent", "Test Agent")
	require.NoError(t, err)
	require.NoError(t, server.listener.Close())
	server.listener = bufconn.Listen(1 << 20)
	server.sessionID = "health-session"
	server.agentClient = &fakeRemoteAgentClient{
		registerFunc: func(context.Context, *pbcore.RegisterRemoteAgentRequest) (*pbcore.RegisterRemoteAgentResponse, error) {
			return &pbcore.RegisterRemoteAgentResponse{SessionId: "health-session", RecommendedRefreshIntervalSecs: 60}, nil
		},
		refreshFunc: func(ctx context.Context, _ *pbcore.RefreshRemoteAgentRequest) (*pbcore.RefreshRemoteAgentResponse, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-server.ctx.Done():
				return nil, server.ctx.Err()
			}
		},
	}
	t.Cleanup(func() {
		server.grpcServer.Stop()
		if server.started {
			server.stop()
		} else {
			_ = server.listener.Close()
		}
	})
	return server
}

func newHealthTestClient(t *testing.T, server *UnimplementedRemoteAgentServer, token string) pbcore.HealthPlatformProviderClient {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///localhost",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return server.listener.(*bufconn.Listener).DialContext(ctx)
		}),
		grpc.WithTransportCredentials(credentials.NewTLS(server.ipcComp.GetTLSClientConfig())),
		grpc.WithPerRPCCredentials(grpcutil.NewBearerTokenAuth(token)),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return pbcore.NewHealthPlatformProviderClient(conn)
}

func fullHealthIssue(t *testing.T) *healthplatform.Issue {
	t.Helper()
	extra, err := structpb.NewStruct(map[string]any{"endpoint": "localhost:8126", "retries": float64(3)})
	require.NoError(t, err)
	issue := &healthplatform.Issue{
		Id:          "apm-connectivity",
		IssueName:   "APM Connectivity",
		IssueType:   "apm_connectivity",
		Title:       "Intake unreachable",
		Description: "Trace intake did not respond",
		Category:    "connectivity",
		Location:    "trace-agent",
		Source:      "apm",
		Severity:    healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH,
		DetectedAt:  "2026-12-04T08:00:00Z",
		Extra:       extra,
		Tags:        []string{"env:test", "service:trace-agent"},
		Remediation: &healthplatform.Remediation{
			Summary: "Check intake connectivity",
			Steps:   []*healthplatform.RemediationStep{{Order: 1, Text: "Check the configured endpoint"}},
			Script: &healthplatform.Script{
				Language:        "bash",
				LanguageVersion: "5",
				Filename:        "check.sh",
				RequiresRoot:    true,
				Content:         "true",
			},
		},
		PersistedIssue: &healthplatform.PersistedIssue{
			FirstSeen: "2026-12-04T08:00:00Z",
			LastSeen:  "2026-12-04T08:01:00Z",
		},
	}
	issue.ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
	return issue
}
