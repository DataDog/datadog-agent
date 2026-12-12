// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coreos/go-semver/semver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/config/mock"
	pbgo "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

func TestUserAgent(t *testing.T) {
	assert := assert.New(t)
	agentConfig := mock.New(t)

	// TLS test uses bogus certs
	agentConfig.SetInTest("skip_ssl_validation", true)                    // Transport
	agentConfig.SetInTest("remote_configuration.no_tls_validation", true) // RC check
	agentConfig.SetInTest("remote_configuration.no_tls", true)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	userAgentCh := make(chan string, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		userAgentCh <- r.UserAgent()
	}))
	defer ts.Close()

	url, err := url.Parse(ts.URL)
	assert.NoError(err)

	client, err := NewHTTPClient(Auth{}, agentConfig, url)
	assert.NoError(err)

	_, _ = client.FetchOrgData(ctx)

	select {
	case ua := <-userAgentCh:
		// Regex explained:
		//   * ^datadog-agent\/ == must start with "datadog-agent/"
		//   * (.+) == agent version: either "unknown" or a semver string
		//   * \(go...\)$ == ends with the Go toolchain version in parens, which is
		//     either a stable release (go1.26.4) or a release candidate (go1.27rc1).
		uaRegex := regexp.MustCompile(`^datadog-agent\/(.+) \(go\d+\.\d+(?:\.\d+|rc\d+)\)$`)
		parts := uaRegex.FindStringSubmatch(ua)
		assert.Len(parts, 2) // Original string + the extracted group.

		// The extracted string must match either "unknown" or be valid semver.
		switch parts[1] {
		case "unknown":
		default:
			_, err = semver.NewVersion(parts[1])
			assert.NoError(err)
		}

	case <-time.After(10 * time.Second):
		t.Fatal("timeout waiting for user agent string")
	}
}

// timeoutTestRequests covers every Remote Config endpoint served by HTTPClient.
var timeoutTestRequests = []struct {
	name  string
	fetch func(context.Context, *HTTPClient) error
	// readsErrorBody is true when the method reads the response body of a
	// non-200 response before returning, so a stalled error body can block it.
	readsErrorBody bool
}{
	{
		name: "configurations",
		fetch: func(ctx context.Context, client *HTTPClient) error {
			_, err := client.Fetch(ctx, &pbgo.LatestConfigsRequest{})
			return err
		},
		readsErrorBody: true,
	},
	{
		name: "org",
		fetch: func(ctx context.Context, client *HTTPClient) error {
			_, err := client.FetchOrgData(ctx)
			return err
		},
	},
	{
		name: "status",
		fetch: func(ctx context.Context, client *HTTPClient) error {
			_, err := client.FetchOrgStatus(ctx)
			return err
		},
	},
}

type timeoutRoundTripper func(*http.Request) (*http.Response, error)

func (f timeoutRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// timeoutBody is a response body that never returns data and only unblocks
// when the request context is done.
type timeoutBody struct {
	ctx context.Context
}

func (b *timeoutBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (*timeoutBody) Close() error {
	return nil
}

func newTimeoutTestClient(t *testing.T) *HTTPClient {
	t.Helper()

	client, err := NewHTTPClient(Auth{}, mock.New(t), &url.URL{
		Scheme: "https",
		Host:   "config.example.invalid",
	})
	require.NoError(t, err)

	return client
}

// TestHTTPClientTimeoutAndRecovery checks that a request which never receives
// its response headers or its full body fails after requestTimeout, and that
// the same client succeeds on the next request.
func TestHTTPClientTimeoutAndRecovery(t *testing.T) {
	stalls := []struct {
		name       string
		statusCode int // 0 means the response headers never arrive
		errorBody  bool
	}{
		{name: "response_headers"},
		{name: "success_response_body", statusCode: http.StatusOK},
		{name: "error_response_body", statusCode: http.StatusServiceUnavailable, errorBody: true},
	}

	for _, request := range timeoutTestRequests {
		for _, stall := range stalls {
			if stall.errorBody && !request.readsErrorBody {
				// This method returns the status error without reading the
				// body, so a stalled error body cannot block it.
				continue
			}

			t.Run(request.name+"/"+stall.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					client := newTimeoutTestClient(t)
					attempts := 0

					// Replace only the transport: the client keeps the
					// production Timeout, so removing it breaks this test.
					client.client.Transport = timeoutRoundTripper(func(req *http.Request) (*http.Response, error) {
						attempts++

						if attempts == 1 {
							if stall.statusCode == 0 {
								<-req.Context().Done()
								return nil, req.Context().Err()
							}

							return &http.Response{
								StatusCode: stall.statusCode,
								Header:     make(http.Header),
								Body:       &timeoutBody{ctx: req.Context()},
								Request:    req,
							}, nil
						}

						// An empty body is a valid empty protobuf message for
						// each of the three endpoints.
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     make(http.Header),
							Body:       io.NopCloser(strings.NewReader("")),
							Request:    req,
						}, nil
					})

					// The caller's deadline is longer than requestTimeout, and
					// also bounds the test if the client timeout is removed.
					ctx, cancel := context.WithTimeout(context.Background(), 2*requestTimeout)
					defer cancel()

					started := time.Now()
					err := request.fetch(ctx, client)

					require.ErrorIs(t, err, context.DeadlineExceeded)
					assert.Equal(t, requestTimeout, time.Since(started))
					require.NoError(t, ctx.Err(), "the HTTP client should time out before its caller")

					require.NoError(t, request.fetch(ctx, client), "the same client should recover on the next request")
					assert.Equal(t, 2, attempts)
				})
			})
		}
	}
}

// TestHTTPClientRespectsCallerCancellation checks that a caller deadline
// shorter than requestTimeout, or an explicit cancellation, still ends the
// request first.
func TestHTTPClientRespectsCallerCancellation(t *testing.T) {
	cases := []struct {
		name     string
		deadline bool
		wantErr  error
		wantTime time.Duration
	}{
		{name: "earlier_deadline", deadline: true, wantErr: context.DeadlineExceeded, wantTime: time.Second},
		{name: "explicit_cancellation", wantErr: context.Canceled},
	}

	for _, request := range timeoutTestRequests {
		for _, testCase := range cases {
			t.Run(request.name+"/"+testCase.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					client := newTimeoutTestClient(t)

					var ctx context.Context
					var cancel context.CancelFunc
					if testCase.deadline {
						ctx, cancel = context.WithTimeout(context.Background(), time.Second)
					} else {
						ctx, cancel = context.WithCancel(context.Background())
					}
					defer cancel()

					client.client.Transport = timeoutRoundTripper(func(req *http.Request) (*http.Response, error) {
						if !testCase.deadline {
							cancel()
						}

						<-req.Context().Done()
						return nil, req.Context().Err()
					})

					started := time.Now()
					err := request.fetch(ctx, client)

					require.ErrorIs(t, err, testCase.wantErr)
					assert.Equal(t, testCase.wantTime, time.Since(started))
				})
			})
		}
	}
}
