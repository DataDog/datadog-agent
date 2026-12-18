// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package metadata submits metric descriptions and units to the Datadog
// metric metadata API: https://docs.datadoghq.com/api/latest/metrics/#edit-metric-metadata
package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/hashicorp/golang-lru/v2/simplelru"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/config/confighttp"
	"go.uber.org/zap"
	"golang.org/x/time/rate"
)

const (
	// rateLimitRequests per rateLimitInterval cap the requests to the API, retries included.
	rateLimitRequests = 200
	rateLimitInterval = 20 * time.Second
	// queueSize is the maximum number of metadata waiting to be sent.
	queueSize = 1000
	// cacheSize is the number of metrics whose last submitted metadata the cache remembers.
	cacheSize = 1 << 17
	// maxTries caps the attempts to send each metadata.
	maxTries = 5
	// updateCooldown is the minimum time between metadata updates for a metric.
	updateCooldown = 30 * time.Minute
	// maxResponseSize caps the bytes read from a response body.
	maxResponseSize = 1 << 16
	// maxRateLimitReset is the longest rate limit reset to wait for instead of backing off.
	maxRateLimitReset = 5 * time.Minute
)

// Metadata is the metadata of a metric.
type Metadata struct {
	Name        string
	Description string
	Unit        string
}

// sentMetadata is a hash of sent metadata and the time it was sent, in Unix nanoseconds.
type sentMetadata struct {
	hash uint64
	at   int64
}

// request is the body of a metric metadata update.
// The API clears omitted fields, so [Submitter.merge] fills them from the current metadata.
type request struct {
	Description    string  `json:"description"`
	ShortName      *string `json:"short_name,omitempty"`
	Type           *string `json:"type,omitempty"`
	Unit           *string `json:"unit,omitempty"`
	PerUnit        *string `json:"per_unit,omitempty"`
	StatsdInterval *int64  `json:"statsd_interval,omitempty"`
}

// Submitter sends metric metadata to the Datadog API from a single worker.
// It uses a cache to reduce the rate at which descriptions are submitted.
type Submitter struct {
	set       component.TelemetrySettings
	clientCfg confighttp.ClientConfig
	endpoint  string
	apiKey    string
	appKey    string

	mu sync.Mutex
	// pending holds the metadata last queued for each metric that is waiting to be sent.
	pending map[string]Metadata
	// sent holds the last sent metadata per hashed metric name, including metadata the API rejected.
	// Hashes save memory; a collision only skips an update.
	sent  *simplelru.LRU[uint64, sentMetadata]
	seed  maphash.Seed
	queue chan Metadata
	now   func() time.Time

	limiter *rate.Limiter
	backOff backoff.BackOff

	cancel context.CancelFunc
	done   chan struct{}
}

// NewSubmitter creates a [Submitter].
func NewSubmitter(set component.TelemetrySettings, clientCfg confighttp.ClientConfig, endpoint, apiKey, appKey string) (*Submitter, error) {
	sent, err := simplelru.NewLRU[uint64, sentMetadata](cacheSize, nil)
	if err != nil {
		return nil, err
	}
	return &Submitter{
		set:       set,
		clientCfg: clientCfg,
		endpoint:  endpoint,
		apiKey:    apiKey,
		appKey:    appKey,
		pending:   make(map[string]Metadata),
		sent:      sent,
		seed:      maphash.MakeSeed(),
		queue:     make(chan Metadata, queueSize),
		now:       time.Now,
		limiter:   rate.NewLimiter(rate.Every(rateLimitInterval/rateLimitRequests), 1),
		backOff:   backoff.NewExponentialBackOff(),
	}, nil
}

// Submit queues each metadata in ms that changed since it was last sent,
// unless its metric is pending or was sent less than updateCooldown ago.
// It never blocks: it drops metadata if the queue is full.
// It starts at a random metric in ms, so Collectors receiving the same
// payloads don't all send the same metrics first.
func (s *Submitter) Submit(ms ...Metadata) {
	if len(ms) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var dropped int
	start := rand.N(len(ms))
	for i := range ms {
		m := ms[(start+i)%len(ms)]
		if _, ok := s.pending[m.Name]; ok {
			continue
		}
		if last, ok := s.sent.Get(maphash.String(s.seed, m.Name)); ok && (last.hash == s.hash(m) || now.UnixNano()-last.at < int64(updateCooldown)) {
			continue
		}
		select {
		case s.queue <- m:
			s.pending[m.Name] = m
		default:
			dropped++
		}
	}
	if dropped > 0 {
		s.set.Logger.Debug("Metric metadata queue is full, dropping metadata", zap.Int("dropped", dropped))
	}
}

// Start starts the worker.
func (s *Submitter) Start(ctx context.Context, host component.Host) error {
	client, err := s.clientCfg.ToClient(ctx, host.GetExtensions(), s.set)
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		s.run(runCtx, client)
	}()
	return nil
}

// Shutdown stops the worker. Queued metadata is dropped.
func (s *Submitter) Shutdown(ctx context.Context) error {
	if s.cancel == nil {
		return nil
	}
	s.cancel()
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Submitter) run(ctx context.Context, client *http.Client) {
	for {
		select {
		case <-ctx.Done():
			return
		case m := <-s.queue:
			err := s.send(ctx, client, m)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				s.set.Logger.Warn("Failed to submit metric metadata", zap.String("metric", m.Name), zap.Error(err))
			}
			s.finish(m, err)
		}
	}
}

// finish records the outcome of sending m.
// Metadata that failed with a temporary error is forgotten, so that a later Submit retries it.
func (s *Submitter) finish(m Metadata, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending[m.Name] == m {
		delete(s.pending, m.Name)
	}
	if err == nil || errors.Is(err, backoff.ErrPermanent) {
		s.sent.Add(maphash.String(s.seed, m.Name), sentMetadata{s.hash(m), s.now().UnixNano()})
	}
}

// hash returns a hash of the description and unit of m.
func (s *Submitter) hash(m Metadata) uint64 {
	return maphash.Comparable(s.seed, struct{ description, unit string }{m.Description, m.Unit})
}

// send sends m, retrying with exponential backoff on network errors, 429 and 5xx responses.
func (s *Submitter) send(ctx context.Context, client *http.Client, m Metadata) error {
	endpoint := s.endpoint + "/api/v1/metrics/" + url.PathEscape(m.Name)
	var body []byte
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		if body == nil {
			var err error
			if body, err = s.merge(ctx, client, endpoint, m); err != nil || body == nil {
				return struct{}{}, err
			}
		}
		_, _, err := s.do(ctx, client, http.MethodPut, endpoint, body)
		return struct{}{}, err
	}, backoff.WithBackOff(s.backOff), backoff.WithMaxTries(maxTries))
	return err
}

// merge returns the update body for m, keeping the current metadata that m does not set.
// It returns a nil body if the current metadata already matches m.
func (s *Submitter) merge(ctx context.Context, client *http.Client, endpoint string, m Metadata) ([]byte, error) {
	var req request
	unit, perUnit, _ := strings.Cut(m.Unit, "/")
	status, body, err := s.do(ctx, client, http.MethodGet, endpoint, nil)
	switch {
	case status == http.StatusNotFound:
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, backoff.Permanent(err)
		}
		if req.Description == m.Description && (unit == "" || (deref(req.Unit) == unit && deref(req.PerUnit) == perUnit)) {
			return nil, nil
		}
	}
	req.Description = m.Description
	if unit != "" {
		req.Unit, req.PerUnit = nonEmpty(unit), nonEmpty(perUnit)
	}
	return json.Marshal(req)
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// do waits on the rate limiter, sends a request and returns the response status and body.
// Errors are permanent unless they are network errors, 429 or 5xx responses.
func (s *Submitter) do(ctx context.Context, client *http.Client, method, endpoint string, body []byte) (int, []byte, error) {
	if err := s.limiter.Wait(ctx); err != nil {
		return 0, nil, backoff.Permanent(err)
	}
	var reqBody io.Reader
	if body != nil {
		reqBody = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reqBody)
	if err != nil {
		return 0, nil, backoff.Permanent(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("DD-API-KEY", s.apiKey)
	req.Header.Set("DD-APPLICATION-KEY", s.appKey)
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return 0, nil, err
	}

	switch {
	case resp.StatusCode < 300:
		return resp.StatusCode, respBody, nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		err := fmt.Errorf("%s: %s", resp.Status, respBody)
		// Wait for the rate limit reset plus up to 1s+10% jitter so collectors do not retry at once.
		if reset, convErr := strconv.Atoi(resp.Header.Get("X-Ratelimit-Reset")); resp.StatusCode == http.StatusTooManyRequests && convErr == nil && reset >= 0 && reset <= int(maxRateLimitReset/time.Second) {
			wait := time.Duration(reset) * time.Second
			err = backoff.RetryAfter(wait+rand.N(time.Second+wait/10), err)
		}
		return resp.StatusCode, respBody, err
	default:
		return resp.StatusCode, respBody, backoff.Permanent(fmt.Errorf("%s: %s", resp.Status, respBody))
	}
}
