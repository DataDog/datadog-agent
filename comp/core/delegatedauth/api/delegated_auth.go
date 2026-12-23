// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

// Package api provides the configuration and implementation for exchanging a delegated auth proof for an API key
package api

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/delegatedauth/common"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/config/utils"
	httputils "github.com/DataDog/datadog-agent/pkg/util/http"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Nil uses the system roots; tests replace it to trust httptest servers.
var oidcExchangeRootCAs *x509.CertPool

const (
	authorizationType = "Delegated"

	contentTypeHeader   = "Content-Type"
	authorizationHeader = "Authorization"
	applicationJSON     = "application/json"

	// httpClientTimeout is the maximum time to wait for the HTTP request to complete
	httpClientTimeout = 30 * time.Second

	// maxResponseBodySize limits the response body to prevent memory exhaustion (1 MB should be more than enough for an API key response)
	maxResponseBodySize = 1 * 1024 * 1024
)

// domainURLRegexp matches and captures known Datadog domains with optional protocol and trailing characters
// Captures: protocol (optional), subdomain (ignored), regional prefix + base domain, trailing dot (optional)
// Examples: https://agent.datad0g.com., http://metrics.us1.datadoghq.com, agent.ddog-gov.com,
// trace.agent.datadoghq.com, agent-http-intake.logs.us3.datadoghq.com (multi-label subdomains).
// The subdomain group is lazy and optional (*?) so a regional prefix like "us3." is captured on its
// own rather than swallowed as part of the subdomain, and a bare site like "us5.datadoghq.com" or
// "datadoghq.com" (no leading subdomain) still matches.
var domainURLRegexp = regexp.MustCompile(`^(?:https?://)?(?:[^./]+\.)*?((?:[a-z]{2,}\d{1,2}\.)?)(?:(datadoghq|datad0g)\.(com|eu)|(ddog-gov\.com))(\.)?\/?$`)

// hostOnly extracts just the host from endpoint (which may be a bare hostname or a full URL,
// e.g. apm_config.profiling_additional_endpoints uses full URLs as map keys) so domainURLRegexp,
// which expects a bare hostname, can match it. Returns endpoint unchanged if it can't be parsed.
func hostOnly(endpoint string) string {
	raw := endpoint
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return endpoint
	}
	// Hostname() strips a port if present (e.g. "agent.datadoghq.com:443" -> "agent.datadoghq.com")
	// - domainURLRegexp expects a bare hostname and doesn't account for a trailing port.
	return strings.ToLower(u.Hostname())
}

// getAPIDomain transforms intake/metrics endpoints (e.g., agent.datad0g.com) to API endpoints (e.g., api.datad0g.com)
// for known Datadog domains. This ensures API operations use the correct subdomain. endpoint may be
// a bare hostname, a full URL, or a full URL with a path - only the host is matched against the
// known Datadog domain pattern.
// If the endpoint doesn't match a known Datadog domain pattern, it is returned unchanged.
func getAPIDomain(endpoint string) string {
	matches := domainURLRegexp.FindStringSubmatch(hostOnly(endpoint))
	if matches == nil {
		log.Debugf("Endpoint '%s' does not match known Datadog domain pattern, using unchanged", endpoint)
		return endpoint
	}

	// matches[1] = regional prefix (e.g., "us1.", "eu1.", or "")
	// matches[2] = base domain name (e.g., "datadoghq", "datad0g", or "")
	// matches[3] = TLD (e.g., "com", "eu", or "")
	// matches[4] = gov cloud domain (e.g., "ddog-gov.com", or "")
	// matches[5] = trailing dot (e.g., ".", or "")

	var baseDomain string
	if matches[4] != "" {
		// Gov cloud domain
		baseDomain = matches[4]
	} else {
		// Regular Datadog domain
		baseDomain = matches[1] + matches[2] + "." + matches[3]
	}

	// Append trailing dot if present
	if matches[5] != "" {
		baseDomain += "."
	}

	return "https://api." + baseDomain
}

// ResolveTokenURL builds the intake-key exchange URL for a given targetSite, including custom DNS
// names and forwarders. Known Datadog targets are normalized to their HTTPS API domain; custom
// explicit targets must use HTTPS. An empty targetSite falls back to the primary dd_url/site.
//
// It is exported so that callers can tell whether two targets exchange against the same endpoint.
// Pipeline hosts differ per product (agent.datadoghq.com, agent-http-intake.logs.datadoghq.com,
// intake.profile.datadoghq.eu, ...) while normalizing to one API domain, so the raw target is not
// a sound identity for the exchange and this resolved URL is.
func ResolveTokenURL(cfg pkgconfigmodel.Reader, targetSite string) (string, error) {
	return resolveExchangeURL(cfg, targetSite, "/api/v2/intake-key")
}

func resolveExchangeURL(cfg pkgconfigmodel.Reader, targetSite, path string) (string, error) {
	explicitTarget := targetSite != ""
	site := targetSite
	if site == "" {
		site = utils.GetInfraEndpoint(cfg)
	}
	if strings.HasPrefix(site, "//") {
		site = "https:" + site
	}
	site = getAPIDomain(site)
	if !strings.Contains(site, "://") {
		site = "https://" + site
	}
	if explicitTarget {
		parsed, err := url.Parse(site)
		if err != nil {
			return "", fmt.Errorf("invalid delegated auth target %q: %w", site, err)
		}
		if parsed.Scheme != "https" || parsed.Host == "" {
			return "", fmt.Errorf("delegated auth target %q must use HTTPS", site)
		}
	}
	return site + path, nil
}

func checkDelegatedAuthRedirect(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return fmt.Errorf("delegated auth redirect target %q must use HTTPS", req.URL.String())
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

func isBearerProof(proof string) bool {
	return strings.HasPrefix(proof, common.OIDCProofPrefix)
}

// hardenForBearerProof applies to every exchange that sends an oidc- proof, whose workload JWT is a replayable bearer credential.
func hardenForBearerProof(endpoint string, transport *http.Transport, client *http.Client) error {
	if parsed, err := url.Parse(endpoint); err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return errors.New("custom OIDC delegated auth requires an HTTPS endpoint")
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if transport.TLSClientConfig.InsecureSkipVerify {
		log.Warn("skip_ssl_validation is ignored for custom OIDC delegated auth; the workload token is only sent to a verified endpoint")
	}
	transport.TLSClientConfig.InsecureSkipVerify = false
	transport.TLSClientConfig.RootCAs = oidcExchangeRootCAs
	transport.TLSClientConfig.KeyLogWriter = nil
	return nil
}

// GetAPIKey performs the cloud auth exchange and returns an API key.
// The delegatedAuthProof is a signed AWS request carrying the org id, or an oidc- workload JWT (see hardenForBearerProof).
//
// targetSite, if non-empty, is the site/domain to exchange the proof against (e.g. an
// `additional_endpoints` domain for a dual-shipping DELA[...] instance targeting a different
// site than the agent's primary `dd_url`/`site`). If empty, falls back to the agent's configured
// primary site - the original, single-org behavior.
func GetAPIKey(ctx context.Context, cfg pkgconfigmodel.Reader, delegatedAuthProof string, targetSite string) (*string, error) {
	var apiKey *string

	url, err := ResolveTokenURL(cfg, targetSite)
	if err != nil {
		return nil, err
	}
	log.Infof("Getting API key from: %s with cloud auth proof", url)

	transport := httputils.CreateHTTPTransport(cfg)
	client := &http.Client{
		Transport: transport,
		Timeout:   httpClientTimeout,
	}
	// Applied whatever the target. It used to be set only for an explicit targetSite, which left
	// the primary site on Go's default policy and so willing to follow an https->http redirect.
	// Since instances sharing one exchange no longer each send their own request, that would have
	// made the policy depend on which instance happened to lead; the strict one is correct for
	// both, and a delegated auth exchange has no reason to accept a downgrade.
	client.CheckRedirect = checkDelegatedAuthRedirect
	if isBearerProof(delegatedAuthProof) {
		if err := hardenForBearerProof(url, transport, client); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewBuffer([]byte("")))
	if err != nil {
		return nil, err
	}
	req.Header.Set(contentTypeHeader, applicationJSON)
	req.Header.Set(authorizationHeader, fmt.Sprintf("%s %s", authorizationType, delegatedAuthProof))
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// Limit response body size to prevent memory exhaustion from malicious/malformed responses
	limitedReader := io.LimitReader(resp.Body, maxResponseBodySize)
	tokenBytes, err := io.ReadAll(limitedReader)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		// Surface the server's JSON:API error detail (ex: the verified identity + "no identity
		// mapping was found" guidance from the intake-key endpoint), which is otherwise only
		// visible in Datadog's internal logs. We extract only the server-authored title/detail
		// fields, never the raw body, so a successful-path token (200 only) or any unexpected
		// content cannot leak into logs.
		err = fmt.Errorf("failed to get API key: %s%s", resp.Status, errorDetail(tokenBytes))
		return nil, err
	}

	apiKey, err = parseResponse(tokenBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}
	log.Infof("Successfully parsed delegated API key")
	return apiKey, nil
}

// TokenResponse represents the response from the intake-key endpoint
type TokenResponse struct {
	Data TokenData `json:"data"`
}

// TokenData represents the data field in the token response
type TokenData struct {
	Attributes TokenAttributes `json:"attributes"`
}

// TokenAttributes represents the attributes field containing the API key
type TokenAttributes struct {
	APIKey string `json:"api_key"`
}

// errorDetail extracts the human-readable message(s) from a JSON:API error response body,
// returning ": <detail>" for appending to an error. It surfaces only the server-authored
// title/detail fields (never the raw body), so a successful-path token or any unexpected content
// cannot leak into logs. Returns "" when the body is not a JSON:API error envelope.
func errorDetail(body []byte) string {
	var envelope struct {
		Errors []struct {
			Title  string `json:"title"`
			Detail string `json:"detail"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return ""
	}
	var msgs []string
	for _, e := range envelope.Errors {
		switch {
		case e.Detail != "":
			msgs = append(msgs, e.Detail)
		case e.Title != "":
			msgs = append(msgs, e.Title)
		}
	}
	if len(msgs) == 0 {
		return ""
	}
	return ": " + strings.Join(msgs, "; ")
}

func parseResponse(tokenBytes []byte) (*string, error) {
	var tokenResponse TokenResponse
	err := json.Unmarshal(tokenBytes, &tokenResponse)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	// Validate that we got an API key
	if tokenResponse.Data.Attributes.APIKey == "" {
		return nil, errors.New("api_key is empty in response")
	}

	return &tokenResponse.Data.Attributes.APIKey, nil
}
