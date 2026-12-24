// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package telemetry

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRedactURL(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "no credentials", in: "http://proxy.example.com:3128", want: "http://proxy.example.com:3128"},
		{name: "user and password", in: "http://user:s3cret@proxy.example.com:3128", want: "http://xxxxx@proxy.example.com:3128"},
		{name: "token as user name", in: "https://s3cret@repo.example.com/apt", want: "https://xxxxx@repo.example.com/apt"},
		{name: "no scheme", in: "user:s3cret@proxy.example.com:3128", want: "xxxxx@proxy.example.com:3128"},
		{name: "no scheme, token as user name", in: "s3cret@registry.example.com/agent-package", want: "xxxxx@registry.example.com/agent-package"},
		{name: "no scheme, URL in query", in: "s3cret@registry.example.com/path?next=https://example.com", want: "xxxxx@registry.example.com/path?next=https://example.com"},
		{name: "no scheme, @ only in query", in: "registry.example.com?contact=user@example.com", want: "registry.example.com?contact=user@example.com"},
		{name: "no scheme, @ only in fragment", in: "registry.example.com#user@example.com", want: "registry.example.com#user@example.com"},
		{name: "no scheme, @ only in path", in: "registry.example.com/agent@sha256:abc", want: "registry.example.com/agent@sha256:abc"},
		{name: "host and port only", in: "proxy.example.com:3128", want: "proxy.example.com:3128"},
		{name: "unparseable", in: "http://user:s3cret@proxy.example.com:port", want: "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, RedactURL(tc.in))
		})
	}
}

type staticRoundTripper struct{}

func (staticRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
}

func TestRoundTripperDropsURLUserInfo(t *testing.T) {
	parent, ctx := StartSpanFromContext(context.Background(), "parent")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://user:s3cret@registry.example.com/v2/", nil)
	require.NoError(t, err)

	res, err := WrapRoundTripper(staticRoundTripper{}).RoundTrip(req)
	require.NoError(t, err)
	defer res.Body.Close()

	var httpSpan *Span
	for _, s := range globalTracer.flushCompletedSpans() {
		if s.span.Name == "http.request" && s.span.ParentID == parent.span.SpanID {
			httpSpan = s
		}
	}
	require.NotNil(t, httpSpan, "the http.request span should be recorded")
	assert.Equal(t, "https://registry.example.com/v2/", httpSpan.span.Meta["http.url"])
	for key, value := range httpSpan.span.Meta {
		assert.NotContains(t, value, "s3cret", "tag %s must not contain URL credentials", key)
	}
}
