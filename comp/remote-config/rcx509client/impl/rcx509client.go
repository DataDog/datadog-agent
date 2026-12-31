// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package rcx509clientimpl implements the Agent's Remote Config x509 client component.
package rcx509clientimpl

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	cfgcomp "github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/delegatedauth/common"
	delegatedauth "github.com/DataDog/datadog-agent/comp/core/delegatedauth/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	rcservice "github.com/DataDog/datadog-agent/comp/remote-config/rcservice/def"
	rcx509client "github.com/DataDog/datadog-agent/comp/remote-config/rcx509client/def"
	"github.com/DataDog/datadog-agent/pkg/config/remote/api"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	pbgo "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/version"
)

const (
	enabledSetting          = "remote_configuration.x509.enabled"
	debugPingEnabledSetting = "remote_configuration.x509.debug_ping_enabled"
	secretsEnabledSetting   = "remote_configuration.x509.secrets.enabled"
	secretProductsSetting   = "remote_configuration.x509.secrets.products"
	websocketPath           = "api/v2/ws"

	// orgStatusCheckInterval is how often the client checks the org status
	// cached by the Remote Config service. The service refreshes it every
	// remote_configuration.org_status_refresh_interval (1m by default), so a
	// change can take up to the sum of both to apply.
	orgStatusCheckInterval = time.Minute

	// closeTimeout bounds how long the client is waited on when the org status
	// turns it off; it keeps shutting down in the background after that.
	closeTimeout = 30 * time.Second
)

// Dependencies defines the dependencies for the x509 client component.
type Dependencies struct {
	compdef.In

	Lifecycle     compdef.Lifecycle
	Config        cfgcomp.Component
	Logger        log.Component
	RCService     option.Option[rcservice.Component]
	Factory       rcx509client.ClientFactory `optional:"true"`
	DelegatedAuth delegatedauth.Component
	// SecretsHandlers are the products' RC secrets delivery handlers.
	SecretsHandlers []rcx509client.SecretsHandler `group:"rcx509SecretsHandler"`
}

// Provides defines the output of the x509 client component.
type Provides struct {
	compdef.Out

	Comp rcx509client.Component
}

type component struct {
	mu    sync.RWMutex
	state rcx509client.State

	logger    log.Component
	factory   rcx509client.ClientFactory
	config    rcx509client.ClientConfig
	orgStatus func() *pbgo.OrgStatusResponse

	// client is the running client, if any. Only the supervisor goroutine
	// changes it (and stop, once the supervisor has exited), under mu, so each
	// client's goroutine can tell whether it is still the current client.
	client     rcx509client.Client
	clientDone chan struct{}

	stopSupervisor context.CancelFunc
	supervisorDone chan struct{}
}

// New constructs the x509 client component. It remains inert unless both the
// existing Remote Config service and the separate x509 feature flag are enabled.
// Once started, it only runs a client while the Remote Config service reports
// Remote Config as enabled for the organization and API key.
func New(deps Dependencies) Provides {
	comp := &component{state: rcx509client.StateDisabled, logger: deps.Logger}
	if !configutils.IsRemoteConfigEnabled(deps.Config) || !deps.Config.GetBool(enabledSetting) {
		return Provides{Comp: comp}
	}

	rcService, ok := deps.RCService.Get()
	if !ok {
		deps.Logger.Info("remote config x509 client disabled: the remote config service is not running")
		return Provides{Comp: comp}
	}

	if deps.Factory == nil {
		comp.state = rcx509client.StateFailed
		deps.Logger.Error("remote config x509 client is enabled but no client factory is available")
		return Provides{Comp: comp}
	}

	clientConfig, err := buildClientConfig(deps.Config)
	if err != nil {
		comp.state = rcx509client.StateFailed
		deps.Logger.Errorf("remote config x509 client configuration failed: %v", err)
		return Provides{Comp: comp}
	}

	if deps.Config.GetBool(secretsEnabledSetting) {
		clientConfig.PrepareSecretDelivery = newSecretPreparer(
			deps.Config.GetStringSlice(secretProductsSetting),
			workloadTokenFromDelegatedAuth(deps),
			placeholderKeys{},
			deps.Logger,
		).prepare
		for _, handler := range deps.SecretsHandlers {
			if handler.URI != "" && handler.Handle != nil {
				clientConfig.SecretsHandlers = append(clientConfig.SecretsHandlers, handler)
			}
		}
	}

	comp.factory = deps.Factory
	comp.config = clientConfig
	comp.orgStatus = rcService.GetOrgStatus
	comp.state = rcx509client.StateInitialized
	deps.Lifecycle.Append(compdef.Hook{
		OnStart: comp.start,
		OnStop:  comp.stop,
	})
	return Provides{Comp: comp}
}

// workloadTokenFromDelegatedAuth requests an rc_secrets workload token from the
// same delegated auth instance that authenticates Remote Config.
func workloadTokenFromDelegatedAuth(deps Dependencies) workloadTokenSource {
	instance := "api_key"
	if deps.Config.IsConfigured("remote_configuration.api_key") {
		instance = "remote_configuration.api_key"
	}
	return func(ctx context.Context) (string, error) {
		return deps.DelegatedAuth.GetWorkloadToken(ctx, instance, common.WorkloadTokenRequest{Grants: []string{"rc_secrets"}})
	}
}

func buildClientConfig(cfg cfgcomp.Component) (rcx509client.ClientConfig, error) {
	// TODO: the API key is read once here, so a rotated key only applies after
	// an Agent restart. The Remote Config service follows rotation through
	// cfg.OnUpdate; do the same once the client can be reconfigured.
	apiKey := cfg.GetString("api_key")
	if cfg.IsConfigured("remote_configuration.api_key") {
		apiKey = cfg.GetString("remote_configuration.api_key")
	}
	apiKey = configutils.SanitizeAPIKey(apiKey)

	baseRawURL := configutils.GetMainEndpoint(cfg, "https://config.", "remote_configuration.rc_dd_url")
	baseURL, err := url.Parse(baseRawURL)
	if err != nil {
		return rcx509client.ClientConfig{}, fmt.Errorf("unable to parse Remote Config URL: %w", err)
	}

	// Reuse the existing RC helper so the x509 WebSocket observes the same
	// proxy, dial, TLS, and plaintext safeguards as the polling client.
	rcHTTPClient, err := api.NewHTTPClient(api.Auth{}, cfg, baseURL)
	if err != nil {
		return rcx509client.ClientConfig{}, err
	}
	transport, err := rcHTTPClient.Transport()
	if err != nil {
		return rcx509client.ClientConfig{}, err
	}

	websocketURL := baseURL.JoinPath(websocketPath)
	switch websocketURL.Scheme {
	case "https":
		websocketURL.Scheme = "wss"
	case "http":
		websocketURL.Scheme = "ws"
	default:
		return rcx509client.ClientConfig{}, fmt.Errorf("unsupported Remote Config URL scheme %q", websocketURL.Scheme)
	}

	return rcx509client.ClientConfig{
		URL:              websocketURL.String(),
		AppName:          flavor.GetHumanReadableFlavor(),
		Version:          version.AgentVersion,
		APIKey:           apiKey,
		HTTPClient:       &http.Client{Transport: transport},
		DebugPingEnabled: cfg.GetBool(debugPingEnabledSetting),
	}, nil
}

func (c *component) State() rcx509client.State {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.state
}

func (c *component) setState(state rcx509client.State) {
	c.mu.Lock()
	c.state = state
	c.mu.Unlock()
}

// setStateUnlessStopping sets state unless stop has begun, so the supervisor
// never overwrites Stopping or Stopped. It reports whether state was set.
func (c *component) setStateUnlessStopping(state rcx509client.State) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == rcx509client.StateStopping || c.state == rcx509client.StateStopped {
		return false
	}
	c.state = state
	return true
}

func (c *component) start(_ context.Context) error {
	ctx, cancel := context.WithCancel(context.Background())
	c.stopSupervisor = cancel
	c.supervisorDone = make(chan struct{})
	go c.supervise(ctx)
	c.logger.Info("remote config x509 client started; it connects while remote config is enabled for this organization and API key")
	return nil
}

// supervise follows the org status until ctx is done, starting and closing
// the client as it changes.
func (c *component) supervise(ctx context.Context) {
	defer close(c.supervisorDone)
	ticker := time.NewTicker(orgStatusCheckInterval)
	defer ticker.Stop()
	for {
		c.reconcile()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// reconcile starts a client if the org status allows one and none is running,
// and closes the running client if it no longer does. The org status is
// unknown (nil) until the Remote Config service's first successful poll.
func (c *component) reconcile() {
	status := c.orgStatus()
	allowed := status != nil && status.Enabled && status.Authorized

	switch {
	case allowed && c.client == nil:
		c.startClient()
	case !allowed && c.client != nil:
		c.logger.Info("remote config x509 client stopping: remote config is not enabled for this organization or API key")
		c.setStateUnlessStopping(rcx509client.StateInitialized)
		ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		if err := c.closeClient(ctx); err != nil {
			c.logger.Warnf("remote config x509 client did not close cleanly: %v", err)
		}
	}
}

// startClient creates a new client and runs it until it stops. A client can
// only be started once, so each (re)start creates a new one.
func (c *component) startClient() {
	client, err := c.factory(c.config)
	if err != nil {
		c.logger.Errorf("remote config x509 client initialization failed: %v", err)
		return
	}
	if client == nil {
		c.logger.Error("remote config x509 client factory returned a nil client")
		return
	}

	if !c.setStateUnlessStopping(rcx509client.StateRunning) {
		_ = client.Close()
		return
	}
	done := make(chan struct{})
	c.mu.Lock()
	c.client, c.clientDone = client, done
	c.mu.Unlock()
	c.logger.Info("remote config x509 client connecting")

	go func() {
		defer close(done)
		err := client.Start()

		c.mu.Lock()
		defer c.mu.Unlock()
		// The client was closed on purpose (by stop, or because the org status
		// turned it off), possibly after a replacement started; only the
		// current client may report a failure.
		if c.clientDone != done || c.state != rcx509client.StateRunning {
			return
		}
		c.state = rcx509client.StateFailed
		if err != nil {
			c.logger.Errorf("remote config x509 client stopped unexpectedly: %v", err)
		} else {
			c.logger.Error("remote config x509 client stopped unexpectedly")
		}
	}()
}

// closeClient closes the running client and waits for it to stop, until ctx
// is done. Close has no deadline, so after that the client keeps shutting
// down in the background. Pass ctx to Close instead once libdd-rc ships
// Close(ctx) (DataDog/libdd-rc#351).
func (c *component) closeClient(ctx context.Context) error {
	client, clientDone := c.client, c.clientDone
	c.mu.Lock()
	c.client, c.clientDone = nil, nil
	c.mu.Unlock()

	done := make(chan error, 1)
	go func() {
		err := client.Close()
		<-clientDone
		done <- err
	}()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *component) stop(ctx context.Context) error {
	c.setState(rcx509client.StateStopping)

	// Close the client once the supervisor has exited, in the background so
	// that stop can give up waiting when ctx is done.
	c.stopSupervisor()
	done := make(chan error, 1)
	go func() {
		<-c.supervisorDone
		if c.client == nil {
			done <- nil
			return
		}
		done <- c.closeClient(context.Background())
	}()

	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		c.logger.Warnf("remote config x509 client did not stop in time, finishing in the background: %v", ctx.Err())
		return ctx.Err()
	}
	if err != nil {
		c.setState(rcx509client.StateFailed)
		c.logger.Errorf("unable to stop remote config x509 client: %v", err)
		return err
	}
	c.setState(rcx509client.StateStopped)
	c.logger.Info("remote config x509 client stopped")
	return nil
}
