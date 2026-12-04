// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

// Package configstreamconsumerimpl implements the configstreamconsumer component.
//
// When enabled, NewComponent dials core, registers with the RAR, fetches the initial
// snapshot, and seeds the global config builder before any other component reads config.
// A background session loop keeps the RAR session alive and re-registers when it is lost.
// Global-builder writes are delegated to pkg/configstreambootstrap because the
// pkgconfigusage depguard blocks pkg/config/setup imports from comp/.
package configstreamconsumerimpl

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v7"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	configstreamconsumer "github.com/DataDog/datadog-agent/comp/core/configstreamconsumer/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	"github.com/DataDog/datadog-agent/comp/core/remoteagent/helper"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/pkg/api/security/cert"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/configstreambootstrap"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/installinfo"
	pkglog "github.com/DataDog/datadog-agent/pkg/util/log"
)

// queryTimeout caps RegisterRemoteAgent and stream open; stream Recv uses ctx.
const queryTimeout = 30 * time.Second

// defaultRefreshInterval is the fallback when RAR reports no interval. The consumer seeds the
// config, so it has no config component to read the schema default from.
const defaultRefreshInterval = 10 * time.Second

// noSessionPollInterval is how often streamLoop re-checks for a session being re-minted.
const noSessionPollInterval = time.Second

// seqIDUnset marks "nothing applied on this stream yet" so sequence ID 0 is still accepted.
const seqIDUnset = -1

// ipcTimeout bounds the wait for the core agent to write the IPC auth token and certificate, and
// ipcPollInterval is how often that wait retries.
const (
	ipcTimeout      = 60 * time.Second
	ipcPollInterval = 2 * time.Second
)

// shadowIPCTimeout bounds each round of the shadow consumer's IPC certificate wait, so it logs once a day.
const shadowIPCTimeout = 24 * time.Hour

// Requires defines the dependencies for the configstreamconsumer component
type Requires struct {
	compdef.In

	Lifecycle compdef.Lifecycle
	Telemetry telemetry.Component
	Params    configstreamconsumer.Params
}

// Provides defines the output of the configstreamconsumer component
type Provides struct {
	compdef.Out

	Comp configstreamconsumer.Component
}

// consumer implements the configstreamconsumer.Component interface
type consumer struct {
	log       log.Component
	telemetry telemetry.Component
	params    configstreamconsumer.Params

	addr      string
	vsockAddr string
	clientTLS *tls.Config

	// sessionID identifies this consumer's registration with the Remote Agent Registry. It is
	// re-minted whenever RAR drops the session, so every access takes sessionMu.
	sessionID       string
	refreshInterval time.Duration
	sessionMu       sync.RWMutex
	// sessionKick replaces an invalidated session now rather than at the next refresh tick.
	sessionKick chan struct{}

	conn       *grpc.ClientConn
	client     pb.AgentSecureClient
	stream     pb.AgentSecure_StreamConfigEventsClient
	streamLock sync.Mutex

	lastSeqID atomic.Int32

	// Layers this stream has written, keyed by setting. Touched only from the stream goroutine.
	streamedLayers map[string]map[pkgconfigmodel.Source]struct{}
	// Keys that applyOverrides has overridden. Only used by the stream goroutine.
	appliedOverrides map[string]struct{}
	// Settings changed after startup, with the value this process started on. Only used by the stream goroutine.
	restartPending map[string]any
	// The value each setting a post-startup change touched had at startup. Only used by the stream goroutine.
	startupValues map[string]any
	// started is set once every component has been constructed and has read its startup settings.
	started atomic.Bool

	// shadow compares the stream with the local config instead of applying it.
	shadow bool
	// sharedSession, when set, supplies the remoteagent component's RAR session, used instead of registering one.
	sharedSession func() (string, bool)
	// The core Agent's settings as last streamed, in shadow mode. Only used by the stream goroutine.
	shadowStreamed map[string]streamedSetting
	// The mismatches already warned about and in the gauge, so each is reported once and its series
	// removed once it resolves. Only used by the stream goroutine.
	reportedShadowDiffs map[string]shadowDiff
	// The settings of Params.LocalConfigFiles, as YAML trees, read when shadow mode starts.
	localFileSettings []map[string]any

	ready     atomic.Bool
	readyCh   chan struct{}
	readyOnce sync.Once

	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	startTime time.Time

	timeToFirstSnapshot   telemetry.Gauge
	streamReconnectCount  telemetry.Counter
	lastSeqIDMetric       telemetry.Gauge
	droppedStaleUpdates   telemetry.Counter
	sessionRegistrations  telemetry.Counter
	sessionRefreshFailure telemetry.Counter
	ignoredEnvVars        telemetry.Gauge
	restartRequired       telemetry.Gauge
	shadowDiffMetric      telemetry.Gauge

	installMethodOnce sync.Once
	installMethodTag  string
}

func (c *consumer) IsActive() bool { return !c.shadow && c.ready.Load() }

// warnf logs at warning level, or at debug level in shadow mode, which nothing depends on.
func (c *consumer) warnf(format string, params ...interface{}) {
	if c.shadow {
		c.log.Debugf(format, params...)
		return
	}
	c.log.Warnf(format, params...)
}

// noopConsumer is returned when configstream is disabled.
type noopConsumer struct{}

func (noopConsumer) IsActive() bool { return false }

// loadIPCCert reads the IPC client certificate, retrying until timeout.
// A remote agent must never mint it itself, so when the core agent has not written
// it yet — routine when both start together in a container — the only option is to wait.
// Failing immediately exits before FX startup completes, which restarts the container.
func loadIPCCert(ctx context.Context, certPath string, timeout, interval time.Duration, logger log.Component) (*tls.Config, error) {
	deadline := time.Now().Add(timeout)
	waiting := false

	for {
		clientTLS, err := cert.LoadClientTLSConfigFromPath(certPath)
		if err == nil {
			if waiting {
				logger.Infof("configstreamconsumer: IPC certificate is now available")
			}
			return clientTLS, nil
		}

		if time.Now().After(deadline) {
			return nil, fmt.Errorf("load IPC certificate: gave up after %v: %w", timeout, err)
		}
		if !waiting {
			logger.Infof("configstreamconsumer: waiting up to %v for the core agent to write the IPC certificate (%v)", timeout, err)
			waiting = true
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
	}
}

// waitForIPCCert retries loadIPCCert in rounds of roundTimeout until ctx is done.
func waitForIPCCert(ctx context.Context, certPath string, roundTimeout time.Duration, logger log.Component) (*tls.Config, error) {
	for {
		clientTLS, err := loadIPCCert(ctx, certPath, roundTimeout, ipcPollInterval, logger)
		if err == nil || ctx.Err() != nil {
			return clientTLS, err
		}
		logger.Debugf("configstreamconsumer: still no IPC certificate, retrying: %v", err)
	}
}

// NewComponent blocks until the first snapshot lands (or ReadyTimeout) when configstream is enabled.
// Otherwise it returns a shadow consumer, or a no-op when shadow mode is disabled too.
func NewComponent(reqs Requires) (Provides, error) {
	if reqs.Params.ClientName == "" {
		return Provides{}, errors.New("configstreamconsumer: ClientName is required")
	}

	enabled, shadow := consumerModes(reqs.Params.CLIConfigPath)
	if !enabled {
		if !shadow {
			return Provides{Comp: noopConsumer{}}, nil
		}
		return newShadowConsumer(reqs), nil
	}

	bs := readSettings(reqs.Params.CLIConfigPath)
	if !bs.RARRegistryEnabled {
		return Provides{}, fmt.Errorf("configstream consumer requires remote_agent.registry.enabled=true; refusing to start %s without RAR", reqs.Params.ClientName)
	}

	configstreambootstrap.SeedGlobalBuilder(bs, resolvedConfigFile(reqs.Params.CLIConfigPath))

	// pkglog.NewWrapper avoids the config → configstreamconsumer → log → config FX cycle
	// in system-probe's binary (log.Component depends on config).
	logger := pkglog.NewWrapper(2)

	clientTLS, err := loadIPCCert(
		context.Background(),
		configstreambootstrap.IPCCertFilepath(),
		ipcTimeout, ipcPollInterval, logger,
	)
	if err != nil {
		return Provides{}, err
	}

	// Must drop before snapshot apply, otherwise streamed SourceEnvVar values get wiped too.
	configstreambootstrap.DisableLocalEnvLayer(reqs.Params.ClientName)

	c := &consumer{
		log:       logger,
		telemetry: reqs.Telemetry,
		params:    reqs.Params,
		addr:      net.JoinHostPort(bs.CmdHost, strconv.Itoa(bs.CmdPort)),
		vsockAddr: bs.VSockAddr,
		clientTLS: clientTLS,
		readyCh:   make(chan struct{}),

		sessionKick:    make(chan struct{}, 1),
		streamedLayers: make(map[string]map[pkgconfigmodel.Source]struct{}),
	}
	c.initMetrics()

	if err := c.start(context.Background()); err != nil {
		return Provides{}, err
	}

	reqs.Lifecycle.Append(compdef.Hook{
		OnStart: func(context.Context) error { c.started.Store(true); return nil },
		OnStop:  c.stop,
	})
	return Provides{Comp: c}, nil
}

func (c *consumer) start(_ context.Context) error {
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.startTime = time.Now()

	if err := c.registerWithBackoff(); err != nil {
		return err
	}

	c.wg.Add(2)
	go c.sessionLoop()
	go c.streamLoop()

	timeout := c.params.ReadyTimeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c.log.Infof("configstreamconsumer[%s]: waiting for initial configuration (timeout: %v)...", c.params.ClientName, timeout)
	if err := c.waitReady(ctx); err != nil {
		c.cancel()
		c.wg.Wait()
		return fmt.Errorf("waiting for initial config snapshot: %w", err)
	}
	c.log.Infof("configstreamconsumer[%s]: initial configuration received.", c.params.ClientName)
	return nil
}

// processSessionID supplies the RAR session of this process's remoteagent component.
var processSessionID = helper.ProcessSessionID

// newShadowConsumer returns a consumer that only compares the stream with the local config.
func newShadowConsumer(reqs Requires) Provides {
	c := &consumer{
		log:            pkglog.NewWrapper(2),
		telemetry:      reqs.Telemetry,
		params:         reqs.Params,
		shadow:         true,
		sharedSession:  processSessionID,
		readyCh:        make(chan struct{}),
		sessionKick:    make(chan struct{}, 1),
		streamedLayers: make(map[string]map[pkgconfigmodel.Source]struct{}),
	}
	c.initMetrics()
	reqs.Lifecycle.Append(compdef.Hook{OnStart: c.startShadow, OnStop: c.stop})
	return Provides{Comp: c}
}

// startShadow subscribes in the background once the local config is loaded, without blocking startup.
func (c *consumer) startShadow(_ context.Context) error {
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.startTime = time.Now()
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.runShadow()
	}()
	return nil
}

func (c *consumer) runShadow() {
	bs := configstreambootstrap.ReadBaseSettings()
	if !bs.RARRegistryEnabled {
		c.log.Debugf("configstreamconsumer[%s]: remote_agent.registry.enabled is false, not comparing with the core Agent's config", c.params.ClientName)
		return
	}
	// Reusing the remoteagent component's session keeps this agent to a single RAR entry.
	if _, ok := c.sharedSession(); !ok {
		c.log.Debugf("configstreamconsumer[%s]: no remote agent registration to share, not comparing with the core Agent's config", c.params.ClientName)
		return
	}
	c.addr = net.JoinHostPort(bs.CmdHost, strconv.Itoa(bs.CmdPort))
	c.vsockAddr = bs.VSockAddr

	clientTLS, err := waitForIPCCert(c.ctx, configstreambootstrap.IPCCertFilepath(), shadowIPCTimeout, c.log)
	if err != nil {
		return
	}
	c.clientTLS = clientTLS
	c.localFileSettings = readLocalConfigFiles(c.params.LocalConfigFiles, c.log)

	c.log.Infof("configstreamconsumer[%s]: comparing the local config with the core Agent's (shadow mode)", c.params.ClientName)
	c.wg.Add(1)
	go c.streamLoop()
}

// session returns the current RAR session ID, or "" while re-registration is pending.
func (c *consumer) session() string {
	if c.sharedSession != nil {
		sessionID, _ := c.sharedSession()
		return sessionID
	}
	c.sessionMu.RLock()
	defer c.sessionMu.RUnlock()
	return c.sessionID
}

func (c *consumer) setSession(sessionID string, refreshInterval time.Duration) {
	c.sessionMu.Lock()
	c.sessionID = sessionID
	c.refreshInterval = refreshInterval
	c.sessionMu.Unlock()
}

// invalidateSession makes sessionLoop mint a new session on its next tick.
func (c *consumer) invalidateSession(reason string) {
	c.sessionMu.Lock()
	dropped := c.sessionID != ""
	if dropped {
		c.warnf("configstreamconsumer[%s]: dropping session %s: %s", c.params.ClientName, c.sessionID, reason)
		c.sessionID = ""
	}
	c.sessionMu.Unlock()

	if dropped {
		// The open stream still carries the dead session_id and the server refreshes it for
		// as long as it holds the stream, so leaving it up would keep a second registration
		// alive alongside the replacement. Drop it and let streamLoop redial.
		c.resetStream()
		select {
		case c.sessionKick <- struct{}{}:
		default:
		}
	}
}

// resetStream tears down the active stream so streamLoop reconnects with a fresh session.
func (c *consumer) resetStream() {
	c.streamLock.Lock()
	defer c.streamLock.Unlock()
	if c.stream != nil {
		_ = c.stream.CloseSend()
		c.stream = nil
	}
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
}

// sessionRejected distinguishes RAR authoritatively refusing the session from a transport
// hiccup, which says nothing about whether the session is still registered.
func sessionRejected(err error) bool {
	st, ok := status.FromError(err)
	if !ok {
		return false
	}
	switch st.Code() {
	case codes.NotFound, codes.PermissionDenied, codes.Unauthenticated:
		return true
	}
	return false
}

func (c *consumer) currentRefreshInterval() time.Duration {
	c.sessionMu.RLock()
	defer c.sessionMu.RUnlock()
	if c.refreshInterval <= 0 {
		return defaultRefreshInterval
	}
	return c.refreshInterval
}

func newRegistrationBackoff() *backoff.ExponentialBackOff {
	bo := backoff.NewExponentialBackOff()
	bo.InitialInterval = 500 * time.Millisecond
	bo.MaxInterval = time.Minute
	bo.Reset()
	return bo
}

// registerOnce mints a new session over a short-lived connection.
func (c *consumer) registerOnce() error {
	client, conn, err := helper.NewAgentSecureClient(c.addr, c.clientTLS, c.vsockAddr, c.log)
	if err != nil {
		return err
	}
	defer conn.Close()

	sessionID, refreshInterval, err := helper.RegisterRemoteAgent(c.ctx, client, helper.RegistrationRequest{
		Flavor: flavor.GetFlavor(),
		// Suffixed so this shows up as a distinct entry from the remoteagent component's own
		// registration in `agent status` instead of looking like a duplicate registration.
		DisplayName: c.params.ClientName + " (configstreamconsumer)",
		// Sentinel URI: the consumer registers no services, so core never dials back.
		APIEndpointURI: "https://configstream-consumer/" + c.params.ClientName,
	}, queryTimeout, defaultRefreshInterval, c.log)
	if err != nil {
		return err
	}
	c.setSession(sessionID, refreshInterval)
	c.sessionRegistrations.Inc()
	return nil
}

// registerWithBackoff retries forever until ctx is canceled, with no fallback.
func (c *consumer) registerWithBackoff() error {
	bo := newRegistrationBackoff()
	for attempt := 1; ; attempt++ {
		err := c.registerOnce()
		if err == nil {
			return nil
		}
		if c.ctx.Err() != nil {
			return c.ctx.Err()
		}
		// NextBackOff never returns backoff.Stop when MaxElapsedTime is 0 (the default).
		next := bo.NextBackOff()
		c.warnf("configstreamconsumer[%s]: register attempt %d failed (%v); retrying in %s", c.params.ClientName, attempt, err, next)
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		case <-time.After(next):
		}
	}
}

// sessionLoop keeps the RAR session alive. An open config stream does not count as activity,
// so without a periodic refresh the reaper evicts the session and every later reconnect is
// rejected with PermissionDenied. Falls back to re-registering once the session is gone.
func (c *consumer) sessionLoop() {
	defer c.wg.Done()

	var (
		client pb.AgentSecureClient
		conn   *grpc.ClientConn
	)
	defer func() {
		if conn != nil {
			_ = conn.Close()
		}
	}()
	dropConn := func() {
		if conn != nil {
			_ = conn.Close()
		}
		client, conn = nil, nil
	}

	bo := newRegistrationBackoff()
	ticker := time.NewTicker(c.currentRefreshInterval())
	defer ticker.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
		case <-c.sessionKick:
		}

		if c.session() == "" {
			if err := c.registerOnce(); err != nil {
				next := bo.NextBackOff()
				c.warnf("configstreamconsumer[%s]: re-registration failed (%v); retrying in %s", c.params.ClientName, err, next)
				ticker.Reset(next)
				continue
			}
			c.log.Infof("configstreamconsumer[%s]: re-registered with RAR (session_id=%s)", c.params.ClientName, c.session())
			bo.Reset()
			ticker.Reset(c.currentRefreshInterval())
			continue
		}

		if client == nil {
			var err error
			if client, conn, err = helper.NewAgentSecureClient(c.addr, c.clientTLS, c.vsockAddr, c.log); err != nil {
				client, conn = nil, nil
				next := bo.NextBackOff()
				c.warnf("configstreamconsumer[%s]: failed to connect for session refresh (%v); retrying in %s", c.params.ClientName, err, next)
				ticker.Reset(next)
				continue
			}
		}

		if err := c.refreshSession(client); err != nil {
			c.sessionRefreshFailure.Inc()
			// The connection may itself be the problem, so redial on the next tick.
			dropConn()
			if sessionRejected(err) {
				c.invalidateSession(fmt.Sprintf("refresh rejected: %v", err))
			} else {
				c.warnf("configstreamconsumer[%s]: session refresh failed (%v); retrying", c.params.ClientName, err)
			}
			ticker.Reset(bo.NextBackOff())
			continue
		}
		bo.Reset()
		ticker.Reset(c.currentRefreshInterval())
	}
}

func (c *consumer) refreshSession(client pb.AgentSecureClient) error {
	ctx, cancel := context.WithTimeout(c.ctx, queryTimeout)
	defer cancel()
	_, err := client.RefreshRemoteAgent(ctx, &pb.RefreshRemoteAgentRequest{SessionId: c.session()})
	return err
}

func (c *consumer) stop(_ context.Context) error {
	if c.cancel == nil {
		return nil
	}
	c.cancel()
	c.streamLock.Lock()
	if c.stream != nil {
		_ = c.stream.CloseSend()
	}
	if c.conn != nil {
		_ = c.conn.Close()
	}
	c.streamLock.Unlock()
	c.wg.Wait()
	return nil
}

func (c *consumer) waitReady(ctx context.Context) error {
	select {
	case <-c.readyCh:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("timed out waiting for config snapshot: %w", ctx.Err())
	}
}

func (c *consumer) streamLoop() {
	defer c.wg.Done()

	for {
		select {
		case <-c.ctx.Done():
			return
		default:
		}

		// sessionLoop is re-registering; dialing now would only earn another rejection.
		if c.session() == "" {
			select {
			case <-c.ctx.Done():
				return
			case <-time.After(noSessionPollInterval):
			}
			continue
		}

		if err := c.connectAndStream(); err != nil {
			if err == context.Canceled || c.ctx.Err() != nil {
				return
			}
			// A rejected session_id stays rejected until a new one is minted.
			if sessionRejected(err) {
				c.invalidateSession(err.Error())
			}
			c.warnf("Config stream error: %v, reconnecting...", err)
			c.streamReconnectCount.Inc()

			select {
			case <-c.ctx.Done():
				return
			case <-time.After(5 * time.Second):
				continue
			}
		}
	}
}

func (c *consumer) connectAndStream() error {
	client, conn, err := helper.NewAgentSecureClient(c.addr, c.clientTLS, c.vsockAddr, c.log)
	if err != nil {
		return fmt.Errorf("failed to connect to core agent: %w", err)
	}
	defer conn.Close()

	c.streamLock.Lock()
	c.conn = conn
	c.client = client
	c.streamLock.Unlock()

	md := metadata.New(map[string]string{"session_id": c.session()})
	ctxWithMetadata := metadata.NewOutgoingContext(c.ctx, md)

	// Sequence IDs are per core-agent process, so they carry no meaning across a reconnect.
	// The leading snapshot of a new subscription is authoritative whatever its sequence ID.
	c.lastSeqID.Store(seqIDUnset)

	stream, err := c.client.StreamConfigEvents(ctxWithMetadata, &pb.ConfigStreamRequest{Name: c.params.ClientName})
	if err != nil {
		return fmt.Errorf("failed to start config stream: %w", err)
	}

	c.streamLock.Lock()
	c.stream = stream
	c.streamLock.Unlock()

	c.log.Infof("configstreamconsumer[%s]: stream established", c.params.ClientName)

	for {
		event, err := stream.Recv()
		if err != nil {
			if err == io.EOF {
				c.log.Info("Config stream closed by server")
				return nil
			}
			return fmt.Errorf("stream receive error: %w", err)
		}

		if err := c.handleConfigEvent(event); err != nil {
			return fmt.Errorf("config event error: %w", err)
		}
	}
}

func (c *consumer) handleConfigEvent(event *pb.ConfigEvent) error {
	if c.shadow {
		return c.handleShadowEvent(event)
	}
	switch e := event.Event.(type) {
	case *pb.ConfigEvent_Snapshot:
		// Only a snapshot replacing a config the process already runs on can move a setting it read at startup.
		var before map[string]any
		if c.ready.Load() {
			keys := make([]string, 0, len(e.Snapshot.Settings))
			for _, setting := range e.Snapshot.Settings {
				keys = append(keys, setting.Key)
			}
			before = captureValues(configstreambootstrap.Config(), c.keysTouchedBy(keys))
		}
		applied, err := c.applySnapshot(e.Snapshot)
		if err != nil {
			return err
		}
		if applied {
			// Apply overrides after applySnapshot, in order to not undo earlier work.
			c.applyOverrides()
			// Finally mark the config as ready, after all other mutations are completed.
			c.markReady()
			// Warn once the first snapshot has landed, so the message follows the streaming logs.
			for _, key := range configstreambootstrap.ReportIgnoredEnvVars(c.params.ClientName) {
				c.ignoredEnvVars.Set(1, key, c.installMethod())
			}
			if before != nil {
				c.trackRestartRequired(before)
			}
		}
	case *pb.ConfigEvent_Update:
		// Updates only follow the first snapshot, which components may already have read from.
		var before map[string]any
		if c.ready.Load() {
			var keys []string
			if setting := e.Update.GetSetting(); setting != nil {
				keys = append(keys, setting.GetKey())
			}
			for _, o := range overridesByClient[c.params.ClientName] {
				keys = append(keys, o.baseKey)
			}
			before = captureValues(configstreambootstrap.Config(), keys)
		}
		if err := c.applyUpdate(e.Update); err != nil {
			return err
		}
		c.applyOverrides()
		if before != nil {
			c.trackRestartRequired(before)
		}
	default:
		return fmt.Errorf("unknown event type: %T", event.Event)
	}
	return nil
}

// handleShadowEvent applies event to the shadow copy and compares it with the local config.
func (c *consumer) handleShadowEvent(event *pb.ConfigEvent) error {
	switch e := event.Event.(type) {
	case *pb.ConfigEvent_Snapshot:
		if e.Snapshot.SequenceId <= c.lastSeqID.Load() {
			c.droppedStaleUpdates.Inc()
			return nil
		}
		c.applyShadowSnapshot(e.Snapshot)
		c.lastSeqID.Store(e.Snapshot.SequenceId)
		c.lastSeqIDMetric.Set(float64(e.Snapshot.SequenceId))
		c.markReady()
		c.compareShadow(nil)
	case *pb.ConfigEvent_Update:
		if e.Update.SequenceId <= c.lastSeqID.Load() {
			c.droppedStaleUpdates.Inc()
			return nil
		}
		if e.Update.SequenceId != c.lastSeqID.Load()+1 {
			return fmt.Errorf("seq_id discontinuity: expected %d, got %d", c.lastSeqID.Load()+1, e.Update.SequenceId)
		}
		if e.Update.GetSetting() == nil {
			return fmt.Errorf("config update (seq_id: %d) carries no setting", e.Update.SequenceId)
		}
		c.applyShadowUpdate(e.Update)
		c.lastSeqID.Store(e.Update.SequenceId)
		c.lastSeqIDMetric.Set(float64(e.Update.SequenceId))
		c.compareShadow(c.keysAffectedBy(e.Update.Setting.Key))
	default:
		return fmt.Errorf("unknown event type: %T", event.Event)
	}
	return nil
}

// applySnapshot reports whether the snapshot was applied; a stale one is dropped and reports false.
func (c *consumer) applySnapshot(snapshot *pb.ConfigSnapshot) (bool, error) {
	if snapshot.SequenceId <= c.lastSeqID.Load() {
		c.log.Warnf("Ignoring stale snapshot (seq_id: %d <= %d)", snapshot.SequenceId, c.lastSeqID.Load())
		c.droppedStaleUpdates.Inc()
		return false, nil
	}

	c.log.Infof("Applying config snapshot (seq_id: %d, settings: %d)", snapshot.SequenceId, len(snapshot.Settings))

	settings := make([]pkgconfigmodel.DirectSetting, 0, len(snapshot.Settings))
	fresh := make(map[string]map[pkgconfigmodel.Source]struct{}, len(snapshot.Settings))
	for _, setting := range snapshot.Settings {
		ds := toDirectSetting(setting)
		settings = append(settings, ds)
		if fresh[ds.Key] == nil {
			fresh[ds.Key] = make(map[pkgconfigmodel.Source]struct{}, 1)
		}
		fresh[ds.Key][ds.Source] = struct{}{}
	}

	cfg := configstreambootstrap.Config()
	// The first snapshot seeds a config nothing has read yet; a later one replaces a config the
	// process is already running on, so its changes have to be broadcast.
	cfg.DirectBulkSet(settings, c.ready.Load())

	// A snapshot is the sender's entire state, so a layer the stream wrote earlier that the
	// snapshot no longer claims has to be retracted. Left in place it would outrank the snapshot's
	// own entry for that key and resurrect a value removed while this client was disconnected.
	// Retracted after the bulk set so each notification already carries the value that now wins.
	for key, sources := range c.streamedLayers {
		for source := range sources {
			if _, stillClaimed := fresh[key][source]; stillClaimed {
				continue
			}
			c.log.Debugf("Snapshot retracts stale layer (key: %s, source: %s)", key, source)
			cfg.UnsetForSource(key, source)
		}
	}
	c.streamedLayers = fresh

	c.lastSeqID.Store(snapshot.SequenceId)
	c.lastSeqIDMetric.Set(float64(snapshot.SequenceId))

	return true, nil
}

// markReady marks the config as being ready for usage. Only an applied snapshot signals it; updates never do.
func (c *consumer) markReady() {
	c.readyOnce.Do(func() {
		close(c.readyCh)
		c.ready.Store(true)
		duration := time.Since(c.startTime)
		c.timeToFirstSnapshot.Set(duration.Seconds())
		c.log.Infof("configstreamconsumer[%s]: first snapshot applied after %v", c.params.ClientName, duration)
	})
}

// recordLayer notes that the stream put key into source, so a later snapshot can retract the
// layer if it stops claiming it.
func (c *consumer) recordLayer(key string, source pkgconfigmodel.Source) {
	if c.streamedLayers == nil {
		c.streamedLayers = make(map[string]map[pkgconfigmodel.Source]struct{})
	}
	if c.streamedLayers[key] == nil {
		c.streamedLayers[key] = make(map[pkgconfigmodel.Source]struct{}, 1)
	}
	c.streamedLayers[key][source] = struct{}{}
}

// toDirectSetting decodes a streamed setting into the form the config builder takes.
func toDirectSetting(setting *pb.ConfigSetting) pkgconfigmodel.DirectSetting {
	return pkgconfigmodel.DirectSetting{
		Key:    setting.Key,
		Value:  pbValueToGo(setting.Value),
		Source: pkgconfigmodel.Source(setting.Source),
	}
}

// pbValueToGo converts a protobuf Value to a Go value. structpb has no integer type, so numbers
// arrive as float64; narrowing is left to the declared default type.
func pbValueToGo(v *structpb.Value) any {
	if v == nil {
		return nil
	}
	return v.AsInterface()
}

func (c *consumer) applyUpdate(update *pb.ConfigUpdate) error {
	if update.SequenceId <= c.lastSeqID.Load() {
		c.log.Warnf("Ignoring stale update (seq_id: %d <= %d)", update.SequenceId, c.lastSeqID.Load())
		c.droppedStaleUpdates.Inc()
		return nil
	}

	if update.SequenceId != c.lastSeqID.Load()+1 {
		return fmt.Errorf("seq_id discontinuity: expected %d, got %d", c.lastSeqID.Load()+1, update.SequenceId)
	}
	// A malformed update forces a resync rather than being half applied.
	if update.GetSetting() == nil {
		return fmt.Errorf("config update (seq_id: %d) carries no setting", update.SequenceId)
	}

	cfg := configstreambootstrap.Config()

	if update.Setting.UnsetSource == "" {
		c.log.Debugf("Applying config update (seq_id: %d, key: %s)", update.SequenceId, update.Setting.Key)
		setting := toDirectSetting(update.Setting)
		// Updates never carry env-var-sourced settings, so Set's guardrail is not in the way and
		// registered receivers still get notified.
		cfg.Set(setting.Key, setting.Value, setting.Source)
		c.recordLayer(setting.Key, setting.Source)
	} else {
		c.log.Debugf("Applying config unset (seq_id: %d, key: %s, cleared source: %s)", update.SequenceId, update.Setting.Key, update.Setting.UnsetSource)
		// Seeding the layer fallen back to is not optional: snapshots only carry the merged view, so
		// this config has no lower layer of its own to fall back to. It is seeded before the unset
		// rather than after, so the unset resolves onto it and notifies local receivers once with
		// the final value instead of transiently with the default. Empty only for an undeclared key.
		if update.Setting.Source != "" {
			cfg.DirectBulkSet([]pkgconfigmodel.DirectSetting{toDirectSetting(update.Setting)}, false)
			c.recordLayer(update.Setting.Key, pkgconfigmodel.Source(update.Setting.Source))
		}
		cleared := pkgconfigmodel.Source(update.Setting.UnsetSource)
		cfg.UnsetForSource(update.Setting.Key, cleared)
		if sources := c.streamedLayers[update.Setting.Key]; sources != nil {
			delete(sources, cleared)
			if len(sources) == 0 {
				delete(c.streamedLayers, update.Setting.Key)
			}
		}
	}

	c.lastSeqID.Store(update.SequenceId)
	c.lastSeqIDMetric.Set(float64(update.SequenceId))

	return nil
}

func (c *consumer) initMetrics() {
	c.timeToFirstSnapshot = c.telemetry.NewGauge(
		"configstream_consumer",
		"time_to_first_snapshot_seconds",
		[]string{},
		"Time taken to receive the first config snapshot",
	)
	c.streamReconnectCount = c.telemetry.NewCounter(
		"configstream_consumer",
		"reconnect_count",
		[]string{},
		"Number of times the config stream has reconnected",
	)
	c.lastSeqIDMetric = c.telemetry.NewGauge(
		"configstream_consumer",
		"last_sequence_id",
		[]string{},
		"Last received config sequence ID",
	)
	c.droppedStaleUpdates = c.telemetry.NewCounter(
		"configstream_consumer",
		"dropped_stale_updates",
		[]string{},
		"Number of stale config updates dropped",
	)
	c.sessionRegistrations = c.telemetry.NewCounter(
		"configstream_consumer",
		"session_registrations",
		[]string{},
		"Number of Remote Agent Registry registrations, including re-registrations after a lost session",
	)
	c.sessionRefreshFailure = c.telemetry.NewCounter(
		"configstream_consumer",
		"session_refresh_failures",
		[]string{},
		"Number of failed Remote Agent Registry session refreshes",
	)
	c.ignoredEnvVars = c.telemetry.NewGauge(
		"configstream_consumer",
		"ignored_env_vars",
		[]string{"setting", "install_method"},
		"Settings set by a DD_* env var on this process, which config streaming ignores",
	)
	c.restartRequired = c.telemetry.NewGauge(
		"configstream_consumer",
		"restart_required_settings",
		[]string{"setting", "install_method"},
		"Settings changed on the core Agent after this process started, which only take effect on restart",
	)
	c.shadowDiffMetric = c.telemetry.NewGauge(
		"configstream_consumer",
		"shadow_config_diffs",
		[]string{"setting", "kind", "local_source", "install_method"},
		"Settings set on this process to a different value than the core Agent's, by kind: local_only or conflict",
	)
}

// installMethod returns the tool that installed the Agent, for the gauges, or "unknown".
func (c *consumer) installMethod() string {
	c.installMethodOnce.Do(func() {
		c.installMethodTag = "unknown"
		if info, err := installinfo.Get(configstreambootstrap.Config()); err == nil && info.Tool != "" {
			c.installMethodTag = info.Tool
		}
	})
	return c.installMethodTag
}
