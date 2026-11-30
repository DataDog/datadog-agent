// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/DataDog/datadog-go/v5/statsd"

	"github.com/DataDog/datadog-agent/pkg/trace/api/apiutil"
	"github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/datadog-agent/pkg/trace/log"
)

// measuringTransport is a transport that emits count and timing metrics
// prefixed with a prefix and decorated with tags.
type measuringTransport struct {
	rt     http.RoundTripper
	prefix string
	tags   []string
	statsd statsd.ClientInterface
}

// newMeasuringTransport creates a measuringTransport wrapping another round
// tripper emitting metrics.
func newMeasuringTransport(rt http.RoundTripper, prefix string, tags []string, statsd statsd.ClientInterface) *measuringTransport {
	return &measuringTransport{rt, prefix, tags, statsd}
}

// RoundTrip makes an HTTP round trip measuring request count and timing.
func (m *measuringTransport) RoundTrip(req *http.Request) (rres *http.Response, rerr error) {
	defer func(start time.Time) {
		_ = m.statsd.Count(m.prefix+".proxy_request", 1, m.tags, 1)
		_ = m.statsd.Timing(m.prefix+".proxy_request_duration_ms", time.Since(start), m.tags, 1)
		if rerr != nil {
			tags := append(m.tags, "error:"+fmt.Sprintf("%T", rerr))
			_ = m.statsd.Count(m.prefix+".proxy_request_error", 1, tags, 1)
		}
	}(time.Now())
	return m.rt.RoundTrip(req)
}

// forwardingTransport is an HTTP transport wraps another transport that
// forwards a request to multiple endpoints. The first target in the targets
// slice is considered the main endpoint. Only the main endpoints response will
// be returned to the client. Responses of additional endpoints in the targets
// slice are dropped. Errors on additional endpoints will be logged.
type forwardingTransport struct {
	rt              http.RoundTripper
	targets         []*url.URL
	keys            []*config.Endpoint
	logger          *log.ThrottledLogger
	maxRequestBytes int64
}

// newForwardingTransport creates a new forwardingTransport, wrapping another
// round tripper with a main endpoint and additional endpoints to forwards the
// request to.
func newForwardingTransport(
	rt http.RoundTripper,
	mainEndpoint *url.URL,
	mainEndpointKey string,
	additionalEndpoints map[string][]string,
	conf *config.AgentConfig,
	configKey string,
	maxRequestBytes int64,
) *forwardingTransport {
	targets := []*url.URL{mainEndpoint}
	apiKeys := []*config.Endpoint{{APIKey: mainEndpointKey}}
	for endpoint, keys := range additionalEndpoints {
		u, err := url.Parse(endpoint)
		if err != nil {
			log.Errorf("Error parsing additional intake URL %s: %v", endpoint, err)
			continue
		}
		for index, key := range keys {
			targets = append(targets, u)
			apiKeys = append(apiKeys, conf.AdditionalEndpoint(configKey, endpoint, key, index))
		}
	}
	return &forwardingTransport{rt: rt, targets: targets, keys: apiKeys, logger: log.NewThrottled(10, 10*time.Second), maxRequestBytes: maxRequestBytes}
}

// RoundTrip makes an HTTP round trip forwarding one request to multiple
// additional endpoints.
func (m *forwardingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	targets, keys := readyProxyEndpoints(m.targets, m.keys)
	if len(targets) == 0 {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, errNoReadyProxyEndpoint
	}
	setTarget := func(r *http.Request, u *url.URL, apiKey string) {
		q := r.URL.Query()
		target := *u
		target.RawQuery = q.Encode()
		r.Host = target.Host
		r.URL = &target
		r.Header.Set("DD-API-KEY", apiKey)
	}
	// Use the configured count so MaxRequestBytes does not change when a pending key resolves.
	if len(m.targets) == 1 {
		setTarget(req, targets[0], keys[0])
		return m.rt.RoundTrip(req)
	}

	var body []byte
	if req.Body != nil {
		req.Body = apiutil.NewLimitedReader(req.Body, m.maxRequestBytes)
		slurp, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		body = slurp
	}

	roundTripAdditional := func(req *http.Request) {
		resp, err := m.rt.RoundTrip(req)
		if err == nil {
			// we discard responses for all subsequent requests
			io.Copy(io.Discard, resp.Body) //nolint:errcheck
		} else {
			m.logger.Error("error forwarding request to %s: %v", req.URL, err)
		}
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
	}
	additionalCtx := context.WithoutCancel(req.Context())
	if deadline, ok := req.Context().Deadline(); ok {
		var cancel context.CancelFunc
		additionalCtx, cancel = context.WithDeadline(additionalCtx, deadline)
		defer cancel()
	}
	var wg sync.WaitGroup
	for i, u := range targets {
		if i == 0 {
			continue
		}
		newreq := req.Clone(additionalCtx)
		if body != nil {
			newreq.Body = io.NopCloser(bytes.NewReader(body))
		}
		setTarget(newreq, u, keys[i])
		wg.Add(1)
		go func() {
			defer wg.Done()
			roundTripAdditional(newreq)
		}()
	}
	setTarget(req, targets[0], keys[0])
	if body != nil {
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	res, err := m.rt.RoundTrip(req)
	wg.Wait()
	return res, err
}

// newMeasuringForwardingTransport creates a forwardingTransport wrapped in a measuringTransport.
func newMeasuringForwardingTransport(
	rt http.RoundTripper,
	mainEndpoint *url.URL,
	mainEndpointKey string,
	additionalEndpoints map[string][]string,
	conf *config.AgentConfig,
	configKey string,
	maxRequestBytes int64,
	metricPrefix string,
	metricTags []string,
	statsd statsd.ClientInterface,
) http.RoundTripper {
	forwardingTransport := newForwardingTransport(rt, mainEndpoint, mainEndpointKey, additionalEndpoints, conf, configKey, maxRequestBytes)
	return newMeasuringTransport(forwardingTransport, metricPrefix, metricTags, statsd)
}

// replayableBody buffers req.Body so it can be sent to several endpoints. When
// req.Body is nil the returned func yields an untyped nil, since a non-nil empty
// body would be sent chunked.
func replayableBody(req *http.Request, maxBytes int64) (func() io.ReadCloser, error) {
	if req.Body == nil {
		return func() io.ReadCloser { return nil }, nil
	}
	slurp, err := io.ReadAll(apiutil.NewLimitedReader(req.Body, maxBytes))
	if err != nil {
		return nil, err
	}
	return func() io.ReadCloser { return io.NopCloser(bytes.NewReader(slurp)) }, nil
}

var errNoReadyProxyEndpoint = errors.New("no proxy endpoint has a resolved API key")

// readyProxyEndpoints takes one credential snapshot per destination for this request.
func readyProxyEndpoints(targets []*url.URL, endpoints []*config.Endpoint) ([]*url.URL, []string) {
	readyTargets := make([]*url.URL, 0, len(targets))
	keys := make([]string, 0, len(targets))
	for i, endpoint := range endpoints {
		if key, ready := endpoint.GetAPIKeyIfReady(); ready {
			readyTargets = append(readyTargets, targets[i])
			keys = append(keys, key)
		}
	}
	return readyTargets, keys
}
