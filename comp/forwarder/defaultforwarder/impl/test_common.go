// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package defaultforwarderimpl

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"

	"github.com/stretchr/testify/mock"

	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	defaultforwarderdef "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/def"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/resolver"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
)

func newTestHTTPTransaction(domain string, pointCount int) *transaction.HTTPTransaction {
	t := transaction.NewHTTPTransaction()
	t.Domain = domain
	t.Endpoint = transaction.Endpoint{Route: "/api/v1/test", Name: "test-endpoint"}
	t.Payload = transaction.NewBytesPayload([]byte(`{"series":[]}`), pointCount)
	return t
}

func newTestHTTPTransactionWithPayloadSize(domain string, size int) *transaction.HTTPTransaction {
	t := newTestHTTPTransaction(domain, 0)
	t.Payload = transaction.NewBytesPayloadWithoutMetaData(make([]byte, size))
	return t
}

// Compile-time checking to ensure that MockedForwarder implements Forwarder
var _ Forwarder = &MockedForwarder{}

// MockedForwarder a mocked forwarder to be use in other module to test their dependencies with the forwarder
type MockedForwarder struct {
	mock.Mock
}

// Start updates the internal mock struct
func (tf *MockedForwarder) Start() error {
	return tf.Called().Error(0)
}

// Stop updates the internal mock struct
func (tf *MockedForwarder) Stop() {
	tf.Called()
}

// SubmitV1Series updates the internal mock struct
func (tf *MockedForwarder) SubmitV1Series(payload transaction.BytesPayloads, extra http.Header) error {
	return tf.Called(payload, extra).Error(0)
}

// SubmitSeries updates the internal mock struct
func (tf *MockedForwarder) SubmitSeries(payload transaction.BytesPayloads, extra http.Header) error {
	return tf.Called(payload, extra).Error(0)
}

// SubmitV1Intake updates the internal mock struct
func (tf *MockedForwarder) SubmitV1Intake(payload transaction.BytesPayloads, _ transaction.Kind, extra http.Header) error {
	return tf.Called(payload, extra).Error(0)
}

// SubmitV1IntakeDirect updates the internal mock struct
func (tf *MockedForwarder) SubmitV1IntakeDirect(ctx context.Context, payload transaction.BytesPayloads, kind transaction.Kind, extra http.Header) error {
	return tf.Called(ctx, payload, kind, extra).Error(0)
}

// SubmitV1CheckRuns updates the internal mock struct
func (tf *MockedForwarder) SubmitV1CheckRuns(payload transaction.BytesPayloads, extra http.Header) error {
	return tf.Called(payload, extra).Error(0)
}

// SubmitSketchSeries updates the internal mock struct
func (tf *MockedForwarder) SubmitSketchSeries(payload transaction.BytesPayloads, extra http.Header) error {
	return tf.Called(payload, extra).Error(0)
}

// SubmitHostMetadata updates the internal mock struct
func (tf *MockedForwarder) SubmitHostMetadata(payload transaction.BytesPayloads, extra http.Header) error {
	return tf.Called(payload, extra).Error(0)
}

// SubmitAgentChecksMetadata updates the internal mock struct
func (tf *MockedForwarder) SubmitAgentChecksMetadata(payload transaction.BytesPayloads, extra http.Header) error {
	return tf.Called(payload, extra).Error(0)
}

// SubmitMetadata updates the internal mock struct
func (tf *MockedForwarder) SubmitMetadata(payload transaction.BytesPayloads, extra http.Header) error {
	return tf.Called(payload, extra).Error(0)
}

// SubmitProcessChecks mock
func (tf *MockedForwarder) SubmitProcessChecks(payload transaction.BytesPayloads, extra http.Header) (chan Response, error) {
	return nil, tf.Called(payload, extra).Error(0)
}

// SubmitProcessDiscoveryChecks mock
func (tf *MockedForwarder) SubmitProcessDiscoveryChecks(payload transaction.BytesPayloads, extra http.Header) (chan Response, error) {
	return nil, tf.Called(payload, extra).Error(0)
}

// SubmitRTProcessChecks mock
func (tf *MockedForwarder) SubmitRTProcessChecks(payload transaction.BytesPayloads, extra http.Header) (chan Response, error) {
	return nil, tf.Called(payload, extra).Error(0)
}

// SubmitContainerChecks mock
func (tf *MockedForwarder) SubmitContainerChecks(payload transaction.BytesPayloads, extra http.Header) (chan Response, error) {
	return nil, tf.Called(payload, extra).Error(0)
}

// SubmitRTContainerChecks mock
func (tf *MockedForwarder) SubmitRTContainerChecks(payload transaction.BytesPayloads, extra http.Header) (chan Response, error) {
	return nil, tf.Called(payload, extra).Error(0)
}

// SubmitConnectionChecks mock
func (tf *MockedForwarder) SubmitConnectionChecks(payload transaction.BytesPayloads, extra http.Header) (chan Response, error) {
	return nil, tf.Called(payload, extra).Error(0)
}

// SubmitOrchestratorChecks mock
func (tf *MockedForwarder) SubmitOrchestratorChecks(payload transaction.BytesPayloads, extra http.Header, _ int) error {
	return tf.Called(payload, extra).Error(0)
}

// SubmitOrchestratorManifests mock
func (tf *MockedForwarder) SubmitOrchestratorManifests(payload transaction.BytesPayloads, extra http.Header) error {
	return tf.Called(payload, extra).Error(0)
}

// GetDomainResolvers returns the list of resolvers used by this forwarder.
func (tf *MockedForwarder) GetDomainResolvers() []resolver.DomainResolver {
	return tf.Called().Get(0).([]resolver.DomainResolver)
}

// SubmitTransaction adds a transaction to the queue for sending.
func (tf *MockedForwarder) SubmitTransaction(t *transaction.HTTPTransaction) error {
	return tf.Called(t).Error(0)
}

// handlerTransport is an http.RoundTripper that serves requests in-process
// with an http.HandlerFunc. It opens no sockets, so tests using it can run
// inside a testing/synctest bubble. Whatever the handler writes is returned
// as the response. A handler that panics with http.ErrAbortHandler fails the
// request instead, with the context's error if it is done.
type handlerTransport http.HandlerFunc

func (tr handlerTransport) RoundTrip(req *http.Request) (resp *http.Response, err error) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		if r != http.ErrAbortHandler {
			panic(r)
		}
		resp, err = nil, http.ErrAbortHandler
		if ctxErr := req.Context().Err(); ctxErr != nil {
			err = ctxErr
		}
	}()
	rec := httptest.NewRecorder()
	tr(rec, req)
	return rec.Result(), nil
}

// holdUntilCanceled simulates a server that never answers: the request
// stays in flight until its context is canceled, then fails with the
// context's error.
func holdUntilCanceled(_ http.ResponseWriter, r *http.Request) {
	<-r.Context().Done()
	panic(http.ErrAbortHandler)
}

// testServer counts the requests it receives per URL host and passes each to
// handle. A nil handle answers 200 OK.
type testServer struct {
	handle http.HandlerFunc

	mu       sync.Mutex
	requests map[string]int
}

func newTestServer(handle http.HandlerFunc) *testServer {
	return &testServer{handle: handle, requests: map[string]int{}}
}

func (s *testServer) transport() http.RoundTripper {
	return handlerTransport(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requests[r.URL.Host]++
		s.mu.Unlock()
		if s.handle != nil {
			s.handle(w, r)
		}
	})
}

func (s *testServer) requestCount(host string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[host]
}

func (s *testServer) totalRequests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for _, n := range s.requests {
		total += n
	}
	return total
}

// NewTestForwarder creates an instance of the component based on config, but without using fx or starting it.
func NewTestForwarder(params defaultforwarderdef.Params, config config.Component, log log.Component, secrets secrets.Component) (Forwarder, error) {
	opts, err := createOptions(params, config, log, secrets)
	if err != nil {
		return nil, err
	}
	return NewDefaultForwarder(config, log, opts), nil
}
