// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package metadata

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/config/confighttp"
	"golang.org/x/time/rate"
)

type receivedRequest struct {
	method, path, apiKey, appKey, body string
}

type response struct {
	status int
	body   string
}

// startServer is [startMetadataServer] without GET responses; it returns only the PUTs.
func startServer(t *testing.T, statuses ...int) (string, <-chan receivedRequest) {
	endpoint, _, puts := startMetadataServer(t, nil, statuses...)
	return endpoint, puts
}

// startMetadataServer starts a server that replies to GETs with gets, then 404 Not Found,
// and to PUTs with statuses, then 200 OK. It returns the GETs and PUTs it receives.
func startMetadataServer(t *testing.T, gets []response, statuses ...int) (string, <-chan receivedRequest, <-chan receivedRequest) {
	getRequests := make(chan receivedRequest, 100)
	putRequests := make(chan receivedRequest, 100)
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		req := receivedRequest{r.Method, r.URL.Path, r.Header.Get("DD-API-KEY"), r.Header.Get("DD-APPLICATION-KEY"), string(body)}
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet {
			getRequests <- req
			if len(gets) == 0 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(gets[0].status)
			_, _ = io.WriteString(w, gets[0].body)
			gets = gets[1:]
			return
		}
		putRequests <- req
		if len(statuses) > 0 {
			w.WriteHeader(statuses[0])
			statuses = statuses[1:]
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, getRequests, putRequests
}

// newSubmitter creates a [Submitter] without a rate limit or delay between retries.
func newSubmitter(t *testing.T, endpoint string) *Submitter {
	s, err := NewSubmitter(componenttest.NewNopTelemetrySettings(), confighttp.NewDefaultClientConfig(), endpoint, "api-key", "app-key")
	require.NoError(t, err)
	s.limiter = rate.NewLimiter(rate.Inf, 1)
	s.backOff = &backoff.ZeroBackOff{}
	return s
}

func startSubmitter(t *testing.T, endpoint string) *Submitter {
	s := newSubmitter(t, endpoint)
	require.NoError(t, s.Start(context.Background(), componenttest.NewNopHost()))
	t.Cleanup(func() { require.NoError(t, s.Shutdown(context.Background())) })
	return s
}

func receive(t *testing.T, requests <-chan receivedRequest) receivedRequest {
	select {
	case r := <-requests:
		return r
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for request")
		return receivedRequest{}
	}
}

func TestSubmit(t *testing.T) {
	tests := []struct {
		name     string
		unit     string
		wantBody string
	}{
		{"unit", "byte", `{"description":"Bytes read.","unit":"byte"}`},
		{"rate", "byte/second", `{"description":"Bytes read.","unit":"byte","per_unit":"second"}`},
		{"no unit", "", `{"description":"Bytes read."}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint, requests := startServer(t)
			s := startSubmitter(t, endpoint)

			s.Submit(Metadata{Name: "test.metric", Description: "Bytes read.", Unit: tt.unit})

			assert.Equal(t, receivedRequest{
				method: http.MethodPut,
				path:   "/api/v1/metrics/test.metric",
				apiKey: "api-key",
				appKey: "app-key",
				body:   tt.wantBody,
			}, receive(t, requests))
		})
	}
}

func TestSubmitMergesCurrentMetadata(t *testing.T) {
	const current = `{"description":"Old.","short_name":"read","type":"gauge","unit":"bit","per_unit":"second","statsd_interval":10,"integration":null}`
	tests := []struct {
		name     string
		current  response
		unit     string
		wantBody string
	}{
		{
			name:     "keeps current fields",
			current:  response{http.StatusOK, current},
			unit:     "",
			wantBody: `{"description":"Bytes read.","short_name":"read","type":"gauge","unit":"bit","per_unit":"second","statsd_interval":10}`,
		},
		{
			name:     "overrides unit",
			current:  response{http.StatusOK, current},
			unit:     "byte",
			wantBody: `{"description":"Bytes read.","short_name":"read","type":"gauge","unit":"byte","statsd_interval":10}`,
		},
		{
			name:     "omits null fields",
			current:  response{http.StatusOK, `{"description":null,"short_name":null,"type":"gauge","unit":null,"per_unit":null,"statsd_interval":null,"integration":null}`},
			unit:     "byte/second",
			wantBody: `{"description":"Bytes read.","type":"gauge","unit":"byte","per_unit":"second"}`,
		},
		{
			name:     "not found",
			current:  response{http.StatusNotFound, `{"errors":["test.metric not found"]}`},
			unit:     "byte",
			wantBody: `{"description":"Bytes read.","unit":"byte"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint, gets, puts := startMetadataServer(t, []response{tt.current})
			s := startSubmitter(t, endpoint)

			s.Submit(Metadata{Name: "test.metric", Description: "Bytes read.", Unit: tt.unit})

			assert.Equal(t, receivedRequest{
				method: http.MethodGet,
				path:   "/api/v1/metrics/test.metric",
				apiKey: "api-key",
				appKey: "app-key",
			}, receive(t, gets))
			assert.JSONEq(t, tt.wantBody, receive(t, puts).body)
		})
	}
}

func TestSubmitSkipsUnchangedMetadata(t *testing.T) {
	tests := []struct {
		name    string
		current string
		unit    string
		wantPut bool
	}{
		{"identical", `{"description":"Bytes read.","type":"gauge","unit":"byte","per_unit":"second"}`, "byte/second", false},
		{"identical without per unit", `{"description":"Bytes read.","unit":"byte","per_unit":null}`, "byte", false},
		{"different unit", `{"description":"Bytes read.","unit":"bit"}`, "byte", true},
		{"different per unit", `{"description":"Bytes read.","unit":"byte","per_unit":"second"}`, "byte", true},
		{"no unit", `{"description":"Bytes read.","unit":"bit"}`, "", false},
		{"different description", `{"description":"Old.","unit":"byte"}`, "byte", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint, gets, puts := startMetadataServer(t, []response{{http.StatusOK, tt.current}})
			s := startSubmitter(t, endpoint)

			m := Metadata{Name: "test.metric", Description: "Bytes read.", Unit: tt.unit}
			s.Submit(m)

			assert.Equal(t, "/api/v1/metrics/test.metric", receive(t, gets).path)
			if tt.wantPut {
				assert.Equal(t, "/api/v1/metrics/test.metric", receive(t, puts).path)
			}
			waitUntilIdle(t, s)
			s.Submit(m)
			assertNoMoreRequests(t, s, puts)
		})
	}
}

func TestSubmitRetriesGet(t *testing.T) {
	tests := []struct {
		status    int
		wantRetry bool
	}{
		{http.StatusServiceUnavailable, true},
		{http.StatusTooManyRequests, true},
		{http.StatusForbidden, false},
	}
	for _, tt := range tests {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			endpoint, gets, puts := startMetadataServer(t, []response{{tt.status, ""}, {http.StatusOK, `{"short_name":"first"}`}})
			s := startSubmitter(t, endpoint)

			s.Submit(Metadata{Name: "first.metric", Description: "First."})

			assert.Equal(t, "/api/v1/metrics/first.metric", receive(t, gets).path)
			if !tt.wantRetry {
				assertNoMoreRequests(t, s, puts)
				return
			}
			assert.Equal(t, "/api/v1/metrics/first.metric", receive(t, gets).path)
			put := receive(t, puts)
			assert.Equal(t, "/api/v1/metrics/first.metric", put.path)
			assert.JSONEq(t, `{"description":"First.","short_name":"first"}`, put.body)
		})
	}
}

func TestSubmitRetriesOnlyPut(t *testing.T) {
	endpoint, gets, puts := startMetadataServer(t, []response{{http.StatusOK, `{"short_name":"first"}`}}, http.StatusTooManyRequests)
	s := startSubmitter(t, endpoint)

	s.Submit(Metadata{Name: "first.metric", Description: "First."})

	assert.Equal(t, "/api/v1/metrics/first.metric", receive(t, gets).path)
	for range 2 {
		assert.JSONEq(t, `{"description":"First.","short_name":"first"}`, receive(t, puts).body)
	}
	assertNoMoreRequests(t, s, gets)
}

// assertNoMoreRequests asserts that the next request s sends is for a newly submitted metric.
func assertNoMoreRequests(t *testing.T, s *Submitter, requests <-chan receivedRequest) {
	s.Submit(Metadata{Name: "barrier.metric", Description: "Barrier."})
	assert.Equal(t, "/api/v1/metrics/barrier.metric", receive(t, requests).path)
}

func waitUntilIdle(t *testing.T, s *Submitter) {
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.pending) == 0
	}, 10*time.Second, time.Millisecond)
}

func TestSubmitSkipsSubmittedMetadata(t *testing.T) {
	endpoint, requests := startServer(t)
	s := startSubmitter(t, endpoint)

	for _, description := range []string{"Foo", "Foo", "Bar", "Foo"} {
		s.Submit(Metadata{Name: "test.metric", Description: description})
	}

	assert.JSONEq(t, `{"description":"Foo"}`, receive(t, requests).body)
	assertNoMoreRequests(t, s, requests)
}

func TestSubmitConflictingMetadata(t *testing.T) {
	endpoint, requests := startServer(t)
	s := startSubmitter(t, endpoint)

	a := Metadata{Name: "test.metric", Description: "A"}
	b := Metadata{Name: "test.metric", Description: "B"}
	s.Submit(a, b)
	assert.Contains(t, []string{`{"description":"A"}`, `{"description":"B"}`}, receive(t, requests).body)
	waitUntilIdle(t, s)
	for range 10 {
		s.Submit(a, b)
	}

	assertNoMoreRequests(t, s, requests)
}

func TestSubmitSkipsManySentMetrics(t *testing.T) {
	s := newSubmitter(t, "http://localhost")
	// Large gateways send about 77k distinct metric names.
	ms := make([]Metadata, 100_000)
	for i := range ms {
		ms[i] = Metadata{Name: fmt.Sprintf("metric.%d", i), Description: "A metric."}
		s.finish(ms[i], nil)
	}

	s.Submit(ms...)
	assert.Empty(t, s.queue)
}

func TestHash(t *testing.T) {
	s := newSubmitter(t, "http://localhost")
	m := Metadata{Name: "test.metric", Description: "Bytes read.", Unit: "byte"}
	assert.Equal(t, s.hash(m), s.hash(Metadata{Name: "other.metric", Description: "Bytes read.", Unit: "byte"}))
	for _, other := range []Metadata{
		{Name: "test.metric", Description: "Bytes written.", Unit: "byte"},
		{Name: "test.metric", Description: "Bytes read.", Unit: "bit"},
		{Name: "test.metric", Description: "Bytes read.byte"},
		{Name: "test.metric", Description: "Bytes read", Unit: ".byte"},
	} {
		assert.NotEqual(t, s.hash(m), s.hash(other), other)
	}
}

func TestSubmitAfterCooldown(t *testing.T) {
	endpoint, requests := startServer(t)
	s := newSubmitter(t, endpoint)
	now := time.Now()
	s.now = func() time.Time { return now }
	require.NoError(t, s.Start(context.Background(), componenttest.NewNopHost()))
	t.Cleanup(func() { require.NoError(t, s.Shutdown(context.Background())) })

	s.Submit(Metadata{Name: "test.metric", Description: "A"})
	assert.JSONEq(t, `{"description":"A"}`, receive(t, requests).body)
	waitUntilIdle(t, s)
	s.Submit(Metadata{Name: "test.metric", Description: "B"})
	assertNoMoreRequests(t, s, requests)

	s.mu.Lock()
	now = now.Add(updateCooldown)
	s.mu.Unlock()
	s.Submit(Metadata{Name: "test.metric", Description: "A"}, Metadata{Name: "test.metric", Description: "B"})
	assert.JSONEq(t, `{"description":"B"}`, receive(t, requests).body)
}

func TestSubmitRetries(t *testing.T) {
	tests := []struct {
		status    int
		wantRetry bool
	}{
		{http.StatusInternalServerError, true},
		{http.StatusTooManyRequests, true},
		{http.StatusNotFound, false},
		{http.StatusForbidden, false},
	}
	for _, tt := range tests {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			endpoint, requests := startServer(t, tt.status)
			s := startSubmitter(t, endpoint)

			s.Submit(Metadata{Name: "first.metric", Description: "First."})
			s.Submit(Metadata{Name: "second.metric", Description: "Second."})

			assert.Equal(t, "/api/v1/metrics/first.metric", receive(t, requests).path)
			wantNext := "/api/v1/metrics/second.metric"
			if tt.wantRetry {
				wantNext = "/api/v1/metrics/first.metric"
			}
			assert.Equal(t, wantNext, receive(t, requests).path)
		})
	}
}

func TestSubmitResubmitsDroppedMetadata(t *testing.T) {
	s := newSubmitter(t, "http://localhost")
	for i := range queueSize {
		s.Submit(Metadata{Name: fmt.Sprintf("metric.%d", i), Description: "A metric."})
	}
	dropped := Metadata{Name: "dropped.metric", Description: "Dropped."}
	s.Submit(dropped)
	require.Len(t, s.queue, queueSize)

	for range queueSize {
		<-s.queue
	}
	s.Submit(dropped)
	require.Len(t, s.queue, 1)
	assert.Equal(t, dropped, <-s.queue)
}

func TestSubmitRandomStart(t *testing.T) {
	s := newSubmitter(t, "http://localhost")
	s.queue = make(chan Metadata, 1)
	ms := make([]Metadata, 10)
	for i := range ms {
		ms[i] = Metadata{Name: fmt.Sprintf("metric.%d", i), Description: "A metric."}
	}
	want := slices.Clone(ms)

	// The chance that 100 random starts are all the same metric is 10^-99.
	queued := make(map[string]bool)
	for range 100 {
		s.Submit(ms...)
		queued[(<-s.queue).Name] = true
		clear(s.pending)
	}
	assert.Greater(t, len(queued), 1)
	assert.Equal(t, want, ms)
}

func TestSubmitAfterFailure(t *testing.T) {
	tests := []struct {
		status          int
		wantResubmitted bool
	}{
		{http.StatusInternalServerError, true},
		{http.StatusNotFound, false},
	}
	for _, tt := range tests {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			endpoint, requests := startServer(t, tt.status)
			s := newSubmitter(t, endpoint)
			s.backOff = &backoff.StopBackOff{}
			require.NoError(t, s.Start(context.Background(), componenttest.NewNopHost()))
			t.Cleanup(func() { require.NoError(t, s.Shutdown(context.Background())) })

			first := Metadata{Name: "first.metric", Description: "First."}
			s.Submit(first)
			assert.Equal(t, "/api/v1/metrics/first.metric", receive(t, requests).path)
			waitUntilIdle(t, s)

			s.Submit(first, Metadata{Name: "second.metric", Description: "Second."})

			if !tt.wantResubmitted {
				assert.Equal(t, "/api/v1/metrics/second.metric", receive(t, requests).path)
				assertNoMoreRequests(t, s, requests)
				return
			}
			paths := []string{receive(t, requests).path, receive(t, requests).path}
			assert.ElementsMatch(t, []string{"/api/v1/metrics/first.metric", "/api/v1/metrics/second.metric"}, paths)
		})
	}
}

func TestSubmitGivesUpAfterMaxTries(t *testing.T) {
	endpoint, requests := startServer(t, slices.Repeat([]int{http.StatusServiceUnavailable}, 2*maxTries)...)
	s := startSubmitter(t, endpoint)

	m := Metadata{Name: "first.metric", Description: "First."}
	s.Submit(m)
	for range maxTries {
		assert.Equal(t, "/api/v1/metrics/first.metric", receive(t, requests).path)
	}
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.pending) == 0
	}, 10*time.Second, time.Millisecond)
	assert.Empty(t, requests, "retried more than maxTries times")

	s.Submit(m)
	assert.Equal(t, "/api/v1/metrics/first.metric", receive(t, requests).path)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestSubmitRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := NewSubmitter(componenttest.NewNopTelemetrySettings(), confighttp.NewDefaultClientConfig(), "http://localhost", "api-key", "app-key")
		require.NoError(t, err)
		var requests atomic.Int64
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			requests.Add(1)
			if r.Method == http.MethodGet {
				return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.run(ctx, client)
		}()

		for i := range 2 * rateLimitRequests {
			s.Submit(Metadata{Name: fmt.Sprintf("metric.%d", i), Description: "A metric."})
		}
		time.Sleep(rateLimitInterval - time.Nanosecond)
		synctest.Wait()
		assert.EqualValues(t, rateLimitRequests, requests.Load())

		cancel()
		<-done
	})
}

func TestSubmitWaitsForRateLimitReset(t *testing.T) {
	tests := []struct {
		name             string
		reset            string
		minWait, maxWait time.Duration
	}{
		{"reset", "30", 30 * time.Second, 34 * time.Second},
		{"invalid", "soon", 0, time.Second},
		{"huge", "10000000000", 0, time.Second},
		{"missing", "", 0, time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := NewSubmitter(componenttest.NewNopTelemetrySettings(), confighttp.NewDefaultClientConfig(), "http://localhost", "api-key", "app-key")
				require.NoError(t, err)
				var mu sync.Mutex
				var puts []time.Time
				client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet {
						return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
					}
					mu.Lock()
					defer mu.Unlock()
					puts = append(puts, time.Now())
					if len(puts) > 1 {
						return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
					}
					header := http.Header{}
					if tt.reset != "" {
						header.Set("X-Ratelimit-Reset", tt.reset)
					}
					return &http.Response{StatusCode: http.StatusTooManyRequests, Header: header, Body: http.NoBody}, nil
				})}
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				go func() {
					defer close(done)
					s.run(ctx, client)
				}()

				s.Submit(Metadata{Name: "test.metric", Description: "A metric."})
				time.Sleep(time.Minute)
				synctest.Wait()

				mu.Lock()
				require.Len(t, puts, 2)
				wait := puts[1].Sub(puts[0])
				mu.Unlock()
				assert.GreaterOrEqual(t, wait, tt.minWait)
				assert.Less(t, wait, tt.maxWait)

				cancel()
				<-done
			})
		})
	}
}
