// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package http

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"expvar"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	secretsnoopimpl "github.com/DataDog/datadog-agent/comp/core/secrets/noop-impl"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/comp/logs-library/client"
	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/logs/message"

	"github.com/DataDog/datadog-agent/pkg/util/backoff"
	"github.com/DataDog/datadog-agent/pkg/util/hostport"
	httputils "github.com/DataDog/datadog-agent/pkg/util/http"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/version"
)

// ContentType options,
const (
	TextContentType     = "text/plain"
	JSONContentType     = "application/json"
	ProtobufContentType = "application/x-protobuf"
)

// NoTimeoutOverride is a special value that tells the httpClientFactory to use the logs_config.http_timeout setting.
// This should generally be used for all HTTP destinations barring special cases like the HTTP connectivity check.
const (
	NoTimeoutOverride = -1
)

// HTTP errors.
var (
	errClient             = errors.New("client error")
	errServer             = errors.New("server error")
	errCredentialNotReady = errors.New("delegated credential not ready")
	tlmSend               = telemetryimpl.GetCompatComponent().NewCounter("logs_client_http_destination", "send", []string{"endpoint_host", "error"}, "Payloads sent")
	tlmInUse              = telemetryimpl.GetCompatComponent().NewCounter("logs_client_http_destination", "in_use_ms", []string{"sender"}, "Time spent sending payloads in ms")
	tlmIdle               = telemetryimpl.GetCompatComponent().NewCounter("logs_client_http_destination", "idle_ms", []string{"sender"}, "Time spent idle while not sending payloads in ms")
	tlmDropped            = telemetryimpl.GetCompatComponent().NewCounter("logs_client_http_destination", "payloads_dropped", []string{}, "Number of payloads dropped because of unrecoverable errors")

	expVarIdleMsMapKey  = "idleMs"
	expVarInUseMsMapKey = "inUseMs"
)

// delegatedAuthMaxWait bounds how long a destination holds payloads waiting for a
// delegated-auth key. Past it, payloads drop until a key arrives: the directive may never
// resolve in this process. A var (not a const) so tests can shorten it.
var delegatedAuthMaxWait = 5 * time.Minute

// startDelegatedAuthWait records when the destination first held a payload for a
// delegated-auth key, and clears any send backoff left over from a previous retry
// episode so the credential recheck cadence is credentialWaitInterval, not the send
// backoff. It returns true only for a new credential wait (retryLock must not be held).
func (d *Destination) startDelegatedAuthWait() bool {
	d.retryLock.Lock()
	defer d.retryLock.Unlock()
	started := d.pendingDelegatedAuthSince.IsZero()
	if started {
		d.pendingDelegatedAuthSince = time.Now()
	}
	d.nbErrors = 0
	return started
}

// stopRetryingForDelegatedAuthDrop ends the retry episode on the delegated-auth timeout
// drop so the worker resumes feeding this destination — otherwise a stuck retrying
// state would keep rejecting it and a key that arrives later could never be sent.
// The pending latch is deliberately kept, so later payloads still drop immediately
// (retryLock must not be held by the caller).
func (d *Destination) stopRetryingForDelegatedAuthDrop(isRetrying chan bool) {
	d.retryLock.Lock()
	defer d.retryLock.Unlock()
	if isRetrying != nil && d.lastRetryError != nil {
		isRetrying <- false
	}
	d.lastRetryError = nil
}

// delegatedAuthWaitExceeded reports whether the destination has been waiting for a
// delegated-auth key longer than delegatedAuthMaxWait (retryLock must not be held).
func (d *Destination) delegatedAuthWaitExceeded() bool {
	d.retryLock.Lock()
	defer d.retryLock.Unlock()
	return !d.pendingDelegatedAuthSince.IsZero() && time.Since(d.pendingDelegatedAuthSince) > delegatedAuthMaxWait
}

// noteDelegatedAuthTimeout logs the first drop of a delegated-auth wait that exceeded the
// bound (retryLock must not be held by the caller).
func (d *Destination) noteDelegatedAuthTimeout() {
	d.retryLock.Lock()
	defer d.retryLock.Unlock()
	if !d.pendingDelegatedAuthTimeoutSeen {
		d.pendingDelegatedAuthTimeoutSeen = true
		log.Warnf("%s: no delegated-auth API key within %s; dropping logs for this destination until the key arrives", d.url, delegatedAuthMaxWait)
	}
}

// clearDelegatedAuthWait resets the pending-hold state; called when a key arrives or a
// send stops retrying (retryLock must not be held by the caller).
func (d *Destination) clearDelegatedAuthWait() {
	d.retryLock.Lock()
	defer d.retryLock.Unlock()
	d.pendingDelegatedAuthSince = time.Time{}
	d.pendingDelegatedAuthTimeoutSeen = false
}

// credentialWaitInterval is how often a reliable destination rechecks for a delegated-auth
// credential while it holds a payload. Waiting for a key isn't a send failure, so it doesn't grow
// the backoff. A var so tests can shorten it.
var credentialWaitInterval = time.Second

// emptyJSONPayload is an empty payload used to check HTTP connectivity without sending logs.
var emptyJSONPayload = message.Payload{MessageMetas: []*message.MessageMetadata{}, Encoded: []byte("{}")}

type destinationResult struct {
	latency time.Duration
	err     error
}

// Destination sends a payload over HTTP.
type Destination struct {
	// Config
	url                 string
	endpoint            config.Endpoint
	contentType         string
	host                string
	client              *httputils.ResetClient
	clientFactory       func() *http.Client
	destinationsContext *client.DestinationsContext
	protocol            config.IntakeProtocol
	origin              config.IntakeOrigin
	isMRF               bool

	// Concurrency
	workerPool *workerPool
	wg         sync.WaitGroup

	// Retry
	backoff        backoff.Policy
	nbErrors       int
	retryLock      sync.Mutex
	shouldRetry    bool
	lastRetryError error

	// Delegated-auth pending hold (guarded by retryLock, like lastRetryError).
	// pendingDelegatedAuthSince records when the destination first held a payload
	// waiting for a delegated-auth key; once the wait exceeds delegatedAuthMaxWait,
	// payloads drop until a key does arrive.
	pendingDelegatedAuthSince       time.Time
	pendingDelegatedAuthTimeoutSeen bool

	// Secrets
	secrets secrets.Component

	// Optional terminal-loss output channel (set before Start) to distinguish
	// permanent HTTP rejection from actual delivery success.
	terminalLossOutput chan *message.Payload

	// Telemetry
	expVars         *expvar.Map
	destMeta        *client.DestinationMetadata
	pipelineMonitor metrics.PipelineMonitor
	utilization     metrics.UtilizationMonitor
	instanceID      string
}

// NewDestination returns a new Destination.
// minConcurrency denotes the minimum number of concurrent http requests the pipeline will allow at once.
// maxConcurrency represents the maximum number of concurrent http requests, reachable when the client is experiencing a large latency in sends.
// secretsComp is used to trigger an API key refresh on 403 responses; pass a SecretNoop when no secrets backend is available.
func NewDestination(endpoint config.Endpoint,
	contentType string,
	destinationsContext *client.DestinationsContext,
	shouldRetry bool,
	destMeta *client.DestinationMetadata,
	cfg pkgconfigmodel.Reader,
	minConcurrency int,
	maxConcurrency int,
	pipelineMonitor metrics.PipelineMonitor,
	instanceID string,
	secretsComp secrets.Component) *Destination {

	return newDestination(endpoint,
		contentType,
		destinationsContext,
		NoTimeoutOverride,
		shouldRetry,
		destMeta,
		cfg,
		minConcurrency,
		maxConcurrency,
		pipelineMonitor,
		instanceID,
		secretsComp)
}

// SetTerminalLossOutput configures an optional output channel for permanent HTTP
// rejections so callers can distinguish terminal loss from delivery success.
// Also disables automatic HTTP redirect following so 3xx responses cannot be
// rewritten to bodyless GET requests that falsely satisfy reliable checkpoints.
// Must be called before Start.
func (d *Destination) SetTerminalLossOutput(output chan *message.Payload) {
	d.terminalLossOutput = output
	if output != nil && d.clientFactory != nil {
		baseFactory := d.clientFactory
		d.client = httputils.NewResetClient(d.endpoint.ConnectionResetInterval, func() *http.Client {
			c := baseFactory()
			c.CheckRedirect = func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			}
			return c
		})
	}
}

func newDestination(endpoint config.Endpoint,
	contentType string,
	destinationsContext *client.DestinationsContext,
	timeoutOverride time.Duration,
	shouldRetry bool,
	destMeta *client.DestinationMetadata,
	cfg pkgconfigmodel.Reader,
	minConcurrency int,
	maxConcurrency int,
	pipelineMonitor metrics.PipelineMonitor,
	instanceID string,
	secretsComp secrets.Component) *Destination {

	policy := backoff.NewExpBackoffPolicy(
		endpoint.BackoffFactor,
		endpoint.BackoffBase,
		endpoint.BackoffMax,
		endpoint.RecoveryInterval,
		endpoint.RecoveryReset,
	)

	expVars := &expvar.Map{}
	expVars.AddFloat(expVarIdleMsMapKey, 0)
	expVars.AddFloat(expVarInUseMsMapKey, 0)

	if destMeta.ReportingEnabled {
		metrics.DestinationExpVars.Set(destMeta.TelemetryName(), expVars)
	}

	metrics.DestinationLogsDropped.Set(endpoint.Host, &expvar.Int{})
	metrics.DestinationDelegatedAuthDropped.Set(endpoint.Host, &expvar.Int{})

	workerPool := newDefaultWorkerPool(minConcurrency, maxConcurrency, destMeta)
	clientFactory := httpClientFactory(cfg, timeoutOverride)

	return &Destination{
		host:                endpoint.Host,
		url:                 buildURL(endpoint),
		endpoint:            endpoint,
		contentType:         contentType,
		client:              httputils.NewResetClient(endpoint.ConnectionResetInterval, clientFactory),
		clientFactory:       clientFactory,
		destinationsContext: destinationsContext,
		workerPool:          workerPool,
		wg:                  sync.WaitGroup{},
		backoff:             policy,
		protocol:            endpoint.Protocol,
		origin:              endpoint.Origin,
		lastRetryError:      nil,
		retryLock:           sync.Mutex{},
		shouldRetry:         shouldRetry,
		secrets:             secretsComp,
		expVars:             expVars,
		destMeta:            destMeta,
		isMRF:               endpoint.IsMRF,
		pipelineMonitor:     pipelineMonitor,
		utilization:         pipelineMonitor.MakeUtilizationMonitor(destMeta.MonitorTag(), instanceID),
		instanceID:          instanceID,
	}
}

func errorToTag(err error) string {
	if err == nil {
		return "none"
	}
	if _, ok := err.(*client.RetryableError); ok {
		return "retryable"
	}
	return "non-retryable"
}

// IsMRF indicates that this destination is a Multi-Region Failover destination.
func (d *Destination) IsMRF() bool {
	return d.isMRF
}

// Target is the address of the destination.
func (d *Destination) Target() string {
	return d.url
}

// Metadata returns the metadata of the destination
func (d *Destination) Metadata() *client.DestinationMetadata {
	return d.destMeta
}

// Start starts reading the input channel
func (d *Destination) Start(input chan *message.Payload, output chan *message.Payload, isRetrying chan bool) (stopChan <-chan struct{}) {
	stop := make(chan struct{})
	go d.run(input, output, stop, isRetrying)
	return stop
}

func (d *Destination) run(input chan *message.Payload, output chan *message.Payload, stopChan chan struct{}, isRetrying chan bool) {
	var startIdle = time.Now()

	for p := range input {
		d.utilization.Start()
		idle := float64(time.Since(startIdle) / time.Millisecond)
		d.expVars.AddFloat(expVarIdleMsMapKey, idle)
		tlmIdle.Add(idle, d.destMeta.TelemetryName())
		var startInUse = time.Now()

		d.sendConcurrent(p, output, isRetrying)

		inUse := float64(time.Since(startInUse) / time.Millisecond)
		d.expVars.AddFloat(expVarInUseMsMapKey, inUse)
		tlmInUse.Add(inUse, d.destMeta.TelemetryName())
		startIdle = time.Now()
		d.utilization.Stop()
	}
	// Wait for any pending concurrent sends to finish or terminate
	d.wg.Wait()

	d.updateRetryState(nil, isRetrying)
	stopChan <- struct{}{}
}

func (d *Destination) sendConcurrent(payload *message.Payload, output chan *message.Payload, isRetrying chan bool) {
	d.wg.Add(1)
	d.workerPool.run(func() destinationResult {
		result := d.sendAndRetry(payload, output, isRetrying)
		d.wg.Done()
		return result
	})
}

// Send sends a payload over HTTP,
func (d *Destination) sendAndRetry(payload *message.Payload, output chan *message.Payload, isRetrying chan bool) destinationResult {
	for {
		d.retryLock.Lock()
		nbErrors := d.nbErrors
		d.retryLock.Unlock()
		backoffDuration := d.backoff.GetBackoffDuration(nbErrors)
		blockedUntil := time.Now().Add(backoffDuration)
		if blockedUntil.After(time.Now()) {
			log.Warnf("%s: sleeping until %v before retrying. Backoff duration %s due to %d errors", d.url, blockedUntil, backoffDuration.String(), nbErrors)
			d.waitForBackoff(blockedUntil)
			metrics.RetryTimeSpent.Add(int64(backoffDuration))
			metrics.RetryCount.Add(1)
			metrics.TlmRetryCount.Add(1)
		}

		start := time.Now()
		err := d.unconditionalSend(payload)
		latency := time.Since(start)
		result := destinationResult{
			latency: latency,
			err:     err,
		}
		if errors.Is(err, errCredentialNotReady) {
			if !d.shouldRetry {
				// Unreliable destinations don't feed the auditor: drop this copy.
				metrics.DestinationLogsDropped.Add(d.host, payload.Count())
				metrics.TlmLogsDropped.Add(float64(payload.Count()), d.host)
				output <- payload
				return destinationResult{latency: latency}
			}
			// Never ack a payload this destination didn't send: that would let the auditor advance
			// past logs nobody delivered. Reporting retrying makes the worker skip this destination,
			// so other reliable destinations keep sending.
			d.markWaitingForCredential(err, isRetrying)
			if d.endpoint.AwaitsDelegatedAuthKey() {
				// Start the clock on every awaited wait, not just retry-episode starts:
				// a credential can turn pending mid-retry-episode (runtime config update
				// re-marking the entry, or a racing write reverting it to the directive).
				if d.startDelegatedAuthWait() {
					log.Infof("%s: queuing logs until delegated auth provides an API key", d.url)
				}
				if d.delegatedAuthWaitExceeded() {
					// The key may have landed since AwaitsDelegatedAuthKey checked: send it
					// rather than drop a payload whose credential is ready.
					if _, ready := d.endpoint.GetAPIKeyIfReady(); ready {
						continue
					}
					// The key has not arrived within the bound: the directive cannot resolve in
					// this process (malformed or unsupported provider, direct-send mode, config
					// stream without a scan) or the credential fetch is persistently failing.
					// Drop this copy without acking, with a dedicated metric so the stall is
					// distinguishable from other drops, until a key does arrive.
					d.noteDelegatedAuthTimeout()
					d.stopRetryingForDelegatedAuthDrop(isRetrying)
					metrics.DestinationLogsDropped.Add(d.host, payload.Count())
					metrics.TlmLogsDropped.Add(float64(payload.Count()), d.host)
					metrics.DestinationDelegatedAuthDropped.Add(d.host, payload.Count())
					metrics.TlmDestinationDelegatedAuthDropped.Add(float64(payload.Count()), d.host)
					return destinationResult{latency: latency}
				}
				// A key is on its way: queue the payload and recheck.
				d.waitForBackoff(time.Now().Add(credentialWaitInterval))
				continue
			}
			if _, ready := d.endpoint.GetAPIKeyIfReady(); ready {
				// The key arrived since unconditionalSend checked: send now.
				d.clearDelegatedAuthWait()
				continue
			}
			// No key will arrive (disabled until restart, or a setting nothing writes back): drop
			// this copy without acking rather than hold it forever.
			metrics.DestinationLogsDropped.Add(d.host, payload.Count())
			metrics.TlmLogsDropped.Add(float64(payload.Count()), d.host)
			return destinationResult{latency: latency}
		}

		if err != nil {
			metrics.DestinationErrors.Add(1)
			metrics.TlmDestinationErrors.Inc()

			// shouldRetry is false for serverless. This log line is too verbose for serverless so make it debug only.
			if d.shouldRetry {
				log.Warnf("Could not send payload: %v", err)
			} else {
				log.Debugf("Could not send payload: %v", err)
			}
		}

		if err == context.Canceled {
			d.updateRetryState(nil, isRetrying)
			return result
		}
		if d.shouldRetry {
			if d.updateRetryState(err, isRetrying) {
				continue
			}
		}

		if err != nil {
			// Permanent error, increment the logs dropped metric
			metrics.DestinationLogsDropped.Add(d.host, payload.Count())
			metrics.TlmLogsDropped.Add(float64(payload.Count()), d.host)
			if d.terminalLossOutput != nil {
				d.terminalLossOutput <- payload
				return result
			}
		} else {
			metrics.LogsSent.Add(payload.Count())
			metrics.TlmLogsSent.Add(float64(payload.Count()))
		}

		output <- payload
		return result
	}
}

func (d *Destination) unconditionalSend(payload *message.Payload) error {
	return d.unconditionalSendWithContext(d.destinationsContext.Context(), payload)
}

func (d *Destination) unconditionalSendWithContext(ctx context.Context, payload *message.Payload) (err error) {
	// Check shutdown first: a destination waiting for a credential would otherwise keep
	// retrying after the context is cancelled.
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	apiKey, ready := d.endpoint.GetAPIKeyIfReady()
	if !ready {
		return client.NewRetryableError(errCredentialNotReady)
	}
	defer func() {
		tlmSend.Inc(d.host, errorToTag(err))
	}()

	metrics.BytesSent.Add(int64(payload.UnencodedSize))
	var sourceTag string
	compressionKind := "none"

	if d.endpoint.UseCompression {
		compressionKind = d.endpoint.CompressionKind
	}

	if strings.Contains(d.Metadata().TelemetryName(), "logs") {
		sourceTag = "logs"
	} else {
		sourceTag = "epforwarder"
	}

	// Use GetAgentIdentityTag() to identify which agent is sending logs
	metrics.TlmBytesSent.Add(float64(payload.UnencodedSize), metrics.GetAgentIdentityTag(), sourceTag)
	metrics.EncodedBytesSent.Add(int64(len(payload.Encoded)))
	metrics.TlmEncodedBytesSent.Add(float64(len(payload.Encoded)), metrics.GetAgentIdentityTag(), sourceTag, compressionKind)

	req, err := http.NewRequest("POST", d.url, bytes.NewReader(payload.Encoded))
	if err != nil {
		// the request could not be built,
		// this can happen when the method or the url are valid.
		return err
	}

	req.Header.Set("DD-API-KEY", apiKey)
	req.Header.Set("Content-Type", d.contentType)
	req.Header.Set("User-Agent", "datadog-agent/"+version.AgentVersion)

	if payload.Encoding != "" {
		req.Header.Set("Content-Encoding", payload.Encoding)
	}
	if d.protocol != "" {
		req.Header.Set("DD-PROTOCOL", string(d.protocol))
	}
	if d.origin != "" {
		req.Header.Set("DD-EVP-ORIGIN", string(d.origin))
		req.Header.Set("DD-EVP-ORIGIN-VERSION", version.AgentVersion)
	}
	req.Header.Set("dd-message-timestamp", strconv.FormatInt(getMessageTimestamp(payload.MessageMetas), 10))
	then := time.Now()
	req.Header.Set("dd-current-timestamp", strconv.FormatInt(then.UnixMilli(), 10))
	for k, v := range d.endpoint.ExtraHTTPHeaders {
		req.Header.Set(k, v)
	}

	req = req.WithContext(ctx)
	resp, err := d.client.Do(req)
	latency := time.Since(then).Milliseconds()
	metrics.TlmSenderLatency.Observe(float64(latency))
	metrics.SenderLatency.Set(latency)

	if err != nil {
		if ctx.Err() == context.Canceled {
			return ctx.Err()
		}
		// most likely a network or a connect error, the callee should retry.
		return client.NewRetryableError(err)
	}

	defer resp.Body.Close()
	response, err := io.ReadAll(resp.Body)
	if err != nil {
		if d.terminalLossOutput == nil {
			// Preserve exact pre-existing legacy and base-group behavior outside
			// routed endpoint-filtering outcome mode.
			log.Debugf("Server closed or terminated the connection after serving the request with err %v", err)
			return err
		}
		if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
			return context.Canceled
		}
		if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
			log.Debugf("Server closed or terminated the connection after serving the request with err %v", err)
			return client.NewRetryableError(err)
		}
		log.Debugf("Response body read failed for HTTP status %d: %v", resp.StatusCode, err)
	}
	log.Tracef("Log payload sent to %s. Response resolved with protocol %s in %d ms", d.url, resp.Proto, latency)

	metrics.DestinationHTTPRespByStatusAndURL.Add(strconv.Itoa(resp.StatusCode), 1)
	metrics.TlmDestinationHTTPRespByStatusAndURL.Inc(strconv.Itoa(resp.StatusCode), d.url)

	if resp.StatusCode >= http.StatusBadRequest {
		log.Warnf("failed to post http payload. code=%d, url=%s, EvP track type=%s, content type=%s, EvP category=%s, origin=%s, response=%s", resp.StatusCode, d.url, d.endpoint.TrackType, d.contentType, d.destMeta.EvpCategory(), d.origin, string(response))
	}
	if resp.StatusCode == http.StatusForbidden &&
		d.secrets.IsValueFromSecret(d.endpoint.GetAPIKey()) &&
		d.secrets.Refresh() {
		return client.NewRetryableError(fmt.Errorf("%w: %s", errServer, resp.Status))
	} else if resp.StatusCode == http.StatusBadRequest ||
		resp.StatusCode == http.StatusUnauthorized ||
		resp.StatusCode == http.StatusForbidden ||
		resp.StatusCode == http.StatusRequestEntityTooLarge {
		tlmDropped.Inc()
		return fmt.Errorf("%w: %s", errClient, resp.Status)
	} else if d.terminalLossOutput != nil && (resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices) {
		return client.NewRetryableError(fmt.Errorf("%w: %s", errServer, resp.Status))
	} else if resp.StatusCode > http.StatusBadRequest {
		return client.NewRetryableError(fmt.Errorf("%w: %s", errServer, resp.Status))
	}
	d.pipelineMonitor.ReportComponentEgress(payload, d.destMeta.MonitorTag(), d.instanceID)
	return nil
}

// markWaitingForCredential reports this destination as retrying without growing the backoff.
func (d *Destination) markWaitingForCredential(err error, isRetrying chan bool) {
	d.retryLock.Lock()
	defer d.retryLock.Unlock()
	started := d.lastRetryError == nil
	if isRetrying != nil && started {
		isRetrying <- true
	}
	d.lastRetryError = err
}

func (d *Destination) updateRetryState(err error, isRetrying chan bool) bool {
	d.retryLock.Lock()
	defer d.retryLock.Unlock()

	if _, ok := err.(*client.RetryableError); ok {
		d.nbErrors = d.backoff.IncError(d.nbErrors)
		if isRetrying != nil && d.lastRetryError == nil {
			isRetrying <- true
		}
		d.lastRetryError = err
		// A retryable send error means the credential was ready: the delegated-auth
		// pending episode is over, so a later pending wait gets a fresh clock instead
		// of dropping on a stale one.
		d.pendingDelegatedAuthSince = time.Time{}
		d.pendingDelegatedAuthTimeoutSeen = false

		return true
	}
	d.nbErrors = d.backoff.DecError(d.nbErrors)
	if isRetrying != nil && d.lastRetryError != nil {
		isRetrying <- false
	}
	d.lastRetryError = nil
	d.pendingDelegatedAuthSince = time.Time{}
	d.pendingDelegatedAuthTimeoutSeen = false

	return false
}

func httpClientFactory(cfg pkgconfigmodel.Reader, timeoutOverride time.Duration) func() *http.Client {
	var transport *http.Transport

	transportConfig := cfg.Get("logs_config.http_protocol")
	timeout := timeoutOverride
	if timeout == NoTimeoutOverride {
		timeout = time.Second * time.Duration(cfg.GetInt("logs_config.http_timeout"))
	}

	// Configure transport based on user setting
	switch transportConfig {
	case "http1":
		// Use default ALPN auto-negotiation to negotiate up to http/1.1
		transport = httputils.CreateHTTPTransport(cfg)
	case "auto":
		fallthrough
	default:
		if cfg.Get("logs_config.http_protocol") != "auto" {
			log.Warnf("Invalid http_protocol '%v', falling back to 'auto'", transportConfig)
		}
		// Use default ALPN auto-negotiation and negotiate to HTTP/2 if possible, if not it will automatically fallback to best available protocol
		transport = httputils.CreateHTTPTransport(cfg, httputils.WithHTTP2())
	}

	return func() *http.Client {
		client := &http.Client{
			Timeout: timeout,
			// reusing core agent HTTP transport to benefit from proxy settings.
			Transport: transport,
		}

		return client
	}
}

// buildURL buils a url from a config endpoint.
func buildURL(endpoint config.Endpoint) string {
	var scheme string
	if endpoint.UseSSL() {
		scheme = "https"
	} else {
		scheme = "http"
	}
	var address string
	if endpoint.Port != 0 {
		address = hostport.Join(endpoint.Host, strconv.Itoa(endpoint.Port))
	} else {
		address = endpoint.Host
	}
	url := url.URL{
		Scheme: scheme,
		Host:   address,
	}
	if endpoint.Version == config.EPIntakeVersion2 && endpoint.TrackType != "" {
		url.Path = fmt.Sprintf("%s/api/v2/%s", endpoint.PathPrefix, endpoint.TrackType)
	} else {
		url.Path = endpoint.PathPrefix + "/v1/input"
	}
	return url.String()
}

func getMessageTimestamp(messages []*message.MessageMetadata) int64 {
	timestampNanos := int64(-1)
	if len(messages) > 0 {
		timestampNanos = messages[len(messages)-1].IngestionTimestamp
	}
	return timestampNanos / int64(time.Millisecond/time.Nanosecond)
}

func prepareCheckConnectivity(endpoint config.Endpoint, cfg pkgconfigmodel.Reader, timeoutOverride time.Duration) (*client.DestinationsContext, *Destination) {
	ctx := client.NewDestinationsContext()
	destination := newDestination(endpoint, JSONContentType, ctx, timeoutOverride, false, client.NewNoopDestinationMetadata(), cfg, 1, 1, metrics.NewNoopPipelineMonitor(""), "", secretsnoopimpl.NewComponent().Comp)

	return ctx, destination
}

func completeCheckConnectivity(ctx *client.DestinationsContext, destination *Destination) error {
	ctx.Start()
	defer ctx.Stop()
	return destination.unconditionalSend(&emptyJSONPayload)
}

// classifyConnectivityError maps a connectivity-check error to a stable failure_cause tag value.
// The returned string is one of: dns, tls, timeout, connection, http_status, other.
//
// These values are designed to be stable over time so that dashboards and monitors that
// filter on failure_cause=<X> remain valid across agent upgrades.
//
// *client.RetryableError implements Unwrap, so errors.Is and errors.As can traverse it.
// This lets us correctly classify wrapped HTTP-status sentinels (errServer/errClient)
// and wrapped *url.Error chains without falling back to fragile message-string matching.
func classifyConnectivityError(err error) string {
	if err == nil {
		return ""
	}

	// HTTP status errors (errClient / errServer) — match both the direct sentinel
	// and the wrapped form produced by client.NewRetryableError(errServer) on 5xx
	// responses and the secret-backed 403 refresh path.
	if errors.Is(err, errClient) || errors.Is(err, errServer) {
		return metrics.FailureCauseHTTPStatus
	}

	// Attempt to classify via *url.Error. errors.As traverses RetryableError now,
	// so this catches both the direct url.Error case and the wrapped one.
	if cause := classifyURLError(err); cause != metrics.FailureCauseOther {
		return cause
	}

	// Fall back to message-string heuristics for any error type we don't recognise
	// structurally (defensive — shouldn't fire on common paths now that Unwrap exists).
	return classifyErrorMessage(err.Error())
}

// classifyURLError inspects a *url.Error and its inner error chain and returns a
// failure_cause tag value, or "other" if the error is not a *url.Error.
func classifyURLError(err error) string {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return metrics.FailureCauseOther
	}

	// Timeout covers both dial timeout and request deadline exceeded.
	if urlErr.Timeout() {
		return metrics.FailureCauseTimeout
	}

	inner := urlErr.Err

	// DNS: *net.DNSError — check before OpError since DNSError is more specific.
	var dnsErr *net.DNSError
	if errors.As(inner, &dnsErr) {
		if dnsErr.Timeout() {
			return metrics.FailureCauseTimeout
		}
		return metrics.FailureCauseDNS
	}

	// TCP connect errors: *net.OpError wrapping syscall errors.
	var opErr *net.OpError
	if errors.As(inner, &opErr) {
		if opErr.Op == "dial" || opErr.Op == "connect" {
			return metrics.FailureCauseConnection
		}
	}

	// TLS errors: tls.AlertError is a byte type, not a pointer.
	var tlsAlert tls.AlertError
	if errors.As(inner, &tlsAlert) {
		return metrics.FailureCauseTLS
	}

	// Guard against malformed *url.Error{Err: nil} from third-party transports.
	if inner == nil {
		return metrics.FailureCauseOther
	}

	return classifyErrorMessage(inner.Error())
}

// classifyErrorMessage classifies an error based on its message string.
// This is a fallback for error types that cannot be type-asserted (e.g. when the
// underlying error is wrapped in a type that lacks Unwrap).
// The message is lowercased before matching so that mixed-case messages from
// custom transports, Windows resolvers, or third-party middleware are handled correctly.
func classifyErrorMessage(msg string) string {
	msg = strings.ToLower(msg)
	if strings.Contains(msg, "x509") ||
		strings.Contains(msg, "certificate") ||
		strings.Contains(msg, "tls") {
		return metrics.FailureCauseTLS
	}
	if strings.Contains(msg, "no such host") ||
		strings.Contains(msg, "dns") ||
		strings.Contains(msg, "lookup") {
		return metrics.FailureCauseDNS
	}
	if strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "timed out") ||
		strings.Contains(msg, "deadline exceeded") {
		return metrics.FailureCauseTimeout
	}
	if strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "connect:") {
		return metrics.FailureCauseConnection
	}
	return metrics.FailureCauseOther
}

// CheckConnectivity check if sending logs through HTTP works
func CheckConnectivity(endpoint config.Endpoint, cfg pkgconfigmodel.Reader) config.HTTPConnectivity {
	log.Info("Checking HTTP connectivity...")
	// Use a short 5s timeout because this check is done synchronously during the agent bootstrap sequence
	ctx, destination := prepareCheckConnectivity(endpoint, cfg, time.Second*5)
	log.Infof("Sending HTTP connectivity request to %s...", destination.url)
	err := completeCheckConnectivity(ctx, destination)
	if err != nil {
		cause := classifyConnectivityError(err)
		log.Warnf("HTTP connectivity failure: %v (failure_cause=%s)", err, cause)
		metrics.TlmHTTPConnectivityFailure.Inc(cause)
	} else {
		log.Info("HTTP connectivity successful")
	}
	return err == nil
}

// CheckConnectivityDiagnose checks HTTP connectivity to an endpoint and returns the URL and any errors for diagnostic purposes
func CheckConnectivityDiagnose(endpoint config.Endpoint, cfg pkgconfigmodel.Reader) (url string, err error) {
	// Use the configured logs_config.http_timeout (default 10s) rather than the short 5s bootstrap timeout
	ctx, destination := prepareCheckConnectivity(endpoint, cfg, NoTimeoutOverride)
	return destination.url, completeCheckConnectivity(ctx, destination)
}

func (d *Destination) waitForBackoff(blockedUntil time.Time) {
	ctx, cancel := context.WithDeadline(d.destinationsContext.Context(), blockedUntil)
	defer cancel()
	<-ctx.Done()
}
