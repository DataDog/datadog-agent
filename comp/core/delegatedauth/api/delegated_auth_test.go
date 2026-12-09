// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package api

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetAPIKeyHonorsCanceledContext(t *testing.T) {
	config := mock.New(t)
	config.SetInTest("dd_url", "http://127.0.0.1:1")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := GetAPIKey(ctx, config, "proof", "")

	require.ErrorIs(t, err, context.Canceled)
}

func TestGetAPIKeyRefusesPlaintextOIDCExchange(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer server.Close()
	config := mock.New(t)
	config.SetInTest("dd_url", server.URL)

	_, err := GetAPIKey(context.Background(), config, "oidc-header.payload.signature", "")

	require.ErrorContains(t, err, "requires an HTTPS endpoint")
	assert.Zero(t, requests.Load())
}

func TestGetAPIKeyDoesNotFollowRedirectsWithOIDCProof(t *testing.T) {
	var redirected atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Add(1) }))
	defer target.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	TrustOIDCExchangeCertificate(t, server.Certificate())
	config := mock.New(t)
	config.SetInTest("dd_url", server.URL)

	for name, targetSite := range map[string]string{"primary site": "", "explicit target site": server.URL} {
		t.Run(name, func(t *testing.T) {
			_, err := GetAPIKey(context.Background(), config, "oidc-header.payload.signature", targetSite)

			require.ErrorContains(t, err, "307")
			assert.Zero(t, redirected.Load())
		})
	}
}

func TestGetAPIKeyVerifiesTLSForOIDCProofDespiteSkipSSLValidation(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	config := mock.New(t)
	config.SetInTest("dd_url", server.URL)
	config.SetInTest("skip_ssl_validation", true)

	_, err := GetAPIKey(context.Background(), config, "oidc-header.payload.signature", "")
	require.ErrorContains(t, err, "certificate")
	assert.Zero(t, requests.Load(), "the workload token reached an unverified server")

	TrustOIDCExchangeCertificate(t, server.Certificate())
	_, err = GetAPIKey(context.Background(), config, "oidc-header.payload.signature", "")
	require.ErrorContains(t, err, "401")
	assert.EqualValues(t, 1, requests.Load())
}

func TestGetAPIKeyKeepsSkipSSLValidationForNonOIDCProofs(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	config := mock.New(t)
	config.SetInTest("dd_url", server.URL)
	config.SetInTest("skip_ssl_validation", true)

	_, _ = GetAPIKey(context.Background(), config, "aws-proof", "")
	assert.EqualValues(t, 1, requests.Load())
}

func TestHardenForBearerProofDisablesTLSKeyLogging(t *testing.T) {
	transport := &http.Transport{TLSClientConfig: &tls.Config{KeyLogWriter: io.Discard, InsecureSkipVerify: true}}

	require.NoError(t, hardenForBearerProof("https://api.datadoghq.com/api/v2/intake-key", transport, &http.Client{}))

	assert.Nil(t, transport.TLSClientConfig.KeyLogWriter)
	assert.False(t, transport.TLSClientConfig.InsecureSkipVerify)
}

func TestParseResponse(t *testing.T) {
	tests := []struct {
		name         string
		responseJSON string
		wantAPIKey   string
		wantErr      bool
	}{
		{
			name: "valid response",
			responseJSON: `{
				"data": {
					"attributes": {
						"api_key": "test-api-key-12345"
					}
				}
			}`,
			wantAPIKey: "test-api-key-12345",
			wantErr:    false,
		},
		{
			name: "valid response with extra fields",
			responseJSON: `{
				"data": {
					"id": "some-id",
					"type": "intake-key",
					"attributes": {
						"api_key": "another-test-key",
						"created_at": "2025-01-01T00:00:00Z",
						"name": "test-key"
					}
				}
			}`,
			wantAPIKey: "another-test-key",
			wantErr:    false,
		},
		{
			name: "empty api_key",
			responseJSON: `{
				"data": {
					"attributes": {
						"api_key": ""
					}
				}
			}`,
			wantAPIKey: "",
			wantErr:    true,
		},
		{
			name: "missing attributes",
			responseJSON: `{
				"data": {
					"id": "some-id"
				}
			}`,
			wantAPIKey: "",
			wantErr:    true,
		},
		{
			name: "missing data",
			responseJSON: `{
				"error": "something went wrong"
			}`,
			wantAPIKey: "",
			wantErr:    true,
		},
		{
			name:         "invalid json",
			responseJSON: `{invalid json`,
			wantAPIKey:   "",
			wantErr:      true,
		},
		{
			name:         "empty response",
			responseJSON: `{}`,
			wantAPIKey:   "",
			wantErr:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			apiKey, err := parseResponse([]byte(tt.responseJSON))

			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, apiKey)
			} else {
				require.NoError(t, err)
				require.NotNil(t, apiKey)
				assert.Equal(t, tt.wantAPIKey, *apiKey)
			}
		})
	}
}

func TestTokenResponseStructure(t *testing.T) {
	// Test that the struct fields are properly tagged and can be marshaled/unmarshaled
	response := TokenResponse{
		Data: TokenData{
			Attributes: TokenAttributes{
				APIKey: "test-key",
			},
		},
	}

	// Marshal to JSON
	jsonBytes, err := json.Marshal(response)
	require.NoError(t, err)

	// Verify JSON structure
	expectedJSON := `{"data":{"attributes":{"api_key":"test-key"}}}`
	assert.JSONEq(t, expectedJSON, string(jsonBytes))

	// Unmarshal back
	var unmarshaled TokenResponse
	err = json.Unmarshal(jsonBytes, &unmarshaled)
	require.NoError(t, err)
	assert.Equal(t, "test-key", unmarshaled.Data.Attributes.APIKey)
}

func TestGetAPIDomain(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		want     string
	}{
		// Production domains
		{
			name:     "production intake domain",
			endpoint: "https://agent.datadoghq.com",
			want:     "https://api.datadoghq.com",
		},
		{
			name:     "production intake domain with trailing dot",
			endpoint: "https://agent.datadoghq.com.",
			want:     "https://api.datadoghq.com.",
		},
		{
			// Regression test: hostOnly must use url.URL.Hostname() (which strips a port),
			// not the raw Host field, or domainURLRegexp never matches and the endpoint is
			// returned unchanged - sending the key exchange to the wrong host/port.
			name:     "production intake domain with explicit port",
			endpoint: "https://agent.datadoghq.com:443",
			want:     "https://api.datadoghq.com",
		},
		{
			name:     "production intake domain with uppercase hostname",
			endpoint: "https://agent.DATADOGHQ.com",
			want:     "https://api.datadoghq.com",
		},
		{
			name:     "production EU domain",
			endpoint: "https://agent.datadoghq.eu",
			want:     "https://api.datadoghq.eu",
		},
		{
			name:     "production regional US1 domain",
			endpoint: "https://agent.us1.datadoghq.com",
			want:     "https://api.us1.datadoghq.com",
		},
		{
			name:     "production regional EU1 domain",
			endpoint: "https://metrics.eu1.datadoghq.com",
			want:     "https://api.eu1.datadoghq.com",
		},
		{
			name:     "multi-label subdomain (APM intake)",
			endpoint: "https://trace.agent.datadoghq.com",
			want:     "https://api.datadoghq.com",
		},
		{
			name:     "multi-label subdomain (logs/EVP intake)",
			endpoint: "https://agent-http-intake.logs.datadoghq.com",
			want:     "https://api.datadoghq.com",
		},
		{
			name:     "multi-label subdomain with regional prefix",
			endpoint: "https://agent-http-intake.logs.us3.datadoghq.com",
			want:     "https://api.us3.datadoghq.com",
		},
		// Regression: a bare regional site (no leading subdomain label) must keep its regional
		// prefix - the regex's leading-subdomain group is optional, so "us5." is captured as the
		// regional prefix rather than swallowed as a subdomain.
		{
			name:     "bare regional site US5",
			endpoint: "https://us5.datadoghq.com",
			want:     "https://api.us5.datadoghq.com",
		},
		{
			name:     "bare regional site AP1",
			endpoint: "https://ap1.datadoghq.com",
			want:     "https://api.ap1.datadoghq.com",
		},
		{
			name:     "bare regional site without scheme",
			endpoint: "us5.datadoghq.com",
			want:     "https://api.us5.datadoghq.com",
		},
		// Regression: a bare Datadog domain (no subdomain at all) must match rather than being
		// returned unchanged, which would produce a malformed token URL (no scheme, no api. prefix).
		{
			name:     "bare production domain",
			endpoint: "https://datadoghq.com",
			want:     "https://api.datadoghq.com",
		},
		{
			name:     "bare production domain without scheme",
			endpoint: "datadoghq.com",
			want:     "https://api.datadoghq.com",
		},
		{
			name:     "bare gov domain",
			endpoint: "ddog-gov.com",
			want:     "https://api.ddog-gov.com",
		},
		{
			name:     "bare staging domain",
			endpoint: "datad0g.com",
			want:     "https://api.datad0g.com",
		},
		// Staging/internal domains (datad0g.com)
		{
			name:     "staging intake domain",
			endpoint: "https://agent.datad0g.com",
			want:     "https://api.datad0g.com",
		},
		{
			name:     "staging intake domain with trailing dot",
			endpoint: "https://agent.datad0g.com.",
			want:     "https://api.datad0g.com.",
		},
		{
			name:     "staging EU domain",
			endpoint: "https://agent.datad0g.eu",
			want:     "https://api.datad0g.eu",
		},
		{
			name:     "staging regional US1 domain",
			endpoint: "https://agent.us1.datad0g.com",
			want:     "https://api.us1.datad0g.com",
		},
		// Gov cloud
		{
			name:     "gov cloud domain",
			endpoint: "https://agent.ddog-gov.com",
			want:     "https://api.ddog-gov.com",
		},
		{
			name:     "gov cloud domain with trailing dot",
			endpoint: "https://agent.ddog-gov.com.",
			want:     "https://api.ddog-gov.com.",
		},
		// Unknown/custom domains (should pass through unchanged)
		{
			name:     "custom domain unchanged",
			endpoint: "https://custom.example.com",
			want:     "https://custom.example.com",
		},
		{
			name:     "localhost unchanged",
			endpoint: "http://localhost:8080",
			want:     "http://localhost:8080",
		},
		{
			name:     "IP address unchanged",
			endpoint: "https://192.168.1.1",
			want:     "https://192.168.1.1",
		},
		// Edge cases
		{
			name:     "already app subdomain",
			endpoint: "https://api.datadoghq.com",
			want:     "https://api.datadoghq.com",
		},
		{
			name:     "with trailing slash",
			endpoint: "https://agent.datadoghq.com/",
			want:     "https://api.datadoghq.com",
		},
		// Regression: map-shaped additional_endpoints entries can be full URLs with a path (e.g.
		// apm_config.profiling_additional_endpoints uses the full intake URL, path included, as
		// its map key). The regex must be matched against the host only, not the whole URL.
		{
			name:     "path-shaped endpoint (profiling intake URL)",
			endpoint: "https://intake.profile.datadoghq.eu/api/v2/profile",
			want:     "https://api.datadoghq.eu",
		},
		{
			name:     "path-shaped endpoint with regional prefix",
			endpoint: "https://agent-http-intake.logs.us3.datadoghq.com/v1/input",
			want:     "https://api.us3.datadoghq.com",
		},
		{
			name:     "custom domain with path unchanged",
			endpoint: "https://custom.example.com/some/path",
			want:     "https://custom.example.com/some/path",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getAPIDomain(tt.endpoint)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolveTokenURL(t *testing.T) {
	// Regression test: dual-shipping additional_endpoints instances must exchange their proof
	// against their OWN target site, not the agent's primary dd_url/site - those are very often
	// different sites (e.g. staging ships to datad0g.com + datadoghq.com, but dd_url only names
	// one of them).
	cfg := mock.NewFromYAML(t, `dd_url: "https://agent.datadoghq.com"`)

	t.Run("empty targetSite falls back to the agent's primary site", func(t *testing.T) {
		got, err := ResolveTokenURL(cfg, "")
		require.NoError(t, err)
		assert.Equal(t, "https://api.datadoghq.com/api/v2/intake-key", got)
	})

	t.Run("non-empty targetSite overrides the primary site", func(t *testing.T) {
		got, err := ResolveTokenURL(cfg, "https://agent.datad0g.com")
		require.NoError(t, err)
		assert.Equal(t, "https://api.datad0g.com/api/v2/intake-key", got)
	})

	t.Run("custom DNS target is preserved", func(t *testing.T) {
		got, err := ResolveTokenURL(cfg, "https://intake.example.com")
		require.NoError(t, err)
		assert.Equal(t, "https://intake.example.com/api/v2/intake-key", got)
	})

	t.Run("bare custom DNS target defaults to HTTPS", func(t *testing.T) {
		got, err := ResolveTokenURL(cfg, "intake.example.internal:8443")
		require.NoError(t, err)
		assert.Equal(t, "https://intake.example.internal:8443/api/v2/intake-key", got)
	})

	t.Run("protocol-relative Datadog target uses its API domain", func(t *testing.T) {
		got, err := ResolveTokenURL(cfg, "//orchestrator.second-org.us3.datadoghq.com")
		require.NoError(t, err)
		assert.Equal(t, "https://api.us3.datadoghq.com/api/v2/intake-key", got)
	})

	t.Run("protocol-relative custom target preserves port and path", func(t *testing.T) {
		got, err := ResolveTokenURL(cfg, "//intake.example.internal:8443/proxy")
		require.NoError(t, err)
		assert.Equal(t, "https://intake.example.internal:8443/proxy/api/v2/intake-key", got)
	})

	t.Run("relative target without a host is rejected", func(t *testing.T) {
		_, err := ResolveTokenURL(cfg, "///orchestrator.example.com")
		require.ErrorContains(t, err, "must use HTTPS")
	})

	t.Run("custom DNS target rejects plaintext HTTP", func(t *testing.T) {
		_, err := ResolveTokenURL(cfg, "http://intake.example.com")
		require.ErrorContains(t, err, "must use HTTPS")
	})

	t.Run("known Datadog HTTP target is upgraded to its HTTPS API domain", func(t *testing.T) {
		got, err := ResolveTokenURL(cfg, "http://agent.datadoghq.com")
		require.NoError(t, err)
		assert.Equal(t, "https://api.datadoghq.com/api/v2/intake-key", got)
	})

	// The primary dd_url may legitimately point at an HTTP proxy.
	t.Run("empty targetSite falling back to an unrecognized primary site (e.g. a proxy) still resolves", func(t *testing.T) {
		proxyCfg := mock.NewFromYAML(t, `dd_url: "https://my-proxy.internal"`)
		got, err := ResolveTokenURL(proxyCfg, "")
		require.NoError(t, err)
		assert.Equal(t, "https://my-proxy.internal/api/v2/intake-key", got)
	})
}

func TestCheckDelegatedAuthRedirect(t *testing.T) {
	httpsRequest := &http.Request{URL: &url.URL{Scheme: "https", Host: "intake.example.com"}}
	require.NoError(t, checkDelegatedAuthRedirect(httpsRequest, nil))

	httpRequest := &http.Request{URL: &url.URL{Scheme: "http", Host: "intake.example.com"}}
	require.ErrorContains(t, checkDelegatedAuthRedirect(httpRequest, nil), "must use HTTPS")
}

func TestErrorDetail(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "json:api detail",
			body: `{"errors":[{"status":"401","title":"Unauthorized","detail":"Authenticated as arn:aws:sts::123:assumed-role/R/s but no identity mapping was found."}]}`,
			want: ": Authenticated as arn:aws:sts::123:assumed-role/R/s but no identity mapping was found.",
		},
		{name: "title only when no detail", body: `{"errors":[{"title":"Unauthorized"}]}`, want: ": Unauthorized"},
		{name: "multiple errors joined", body: `{"errors":[{"detail":"a"},{"detail":"b"}]}`, want: ": a; b"},
		{name: "non-json body yields nothing", body: `<html>502 Bad Gateway</html>`, want: ""},
		{name: "empty errors array yields nothing", body: `{"errors":[]}`, want: ""},
		{name: "empty body yields nothing", body: ``, want: ""},
		// A success-shaped body must never be surfaced (defense-in-depth: the API key lives here on 200,
		// but errorDetail only runs on non-200 and reads only errors[].title/detail).
		{name: "success-shaped body yields nothing", body: `{"data":{"attributes":{"api_key":"SECRETKEY"}}}`, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := errorDetail([]byte(tt.body))
			assert.Equal(t, tt.want, got)
			assert.NotContains(t, got, "SECRETKEY")
		})
	}
}

func TestGetAPIKeyRefusesAnHTTPSToHTTPRedirectForEveryTarget(t *testing.T) {
	// The strict redirect policy used to apply only to an explicit target site, leaving the
	// primary site on Go's default, which follows a downgrade to plaintext. Instances sharing
	// one exchange no longer each send their own request, so the policy would otherwise depend
	// on which instance happened to lead.
	var downgraded atomic.Int32
	plaintext := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { downgraded.Add(1) }))
	defer plaintext.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plaintext.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer server.Close()

	config := mock.New(t)
	config.SetInTest("dd_url", server.URL)
	config.SetInTest("skip_ssl_validation", true)

	for name, targetSite := range map[string]string{"primary site": "", "explicit target site": server.URL} {
		t.Run(name, func(t *testing.T) {
			_, err := GetAPIKey(context.Background(), config, "aws-sigv4-proof", targetSite)

			require.ErrorContains(t, err, "must use HTTPS")
			assert.Zero(t, downgraded.Load(), "the exchange must never reach a plaintext endpoint")
		})
	}
}
