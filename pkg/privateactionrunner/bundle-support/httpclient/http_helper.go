// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package httpclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/util"
)

// HTTPClient is an interface for http.Client that enables mocking
type HTTPClient interface {
	Do(*http.Request) (*http.Response, error)
}

// Provider can be used by action handlers to create HTTP clients
type Provider interface {
	NewDefaultClient() (HTTPClient, error)
	NewClient(runnerConfig *RunnerHttpClientConfig) (HTTPClient, error)
}

type defaultHTTPClientProvider struct {
	runnerConfig            config.Config
	enforceURLAllowlist     bool
	enforceDomainAllowlist  bool
	sameOriginRedirectsOnly bool
}

// ProviderOption configures optional behavior on the default HTTP client provider.
type ProviderOption func(*defaultHTTPClientProvider)

// WithURLAllowlistDisabled stops clients created by this provider from enforcing
// private_action_runner.http_allowlist, and domain_allowlist in its place unless
// WithDomainAllowlist is also set.
func WithURLAllowlistDisabled() ProviderOption {
	return func(p *defaultHTTPClientProvider) {
		p.enforceURLAllowlist = false
	}
}

// WithDomainAllowlist makes all clients created by this provider refuse
// requests, redirects included, to a host outside private_action_runner.domain_allowlist.
func WithDomainAllowlist() ProviderOption {
	return func(p *defaultHTTPClientProvider) {
		p.enforceDomainAllowlist = true
	}
}

// WithSameOriginRedirectsOnly makes all clients created by this provider refuse
// redirects to another origin, see RunnerHttpClientConfig.SameOriginRedirectsOnly.
func WithSameOriginRedirectsOnly() ProviderOption {
	return func(p *defaultHTTPClientProvider) {
		p.sameOriginRedirectsOnly = true
	}
}

func NewDefaultProvider(runnerConfig config.Config, opts ...ProviderOption) Provider {
	p := &defaultHTTPClientProvider{
		runnerConfig:        runnerConfig,
		enforceURLAllowlist: true,
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// wrapClient enforces private_action_runner.domain_allowlist when it is set, in place
// of http_allowlist, which it replaces; http_allowlist applies only while it is unset.
func (d defaultHTTPClientProvider) wrapClient(client *http.Client) HTTPClient {
	domainAllowlistSet := d.runnerConfig.DomainAllowlist() != nil
	if d.enforceDomainAllowlist || (d.enforceURLAllowlist && domainAllowlistSet) {
		client.Transport = &domainAllowlistTransport{inner: client.Transport, config: d.runnerConfig}
	}
	if d.enforceURLAllowlist && !domainAllowlistSet {
		client.Transport = &urlAllowlistTransport{inner: client.Transport, config: d.runnerConfig}
	}
	return client
}

func (d defaultHTTPClientProvider) NewDefaultClient() (HTTPClient, error) {
	client, err := NewRunnerHttpClient(&RunnerHttpClientConfig{
		HTTPTimeout:             d.runnerConfig.HTTPTimeout(),
		SameOriginRedirectsOnly: d.sameOriginRedirectsOnly,
	})
	if err != nil {
		return nil, util.DefaultActionErrorWithDisplayError(fmt.Errorf("error creating HTTP client: %w", err), "Failed to create HTTP client")
	}
	return d.wrapClient(client), nil
}

func (d defaultHTTPClientProvider) NewClient(clientConfig *RunnerHttpClientConfig) (HTTPClient, error) {
	if d.sameOriginRedirectsOnly && !clientConfig.SameOriginRedirectsOnly {
		withRedirectPolicy := *clientConfig
		withRedirectPolicy.SameOriginRedirectsOnly = true
		clientConfig = &withRedirectPolicy
	}
	client, err := NewRunnerHttpClient(clientConfig)
	if err != nil {
		return nil, util.DefaultActionErrorWithDisplayError(fmt.Errorf("error creating HTTP client: %w", err), "Failed to create HTTP client")
	}
	if clientConfig.DisableRedirects {
		client.Transport = hideLocationTransport{inner: client.Transport}
		return noRedirectClient{inner: d.wrapClient(client)}, nil
	}
	return d.wrapClient(client), nil
}

type hiddenLocationKey struct{}

// noRedirectClient hides Location from http.Client, which fails on one it can't parse.
type noRedirectClient struct {
	inner HTTPClient
}

func (c noRedirectClient) Do(req *http.Request) (*http.Response, error) {
	var location []string
	resp, err := c.inner.Do(req.WithContext(context.WithValue(req.Context(), hiddenLocationKey{}, &location)))
	if resp != nil && location != nil {
		resp.Header["Location"] = location
	}
	return resp, err
}

type hideLocationTransport struct {
	inner http.RoundTripper
}

func (t hideLocationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.inner.RoundTrip(req)
	location, ok := req.Context().Value(hiddenLocationKey{}).(*[]string)
	if ok && resp != nil {
		if values, found := resp.Header["Location"]; found {
			*location = values
			delete(resp.Header, "Location")
		}
	}
	return resp, err
}

// urlAllowlistTransport checks every request, including each redirect, against
// the URL allowlist.
type urlAllowlistTransport struct {
	inner  http.RoundTripper
	config config.Config
}

func (t *urlAllowlistTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !t.config.IsURLInAllowlist(req.URL.String()) {
		// http.RoundTripper must close the request body, even on error.
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, util.DefaultActionError(errors.New("request url is not allowed by runner policy: check your configuration file"))
	}
	return t.inner.RoundTrip(req)
}

// domainAllowlistTransport checks every request, including each redirect, against
// the domain allowlist.
type domainAllowlistTransport struct {
	inner  http.RoundTripper
	config config.Config
}

func (t *domainAllowlistTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if host := req.URL.Hostname(); !t.config.IsDomainAllowed(host) {
		// http.RoundTripper must close the request body, even on error.
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("domain %q is not allowed by %s", host, par.DomainAllowlist)
	}
	return t.inner.RoundTrip(req)
}
