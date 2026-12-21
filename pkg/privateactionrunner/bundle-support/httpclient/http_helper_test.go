// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package httpclient

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	parconfigmock "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config/mock"
)

func TestURLAllowlistTransport(t *testing.T) {
	tests := []struct {
		name          string
		allowlist     []string
		requestURL    string
		expectAllowed bool
	}{
		{
			name:          "blocks disallowed URL",
			allowlist:     []string{"allowed.example.com"},
			requestURL:    "http://blocked.example.com/test",
			expectAllowed: false,
		},
		{
			name:          "allows matching URL",
			allowlist:     []string{"allowed.example.com"},
			requestURL:    "http://allowed.example.com/test",
			expectAllowed: true,
		},
		{
			name:          "allows all when no allowlist configured",
			allowlist:     nil,
			requestURL:    "http://any-url.example.com/test",
			expectAllowed: true,
		},
		{
			name:          "blocks all when allowlist is empty",
			allowlist:     []string{},
			requestURL:    "http://any-url.example.com/test",
			expectAllowed: false,
		},
		{
			name:          "allows URL matching one of multiple allowlist entries",
			allowlist:     []string{"first.example.com", "second.example.com"},
			requestURL:    "http://second.example.com/path",
			expectAllowed: true,
		},
		{
			name:          "blocks URL not in multi-entry allowlist",
			allowlist:     []string{"first.example.com", "second.example.com"},
			requestURL:    "http://third.example.com/path",
			expectAllowed: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.New(parconfigmock.New(map[string]any{"private_action_runner.http_allowlist": tt.allowlist}))
			inner := &fakeRoundTripper{response: &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}}
			transport := &urlAllowlistTransport{inner: inner, config: cfg}

			body := &closeRecorder{Reader: strings.NewReader("payload")}
			req, _ := http.NewRequest("POST", tt.requestURL, body)
			resp, err := transport.RoundTrip(req)
			if resp != nil && resp.Body != nil {
				defer resp.Body.Close()
			}

			if tt.expectAllowed {
				require.NoError(t, err)
				assert.Equal(t, 200, resp.StatusCode)
				assert.True(t, inner.called, "inner transport should be called for allowed URLs")
			} else {
				assert.Nil(t, resp)
				require.Error(t, err)
				assert.Contains(t, err.Error(), "request url is not allowed by runner policy")
				assert.False(t, inner.called, "inner transport should not be called for blocked URLs")
				assert.True(t, body.closed, "request body should be closed for blocked URLs")
			}
		})
	}
}

func TestNewDefaultProvider_EnforcesAllowlistByDefault(t *testing.T) {
	cfg := config.New(parconfigmock.New(map[string]any{"private_action_runner.http_allowlist": []string{"allowed.example.com"}}))
	provider := NewDefaultProvider(cfg)

	client, err := provider.NewDefaultClient()
	require.NoError(t, err)

	httpClient, ok := client.(*http.Client)
	require.True(t, ok)
	_, isWrapped := httpClient.Transport.(*urlAllowlistTransport)
	assert.True(t, isWrapped, "client transport should be wrapped with urlAllowlistTransport by default")
}

func TestNewDefaultProvider_WithURLAllowlistDisabled(t *testing.T) {
	cfg := config.New(parconfigmock.New(map[string]any{"private_action_runner.http_allowlist": []string{"allowed.example.com"}}))
	provider := NewDefaultProvider(cfg, WithURLAllowlistDisabled())

	client, err := provider.NewDefaultClient()
	require.NoError(t, err)

	httpClient, ok := client.(*http.Client)
	require.True(t, ok)
	_, isWrapped := httpClient.Transport.(*urlAllowlistTransport)
	assert.False(t, isWrapped, "client transport should not be wrapped when WithURLAllowlistDisabled is used")
}

type fakeRoundTripper struct {
	response *http.Response
	called   bool
}

func (f *fakeRoundTripper) RoundTrip(_ *http.Request) (*http.Response, error) {
	f.called = true
	return f.response, nil
}

type closeRecorder struct {
	io.Reader
	closed bool
}

func (c *closeRecorder) Close() error {
	c.closed = true
	return nil
}
