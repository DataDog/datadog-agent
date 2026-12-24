// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package rcx509clientimpl

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	cfgcomp "github.com/DataDog/datadog-agent/comp/core/config"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	rcservice "github.com/DataDog/datadog-agent/comp/remote-config/rcservice/def"
	rcx509client "github.com/DataDog/datadog-agent/comp/remote-config/rcx509client/def"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	pbgo "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/version"
	remoteconfigv1 "github.com/DataDog/libdd-rc/ffi-hosts/go/rcproto/magic_tunnel/remote_config"
)

type fakeClient struct {
	started   chan struct{}
	stop      chan struct{}
	startOnce sync.Once
	stopOnce  sync.Once
	closeErr  error

	// closeBlock, if set, makes Close wait until it is closed.
	closeBlock chan struct{}
	// exitBlock, if set, keeps Start running after Close until it is closed.
	exitBlock chan struct{}
}

func newFakeClient() *fakeClient {
	return &fakeClient{
		started: make(chan struct{}),
		stop:    make(chan struct{}),
	}
}

func (c *fakeClient) Start() error {
	c.startOnce.Do(func() { close(c.started) })
	<-c.stop
	if c.exitBlock != nil {
		<-c.exitBlock
	}
	return nil
}

func (c *fakeClient) Close() error {
	if c.closeBlock != nil {
		<-c.closeBlock
	}
	c.stopOnce.Do(func() { close(c.stop) })
	return c.closeErr
}

// waitStarted waits for client's Start to be called.
func waitStarted(t *testing.T, client *fakeClient) {
	t.Helper()
	select {
	case <-client.started:
	case <-time.After(5 * time.Second):
		t.Fatal("client Start was not called")
	}
}

// fakeRCService reports a settable org status. Only GetOrgStatus is used by
// the x509 client.
type fakeRCService struct {
	rcservice.Component

	mu     sync.Mutex
	status *pbgo.OrgStatusResponse
}

func (s *fakeRCService) GetOrgStatus() *pbgo.OrgStatusResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *fakeRCService) setStatus(status *pbgo.OrgStatusResponse) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
}

var orgEnabled = &pbgo.OrgStatusResponse{Enabled: true, Authorized: true}

// newDependencies returns the component's dependencies, with a Remote Config
// service reporting the org as enabled and the API key as authorized.
func newDependencies(t *testing.T, overrides map[string]interface{}, factory rcx509client.ClientFactory) (Dependencies, *compdef.TestLifecycle) {
	t.Helper()
	lifecycle := compdef.NewTestLifecycle(t)
	return Dependencies{
		Lifecycle: lifecycle,
		Config:    cfgcomp.NewMockWithOverrides(t, overrides),
		Logger:    logmock.New(t),
		RCService: option.New[rcservice.Component](&fakeRCService{status: orgEnabled}),
		Factory:   factory,
	}, lifecycle
}

// rcServiceOf returns the fake Remote Config service in deps.
func rcServiceOf(deps Dependencies) *fakeRCService {
	svc, _ := deps.RCService.Get()
	return svc.(*fakeRCService)
}

// TestDisabledByDefault verifies the x509 client stays off with the default
// configuration, where Remote Config itself is enabled.
func TestDisabledByDefault(t *testing.T) {
	called := false
	deps, lifecycle := newDependencies(t, nil, func(rcx509client.ClientConfig) (rcx509client.Client, error) {
		called = true
		return newFakeClient(), nil
	})
	provided := New(deps)

	require.Equal(t, rcx509client.StateDisabled, provided.Comp.State())
	require.False(t, called)
	lifecycle.AssertHooksNumber(0)
}

func TestDisabledWhenRemoteConfigIsDisabled(t *testing.T) {
	called := false
	deps, lifecycle := newDependencies(t, map[string]interface{}{
		enabledSetting:                 true,
		"remote_configuration.enabled": false,
	}, func(rcx509client.ClientConfig) (rcx509client.Client, error) {
		called = true
		return newFakeClient(), nil
	})

	provided := New(deps)
	require.Equal(t, rcx509client.StateDisabled, provided.Comp.State())
	require.False(t, called)
	lifecycle.AssertHooksNumber(0)
}

func TestEnabledWithoutFactoryFailsClosed(t *testing.T) {
	deps, lifecycle := newDependencies(t, map[string]interface{}{enabledSetting: true}, nil)
	provided := New(deps)

	require.Equal(t, rcx509client.StateFailed, provided.Comp.State())
	lifecycle.AssertHooksNumber(0)
}

func TestClientConfigurationAndLifecycle(t *testing.T) {
	client := newFakeClient()
	var gotConfig rcx509client.ClientConfig
	deps, lifecycle := newDependencies(t, map[string]interface{}{
		enabledSetting:                           true,
		"api_key":                                "default-key",
		"remote_configuration.api_key":           "  override-key\n",
		debugPingEnabledSetting:                  true,
		"remote_configuration.rc_dd_url":         "https://config.example.test/base/path",
		"remote_configuration.enabled":           true,
		"remote_configuration.no_tls":            false,
		"remote_configuration.no_tls_validation": false,
	}, func(config rcx509client.ClientConfig) (rcx509client.Client, error) {
		gotConfig = config
		return client, nil
	})

	provided := New(deps)
	require.Equal(t, rcx509client.StateInitialized, provided.Comp.State())
	lifecycle.AssertHooksNumber(1)

	require.NoError(t, lifecycle.Start(context.Background()))
	waitStarted(t, client)
	require.Equal(t, rcx509client.StateRunning, provided.Comp.State())
	require.Equal(t, "wss://config.example.test/base/path/api/v2/ws", gotConfig.URL)
	require.Equal(t, flavor.GetHumanReadableFlavor(), gotConfig.AppName)
	require.Equal(t, version.AgentVersion, gotConfig.Version)
	require.Equal(t, "override-key", gotConfig.APIKey)
	require.NotNil(t, gotConfig.HTTPClient)
	require.IsType(t, &http.Transport{}, gotConfig.HTTPClient.Transport)
	require.True(t, gotConfig.DebugPingEnabled)

	require.NoError(t, lifecycle.Stop(context.Background()))
	require.Equal(t, rcx509client.StateStopped, provided.Comp.State())
}

func TestDebugPingHandler(t *testing.T) {
	payload, err := proto.Marshal(&remoteconfigv1.PingRequest{
		ConnectionId: "staging-connection",
		Reason:       "must not be logged",
		Payload:      []byte("must not be logged"),
	})
	require.NoError(t, err)

	responsePayload, err := NewDebugPingHandler(logmock.New(t))(context.Background(), 42, payload)
	require.NoError(t, err)

	var response remoteconfigv1.PingResponse
	require.NoError(t, proto.Unmarshal(responsePayload, &response))
	require.NotNil(t, response.Now)
	require.NoError(t, response.Now.CheckValid())
}

func TestDebugPingHandlerRejectsMalformedPayload(t *testing.T) {
	_, err := NewDebugPingHandler(logmock.New(t))(context.Background(), 42, []byte("not protobuf"))
	require.ErrorContains(t, err, "decode x509 debug ping request")
}

func TestPlaintextRequiresExistingRemoteConfigOptIn(t *testing.T) {
	called := false
	deps, lifecycle := newDependencies(t, map[string]interface{}{
		enabledSetting:                   true,
		"remote_configuration.rc_dd_url": "http://config.example.test/base",
	}, func(rcx509client.ClientConfig) (rcx509client.Client, error) {
		called = true
		return newFakeClient(), nil
	})

	provided := New(deps)
	require.Equal(t, rcx509client.StateFailed, provided.Comp.State())
	require.False(t, called)
	lifecycle.AssertHooksNumber(0)
}

func TestPlaintextUsesWebSocketWhenExplicitlyAllowed(t *testing.T) {
	deps, lifecycle := newDependencies(t, map[string]interface{}{
		enabledSetting:                   true,
		"remote_configuration.no_tls":    true,
		"remote_configuration.rc_dd_url": "http://config.example.test/base",
	}, func(rcx509client.ClientConfig) (rcx509client.Client, error) {
		return newFakeClient(), nil
	})

	provided := New(deps)
	require.Equal(t, rcx509client.StateInitialized, provided.Comp.State())
	require.Equal(t, "ws://config.example.test/base/api/v2/ws", provided.Comp.(*component).config.URL)
	lifecycle.AssertHooksNumber(1)
}

// TestFactoryFailureIsRetried verifies a client that fails to be created, or
// is nil, is retried on the next check instead of failing the component.
func TestFactoryFailureIsRetried(t *testing.T) {
	for _, tt := range []struct {
		name   string
		client rcx509client.Client
		err    error
	}{
		{name: "error", err: errors.New("factory failed")},
		{name: "nil client"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			deps, lifecycle := newDependencies(t, map[string]interface{}{enabledSetting: true}, func(rcx509client.ClientConfig) (rcx509client.Client, error) {
				calls++
				return tt.client, tt.err
			})
			comp := New(deps).Comp.(*component)
			lifecycle.AssertHooksNumber(1)

			comp.reconcile()
			comp.reconcile()
			require.Equal(t, 2, calls)
			require.Nil(t, comp.client)
			require.Equal(t, rcx509client.StateInitialized, comp.State())
		})
	}
}

func TestCloseFailureIsReported(t *testing.T) {
	client := newFakeClient()
	client.closeErr = errors.New("close failed")
	deps, lifecycle := newDependencies(t, map[string]interface{}{enabledSetting: true}, func(rcx509client.ClientConfig) (rcx509client.Client, error) {
		return client, nil
	})
	provided := New(deps)

	require.NoError(t, lifecycle.Start(context.Background()))
	waitStarted(t, client)
	require.ErrorContains(t, lifecycle.Stop(context.Background()), "close failed")
	require.Equal(t, rcx509client.StateFailed, provided.Comp.State())
}

func TestStopReturnsWhenContextDone(t *testing.T) {
	client := newFakeClient()
	client.closeBlock = make(chan struct{})
	deps, lifecycle := newDependencies(t, map[string]interface{}{enabledSetting: true}, func(rcx509client.ClientConfig) (rcx509client.Client, error) {
		return client, nil
	})
	provided := New(deps)
	require.NoError(t, lifecycle.Start(context.Background()))
	waitStarted(t, client)
	clientDone := provided.Comp.(*component).clientDone

	// Close blocks until closeBlock is closed, so Stop can only return through ctx.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, lifecycle.Stop(ctx), context.Canceled)
	require.Equal(t, rcx509client.StateStopping, provided.Comp.State())

	// Let the background shutdown finish before the test ends.
	close(client.closeBlock)
	<-clientDone
}

// TestDisabledWithoutRCService verifies the x509 client stays off when the
// Remote Config service isn't running, since it has no org status to follow.
func TestDisabledWithoutRCService(t *testing.T) {
	called := false
	deps, lifecycle := newDependencies(t, map[string]interface{}{enabledSetting: true}, func(rcx509client.ClientConfig) (rcx509client.Client, error) {
		called = true
		return newFakeClient(), nil
	})
	deps.RCService = option.None[rcservice.Component]()

	provided := New(deps)
	require.Equal(t, rcx509client.StateDisabled, provided.Comp.State())
	require.False(t, called)
	lifecycle.AssertHooksNumber(0)
}

// TestNoClientUnlessOrgAllows verifies no client is created until the org
// status is known, and only while the org is enabled and the key authorized.
func TestNoClientUnlessOrgAllows(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status *pbgo.OrgStatusResponse
	}{
		{name: "unknown", status: nil},
		{name: "org disabled", status: &pbgo.OrgStatusResponse{Enabled: false, Authorized: true}},
		{name: "key unauthorized", status: &pbgo.OrgStatusResponse{Enabled: true, Authorized: false}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			called := false
			deps, _ := newDependencies(t, map[string]interface{}{enabledSetting: true}, func(rcx509client.ClientConfig) (rcx509client.Client, error) {
				called = true
				return newFakeClient(), nil
			})
			rcServiceOf(deps).setStatus(tt.status)
			comp := New(deps).Comp.(*component)

			comp.reconcile()
			require.False(t, called)
			require.Equal(t, rcx509client.StateInitialized, comp.State())
		})
	}
}

// TestFollowsOrgStatus verifies the client is closed when the org status no
// longer allows it, and that a new client is created when it does again.
func TestFollowsOrgStatus(t *testing.T) {
	var clients []*fakeClient
	deps, _ := newDependencies(t, map[string]interface{}{enabledSetting: true}, func(rcx509client.ClientConfig) (rcx509client.Client, error) {
		client := newFakeClient()
		clients = append(clients, client)
		return client, nil
	})
	rcService := rcServiceOf(deps)
	comp := New(deps).Comp.(*component)

	comp.reconcile()
	require.Len(t, clients, 1)
	waitStarted(t, clients[0])
	require.Equal(t, rcx509client.StateRunning, comp.State())

	// Unchanged status: the running client is kept.
	comp.reconcile()
	require.Len(t, clients, 1)

	rcService.setStatus(&pbgo.OrgStatusResponse{Enabled: false, Authorized: true})
	comp.reconcile()
	require.Nil(t, comp.client)
	<-clients[0].stop // closed
	require.Equal(t, rcx509client.StateInitialized, comp.State())

	rcService.setStatus(orgEnabled)
	comp.reconcile()
	require.Len(t, clients, 2)
	waitStarted(t, clients[1])
	require.Equal(t, rcx509client.StateRunning, comp.State())

	// Clean up the running client.
	require.NoError(t, comp.closeClient(context.Background()))
}

// TestOldClientDoesNotFailItsReplacement verifies that a client still running
// after its close timed out doesn't change the state once a replacement runs.
func TestOldClientDoesNotFailItsReplacement(t *testing.T) {
	old := newFakeClient()
	old.exitBlock = make(chan struct{})
	replacement := newFakeClient()
	clients := []*fakeClient{old, replacement}
	deps, _ := newDependencies(t, map[string]interface{}{enabledSetting: true}, func(rcx509client.ClientConfig) (rcx509client.Client, error) {
		client := clients[0]
		clients = clients[1:]
		return client, nil
	})
	comp := New(deps).Comp.(*component)

	comp.reconcile()
	waitStarted(t, old)
	oldDone := comp.clientDone

	// The close times out while the old client keeps running.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, comp.closeClient(ctx), context.Canceled)

	// Remote Config is still enabled, so a replacement starts.
	comp.reconcile()
	waitStarted(t, replacement)
	require.Equal(t, rcx509client.StateRunning, comp.State())

	// The old client finally exits.
	close(old.exitBlock)
	<-oldDone
	require.Equal(t, rcx509client.StateRunning, comp.State())

	require.NoError(t, comp.closeClient(context.Background()))
}

// TestFollowsAPIKeyRotation verifies rotating api_key restarts the client with
// the new key, and that an overridden remote_configuration.api_key ignores
// api_key changes until the override itself rotates.
func TestFollowsAPIKeyRotation(t *testing.T) {
	type created struct {
		client *fakeClient
		apiKey string
	}
	createdCh := make(chan created, 4)
	deps, lifecycle := newDependencies(t, map[string]interface{}{
		enabledSetting: true,
		"api_key":      "initial-key",
	}, func(cfg rcx509client.ClientConfig) (rcx509client.Client, error) {
		c := newFakeClient()
		createdCh <- created{client: c, apiKey: cfg.APIKey}
		return c, nil
	})
	provided := New(deps)
	require.NoError(t, lifecycle.Start(context.Background()))

	first := <-createdCh
	waitStarted(t, first.client)
	require.Equal(t, "initial-key", first.apiKey)

	// Rotating api_key closes the old client and starts a new one with the rotated key.
	deps.Config.Set("api_key", "  rotated-key\n", model.SourceAgentRuntime)
	second := <-createdCh
	waitStarted(t, second.client)
	<-first.client.stop
	require.Equal(t, "rotated-key", second.apiKey)
	require.Equal(t, rcx509client.StateRunning, provided.Comp.State())

	// Setting remote_configuration.api_key overrides api_key and restarts the client.
	deps.Config.Set("remote_configuration.api_key", "rc-override-key", model.SourceAgentRuntime)
	third := <-createdCh
	waitStarted(t, third.client)
	<-second.client.stop
	require.Equal(t, "rc-override-key", third.apiKey)

	// Rotating api_key while remote_configuration.api_key is configured does not restart.
	deps.Config.Set("api_key", "ignored-key", model.SourceAgentRuntime)
	require.NoError(t, lifecycle.Stop(context.Background()))
	require.Empty(t, createdCh)
	require.Equal(t, rcx509client.StateStopped, provided.Comp.State())
}
