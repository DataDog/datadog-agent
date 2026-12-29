// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package client maintains streaming gNMI subscriptions and a latest-value cache.
package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/benbjohnson/clock"
	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/admission"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/config"
	"github.com/DataDog/datadog-agent/pkg/util/backoff"
)

const (
	defaultMinReconnectDelay = 1 * time.Second
	defaultMaxReconnectDelay = 30 * time.Second

	// DefaultSampleInterval is the SAMPLE subscription interval used when
	// Config.SampleInterval is unset. It matches the default check interval.
	DefaultSampleInterval = time.Duration(config.DefaultMinCollectionInterval) * time.Second

	// defaultAttemptTimeout bounds how long one connection attempt may wait
	// for the device's initial sync after the subscribe request was sent.
	defaultAttemptTimeout = 2 * time.Minute
)

// Config holds the connection and subscription settings for a gNMI client.
type Config struct {
	Address string
	Port    int
	// Credentials supplies the username and password per request. When nil,
	// Username and Password are used.
	Credentials        CredentialProvider
	Username           string
	Password           string
	Profile            config.ProfileDefinition
	CollectTopology    bool
	UseTLS             bool
	InsecureSkipVerify bool
	// SampleInterval is the interval requested for every SAMPLE subscription.
	// A zero value selects DefaultSampleInterval. It is never sent as 0:
	// targets may reject a zero sample_interval with Unimplemented.
	SampleInterval time.Duration
	Encoding       config.Encoding
}

// Option configures optional client behavior, primarily for tests.
type Option func(*options)

type options struct {
	minReconnectDelay time.Duration
	maxReconnectDelay time.Duration
	attemptTimeout    time.Duration
	dial              func(context.Context, string, ...grpc.DialOption) (*grpc.ClientConn, error)
	clock             clock.Clock
}

// WithAttemptTimeout overrides how long one connection attempt waits for the
// initial sync before it is abandoned and counted as a failure.
func WithAttemptTimeout(timeout time.Duration) Option {
	return func(o *options) {
		o.attemptTimeout = timeout
	}
}

// WithReconnectDelays overrides reconnect backoff bounds.
func WithReconnectDelays(minDelay, maxDelay time.Duration) Option {
	return func(o *options) {
		o.minReconnectDelay = minDelay
		o.maxReconnectDelay = maxDelay
	}
}

// WithClock overrides the clock used by the reconnect loop.
func WithClock(clk clock.Clock) Option {
	return func(o *options) {
		o.clock = clk
	}
}

// ConnectionStatus exposes connection diagnostics for status reporting.
type ConnectionStatus struct {
	LastError       string
	LastErrorAt     time.Time
	NextReconnectAt time.Time
	// RejectedSubscriptions records isolated request rejections, not inferred
	// lack of data. Other subscriptions can remain connected while these fail.
	RejectedSubscriptions map[string]string
	EverConnected         bool
	LastConnectedAt       time.Time
	// AttemptsTotal and FailuresTotal count connection attempts since Start.
	// They are monotonic and never reset, so consumers can derive rates.
	AttemptsTotal uint64
	FailuresTotal uint64
	// ConsecutiveFailures is reset when an attempt reaches the initial sync.
	ConsecutiveFailures int
	// LastUpdate is when the last sample was received; zero if none.
	LastUpdate time.Time
}

// Client maintains a streaming gNMI subscription and a latest-value cache.
type Client struct {
	cfg       Config
	opt       options
	transport TransportConfig

	mu       sync.Mutex
	started  bool
	conn     *grpc.ClientConn
	cancel   context.CancelFunc
	done     chan struct{}
	closeErr error

	cache *cache
	// Protected by mu; scoped to this client/configuration and its encoding.
	rejectedSubscriptions map[string]rejectedSubscription

	synchronized atomic.Bool

	reconnectAttempts int
	streamState       StreamState
	everConnected     bool
	lastConnectedAt   time.Time

	lastStreamError   string
	lastStreamErrorAt time.Time
	nextReconnectAt   time.Time

	attemptsTotal       uint64
	failuresTotal       uint64
	consecutiveFailures int
	lastUpdate          time.Time
}

// New creates a client. Call Start to open the subscription loop.
func New(cfg Config, opts ...Option) (*Client, error) {
	if cfg.Address == "" {
		return nil, errors.New("address is required")
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		return nil, fmt.Errorf("invalid port %d", cfg.Port)
	}
	if cfg.Credentials == nil {
		if cfg.Username == "" {
			return nil, errors.New("username is required")
		}
		if cfg.Password == "" {
			return nil, errors.New("password is required")
		}
		cfg.Credentials = InlineCredentials{Username: cfg.Username, Password: cfg.Password}
		// The provider now owns the secret; do not keep a second copy.
		cfg.Username, cfg.Password = "", ""
	}
	if len(cfg.Profile.Metrics) == 0 {
		return nil, errors.New("profile must define at least one metric")
	}
	if cfg.SampleInterval < 0 {
		return nil, fmt.Errorf("invalid sample interval %s", cfg.SampleInterval)
	}
	if cfg.SampleInterval == 0 {
		cfg.SampleInterval = DefaultSampleInterval
	}

	// Reject malformed selectors before starting an endless reconnect loop.
	for _, spec := range buildSubscriptionSpecs(cfg) {
		if _, err := CompilePath(spec.Path, spec.Keys); err != nil {
			return nil, fmt.Errorf("subscription path %q: %w", spec.Path, err)
		}
	}

	clientOpts := options{
		minReconnectDelay: defaultMinReconnectDelay,
		maxReconnectDelay: defaultMaxReconnectDelay,
		attemptTimeout:    defaultAttemptTimeout,
		dial: func(_ context.Context, target string, opts ...grpc.DialOption) (*grpc.ClientConn, error) {
			return grpc.NewClient(target, opts...)
		},
		clock: clock.New(),
	}
	for _, opt := range opts {
		opt(&clientOpts)
	}
	if clientOpts.minReconnectDelay <= 0 {
		return nil, errors.New("min reconnect delay must be greater than 0")
	}
	if clientOpts.maxReconnectDelay < clientOpts.minReconnectDelay {
		return nil, fmt.Errorf("max reconnect delay %s must be >= min reconnect delay %s", clientOpts.maxReconnectDelay, clientOpts.minReconnectDelay)
	}
	if clientOpts.attemptTimeout <= 0 {
		return nil, errors.New("attempt timeout must be greater than 0")
	}
	if clientOpts.clock == nil {
		return nil, errors.New("clock is required")
	}

	return &Client{
		cfg: cfg,
		opt: clientOpts,
		transport: TransportConfig{
			UseTLS:             cfg.UseTLS,
			InsecureSkipVerify: cfg.InsecureSkipVerify,
		},
		cache: newCache(),
	}, nil
}

// Start launches the reconnect loop and receive goroutine.
func (c *Client) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.started {
		return errors.New("client already started")
	}

	runCtx, cancel := context.WithCancel(ctx)
	c.started = true
	c.cancel = cancel
	c.done = make(chan struct{})
	c.closeErr = nil
	c.reconnectAttempts = 0

	go c.run(runCtx)
	return nil
}

// Close stops the reconnect loop, closes the active stream and connection, and waits for shutdown.
func (c *Client) Close() error {
	c.mu.Lock()
	if !c.started {
		c.mu.Unlock()
		return nil
	}
	cancel := c.cancel
	done := c.done
	c.mu.Unlock()

	cancel()
	<-done

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closeErr != nil && errors.Is(c.closeErr, context.Canceled) {
		return nil
	}
	return c.closeErr
}

// Cancel is an alias for Close.
func (c *Client) Cancel() error {
	return c.Close()
}

// Get returns the latest cached value for a normalized path and key set.
func (c *Client) Get(path string, keys map[string]string) (CacheEntry, bool) {
	selector, err := SelectorKey(path)
	if err != nil {
		return CacheEntry{}, false
	}
	return c.cache.get(selector, keys)
}

// Snapshot returns a copy of all cached entries.
func (c *Client) Snapshot() []CachedValue {
	return c.cache.snapshot()
}

// ReconnectAttempts returns the number of reconnect attempts since the last successful stream.
func (c *Client) ReconnectAttempts() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reconnectAttempts
}

// StreamState returns the current subscribe stream lifecycle state.
func (c *Client) StreamState() StreamState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.streamState
}

// Synchronized reports whether the active subscribe stream has received sync_response.
func (c *Client) Synchronized() bool {
	return c.synchronized.Load()
}

// ReceivedSamples returns the number of cached samples.
func (c *Client) ReceivedSamples() int {
	return c.cache.count()
}

// TransportMode returns the configured transport security mode.
func (c *Client) TransportMode() TransportMode {
	return c.transport.mode()
}

// ConnectionStatus returns the latest connection error and reconnect timing.
func (c *Client) ConnectionStatus() ConnectionStatus {
	c.mu.Lock()
	defer c.mu.Unlock()

	return ConnectionStatus{
		LastError:             c.lastStreamError,
		LastErrorAt:           c.lastStreamErrorAt,
		NextReconnectAt:       c.nextReconnectAt,
		RejectedSubscriptions: c.rejectedSubscriptionErrors(),
		EverConnected:         c.everConnected,
		LastConnectedAt:       c.lastConnectedAt,
		AttemptsTotal:         c.attemptsTotal,
		FailuresTotal:         c.failuresTotal,
		ConsecutiveFailures:   c.consecutiveFailures,
		LastUpdate:            c.lastUpdate,
	}
}

// ConnectionCounters returns the monotonic number of connection attempts and
// failed attempts since the client started.
func (c *Client) ConnectionCounters() (attempts, failures uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.attemptsTotal, c.failuresTotal
}

func (c *Client) setStreamState(state StreamState) {
	c.mu.Lock()
	c.streamState = state
	c.mu.Unlock()
}

func (c *Client) setPreConnectStreamState() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.everConnected {
		c.streamState = StreamStateReconnecting
	} else {
		c.streamState = StreamStateNotReady
	}
}

func (c *Client) setPostDisconnectStreamState() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.everConnected {
		c.streamState = StreamStateReconnecting
	} else {
		c.streamState = StreamStateNotReady
	}
}

func (c *Client) run(ctx context.Context) {
	defer close(c.done)

	c.setStreamState(StreamStateNotReady)

	policy := backoff.NewExpBackoffPolicy(
		2,
		float64(c.opt.minReconnectDelay)/float64(time.Second),
		float64(c.opt.maxReconnectDelay)/float64(time.Second),
		1,
		false,
	)

	numErrors := 0
	for {
		if ctx.Err() != nil {
			c.setCloseErr(ctx.Err())
			return
		}

		c.setPreConnectStreamState()

		c.mu.Lock()
		c.attemptsTotal++
		c.mu.Unlock()

		synced, err := c.connectAndReceive(ctx)
		if ctx.Err() != nil {
			c.setCloseErr(ctx.Err())
			return
		}
		c.recordAttemptResult(synced, err)
		if err != nil {
			if synced {
				numErrors = 0
			}
			c.setPostDisconnectStreamState()
			numErrors = policy.IncError(numErrors)
			c.setReconnectAttempts(numErrors)

			delay := policy.GetBackoffDuration(numErrors)
			c.recordReconnectError(err, numErrors, delay)

			timer := c.opt.clock.Timer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				c.setCloseErr(ctx.Err())
				return
			case <-timer.C:
			}
		}
	}
}

// recordAttemptResult updates the monotonic attempt counters. An attempt that
// reached the initial sync resets the consecutive-failure streak even when the
// stream later broke, because the connection itself worked.
func (c *Client) recordAttemptResult(synced bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.failuresTotal++
	}
	switch {
	case synced:
		c.consecutiveFailures = 0
	case err != nil:
		c.consecutiveFailures++
	}
}

func (c *Client) connectAndReceive(ctx context.Context) (bool, error) {
	c.synchronized.Store(false)

	conn, err := c.dial(ctx)
	if err != nil {
		return false, err
	}

	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		c.conn = nil
		c.mu.Unlock()
		admission.Gate().Release()
		_ = conn.Close()
	}()

	specs := c.activeSubscriptions()
	if len(specs) == 0 {
		return false, noActiveSubscriptionsError()
	}
	synced, err := c.receiveSubscriptions(ctx, conn, specs)
	if ctx.Err() != nil || !isRequestRejection(err) {
		return synced, err
	}
	c.synchronized.Store(false)
	c.setPostDisconnectStreamState()
	c.mu.Lock()
	c.lastStreamError = fmt.Sprintf("isolating rejected subscription request: %s", err)
	c.lastStreamErrorAt = c.opt.clock.Now()
	c.nextReconnectAt = time.Time{}
	c.mu.Unlock()
	isolated, isolationErr := c.isolateRequest(ctx, conn, specs)
	if isolationErr != nil {
		return synced, fmt.Errorf("isolate rejected subscription: %w", isolationErr)
	}
	if !isolated {
		return synced, fmt.Errorf("subscription rejected without an isolated path; check model, encoding and mode: %w", err)
	}
	// At most one diagnostic pass per connection attempt. If the remaining
	// combination still fails, normal reconnect backoff applies (no busy loop).
	specs = c.activeSubscriptions()
	if len(specs) == 0 {
		return synced, noActiveSubscriptionsError()
	}
	recovered, err := c.receiveSubscriptions(ctx, conn, specs)
	return synced || recovered, err
}

func (c *Client) receiveSubscriptions(ctx context.Context, conn *grpc.ClientConn, specs []SubscriptionSpec) (bool, error) {
	c.synchronized.Store(false)
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// A device that accepts the stream but never completes the initial sync
	// would otherwise hold the attempt forever.
	var timedOut atomic.Bool
	syncTimer := time.AfterFunc(c.opt.attemptTimeout, func() {
		timedOut.Store(true)
		cancel()
	})
	defer syncTimer.Stop()
	gnmiClient := gnmipb.NewGNMIClient(conn)
	stream, err := gnmiClient.Subscribe(streamCtx)
	if err != nil {
		return false, fmt.Errorf("open subscribe stream: %w", err)
	}

	subscribeReq, err := c.buildSubscribeRequestForSpecs(specs)
	if err != nil {
		return false, err
	}
	if err := stream.Send(subscribeReq); err != nil {
		return false, fmt.Errorf("send subscribe request: %w", err)
	}

	initialCache := newCache()
	synced := false

	for {
		resp, err := stream.Recv()
		if err != nil {
			if timedOut.Load() && ctx.Err() == nil {
				return synced, fmt.Errorf("timed out after %s waiting for initial sync", c.opt.attemptTimeout)
			}
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return synced, ctx.Err()
			}
			if errors.Is(err, io.EOF) {
				return synced, errors.New("subscribe stream closed")
			}
			return synced, fmt.Errorf("receive subscribe response: %w", err)
		}

		targetCache := c.cache
		if !synced {
			targetCache = initialCache
		}
		isSync, err := c.handleSubscribeResponse(targetCache, resp)
		if err != nil {
			return synced, err
		}
		if isSync && !synced {
			syncTimer.Stop()
			c.cache.replace(initialCache)
			now := c.opt.clock.Now()
			c.mu.Lock()
			c.reconnectAttempts = 0
			c.consecutiveFailures = 0
			c.everConnected = true
			c.lastConnectedAt = now
			c.streamState = StreamStateConnected
			c.lastStreamError = ""
			c.lastStreamErrorAt = time.Time{}
			c.nextReconnectAt = time.Time{}
			c.mu.Unlock()
			synced = true
		}
	}
}

func (c *Client) dial(ctx context.Context) (*grpc.ClientConn, error) {
	if err := admission.Gate().Admit(ctx); err != nil {
		return nil, fmt.Errorf("admission gate: %w", err)
	}

	target := net.JoinHostPort(c.cfg.Address, strconv.Itoa(c.cfg.Port))
	conn, err := c.opt.dial(
		ctx,
		target,
		grpc.WithTransportCredentials(c.transport.transportCredentials()),
		grpc.WithPerRPCCredentials(newPassCred(c.cfg.Credentials, c.transport.UseTLS)),
	)
	if err != nil {
		admission.Gate().Release()
		return nil, fmt.Errorf("dial %s: %w", target, err)
	}
	return conn, nil
}

func (c *Client) buildSubscribeRequestForSpecs(specs []SubscriptionSpec) (*gnmipb.SubscribeRequest, error) {
	subscriptions := make([]*gnmipb.Subscription, 0, len(specs))
	for _, spec := range specs {
		path, err := CompilePath(spec.Path, spec.Keys)
		if err != nil {
			return nil, fmt.Errorf("path %q: %w", spec.Path, err)
		}
		subscriptions = append(subscriptions, &gnmipb.Subscription{
			Path:           path,
			Mode:           gnmipb.SubscriptionMode_SAMPLE,
			SampleInterval: uint64(c.cfg.SampleInterval.Nanoseconds()),
		})
	}

	return &gnmipb.SubscribeRequest{
		Request: &gnmipb.SubscribeRequest_Subscribe{
			Subscribe: &gnmipb.SubscriptionList{
				Mode:         gnmipb.SubscriptionList_STREAM,
				Encoding:     gnmipb.Encoding(c.cfg.Encoding),
				Subscription: subscriptions,
			},
		},
	}, nil
}

func (c *Client) handleSubscribeResponse(targetCache *cache, resp *gnmipb.SubscribeResponse) (bool, error) {
	if err := subscriptionResponseError(resp); err != nil {
		return false, err
	}
	switch payload := resp.GetResponse().(type) {
	case *gnmipb.SubscribeResponse_SyncResponse:
		if !payload.SyncResponse {
			return false, errors.New("received false sync response")
		}
		c.synchronized.Store(true)
		return true, nil
	case *gnmipb.SubscribeResponse_Update:
		c.applyNotification(targetCache, payload.Update)
		return false, nil
	default:
		return false, fmt.Errorf("unsupported subscribe response type %T", payload)
	}
}

// applyNotification applies one notification as a unit. Following the gNMI
// specification, deletes are processed before updates, so a delete of a subtree
// followed by updates of its new contents replaces it. An atomic notification
// carries the complete state of its prefix, so it first drops everything
// previously cached under that prefix.
func (c *Client) applyNotification(targetCache *cache, notification *gnmipb.Notification) {
	if notification == nil {
		return
	}

	timestamp := time.Unix(0, notification.GetTimestamp())
	now := c.opt.clock.Now()
	c.mu.Lock()
	c.lastUpdate = now
	c.mu.Unlock()

	prefix := notification.GetPrefix()
	var deletes []normalizedPath
	if notification.GetAtomic() {
		deletes = append(deletes, normalizedPathFromGNMIPath(joinGNMIPaths(prefix, nil)))
	}
	for _, deletedPath := range notification.GetDelete() {
		if deletedPath == nil {
			continue
		}
		deletes = append(deletes, normalizedPathFromGNMIPath(joinGNMIPaths(prefix, deletedPath)))
	}
	var writes []cacheWrite
	for _, update := range notification.GetUpdate() {
		writes = append(writes, c.updateWrites(prefix, update, timestamp, now)...)
	}
	targetCache.applyBatch(deletes, writes)
}

// updateWrites decodes one update into the cache writes for its value and, for
// JSON values, its flattened leaves.
func (c *Client) updateWrites(prefix *gnmipb.Path, update *gnmipb.Update, timestamp, receivedAt time.Time) []cacheWrite {
	if update == nil || update.GetPath() == nil {
		return nil
	}

	value, err := decodeTypedValue(update.GetVal())
	if err != nil {
		return nil
	}

	path := normalizedPathFromGNMIPath(joinGNMIPaths(prefix, update.GetPath()))
	key := path.cacheKey()
	writes := []cacheWrite{{path: path, entry: CacheEntry{
		Value:      value,
		Timestamp:  timestamp,
		ReceivedAt: receivedAt,
		Keys:       cloneKeys(key.Keys),
	}}}

	for _, leaf := range flattenJSONLeaves(key.Path, key.Keys, value, timestamp) {
		leaf.Entry.ReceivedAt = receivedAt
		leafPath := path
		leafPath.elements = append(append([]pathElement{}, path.elements...), leafSuffixElements(key.Path, leaf.Key.Path)...)
		writes = append(writes, cacheWrite{path: leafPath, entry: leaf.Entry})
	}
	return writes
}

// leafSuffixElements returns the path elements added by flattenJSONLeaves beyond
// basePath, so a flattened leaf can be stored under a normalizedPath that extends
// the real gNMI path it was decoded from (letting deletePrefix reach it structurally).
func leafSuffixElements(basePath, leafPath string) []pathElement {
	suffix := strings.TrimPrefix(leafPath, basePath)
	suffix = strings.Trim(suffix, "/")
	if suffix == "" {
		return nil
	}
	segments := strings.Split(suffix, "/")
	elements := make([]pathElement, 0, len(segments))
	for _, segment := range segments {
		elements = append(elements, pathElement{name: segment})
	}
	return elements
}

func (c *Client) applyUpdate(targetCache *cache, prefix *gnmipb.Path, update *gnmipb.Update, timestamp time.Time) {
	targetCache.applyBatch(nil, c.updateWrites(prefix, update, timestamp, c.opt.clock.Now()))
}

func (c *Client) applyDelete(targetCache *cache, prefix, path *gnmipb.Path) {
	if path == nil {
		return
	}
	targetCache.deletePrefix(normalizedPathFromGNMIPath(joinGNMIPaths(prefix, path)))
}

func (c *Client) setReconnectAttempts(attempts int) {
	c.mu.Lock()
	c.reconnectAttempts = attempts
	c.mu.Unlock()
}

func (c *Client) setCloseErr(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closeErr == nil {
		c.closeErr = err
	}
}

func (c *Client) recordReconnectError(err error, numErrors int, delay time.Duration) {
	now := c.opt.clock.Now()

	c.mu.Lock()
	defer c.mu.Unlock()

	c.reconnectAttempts = numErrors
	if err != nil {
		c.lastStreamError = err.Error()
		c.lastStreamErrorAt = now
	}
	if delay > 0 {
		c.nextReconnectAt = now.Add(delay)
	} else {
		c.nextReconnectAt = time.Time{}
	}
}
