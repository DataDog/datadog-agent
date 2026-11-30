// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	stdlog "log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/datadog-agent/pkg/trace/log"
	"github.com/DataDog/datadog-go/v5/statsd"
)

const (
	// profilingURLTemplate specifies the template for obtaining the profiling URL along with the site.
	profilingURLTemplate = config.ProfilingEndpointPrefix + "%s" + config.ProfilingEndpointPath
	// profilingURLDefault specifies the default intake API URL.
	profilingURLDefault = config.ProfilingEndpointPrefix + "datadoghq.com" + config.ProfilingEndpointPath
	// profilingV1EndpointSuffix suffix identifying a user-configured V1 endpoint
	profilingV1EndpointSuffix = "v1/input"
)

// profilingEndpoints returns the profiling intake urls and their corresponding
// api keys based on agent configuration. Unless the main endpoint is skipped
// via MainEndpointMode, it is returned as the first element in the slice.
func profilingEndpoints(conf *config.AgentConfig) (urls []*url.URL, apiKeys []*config.Endpoint, err error) {
	if conf.ProfilingProxy.MainEndpointMode == config.ProfilingMainEndpointSend {
		main := mainProfilingURL(conf)
		u, err := url.Parse(main)
		if err != nil {
			// if the main intake URL is invalid we don't use additional endpoints
			return nil, nil, fmt.Errorf("error parsing main profiling intake URL %s: %v", main, err)
		}
		urls = append(urls, u)
		apiKeys = append(apiKeys, &config.Endpoint{APIKey: conf.APIKey()})
	}

	if extra := conf.ProfilingProxy.AdditionalEndpoints; extra != nil {
		// Iterate AdditionalEndpoints in sorted order so the target slice is
		// deterministic across restarts. multiTransport.RoundTrip returns the
		// response from index 0 to the client; without sorting, when the main
		// endpoint is skipped the "primary" additional endpoint would be picked
		// at random from Go's map iteration order.
		endpoints := make([]string, 0, len(extra))
		for endpoint := range extra {
			endpoints = append(endpoints, endpoint)
		}
		sort.Strings(endpoints)
		for _, endpoint := range endpoints {
			u, err := url.Parse(endpoint)
			if err != nil {
				log.Errorf("Error parsing additional profiling intake URL %s: %v", endpoint, err)
				continue
			}
			for index, key := range extra[endpoint] {
				urls = append(urls, u)
				apiKeys = append(apiKeys, conf.AdditionalEndpoint("apm_config.profiling_additional_endpoints", endpoint, key, index))
			}
		}
	}
	if len(urls) == 0 {
		return nil, nil, errors.New("profiling proxy has no valid endpoints configured")
	}
	return urls, apiKeys, nil
}

// mainProfilingURL returns the main profiling intake URL, preferring an
// explicit DDURL override, then deriving from Site, then falling back to the
// default intake.
func mainProfilingURL(conf *config.AgentConfig) string {
	if v := conf.ProfilingProxy.DDURL; v != "" {
		if strings.HasSuffix(v, profilingV1EndpointSuffix) {
			log.Warnf("The configured url %s for apm_config.profiling_dd_url is deprecated. "+
				"The updated endpoint path is /api/v2/profile.", v)
		}
		return v
	}
	// The component config loader resolves DDURL. Keep the Site/default fallback
	// for standalone pkg/trace callers that construct AgentConfig directly.
	if conf.Site != "" {
		return fmt.Sprintf(profilingURLTemplate, conf.Site)
	}
	return profilingURLDefault
}

// profileProxyHandler returns a new HTTP handler which will proxy requests to the profiling intakes.
// If the main intake URL can not be computed because of config, the returned handler will always
// return http.StatusInternalServerError along with a clarification.
func (r *HTTPReceiver) profileProxyHandler() http.Handler {
	targets, keys, err := profilingEndpoints(r.conf)
	if err != nil {
		return errorHandler(err)
	}
	var tags strings.Builder
	tags.WriteString(fmt.Sprintf("host:%s,default_env:%s,agent_version:%s", r.conf.Hostname, r.conf.DefaultEnv, r.conf.AgentVersion))

	if orch := r.conf.FargateOrchestrator; orch != config.OrchestratorUnknown {
		tags.WriteString(",orchestrator:fargate_" + strings.ToLower(string(orch)))
	}
	// Add any additional environment-identifying tags
	for k, v := range r.conf.AdditionalProfileTags {
		tags.WriteString(fmt.Sprintf(",%s:%s", k, v))
	}

	return newProfileProxy(r.conf, targets, keys, tags.String(), r.statsd)
}

func errorHandler(err error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		msg := fmt.Sprintf("Profile forwarder is OFF: %v", err)
		http.Error(w, msg, http.StatusInternalServerError)
	})
}

// isRetryableBodyReadError determines if a body read error should be retried
func isRetryableBodyReadError(err error) bool {
	if err == nil {
		return false
	}

	// Check for specific connection errors during body read
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if opErr.Op == "read" {
			return true
		}
	}

	// Check for network-level errors that might be transient
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout()
	}

	// Check for context cancellation (might be transient)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// Default to false, this covers EOF and other stream-related errors
	return false
}

// newProfileProxy creates an http.ReverseProxy which can forward requests to
// one or more endpoints.
//
// The endpoint URLs are passed in through the targets slice. Each endpoint
// must have a corresponding API key in the same position in the keys slice.
//
// The tags will be added as a header to all proxied requests.
// For more details please see multiTransport.
func newProfileProxy(conf *config.AgentConfig, targets []*url.URL, keys []*config.Endpoint, tags string, statsd statsd.ClientInterface) *httputil.ReverseProxy {
	cidProvider := NewContainerIDProviderFromConfig(conf)
	rewrite := func(req *httputil.ProxyRequest) {
		req.SetXForwarded()
		req.Out.Header.Set("Via", "trace-agent "+conf.AgentVersion)
		containerID := cidProvider.GetContainerID(req.In.Context(), req.In.Header)
		if ctags := getContainerTags(conf.ContainerTags, containerID); ctags != "" {
			ctagsHeader := normalizeHTTPHeader(ctags)
			req.Out.Header.Set("X-Datadog-Container-Tags", ctagsHeader)
			log.Debugf("Setting header X-Datadog-Container-Tags=%s for profiles proxy", ctagsHeader)
		}
		req.Out.Header.Set("X-Datadog-Additional-Tags", tags)
		log.Debugf("Setting header X-Datadog-Additional-Tags=%s for profiles proxy", tags)
		_ = statsd.Count("datadog.trace_agent.profile", 1, nil, 1)
		// URL, Host and key are set in the transport for each outbound request
	}
	transport := conf.NewHTTPTransport()
	// The intake's connection timeout is 60 seconds, which is similar to the default profiling periodicity of our
	// tracers. When a new profile upload is simultaneous to the intake closing the connection, Go's ReverseProxy
	// returns a 502 error to the tracer. Ensuring that the agent closes the connection before the intake solves this
	// race condition. A value of 47 was chosen as it's a prime number which doesn't divide 60, reducing the risk of
	// overlap with other timeouts or periodicities. It provides sufficient buffer time compared to 60, whilst still
	// allowing connection reuse for tracer setups that upload multiple profiles per minute.
	transport.IdleConnTimeout = 47 * time.Second
	ptransport := newProfilingTransport(transport)
	logger := log.NewThrottled(5, 10*time.Second) // limit to 5 messages every 10 seconds
	return &httputil.ReverseProxy{
		Rewrite:      rewrite,
		ErrorLog:     stdlog.New(logger, "profiling.Proxy: ", 0),
		Transport:    &multiTransport{rt: ptransport, targets: targets, keys: keys, maxRequestBytes: conf.ProfilingProxy.MaxRequestBytes},
		ErrorHandler: handleProxyError,
	}
}

// handleProxyError handles errors from the profiling reverse proxy with appropriate
// HTTP status codes and comprehensive logging.
func handleProxyError(w http.ResponseWriter, r *http.Request, err error) {
	// Extract useful context for logging
	var payloadSize int64
	if r.ContentLength > 0 {
		payloadSize = r.ContentLength
	} else if r.Body != nil {
		// For chunked uploads, ContentLength is 0 but there might still be a body
		// Try to get a size estimate, but don't consume the body as it may have already been read
		payloadSize = -1 // Indicate chunked/unknown size
	}

	var timeoutSetting time.Duration
	if deadline, ok := r.Context().Deadline(); ok {
		timeoutSetting = time.Until(deadline)
	}

	// Determine appropriate HTTP status code based on error type
	var statusCode int
	var errorType string

	if errors.Is(err, context.DeadlineExceeded) {
		// Context deadline exceeded during request processing
		// This typically means the client was too slow uploading the request body
		statusCode = http.StatusRequestTimeout // 408 (client timeout)
		errorType = "request timeout"
	} else if isRetryableBodyReadError(err) {
		// Check if this is specifically a timeout error
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			statusCode = http.StatusRequestTimeout // 408 (client timeout)
			errorType = "body read timeout"
		} else {
			statusCode = http.StatusServiceUnavailable // 503 (other retryable errors)
			errorType = "retryable body read error"
		}
	} else { // default case
		statusCode = http.StatusBadGateway // 502 (default)
		errorType = "transport error"
	}

	payloadSizeStr := "chunked"
	if payloadSize != -1 {
		payloadSizeStr = strconv.FormatInt(payloadSize, 10)
	}

	// Single comprehensive log with all context
	if errors.Is(err, context.Canceled) && errors.Is(r.Context().Err(), context.Canceled) {
		log.Debugf("profiling proxy: client disconnected before the proxy received an intake response for %s %s - payload_size=%s timeout_remaining=%v error=%v",
			r.Method, r.URL.Path, payloadSizeStr, timeoutSetting, err)
	} else {
		log.Warnf("profiling proxy error: %s (%d) for %s %s - payload_size=%s timeout_remaining=%v error=%v",
			errorType, statusCode, r.Method, r.URL.Path, payloadSizeStr, timeoutSetting, err)
	}

	w.WriteHeader(statusCode)
	if _, writeErr := w.Write([]byte(err.Error())); writeErr != nil {
		log.Debugf("Failed to write error response body: %v", writeErr)
	}
}

// multiTransport sends HTTP requests to multiple targets using an
// underlying http.RoundTripper. API keys are set separately for each target.
// When multiple endpoints are in use the response from the main endpoint
// is proxied back to the client, while for all aditional endpoints the
// response is discarded. There is no de-duplication done between endpoint
// hosts or api keys.
type multiTransport struct {
	rt              http.RoundTripper
	targets         []*url.URL
	keys            []*config.Endpoint
	maxRequestBytes int64
}

func (m *multiTransport) RoundTrip(req *http.Request) (rresp *http.Response, rerr error) {
	targets, keys := readyProxyEndpoints(m.targets, m.keys)
	if len(targets) == 0 {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, errNoReadyProxyEndpoint
	}
	setTarget := func(r *http.Request, u *url.URL, apiKey string) {
		r.Host = u.Host
		r.URL = u
		r.Header.Set("DD-API-KEY", apiKey)
	}
	defer func() {
		// Hack for backwards-compatibility
		// The old v1/input endpoint responded with 200 and as this handler
		// is just a proxy to existing clients, some clients break on
		// encountering a 202 response when proxying for the new api/v2/profile endpoints.
		if rresp != nil && rresp.StatusCode == http.StatusAccepted {
			rresp.Status = http.StatusText(http.StatusOK)
			rresp.StatusCode = http.StatusOK
		}
	}()
	if len(targets) == 1 {
		setTarget(req, targets[0], keys[0])
		rresp, rerr = m.rt.RoundTrip(req)
		// Avoid sub-sequent requests from getting a use of closed network connection error
		if rerr != nil && req.Body != nil {
			req.Body.Close()
		}
		return rresp, rerr
	}
	body, err := replayableBody(req, m.maxRequestBytes)
	if err != nil {
		return nil, err
	}
	for i, u := range targets {
		newreq := req.Clone(req.Context())
		newreq.Body = body()
		setTarget(newreq, u, keys[i])
		if i == 0 {
			// given the way we construct the list of targets the main endpoint
			// will be the first one called, we return its response and error
			rresp, rerr = m.rt.RoundTrip(newreq)
			continue
		}

		if resp, err := m.rt.RoundTrip(newreq); err == nil {
			// we discard responses for all subsequent requests
			io.Copy(io.Discard, resp.Body) //nolint:errcheck
			resp.Body.Close()
		} else {
			log.Error(err)
		}
	}
	return rresp, rerr
}

// profilingTransport wraps an *http.Transport to improve connection hygiene after
// response body copy errors by flushing idle connections and forcing the next
// outbound request to close instead of reusing a possibly bad connection.
type profilingTransport struct {
	*http.Transport
	forceCloseNext atomic.Bool
}

func newProfilingTransport(transport *http.Transport) *profilingTransport {
	return &profilingTransport{Transport: transport}
}

func (p *profilingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// If a previous response body read error occurred, force this request to not reuse connections.
	if p.forceCloseNext.Load() {
		// Clone to avoid mutating caller's request.
		req = req.Clone(req.Context())
		req.Close = true
		req.Header.Set("Connection", "close")
		p.forceCloseNext.Store(false)
	}

	resp, err := p.Transport.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}

	// Wrap the response body to detect mid-stream read errors during reverse proxy copy.
	origBody := resp.Body
	resp.Body = &readTrackingBody{
		ReadCloser: origBody,
		onReadError: func(rerr error) {
			if rerr != nil && rerr != io.EOF {
				p.CloseIdleConnections()
				p.forceCloseNext.Store(true)
				log.Warnf("profiling proxy: upstream body read error detected, flushed idle conns and will force close on next request: %v", rerr)
			}
		},
	}
	return resp, nil
}

type readTrackingBody struct {
	io.ReadCloser
	onReadError func(error)
}

func (b *readTrackingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && b.onReadError != nil {
		b.onReadError(err)
	}
	return n, err
}
