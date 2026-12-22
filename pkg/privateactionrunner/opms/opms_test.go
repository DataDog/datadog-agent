// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package opms

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/DataDog/jsonapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	parconfigmock "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config/mock"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
	actionsclientpb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/actionsclient"
	aperrorpb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/errorcode"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// newTestKey generates a throwaway ECDSA key for unit tests.
func newTestKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return key
}

// newTestClient builds a client wired to the given httptest server.
func newTestClient(t *testing.T, srv *httptest.Server) *client {
	t.Helper()
	return &client{
		httpClient:      &http.Client{Timeout: 5 * time.Second},
		config:          config.New(parconfigmock.New(map[string]any{par.RunnerURL: srv.URL})),
		orgID:           1,
		runnerID:        "test-runner",
		privateKey:      newTestKey(t),
		runnerStartedAt: time.Now().UTC(),
	}
}

func TestEndpointURL(t *testing.T) {
	for _, test := range []struct {
		name     string
		ddHost   string
		expected string
	}{
		{
			name:     "HTTP URL",
			ddHost:   "http://fakeintake.test:8080",
			expected: "http://fakeintake.test:8080/task",
		},
		{
			name:     "HTTPS URL",
			ddHost:   "https://fakeintake.test:8443",
			expected: "https://fakeintake.test:8443/task",
		},
		{
			name:     "trailing slash",
			ddHost:   "https://fakeintake.test:8443/",
			expected: "https://fakeintake.test:8443/task",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &client{config: config.New(parconfigmock.New(map[string]any{par.RunnerURL: test.ddHost}))}
			endpoint, err := client.endpointURL("/task")
			require.NoError(t, err)
			assert.Equal(t, test.expected, endpoint)
		})
	}
}

func TestParseRetryAfterMs(t *testing.T) {
	tests := []struct {
		name     string
		headers  http.Header
		expected time.Duration
	}{
		{"nil headers", nil, 0},
		{"absent header", http.Header{}, 0},
		{"zero value", http.Header{retryAfterMsHeader: []string{"0"}}, 0},
		{"negative value", http.Header{retryAfterMsHeader: []string{"-100"}}, 0},
		{"non-numeric value", http.Header{retryAfterMsHeader: []string{"soon"}}, 0},
		{"500 ms", http.Header{retryAfterMsHeader: []string{"500"}}, 500 * time.Millisecond},
		{"1000 ms", http.Header{retryAfterMsHeader: []string{"1000"}}, time.Second},
		{"at clamp", http.Header{retryAfterMsHeader: []string{"120000"}}, maxRetryAfter},
		{"above clamp is capped", http.Header{retryAfterMsHeader: []string{"300000"}}, maxRetryAfter},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, parseRetryAfterMs(tt.headers))
		})
	}
}

// ---------- DequeueTask ----------

func TestDequeueTask_RetryAfterMs_EmptyResponse(t *testing.T) {
	// Server returns no task body and a retry-after hint.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(retryAfterMsHeader, "2000")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	task, retryAfter, err := c.DequeueTask(context.Background())

	require.NoError(t, err)
	assert.Nil(t, task, "empty body should produce a nil task")
	assert.Equal(t, 2000*time.Millisecond, retryAfter)
}

func TestDequeueTask_RetryAfterMs_ZeroMeansDefault(t *testing.T) {
	// Server sends the header but with value 0 — caller should use default interval.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(retryAfterMsHeader, "0")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, retryAfter, err := c.DequeueTask(context.Background())

	require.NoError(t, err)
	assert.Equal(t, time.Duration(0), retryAfter, "zero value should signal 'use default'")
}

func TestDequeueTask_RetryAfterMs_AbsentHeader(t *testing.T) {
	// Server does not include the header — retryAfter should be 0.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, retryAfter, err := c.DequeueTask(context.Background())

	require.NoError(t, err)
	assert.Equal(t, time.Duration(0), retryAfter)
}

// ---------- dequeue request body ----------

// TestDequeueTask_RequestBody walks the runner through a scripted sequence of
// server responses and asserts what each request body contains:
//   - runner_started_at is on every request and stable
//   - last_task_received_at is omitted until a non-empty dequeue succeeds, then
//     populated, and not updated by empty or error responses.
func TestDequeueTask_RequestBody(t *testing.T) {
	empty := func(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) }
	fail := func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) }
	task := func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":{"id":"task-1"}}`))
	}

	steps := []struct {
		name                   string
		respond                func(w http.ResponseWriter)
		wantErr                bool
		wantLastTaskReceivedAt bool
	}{
		{"first call, no prior task", empty, false, false},
		{"error response does not record a timestamp", fail, true, false},
		{"empty response does not record a timestamp", empty, false, false},
		{"successful task: body sent before timestamp is recorded", task, false, false},
		{"after a successful task, body carries the timestamp", empty, false, true},
	}

	bodies := make(chan DequeueJSONRequest, len(steps))
	var i int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var body DequeueJSONRequest
		require.NoError(t, jsonapi.Unmarshal(raw, &body))
		bodies <- body
		steps[i].respond(w)
		i++
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	runnerStartedAt := c.runnerStartedAt.Format(time.RFC3339)

	for _, s := range steps {
		_, _, err := c.DequeueTask(context.Background())
		if s.wantErr {
			require.Error(t, err, s.name)
		} else {
			require.NoError(t, err, s.name)
		}

		body := <-bodies
		assert.Equal(t, runnerStartedAt, body.RunnerStartedAt, "%s: runner_started_at", s.name)

		if s.wantLastTaskReceivedAt {
			require.NotEmpty(t, body.LastTaskReceivedAt, "%s: last_task_received_at must be set", s.name)
			_, err := time.Parse(time.RFC3339, body.LastTaskReceivedAt)
			require.NoError(t, err, "%s: last_task_received_at must be RFC3339", s.name)
		} else {
			assert.Empty(t, body.LastTaskReceivedAt, "%s: last_task_received_at must be empty", s.name)
		}
	}
}

// ---------- DequeueTask error handling ----------

func TestDequeueTask_RetryAfterMs_OnErrorResponse(t *testing.T) {
	// Server returns a 429 with a retry-after hint.
	// The error is surfaced, but the duration is still parsed from headers.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(retryAfterMsHeader, "5000")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, retryAfter, err := c.DequeueTask(context.Background())

	require.Error(t, err)
	assert.Equal(t, 5000*time.Millisecond, retryAfter, "retry-after should still be parsed on error response")
}

// ---------- HealthCheck ----------

func TestHealthCheckUsesPAROverride(t *testing.T) {
	t.Setenv("DD_INTERNAL_PAR_USE_DD_URL_FOR_OPMS", "false")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/prefix"+healthCheckPath, r.URL.Path)
		assert.NotEmpty(t, r.Header.Get("X-Datadog-OnPrem-JWT"))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	cfg := coreconfig.NewMockWithOverrides(t, map[string]interface{}{
		"site":                             "datadoghq.eu",
		"private_action_runner.par_dd_url": srv.URL + "/prefix/",
		"private_action_runner.enabled":    true,
		"remote_configuration.rc_dd_url":   "https://rc-proxy.example.com",
	})
	_, err := NewClient(cfg, config.New(cfg), 1, "test-runner", newTestKey(t)).HealthCheck(context.Background())
	require.NoError(t, err)
}

func TestHealthCheck_RetryAfterMs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(retryAfterMsHeader, "1500")
		w.Header().Set(serverTimeHeader, "2025-01-01T00:00:00Z")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	data, err := c.HealthCheck(context.Background())

	require.NoError(t, err)
	require.NotNil(t, data)
	assert.Equal(t, 1500*time.Millisecond, data.RetryAfter)
	require.NotNil(t, data.ServerTime)
}

func TestHealthCheck_RetryAfterMs_ZeroMeansDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(retryAfterMsHeader, "0")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	data, err := c.HealthCheck(context.Background())

	require.NoError(t, err)
	assert.Equal(t, time.Duration(0), data.RetryAfter)
}

func TestHealthCheck_RetryAfterMs_PopulatedOnError(t *testing.T) {
	// Even a failing health check should return the retry-after hint.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(retryAfterMsHeader, "3000")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	data, err := c.HealthCheck(context.Background())

	require.Error(t, err)
	require.NotNil(t, data)
	assert.Equal(t, 3000*time.Millisecond, data.RetryAfter)
}

// ---------- proxy transport wiring ----------

func TestNewClientHonorsProxyConfig(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("proxy.https", "https://proxy.example.com:3128")
	parCfg := config.New(parconfigmock.New(nil))

	c := NewClient(cfg, parCfg, 0, "", nil).(*client)

	transport, ok := c.httpClient.Transport.(*http.Transport)
	require.True(t, ok)
	require.NotNil(t, transport.Proxy)

	req, _ := http.NewRequest(http.MethodPost, "https://api.datadoghq.com/api/v2/on-prem-management-service/workflow-tasks/dequeue", nil)
	proxyURL, err := transport.Proxy(req)
	require.NoError(t, err)
	assert.Equal(t, "https://proxy.example.com:3128", proxyURL.String())
}

func TestNewPublicClientPreservesHTTPBaseURL(t *testing.T) {
	cfg := configmock.New(t)
	pc := NewPublicClient(cfg, "http://fakeintake.test:8080/", nil).(*publicClient)
	assert.Equal(t, "http://fakeintake.test:8080", pc.ddBaseURL)
}

func TestNewPublicClientHonorsProxyConfig(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("proxy.https", "https://proxy.example.com:3128")

	pc := NewPublicClient(cfg, "https://api.datadoghq.com", nil).(*publicClient)

	transport, ok := pc.httpClient.Transport.(*http.Transport)
	require.True(t, ok)
	require.NotNil(t, transport.Proxy)

	req, _ := http.NewRequest(http.MethodPost, "https://api.datadoghq.com/api/unstable/on_prem_runners", nil)
	proxyURL, err := transport.Proxy(req)
	require.NoError(t, err)
	assert.Equal(t, "https://proxy.example.com:3128", proxyURL.String())
}

func TestDoEnrollRequestUsesOwnHttpClient(t *testing.T) {
	var transportCalled bool
	p := &publicClient{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				transportCalled = true
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("{}")),
				}, nil
			}),
		},
	}

	_, _, err := p.doEnrollRequest(context.Background(), "https://app.datadoghq.com/enroll", []byte("{}"), "apikey", "")

	require.NoError(t, err)
	assert.True(t, transportCalled, "doEnrollRequest must use p.httpClient, not http.DefaultClient")
}

func TestEnrollmentCredentialRejectionStopsRetrying(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusBadRequest, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"errors":["sensitive response"]}`))
			}))
			defer srv.Close()

			p := &publicClient{httpClient: srv.Client()}
			_, err := p.doEnrollRequestWithRetry(context.Background(), srv.URL, []byte("{}"), "api-key", "app-key")
			require.Error(t, err)
			assert.Equal(t, 1, calls)
			assert.ErrorIs(t, err, ErrEnrollmentRejected)
			assert.Equal(t, status == http.StatusUnauthorized || status == http.StatusForbidden, errors.Is(err, ErrEnrollmentUnauthorized))
			if errors.Is(err, ErrEnrollmentUnauthorized) {
				assert.NotContains(t, err.Error(), "sensitive response")
				assert.Contains(t, err.Error(), "restart")
			}
		})
	}
}

func TestEnrollmentRejectionWithUnreadableBodyStopsRetrying(t *testing.T) {
	calls := 0
	p := &publicClient{
		httpClient: &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Body:       io.NopCloser(iotest.ErrReader(errors.New("connection reset"))),
				}, nil
			}),
		},
	}

	_, err := p.doEnrollRequestWithRetry(context.Background(), "https://app.datadoghq.com/enroll", []byte("{}"), "api-key", "app-key")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrEnrollmentRejected)
	assert.Equal(t, 1, calls)
}

func TestEnrollmentTransientStatusIsRetried(t *testing.T) {
	for _, status := range []int{http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				if calls == 1 {
					w.WriteHeader(status)
					return
				}
				_, _ = w.Write([]byte("{}"))
			}))
			defer srv.Close()

			p := &publicClient{httpClient: srv.Client()}
			body, err := p.doEnrollRequestWithRetry(context.Background(), srv.URL, []byte("{}"), "api-key", "app-key")
			require.NoError(t, err)
			assert.Equal(t, "{}", string(body))
			assert.Equal(t, 2, calls)
		})
	}
}

func TestHeartbeat_NotFoundReturnsErrJobNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"errors":["job info not found"]}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	err := c.Heartbeat(context.Background(), actionsclientpb.Client_WORKFLOWS, "task-id", "com.datadoghq.test.action", "job-id")

	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrJobNotFound), "expected ErrJobNotFound, got %v", err)
}

func TestHeartbeat_OtherErrorIsNotJobNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	err := c.Heartbeat(context.Background(), actionsclientpb.Client_WORKFLOWS, "task-id", "com.datadoghq.test.action", "job-id")

	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrJobNotFound), "500 must not be treated as job-not-found")
}

func TestPublishTaskUpdateSendsSealedOAuth2Tokens(t *testing.T) {
	for _, test := range []struct {
		name        string
		publish     func(c *client, sealed []byte) error
		wantID      string
		wantPayload map[string]any
	}{
		{
			name: "success",
			publish: func(c *client, sealed []byte) error {
				return c.PublishSuccess(context.Background(), actionsclientpb.Client_WORKFLOWS, "task-id", "job-id", "com.datadoghq.http.request", map[string]any{"status": 200}, "", &types.SystemsOutput{SealedOAuth2Tokens: sealed})
			},
			wantID:      "succeed_task",
			wantPayload: map[string]any{"branch": "main", "outputs": map[string]any{"status": float64(200)}},
		},
		{
			name: "failure",
			publish: func(c *client, sealed []byte) error {
				return c.PublishFailure(context.Background(), actionsclientpb.Client_WORKFLOWS, "task-id", "job-id", "com.datadoghq.http.request", aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR, "details", "display", &types.SystemsOutput{SealedOAuth2Tokens: sealed})
			},
			wantID: "fail_task",
			wantPayload: map[string]any{
				"error_code":    float64(aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR),
				"error_details": "details",
			},
		},
	} {
		for _, sealed := range []struct {
			name  string
			value []byte
		}{{name: "none"}, {name: "sealed", value: []byte("sealed")}} {
			t.Run(test.name+"/"+sealed.name, func(t *testing.T) {
				bodies := make(chan []byte, 1)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					raw, err := io.ReadAll(r.Body)
					require.NoError(t, err)
					bodies <- raw
					w.WriteHeader(http.StatusOK)
				}))
				defer srv.Close()

				require.NoError(t, test.publish(newTestClient(t, srv), sealed.value))

				var request struct {
					Data struct {
						ID         string `json:"id"`
						Attributes struct {
							Payload map[string]any `json:"payload"`
						} `json:"attributes"`
					} `json:"data"`
				}
				require.NoError(t, json.Unmarshal(<-bodies, &request))
				assert.Equal(t, test.wantID, request.Data.ID)
				want := map[string]any{}
				for k, v := range test.wantPayload {
					want[k] = v
				}
				if sealed.value != nil {
					want["systems_output"] = map[string]any{"sealed_oauth2_tokens": "c2VhbGVk"}
				}
				assert.Equal(t, want, request.Data.Attributes.Payload)
			})
		}
	}
}
