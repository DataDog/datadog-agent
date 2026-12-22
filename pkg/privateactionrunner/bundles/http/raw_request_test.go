// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package com_datadoghq_http

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdh"
	"crypto/hpke"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	parconfigmock "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config/mock"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/encryptioncontext"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
)

// rawResult is a rawRequest output with its sealed body opened.
type rawResult struct {
	*RawRequestOutputs
	Body string
}

func runRawRequest(t *testing.T, servers []*httptest.Server, inputs map[string]interface{}, credential *privateconnection.PrivateCredentials) (*rawResult, error) {
	t.Helper()
	return runRawRequestWithStore(t, servers, inputs, credential, encryptioncontext.NewStore())
}

// runRawRequestWithStore seals every response to a fresh key, unless the inputs
// set encryptResponseTo themselves, and opens it.
func runRawRequestWithStore(t *testing.T, servers []*httptest.Server, inputs map[string]interface{}, credential *privateconnection.PrivateCredentials, store *encryptioncontext.Store) (*rawResult, error) {
	t.Helper()
	var hosts []string
	for _, server := range servers {
		target, err := url.Parse(server.URL)
		require.NoError(t, err)
		hosts = append(hosts, target.Hostname())
	}
	var privateKey hpke.PrivateKey
	if _, set := inputs["encryptResponseTo"]; !set {
		var err error
		privateKey, err = hpke.DHKEM(ecdh.P256()).GenerateKey()
		require.NoError(t, err)
		inputs["encryptResponseTo"] = responseKeyInput(privateKey)
	}
	task := &types.Task{}
	task.Data.Attributes = &types.Attributes{
		BundleID: "com.datadoghq.http", Name: "rawRequest",
		Inputs:                rawInputs(inputs),
		SecDatadogHeaderValue: "sec-value",
	}
	handler := NewRawRequestAction(config.New(parconfigmock.New(map[string]any{par.HTTPTimeoutSeconds: 5, par.HTTPAllowlist: hosts})), store)
	output, err := handler.Run(context.Background(), task, credential)
	if err != nil {
		return nil, err
	}
	result := &rawResult{RawRequestOutputs: output.(*RawRequestOutputs)}
	if privateKey != nil {
		result.Body = openResponse(t, privateKey, result.EncryptedBody)
	}
	return result, nil
}

func responseKeyInput(privateKey hpke.PrivateKey) map[string]interface{} {
	return map[string]interface{}{
		"keyType":   encryptioncontext.KeyTypeHPKE,
		"publicKey": base64.StdEncoding.EncodeToString(privateKey.PublicKey().Bytes()),
	}
}

func openResponse(t *testing.T, privateKey hpke.PrivateKey, encryptedBody string) string {
	t.Helper()
	sealed, err := base64.StdEncoding.DecodeString(encryptedBody)
	require.NoError(t, err)
	opened, err := hpke.Open(privateKey, hpke.HKDFSHA256(), hpke.AES256GCM(), []byte("dd-par-http-request-raw-response"), sealed)
	require.NoError(t, err)
	return string(opened)
}

func rawInputs(inputs map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	for key, value := range inputs {
		switch key {
		case "method":
			out["verb"] = value
		case "headers":
			var headers []interface{}
			for name, values := range value.(map[string]interface{}) {
				headers = append(headers, map[string]interface{}{"key": name, "value": values})
			}
			out["requestHeaders"] = headers
		default:
			out[key] = value
		}
	}
	return out
}

func tokenConnection(baseURL string, headers ...privateconnection.PrivateCredentialsToken) *privateconnection.PrivateCredentials {
	return &privateconnection.PrivateCredentials{
		Type:        privateconnection.TokenAuthType,
		Tokens:      []privateconnection.PrivateCredentialsToken{{Name: "token", Value: "runner-secret"}},
		HttpDetails: privateconnection.HttpDetails{BaseURL: baseURL, Headers: headers},
	}
}

func TestRawRequestReturnsUnauthorizedChallenge(t *testing.T) {
	challenge := `Bearer resource_metadata="https://mcp.internal/.well-known/oauth-protected-resource", scope="tools"`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", challenge)
		w.Header().Set("Set-Cookie", "session=private")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_token"}`))
	}))
	defer server.Close()

	output, err := runRawRequest(t, []*httptest.Server{server}, map[string]interface{}{"method": "POST", "url": server.URL + "/mcp"}, nil)
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, output.Status)
	assert.Equal(t, challenge, output.Headers.Get("WWW-Authenticate"))
	assert.Empty(t, output.Headers.Get("Set-Cookie"))
	assert.JSONEq(t, `{"error":"invalid_token"}`, output.Body)
}

func TestRawRequestSendsBodyVerbatim(t *testing.T) {
	form := "grant_type=authorization_code&code=abc&code_verifier=xyz&redirect_uri=https%3A%2F%2Fapp.datadoghq.com%2Fcb"
	var gotBody, gotContentType, gotSecHeader, gotCookie string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotBody, gotContentType = string(body), r.Header.Get("Content-Type")
		gotSecHeader, gotCookie = r.Header.Get(DdSecurityHeader), r.Header.Get("Cookie")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"at","token_type":"Bearer"}`))
	}))
	defer server.Close()

	output, err := runRawRequest(t, []*httptest.Server{server}, map[string]interface{}{
		"method": "POST",
		"url":    server.URL + "/token",
		"headers": map[string]interface{}{
			"Content-Type": []string{"application/x-www-form-urlencoded"},
			"Cookie":       []string{"leak=1"},
			"Sec-Datadog":  []string{"forged"},
		},
		"bodyBase64": base64.StdEncoding.EncodeToString([]byte(form)),
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, output.Status)
	assert.Equal(t, form, gotBody)
	assert.Equal(t, "application/x-www-form-urlencoded", gotContentType)
	assert.Equal(t, "sec-value", gotSecHeader)
	assert.Empty(t, gotCookie)
	assert.JSONEq(t, `{"access_token":"at","token_type":"Bearer"}`, output.Body)
}

func TestRawRequestDoesNotFollowRedirects(t *testing.T) {
	var followed bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed = true
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer server.Close()

	output, err := runRawRequest(t, []*httptest.Server{server}, map[string]interface{}{"method": "GET", "url": server.URL + "/.well-known/oauth-protected-resource"}, nil)
	require.NoError(t, err)
	assert.Equal(t, http.StatusFound, output.Status)
	assert.Equal(t, "/elsewhere", output.Headers.Get("Location"))
	assert.False(t, followed)
}

func TestRawRequestReturnsRedirectWithInvalidLocation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", ":")
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()

	output, err := runRawRequest(t, []*httptest.Server{server}, map[string]interface{}{"method": "GET", "url": server.URL}, nil)
	require.NoError(t, err)
	assert.Equal(t, http.StatusFound, output.Status)
	assert.Equal(t, ":", output.Headers.Get("Location"))
}

func TestRawRequestKeepsResponseEncoding(t *testing.T) {
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	_, _ = gz.Write([]byte("hello"))
	require.NoError(t, gz.Close())
	var acceptEncoding []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		acceptEncoding = r.Header.Values("Accept-Encoding")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(compressed.Bytes())
	}))
	defer server.Close()

	output, err := runRawRequest(t, []*httptest.Server{server}, map[string]interface{}{"method": "GET", "url": server.URL}, nil)
	require.NoError(t, err)
	assert.Empty(t, acceptEncoding)
	assert.Equal(t, "gzip", output.Headers.Get("Content-Encoding"))
	assert.Equal(t, compressed.String(), output.Body)
}

func TestRawRequestScopesConnectionHeadersToTheirHost(t *testing.T) {
	var mcpAuthorization, mcpProbe, idpAuthorization string
	mcp := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mcpAuthorization, mcpProbe = r.Header.Get("Authorization"), r.Header.Get("Accept")
	}))
	defer mcp.Close()
	idp := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		idpAuthorization = r.Header.Get("Authorization")
	}))
	defer idp.Close()
	servers := []*httptest.Server{mcp, idp}
	credential := tokenConnection(mcp.URL, privateconnection.PrivateCredentialsToken{Name: "Authorization", Value: "Bearer runner-secret"})

	_, err := runRawRequest(t, servers, map[string]interface{}{
		"method":  "POST",
		"url":     mcp.URL + "/mcp",
		"headers": map[string]interface{}{"Accept": []string{"{{ root_tokens.token }}"}},
	}, credential)
	require.NoError(t, err)
	assert.Equal(t, "Bearer runner-secret", mcpAuthorization)
	assert.Equal(t, "{{ root_tokens.token }}", mcpProbe)

	// httptest servers share 127.0.0.1, so the port is what tells the hosts apart.
	_, err = runRawRequest(t, servers, map[string]interface{}{"method": "POST", "url": idp.URL + "/token"}, credential)
	require.NoError(t, err)
	assert.Empty(t, idpAuthorization)
}

func TestRawRequestForwardsOnlyAllowedCallerHeaders(t *testing.T) {
	var got http.Header
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer server.Close()

	_, err := runRawRequest(t, []*httptest.Server{server}, map[string]interface{}{
		"method": "POST",
		"url":    server.URL + "/mcp",
		"headers": map[string]interface{}{
			"Mcp-Session-Id":       []string{"session-1"},
			"mcp-protocol-version": []string{"2025-06-18"},
			"X-Forwarded-For":      []string{"10.0.0.1"},
			"X-Custom":             []string{"dropped"},
		},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, "session-1", got.Get("Mcp-Session-Id"))
	assert.Equal(t, "2025-06-18", got.Get("Mcp-Protocol-Version"))
	assert.Empty(t, got.Get("X-Forwarded-For"))
	assert.Empty(t, got.Get("X-Custom"))
}

func TestRawRequestDropsRunnerOwnedConnectionHeaders(t *testing.T) {
	var got http.Header
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer server.Close()
	credential := tokenConnection(server.URL,
		privateconnection.PrivateCredentialsToken{Name: "Cookie", Value: "session=runner"},
		privateconnection.PrivateCredentialsToken{Name: "Proxy-Authorization", Value: "Basic x"},
		privateconnection.PrivateCredentialsToken{Name: DdSecurityHeader, Value: "spoofed"},
		privateconnection.PrivateCredentialsToken{Name: "X-Api-Key", Value: "kept"},
	)

	_, err := runRawRequest(t, []*httptest.Server{server}, map[string]interface{}{"method": "GET", "url": server.URL}, credential)
	require.NoError(t, err)
	assert.Empty(t, got.Get("Cookie"))
	assert.Empty(t, got.Get("Proxy-Authorization"))
	assert.Equal(t, "sec-value", got.Get(DdSecurityHeader))
	assert.Equal(t, "kept", got.Get("X-Api-Key"))
}

func TestRawRequestRejectsLargeRequestBodies(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("no request expected")
	}))
	defer server.Close()
	body := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("a"), MaxRawRequestBodyBytes+1))

	_, err := runRawRequest(t, []*httptest.Server{server}, map[string]interface{}{"method": "POST", "url": server.URL, "bodyBase64": body}, nil)
	require.ErrorContains(t, err, "larger than 8 MiB")
}

func TestSameOrigin(t *testing.T) {
	for _, test := range []struct {
		target, base string
		want         bool
	}{
		{target: "https://mcp.internal/mcp", base: "https://mcp.internal", want: true},
		{target: "https://mcp.internal/mcp", base: "http://mcp.internal", want: true},
		{target: "https://mcp.internal:443/mcp", base: "http://mcp.internal:80", want: true},
		{target: "http://mcp.internal/mcp", base: "https://mcp.internal", want: false},
		{target: "https://mcp.internal:8443/mcp", base: "https://mcp.internal", want: false},
		{target: "https://mcp.internal:8443/mcp", base: "http://mcp.internal:8443", want: true},
		{target: "https://mcp.internal:8443/mcp", base: "https://mcp.internal:9443", want: false},
		{target: "https://idp.internal/token", base: "https://mcp.internal", want: false},
	} {
		target, err := url.Parse(test.target)
		require.NoError(t, err)
		assert.Equal(t, test.want, sameOrigin(target, test.base), "%s against %s", test.target, test.base)
	}
}

func TestRawRequestRejectsAuthorizationCollision(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	defer server.Close()
	credential := tokenConnection(server.URL, privateconnection.PrivateCredentialsToken{Name: "Authorization", Value: "Bearer runner-secret"})

	_, err := runRawRequest(t, []*httptest.Server{server}, map[string]interface{}{
		"method":  "POST",
		"url":     server.URL + "/mcp",
		"headers": map[string]interface{}{"authorization": []string{"Bearer oauth-access-token"}},
	}, credential)
	require.ErrorContains(t, err, "both the request and the connection set Authorization")
	assert.Zero(t, requests)
}

func TestRawRequestRequiresBaseURLForConnectionHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("no request expected")
	}))
	defer server.Close()
	credential := tokenConnection("", privateconnection.PrivateCredentialsToken{Name: "X-Api-Key", Value: "runner-secret"})

	_, err := runRawRequest(t, []*httptest.Server{server}, map[string]interface{}{"method": "GET", "url": server.URL}, credential)
	require.ErrorContains(t, err, "require a base URL")
}

func TestRawRequestEncryptsResponseBody(t *testing.T) {
	tokenResponse := `{"access_token":"at","refresh_token":"rt"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(tokenResponse))
	}))
	defer server.Close()
	privateKey, err := hpke.DHKEM(ecdh.P256()).GenerateKey()
	require.NoError(t, err)

	output, err := runRawRequest(t, []*httptest.Server{server}, map[string]interface{}{
		"method":            "POST",
		"url":               server.URL + "/token",
		"encryptResponseTo": responseKeyInput(privateKey),
	}, nil)
	require.NoError(t, err)
	sealed, err := base64.StdEncoding.DecodeString(output.EncryptedBody)
	require.NoError(t, err)
	assert.NotContains(t, string(sealed), "refresh_token")
	assert.Equal(t, tokenResponse, openResponse(t, privateKey, output.EncryptedBody))
}

// A response can carry tokens, so rawRequest never returns one unsealed.
func TestRawRequestRequiresEncryptResponseTo(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("no request expected")
	}))
	defer server.Close()

	_, err := runRawRequest(t, []*httptest.Server{server}, map[string]interface{}{"method": "GET", "url": server.URL, "encryptResponseTo": nil}, nil)
	require.ErrorContains(t, err, "encryptResponseTo is required")
}

func TestRawRequestDecryptsSecretInputs(t *testing.T) {
	form := "grant_type=authorization_code&code=secret-code&code_verifier=v"
	var gotBody, gotAuthorization, gotAccept string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotBody, gotAuthorization, gotAccept = string(body), r.Header.Get("Authorization"), r.Header.Get("Accept")
		_, _ = w.Write([]byte(`{"access_token":"at"}`))
	}))
	defer server.Close()

	store := encryptioncontext.NewStore()
	privateKey, err := hpke.DHKEM(ecdh.P256()).GenerateKey()
	require.NoError(t, err)
	store.Set("ctx-1", privateKey)
	secrets := `{"headers":{"Authorization":["Basic Y2xpZW50OnNlY3JldA=="]},"bodyBase64":"` + base64.StdEncoding.EncodeToString([]byte(form)) + `"}`
	// Same info bytes as libs/encryptioncontext, which wf-actions-server seals with.
	sealed, err := hpke.Seal(privateKey.PublicKey(), hpke.HKDFSHA256(), hpke.AES256GCM(), []byte("dd-par-per-task-secret-input"), []byte(secrets))
	require.NoError(t, err)

	inputs := map[string]interface{}{
		"method":               "POST",
		"url":                  server.URL + "/token",
		"headers":              map[string]interface{}{"Accept": []string{"application/json"}},
		"encryptionContext":    map[string]interface{}{"keyType": encryptioncontext.KeyTypeHPKE, "encryptionContextId": "ctx-1"},
		"encryptedCredentials": base64.StdEncoding.EncodeToString(sealed),
	}
	output, err := runRawRequestWithStore(t, []*httptest.Server{server}, inputs, nil, store)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, output.Status)
	assert.Equal(t, form, gotBody)
	assert.Equal(t, "Basic Y2xpZW50OnNlY3JldA==", gotAuthorization)
	assert.Equal(t, "application/json", gotAccept)

	// The key is single use, so replaying the same task fails before any request.
	_, err = runRawRequestWithStore(t, []*httptest.Server{server}, inputs, nil, store)
	require.ErrorContains(t, err, "failed to decrypt secret inputs")
}

func TestRawRequestTruncatesLargeResponses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("a", MaxRawResponseBodyBytes+10)))
	}))
	defer server.Close()

	output, err := runRawRequest(t, []*httptest.Server{server}, map[string]interface{}{"method": "GET", "url": server.URL}, nil)
	require.NoError(t, err)
	assert.True(t, output.BodyTruncated)
	assert.Len(t, output.Body, MaxRawResponseBodyBytes)
}

func TestRawRequestRejectsInvalidInputs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("no request expected")
	}))
	defer server.Close()
	for name, inputs := range map[string]map[string]interface{}{
		"method":    {"method": "CONNECT", "url": server.URL},
		"scheme":    {"method": "GET", "url": "file:///etc/passwd"},
		"user info": {"method": "GET", "url": "https://user:pass@mcp.internal/"},
		"body":      {"method": "POST", "url": server.URL, "bodyBase64": "%%%"},
		"key type":  {"method": "GET", "url": server.URL, "encryptResponseTo": map[string]interface{}{"keyType": "rsa", "publicKey": "AA=="}},
		"key bytes": {"method": "GET", "url": server.URL, "encryptResponseTo": map[string]interface{}{"keyType": encryptioncontext.KeyTypeHPKE, "publicKey": "AA=="}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := runRawRequest(t, []*httptest.Server{server}, inputs, nil)
			require.Error(t, err)
		})
	}
}

const tokenFormTemplate = "grant_type=refresh_token&client_id={{ client_id }}&client_secret={{ client_secret }}&refresh_token={{ refresh_token }}"

// oauthConnection mirrors the HTTP_PAR_OAUTH2 token connection: Datadog sends the token values
// URL-encoded, so the runner inserts them in the form as is.
func oauthConnection(baseURL, template string) *privateconnection.PrivateCredentials {
	return &privateconnection.PrivateCredentials{
		Type: privateconnection.TokenAuthType,
		Tokens: []privateconnection.PrivateCredentialsToken{
			{Name: "client_id", Value: "client-1"},
			{Name: "client_secret", Value: "s%2Bcret%26value"},
			{Name: "refresh_token", Value: "refresh-secret"},
		},
		HttpDetails: privateconnection.HttpDetails{
			BaseURL: baseURL,
			Body:    privateconnection.HttpDetailsBody{Content: template, ContentType: "application/x-www-form-urlencoded"},
		},
	}
}

func TestRawRequestSendsConnectionBody(t *testing.T) {
	tokenResponse := `{"access_token":"at","refresh_token":"rt"}`
	var gotBody, gotContentType string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotBody, gotContentType = string(body), r.Header.Get("Content-Type")
		_, _ = w.Write([]byte(tokenResponse))
	}))
	defer server.Close()
	privateKey, err := hpke.DHKEM(ecdh.P256()).GenerateKey()
	require.NoError(t, err)

	output, err := runRawRequest(t, []*httptest.Server{server}, map[string]interface{}{
		"method":            "POST",
		"url":               server.URL + "/oauth/token",
		"encryptResponseTo": responseKeyInput(privateKey),
	}, oauthConnection(server.URL, tokenFormTemplate))
	require.NoError(t, err)
	assert.Equal(t, "grant_type=refresh_token&client_id=client-1&client_secret=s%2Bcret%26value&refresh_token=refresh-secret", gotBody)
	assert.Equal(t, "application/x-www-form-urlencoded", gotContentType)
	sealed, err := base64.StdEncoding.DecodeString(output.EncryptedBody)
	require.NoError(t, err)
	assert.NotContains(t, string(sealed), "refresh_token")
	assert.Equal(t, tokenResponse, openResponse(t, privateKey, output.EncryptedBody))
}

func TestRawRequestKeepsCallerContentTypeWithConnectionBody(t *testing.T) {
	var gotContentType string
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		gotContentType = r.Header.Get("Content-Type")
	}))
	defer server.Close()

	_, err := runRawRequest(t, []*httptest.Server{server}, map[string]interface{}{
		"method":  "POST",
		"url":     server.URL + "/oauth/token",
		"headers": map[string]interface{}{"Content-Type": []string{"application/x-www-form-urlencoded; charset=utf-8"}},
	}, oauthConnection(server.URL, tokenFormTemplate))
	require.NoError(t, err)
	assert.Equal(t, "application/x-www-form-urlencoded; charset=utf-8", gotContentType)
}

func TestRawRequestRejectsConnectionBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("no request expected")
	}))
	defer server.Close()
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("no request expected")
	}))
	defer other.Close()
	servers := []*httptest.Server{server, other}

	for name, test := range map[string]struct {
		inputs     map[string]interface{}
		credential *privateconnection.PrivateCredentials
		wantErr    string
	}{
		"task body": {
			inputs:     map[string]interface{}{"method": "POST", "url": server.URL + "/oauth/token", "bodyBase64": base64.StdEncoding.EncodeToString([]byte("grant_type=client_credentials"))},
			credential: oauthConnection(server.URL, tokenFormTemplate),
			wantErr:    "both the request and the connection set a body",
		},
		"no base URL": {
			inputs:     map[string]interface{}{"method": "POST", "url": server.URL + "/oauth/token"},
			credential: oauthConnection("", tokenFormTemplate),
			wantErr:    "requires a base URL",
		},
		"other origin": {
			inputs:     map[string]interface{}{"method": "POST", "url": other.URL + "/oauth/token"},
			credential: oauthConnection(server.URL, tokenFormTemplate),
			wantErr:    "only sent to the connection's base URL host",
		},
		"invalid template": {
			inputs:     map[string]interface{}{"method": "POST", "url": server.URL + "/oauth/token"},
			credential: oauthConnection(server.URL, "client_secret={{ client_secret"),
			wantErr:    "cannot evaluate variables in the connection body",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := runRawRequest(t, servers, test.inputs, test.credential)
			require.ErrorContains(t, err, test.wantErr)
			for _, secret := range []string{test.credential.HttpDetails.Body.Content, "client_secret", "s%2Bcret%26value", "refresh-secret"} {
				assert.NotContains(t, err.Error(), secret)
			}
		})
	}
}
