// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package com_datadoghq_http

import (
	"context"
	"crypto/ecdh"
	"crypto/hpke"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/credentials/resolver"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/encryptioncontext"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/util"
	aperrorpb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/errorcode"
	privateactionspb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/privateactions"
)

const (
	testRefreshToken   = "rt-secret-value"
	testClientSecret   = "cs-secret-value"
	testNewAccessToken = "new-access-token"
	testNewRefresh     = "new-refresh-token"
	testSealedBearer   = "Bearer sealed-access-token"
)

// recordingServer records each request and answers with respond.
type recordingServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []*http.Request
	forms    []url.Values
}

func newRecordingServer(t *testing.T, respond func(w http.ResponseWriter, r *http.Request)) *recordingServer {
	t.Helper()
	s := &recordingServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		s.mu.Lock()
		s.requests = append(s.requests, r.Clone(context.Background()))
		s.forms = append(s.forms, r.PostForm)
		s.mu.Unlock()
		respond(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *recordingServer) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func respondWith(status int, body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func newResultKey(t *testing.T) (hpke.PrivateKey, encryptioncontext.ResponseKey) {
	t.Helper()
	privateKey, err := hpke.DHKEM(ecdh.P256()).GenerateKey()
	require.NoError(t, err)
	return privateKey, encryptioncontext.ResponseKey{
		KeyType:   encryptioncontext.KeyTypeHPKE,
		PublicKey: base64.StdEncoding.EncodeToString(privateKey.PublicKey().Bytes()),
	}
}

func openOAuth2Tokens(t *testing.T, privateKey hpke.PrivateKey, sealed []byte) oauth2TokenResponse {
	t.Helper()
	plaintext, err := hpke.Open(privateKey, hpke.HKDFSHA256(), hpke.AES256GCM(), []byte("dd-par-oauth2-token-response"), sealed)
	require.NoError(t, err)
	var response oauth2TokenResponse
	require.NoError(t, json.Unmarshal(plaintext, &response))
	return response
}

func newRefreshHandler(t *testing.T, serverURL string) *Handler {
	t.Helper()
	return NewHttpRequestAction(newHTTPTestConfig(t, serverURL))
}

func newRefreshTask(apiURL string, withSink bool) *types.Task {
	task := newRequestTask(map[string]interface{}{"verb": "GET", "url": apiURL + "/resource"})
	task.Data.ID = "task-1"
	task.Data.Attributes.SecDatadogHeaderValue = "sec-value"
	if !withSink {
		task.DisableSystemsOutput()
	}
	return task
}

func TestRequestRefreshesOAuth2AccessToken(t *testing.T) {
	success := `{"access_token":"` + testNewAccessToken + `","refresh_token":"` + testNewRefresh + `","expires_in":300}`
	oversized := `{"access_token":"` + testNewAccessToken + `","pad":"` + strings.Repeat("a", maxOAuth2TokenResponseBytes) + `"}`
	for _, test := range []struct {
		name            string
		idpStatus       int
		idpBody         string
		apiStatus       int
		sealedHeader    bool
		noSink          bool
		notAfterIn      time.Duration // zero means a minute from now
		wantIdPCall     bool
		wantAPIAuth     string // empty means the API must not be called
		wantSealed      bool
		wantErrCode     aperrorpb.ActionPlatformErrorCode
		wantDisplayErr  string
		wantOutputError bool
	}{
		{name: "refresh then call", idpStatus: 200, idpBody: success, apiStatus: 200, sealedHeader: true,
			wantIdPCall: true, wantAPIAuth: "Bearer " + testNewAccessToken, wantSealed: true},
		{name: "refresh without a current token", idpStatus: 200, idpBody: success, apiStatus: 200,
			wantIdPCall: true, wantAPIAuth: "Bearer " + testNewAccessToken, wantSealed: true},
		{name: "API 404 keeps the new tokens", idpStatus: 200, idpBody: success, apiStatus: 404,
			wantIdPCall: true, wantAPIAuth: "Bearer " + testNewAccessToken, wantSealed: true, wantOutputError: true},
		{name: "invalid_grant falls back to the sealed token", idpStatus: 400, idpBody: `{"error":"invalid_grant","error_description":"` + testRefreshToken + `"}`, apiStatus: 200, sealedHeader: true,
			wantIdPCall: true, wantAPIAuth: testSealedBearer, wantSealed: true},
		{name: "invalid_grant without a sealed token", idpStatus: 400, idpBody: `{"error":"invalid_grant","error_description":"` + testRefreshToken + `"}`,
			wantIdPCall: true, wantSealed: true, wantErrCode: aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR,
			wantDisplayErr: oauth2RefreshRejectedMessage},
		{name: "invalid_client falls back to the sealed token", idpStatus: 401, idpBody: `{"error":"invalid_client"}`, apiStatus: 200, sealedHeader: true,
			wantIdPCall: true, wantAPIAuth: testSealedBearer, wantSealed: true},
		{name: "invalid_client without a sealed token", idpStatus: 401, idpBody: `{"error":"invalid_client"}`,
			wantIdPCall: true, wantSealed: true, wantErrCode: aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR,
			wantDisplayErr: oauth2RefreshRejectedMessage},
		{name: "IdP 5xx falls back to the sealed token", idpStatus: 503, idpBody: `{"refresh_token":"` + testNewRefresh + `"}`, apiStatus: 200, sealedHeader: true,
			wantIdPCall: true, wantAPIAuth: testSealedBearer, wantSealed: true},
		{name: "IdP 5xx without a sealed token", idpStatus: 503, idpBody: `oops`,
			wantIdPCall: true, wantSealed: true, wantErrCode: aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR,
			wantDisplayErr: oauth2RefreshFailedMessage},
		{name: "other IdP error falls back to the sealed token", idpStatus: 400, idpBody: `{"error":"invalid_scope"}`, apiStatus: 200, sealedHeader: true,
			wantIdPCall: true, wantAPIAuth: testSealedBearer, wantSealed: true},
		{name: "other IdP error without a sealed token", idpStatus: 400, idpBody: `{"error":"invalid_scope"}`,
			wantIdPCall: true, wantSealed: true, wantErrCode: aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR,
			wantDisplayErr: oauth2RefreshFailedMessage},
		{name: "access token missing falls back to the sealed token", idpStatus: 200, idpBody: `{"token":"` + testNewAccessToken + `"}`, apiStatus: 200, sealedHeader: true,
			wantIdPCall: true, wantAPIAuth: testSealedBearer, wantSealed: true},
		{name: "access token missing without a sealed token", idpStatus: 200, idpBody: `{"token":"` + testNewAccessToken + `"}`,
			wantIdPCall: true, wantSealed: true, wantErrCode: aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR,
			wantDisplayErr: oauth2RefreshFailedMessage},
		{name: "IdP 201 is not a success", idpStatus: 201, idpBody: success, apiStatus: 200, sealedHeader: true,
			wantIdPCall: true, wantAPIAuth: testSealedBearer, wantSealed: true},
		{name: "IdP 201 without a sealed token", idpStatus: 201, idpBody: success,
			wantIdPCall: true, wantSealed: true, wantErrCode: aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR,
			wantDisplayErr: oauth2RefreshFailedMessage},
		{name: "token response over the cap falls back to the sealed token", idpStatus: 200, idpBody: oversized, apiStatus: 200, sealedHeader: true,
			wantIdPCall: true, wantAPIAuth: testSealedBearer},
		{name: "token response over the cap without a sealed token", idpStatus: 200, idpBody: oversized,
			wantIdPCall: true, wantErrCode: aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR,
			wantDisplayErr: oauth2RefreshFailedMessage},
		{name: "IdP 5xx over the cap falls back to the sealed token", idpStatus: 502, idpBody: oversized, apiStatus: 200, sealedHeader: true,
			wantIdPCall: true, wantAPIAuth: testSealedBearer},
		{name: "IdP 5xx over the cap without a sealed token", idpStatus: 502, idpBody: oversized,
			wantIdPCall: true, wantErrCode: aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR,
			wantDisplayErr: oauth2RefreshFailedMessage},
		{name: "after not_after", notAfterIn: -time.Second, apiStatus: 200, sealedHeader: true, wantAPIAuth: testSealedBearer},
		{name: "not_after within the refresh timeout", notAfterIn: oauth2RefreshTimeout / 2, apiStatus: 200, sealedHeader: true, wantAPIAuth: testSealedBearer},
		{name: "after not_after without a sealed token", notAfterIn: -time.Second,
			wantErrCode: aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR, wantDisplayErr: oauth2RefreshFailedMessage},
		{name: "runner cannot return tokens", noSink: true, apiStatus: 200, sealedHeader: true, wantAPIAuth: testSealedBearer},
	} {
		t.Run(test.name, func(t *testing.T) {
			idp := newRecordingServer(t, respondWith(test.idpStatus, test.idpBody))
			api := newRecordingServer(t, respondWith(test.apiStatus, `{"ok":true}`))
			privateKey, resultKey := newResultKey(t)
			notAfter := time.Now().Add(time.Minute)
			if test.notAfterIn != 0 {
				notAfter = time.Now().Add(test.notAfterIn)
			}
			credential := &privateconnection.PrivateCredentials{
				Type: privateconnection.TokenAuthType,
				HttpDetails: privateconnection.HttpDetails{
					BaseURL: api.URL,
					Headers: []privateconnection.PrivateCredentialsToken{{Name: "X-Static", Value: "static"}},
				},
				OAuth2Refresh: &privateconnection.OAuth2Refresh{
					TokenURL: idp.URL + "/token", ClientID: "client-1", Scope: "read write",
					ClientSecret: testClientSecret, RefreshToken: testRefreshToken, NotAfter: notAfter,
					AccessTokenField: "access_token", ResultKey: resultKey,
				},
			}
			if test.sealedHeader {
				credential.HttpDetails.Headers = append(credential.HttpDetails.Headers, privateconnection.PrivateCredentialsToken{Name: "Authorization", Value: testSealedBearer})
			}
			task := newRefreshTask(api.URL, !test.noSink)

			output, err := newRefreshHandler(t, api.URL).Run(context.Background(), task, credential)

			if test.wantIdPCall {
				require.Equal(t, 1, idp.calls())
				req, form := idp.requests[0], idp.forms[0]
				assert.Equal(t, http.MethodPost, req.Method)
				assert.Equal(t, "application/x-www-form-urlencoded", req.Header.Get("Content-Type"))
				assert.Equal(t, "application/json", req.Header.Get("Accept"))
				assert.Equal(t, "sec-value", req.Header.Get(DdSecurityHeader))
				assert.Empty(t, req.Header.Get("Authorization"))
				assert.Empty(t, req.Header.Get("X-Static"))
				assert.Equal(t, url.Values{
					"grant_type": {"refresh_token"}, "refresh_token": {testRefreshToken}, "client_id": {"client-1"},
					"scope": {"read write"}, "client_secret": {testClientSecret},
				}, form)
			} else {
				assert.Zero(t, idp.calls())
			}
			if test.wantAPIAuth != "" {
				require.Equal(t, 1, api.calls())
				assert.Equal(t, []string{test.wantAPIAuth}, api.requests[0].Header.Values("Authorization"))
				assert.Equal(t, "static", api.requests[0].Header.Get("X-Static"))
			} else {
				assert.Zero(t, api.calls(), "the user's request must not be sent")
			}
			if test.wantSealed {
				assert.Equal(t, oauth2TokenResponse{
					Version: 1, TaskID: "task-1", Status: test.idpStatus, Body: test.idpBody,
				}, openOAuth2Tokens(t, privateKey, task.SystemsOutput().GetSealedOAuth2Tokens()))
			} else {
				assert.Empty(t, task.SystemsOutput().GetSealedOAuth2Tokens())
			}

			switch {
			case test.wantDisplayErr != "":
				require.Error(t, err)
				parErr := util.DefaultPARError(err)
				assert.Equal(t, test.wantErrCode, parErr.ErrorCode)
				assert.Equal(t, test.wantDisplayErr, parErr.ExternalMessage)
				for _, secret := range []string{testRefreshToken, testClientSecret, testNewAccessToken, testNewRefresh, "sealed-access-token"} {
					assert.NotContains(t, err.Error(), secret)
				}
			case test.wantOutputError:
				require.Error(t, err)
				assert.NotContains(t, err.Error(), testNewAccessToken)
			default:
				require.NoError(t, err)
				assert.Equal(t, 200, output.(*RequestOutputs).Status)
			}
		})
	}
}

func TestOAuth2RefreshDoesNotFollowRedirects(t *testing.T) {
	target := newRecordingServer(t, respondWith(200, `{"access_token":"`+testNewAccessToken+`"}`))
	idp := newRecordingServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/token", http.StatusTemporaryRedirect)
	})
	api := newRecordingServer(t, respondWith(200, `{}`))
	_, resultKey := newResultKey(t)
	credential := &privateconnection.PrivateCredentials{
		Type:        privateconnection.TokenAuthType,
		HttpDetails: privateconnection.HttpDetails{BaseURL: api.URL},
		OAuth2Refresh: &privateconnection.OAuth2Refresh{
			TokenURL: idp.URL + "/token", ClientID: "client-1", RefreshToken: testRefreshToken,
			NotAfter: time.Now().Add(time.Minute), AccessTokenField: "access_token", ResultKey: resultKey,
		},
	}

	_, err := newRefreshHandler(t, api.URL).Run(context.Background(), newRefreshTask(api.URL, true), credential)

	require.Error(t, err)
	assert.Equal(t, aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR, util.DefaultPARError(err).ErrorCode)
	assert.Equal(t, 1, idp.calls())
	assert.Zero(t, target.calls(), "the refresh token must not follow a redirect")
	assert.Zero(t, api.calls())
}

func TestOAuth2RefreshRejectsInvalidTokenURL(t *testing.T) {
	idp := newRecordingServer(t, respondWith(200, `{"access_token":"`+testNewAccessToken+`"}`))
	idpHost := strings.TrimPrefix(idp.URL, "http://")
	for _, test := range []struct {
		name     string
		tokenURL string
	}{
		{name: "other scheme", tokenURL: "ftp://" + idpHost + "/token"},
		{name: "userinfo", tokenURL: "http://user:pass@" + idpHost + "/token"},
		{name: "no host", tokenURL: "/token"},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := newRecordingServer(t, respondWith(200, `{}`))
			_, resultKey := newResultKey(t)
			credential := &privateconnection.PrivateCredentials{
				Type:        privateconnection.TokenAuthType,
				HttpDetails: privateconnection.HttpDetails{BaseURL: api.URL},
				OAuth2Refresh: &privateconnection.OAuth2Refresh{
					TokenURL: test.tokenURL, ClientID: "client-1", RefreshToken: testRefreshToken,
					NotAfter: time.Now().Add(time.Minute), AccessTokenField: "access_token", ResultKey: resultKey,
				},
			}

			_, err := newRefreshHandler(t, api.URL).Run(context.Background(), newRefreshTask(api.URL, true), credential)

			require.Error(t, err)
			assert.Zero(t, idp.calls())
			assert.Zero(t, api.calls())
		})
	}
}

// A connection template can't read the refresh group: its values are never template variables.
func TestOAuth2RefreshValuesAreNotTemplateVariables(t *testing.T) {
	key, err := runnerkey.Generate()
	require.NoError(t, err)
	idp := newRecordingServer(t, respondWith(200, `{"access_token":"`+testNewAccessToken+`"}`))
	api := newRecordingServer(t, respondWith(200, `{}`))
	_, resultKey := newResultKey(t)
	seal := func(value string) *privateactionspb.ConnectionTokenV2_Sealed_ {
		sealed, err := hpke.Seal(key.HPKEPrivateKey().PublicKey(), hpke.HKDFSHA256(), hpke.AES256GCM(), runnerkey.HPKEInfo, []byte(value))
		require.NoError(t, err)
		return &privateactionspb.ConnectionTokenV2_Sealed_{Sealed: &privateactionspb.ConnectionTokenV2_Sealed{
			EncryptedValue: sealed, KeyId: key.ID(), KeyType: privateactionspb.ConnectionTokenV2_Sealed_RUNNER_ENCRYPTION_KEY,
		}}
	}
	plain := func(value string) *privateactionspb.ConnectionTokenV2_PlainText_ {
		return &privateactionspb.ConnectionTokenV2_PlainText_{PlainText: &privateactionspb.ConnectionTokenV2_PlainText{Value: value}}
	}
	tokens := []*privateactionspb.ConnectionTokenV2{
		{NameSegments: []string{"base_url"}, Source: plain(api.URL)},
		{NameSegments: []string{"headers", "X-Probe"}, Source: plain("{{ refresh_token }}{{ client_secret }}")},
		{NameSegments: []string{"oauth2_refresh", "version"}, Source: plain("1")},
		{NameSegments: []string{"oauth2_refresh", "token_url"}, Source: plain(idp.URL + "/token")},
		{NameSegments: []string{"oauth2_refresh", "client_id"}, Source: plain("client-1")},
		{NameSegments: []string{"oauth2_refresh", "client_secret"}, Source: seal(testClientSecret)},
		{NameSegments: []string{"oauth2_refresh", "refresh_token"}, Source: seal(testRefreshToken)},
		{NameSegments: []string{"oauth2_refresh", "not_after"}, Source: plain(time.Now().Add(time.Minute).UTC().Format(time.RFC3339))},
		{NameSegments: []string{"oauth2_refresh", "result_key", "key_type"}, Source: plain(resultKey.KeyType)},
		{NameSegments: []string{"oauth2_refresh", "result_key", "public_key"}, Source: plain(resultKey.PublicKey)},
	}
	credentialResolver, err := resolver.NewPrivateCredentialResolver(nil, runnerkey.NewKeyring(key, nil))
	require.NoError(t, err)
	task := newRefreshTask(api.URL, true)
	task.Data.Attributes.ConnectionInfo = &privateactionspb.ConnectionInfo{
		CredentialsType: privateactionspb.CredentialsType_CONNECTION_TOKENS_V2,
		TokensV2:        tokens,
	}
	credential, err := credentialResolver.ResolveCredentials(context.Background(), task)
	require.NoError(t, err)
	require.NotNil(t, credential.OAuth2Refresh)

	_, err = newRefreshHandler(t, api.URL).Run(context.Background(), task, credential)

	require.NoError(t, err)
	require.Equal(t, 1, api.calls())
	assert.Equal(t, []string{""}, api.requests[0].Header.Values("X-Probe"))
	assert.Equal(t, "Bearer "+testNewAccessToken, api.requests[0].Header.Get("Authorization"))
	for _, values := range api.requests[0].Header {
		for _, value := range values {
			assert.NotContains(t, value, testRefreshToken)
			assert.NotContains(t, value, testClientSecret)
		}
	}
}

func TestSealOAuth2TokenResponse(t *testing.T) {
	privateKey, err := hpke.DHKEM(ecdh.P256()).GenerateKey()
	require.NoError(t, err)
	publicKey, err := encryptioncontext.ParseResponseKey(encryptioncontext.ResponseKey{
		KeyType:   encryptioncontext.KeyTypeHPKE,
		PublicKey: base64.StdEncoding.EncodeToString(privateKey.PublicKey().Bytes()),
	})
	require.NoError(t, err)
	plaintext, err := json.Marshal(oauth2TokenResponse{Version: oauth2TokenResponseVersion, TaskID: "task-1", Status: 200, Body: `{"access_token":"at"}`})
	require.NoError(t, err)
	require.JSONEq(t, `{"v":1,"task_id":"task-1","status":200,"body":"{\"access_token\":\"at\"}"}`, string(plaintext))

	ciphertext, err := encryptioncontext.Seal(publicKey, oauth2TokenResponseHPKEInfo, plaintext)
	require.NoError(t, err)
	opened, err := hpke.Open(privateKey, hpke.HKDFSHA256(), hpke.AES256GCM(), []byte("dd-par-oauth2-token-response"), ciphertext)
	require.NoError(t, err)
	require.Equal(t, plaintext, opened)

	for _, info := range [][]byte{[]byte("dd-par-http-request-raw-response"), []byte("dd-par-per-task-secret-input")} {
		_, err = hpke.Open(privateKey, hpke.HKDFSHA256(), hpke.AES256GCM(), info, ciphertext)
		require.Error(t, err)
	}
}

// The same vector is checked by the opening side in wf-actions-server.
func TestOAuth2TokenResponseGoldenVector(t *testing.T) {
	raw, err := os.ReadFile("testdata/oauth2_token_response_vector.json")
	require.NoError(t, err)
	var vector struct {
		PrivateKey string `json:"private_key_b64"`
		PublicKey  string `json:"public_key_b64"`
		TaskID     string `json:"task_id"`
		Sealed     string `json:"sealed_b64"`
		Plaintext  string `json:"plaintext_json"`
	}
	require.NoError(t, json.Unmarshal(raw, &vector))

	keyBytes, err := base64.StdEncoding.DecodeString(vector.PrivateKey)
	require.NoError(t, err)
	privateKey, err := hpke.DHKEM(ecdh.P256()).NewPrivateKey(keyBytes)
	require.NoError(t, err)
	require.Equal(t, vector.PublicKey, base64.StdEncoding.EncodeToString(privateKey.PublicKey().Bytes()))
	ciphertext, err := base64.StdEncoding.DecodeString(vector.Sealed)
	require.NoError(t, err)
	opened, err := hpke.Open(privateKey, hpke.HKDFSHA256(), hpke.AES256GCM(), oauth2TokenResponseHPKEInfo, ciphertext)
	require.NoError(t, err)
	require.Equal(t, vector.Plaintext, string(opened))

	var response oauth2TokenResponse
	require.NoError(t, json.Unmarshal(opened, &response))
	require.Equal(t, oauth2TokenResponse{
		Version: 1, TaskID: vector.TaskID, Status: 200,
		Body: `{"access_token":"at-test","refresh_token":"rt-test","expires_in":300}`,
	}, response)

	// A fresh seal to the vector's public key opens the same way.
	publicKey, err := encryptioncontext.ParseResponseKey(encryptioncontext.ResponseKey{KeyType: encryptioncontext.KeyTypeHPKE, PublicKey: vector.PublicKey})
	require.NoError(t, err)
	ciphertext, err = encryptioncontext.Seal(publicKey, oauth2TokenResponseHPKEInfo, opened)
	require.NoError(t, err)
	reopened, err := hpke.Open(privateKey, hpke.HKDFSHA256(), hpke.AES256GCM(), oauth2TokenResponseHPKEInfo, ciphertext)
	require.NoError(t, err)
	require.Equal(t, opened, reopened)
}

func newRawRefreshTask(t *testing.T, requestURL string, headers map[string][]string) *types.Task {
	t.Helper()
	privateKey, err := hpke.DHKEM(ecdh.P256()).GenerateKey()
	require.NoError(t, err)
	var requestHeaders []interface{}
	for name, values := range headers {
		requestHeaders = append(requestHeaders, map[string]interface{}{"key": name, "value": values})
	}
	task := &types.Task{}
	task.Data.ID = "task-1"
	task.Data.Attributes = &types.Attributes{
		BundleID: "com.datadoghq.http", Name: "rawRequest",
		Inputs: map[string]interface{}{
			"verb": "GET", "url": requestURL, "requestHeaders": requestHeaders,
			"encryptResponseTo": responseKeyInput(privateKey),
		},
		SecDatadogHeaderValue: "sec-value",
	}
	return task
}

func refreshConnection(baseURL, tokenURL string, resultKey encryptioncontext.ResponseKey, notAfter time.Time, sealedHeader bool) *privateconnection.PrivateCredentials {
	credential := &privateconnection.PrivateCredentials{
		Type: privateconnection.TokenAuthType,
		HttpDetails: privateconnection.HttpDetails{
			BaseURL: baseURL,
			Headers: []privateconnection.PrivateCredentialsToken{{Name: "X-Static", Value: "static"}},
		},
		OAuth2Refresh: &privateconnection.OAuth2Refresh{
			TokenURL: tokenURL, ClientID: "client-1", Scope: "read write",
			ClientSecret: testClientSecret, RefreshToken: testRefreshToken, NotAfter: notAfter,
			AccessTokenField: "access_token", ResultKey: resultKey,
		},
	}
	if sealedHeader {
		credential.HttpDetails.Headers = append(credential.HttpDetails.Headers, privateconnection.PrivateCredentialsToken{Name: "Authorization", Value: testSealedBearer})
	}
	return credential
}

func TestRawRequestRefreshesOAuth2AccessToken(t *testing.T) {
	success := `{"access_token":"` + testNewAccessToken + `","refresh_token":"` + testNewRefresh + `","expires_in":300}`
	invalidGrant := `{"error":"invalid_grant","error_description":"` + testRefreshToken + `"}`
	for _, test := range []struct {
		name           string
		idpStatus      int
		idpBody        string
		noRefreshGroup bool
		sealedHeader   bool
		notAfterIn     time.Duration // zero means a minute from now
		wantIdPCall    bool
		wantAPIAuth    string // empty means the API must not be called
		wantDisplayErr string
	}{
		{name: "no refresh group", noRefreshGroup: true, sealedHeader: true, wantAPIAuth: testSealedBearer},
		{name: "after not_after", notAfterIn: -time.Second, sealedHeader: true, wantAPIAuth: testSealedBearer},
		{name: "refresh then call", idpStatus: 200, idpBody: success, sealedHeader: true,
			wantIdPCall: true, wantAPIAuth: "Bearer " + testNewAccessToken},
		{name: "refresh without a current token", idpStatus: 200, idpBody: success,
			wantIdPCall: true, wantAPIAuth: "Bearer " + testNewAccessToken},
		{name: "invalid_grant falls back to the sealed token", idpStatus: 400, idpBody: invalidGrant, sealedHeader: true,
			wantIdPCall: true, wantAPIAuth: testSealedBearer},
		{name: "invalid_grant without a sealed token", idpStatus: 400, idpBody: invalidGrant,
			wantIdPCall: true, wantDisplayErr: oauth2RefreshRejectedMessage},
	} {
		t.Run(test.name, func(t *testing.T) {
			idp := newRecordingServer(t, respondWith(test.idpStatus, test.idpBody))
			api := newRecordingServer(t, respondWith(401, `{"error":"unauthorized"}`))
			privateKey, resultKey := newResultKey(t)
			notAfter := time.Now().Add(time.Minute)
			if test.notAfterIn != 0 {
				notAfter = time.Now().Add(test.notAfterIn)
			}
			credential := refreshConnection(api.URL, idp.URL+"/token", resultKey, notAfter, test.sealedHeader)
			if test.noRefreshGroup {
				credential.OAuth2Refresh = nil
			}
			task := newRawRefreshTask(t, api.URL+"/mcp", nil)

			output, err := NewRawRequestAction(newHTTPTestConfig(t, api.URL), nil).Run(t.Context(), task, credential)

			if test.wantIdPCall {
				require.Equal(t, 1, idp.calls())
				assert.Equal(t, url.Values{
					"grant_type": {"refresh_token"}, "refresh_token": {testRefreshToken}, "client_id": {"client-1"},
					"scope": {"read write"}, "client_secret": {testClientSecret},
				}, idp.forms[0])
				assert.Empty(t, idp.requests[0].Header.Get("Authorization"))
				assert.Equal(t, oauth2TokenResponse{
					Version: 1, TaskID: "task-1", Status: test.idpStatus, Body: test.idpBody,
				}, openOAuth2Tokens(t, privateKey, task.SystemsOutput().GetSealedOAuth2Tokens()))
			} else {
				assert.Zero(t, idp.calls())
				assert.Empty(t, task.SystemsOutput().GetSealedOAuth2Tokens())
			}
			if test.wantDisplayErr != "" {
				require.Error(t, err)
				parErr := util.DefaultPARError(err)
				assert.Equal(t, aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR, parErr.ErrorCode)
				assert.Equal(t, test.wantDisplayErr, parErr.ExternalMessage)
				for _, secret := range []string{testRefreshToken, testClientSecret, "sealed-access-token"} {
					assert.NotContains(t, err.Error(), secret)
				}
				assert.Zero(t, api.calls(), "the user's request must not be sent")
				return
			}
			require.NoError(t, err)
			// rawRequest returns every response, a 401 included.
			assert.Equal(t, 401, output.(*RawRequestOutputs).Status)
			require.Equal(t, 1, api.calls())
			assert.Equal(t, []string{test.wantAPIAuth}, api.requests[0].Header.Values("Authorization"))
			assert.Equal(t, "static", api.requests[0].Header.Get("X-Static"))
		})
	}
}

// A request to another origin gets none of the connection's headers, so it must not spend a refresh either.
func TestRawRequestSendsNoOAuth2TokenToAnotherOrigin(t *testing.T) {
	idp := newRecordingServer(t, respondWith(200, `{"access_token":"`+testNewAccessToken+`"}`))
	api := newRecordingServer(t, respondWith(200, `{}`))
	other := newRecordingServer(t, respondWith(200, `{}`))
	_, resultKey := newResultKey(t)
	for _, sealedHeader := range []bool{true, false} {
		credential := refreshConnection(api.URL, idp.URL+"/token", resultKey, time.Now().Add(time.Minute), sealedHeader)
		task := newRawRefreshTask(t, other.URL+"/mcp", nil)

		_, err := NewRawRequestAction(newHTTPTestConfig(t, other.URL), nil).Run(t.Context(), task, credential)

		require.NoError(t, err)
		assert.Zero(t, idp.calls())
		assert.Empty(t, task.SystemsOutput().GetSealedOAuth2Tokens())
	}
	require.Equal(t, 2, other.calls())
	for _, req := range other.requests {
		assert.Empty(t, req.Header.Values("Authorization"))
		assert.Empty(t, req.Header.Get("X-Static"))
	}
	assert.Zero(t, api.calls())
}

func TestRawRequestRejectsCallerAuthorizationWithRefreshedToken(t *testing.T) {
	idp := newRecordingServer(t, respondWith(200, `{"access_token":"`+testNewAccessToken+`"}`))
	api := newRecordingServer(t, respondWith(200, `{}`))
	_, resultKey := newResultKey(t)
	credential := refreshConnection(api.URL, idp.URL+"/token", resultKey, time.Now().Add(time.Minute), false)
	task := newRawRefreshTask(t, api.URL+"/mcp", map[string][]string{"Authorization": {"Bearer caller"}})

	_, err := NewRawRequestAction(newHTTPTestConfig(t, api.URL), nil).Run(t.Context(), task, credential)

	require.ErrorContains(t, err, "both the request and the connection set Authorization")
	assert.NotContains(t, err.Error(), testNewAccessToken)
	assert.Zero(t, api.calls())
}

func TestOAuth2RefreshSendsResource(t *testing.T) {
	for _, test := range []struct {
		name     string
		resource string
		wantForm url.Values
	}{
		{name: "set", resource: "https://mcp.example.com/mcp", wantForm: url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {testRefreshToken}, "client_id": {"client-1"},
			"scope": {"read write"}, "client_secret": {testClientSecret}, "resource": {"https://mcp.example.com/mcp"},
		}},
		{name: "unset", wantForm: url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {testRefreshToken}, "client_id": {"client-1"},
			"scope": {"read write"}, "client_secret": {testClientSecret},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			idp := newRecordingServer(t, respondWith(200, `{"access_token":"`+testNewAccessToken+`"}`))
			api := newRecordingServer(t, respondWith(200, `{}`))
			_, resultKey := newResultKey(t)
			credential := refreshConnection(api.URL, idp.URL+"/token", resultKey, time.Now().Add(time.Minute), false)
			credential.OAuth2Refresh.Resource = test.resource

			_, err := NewRawRequestAction(newHTTPTestConfig(t, api.URL), nil).Run(t.Context(), newRawRefreshTask(t, api.URL+"/mcp", nil), credential)

			require.NoError(t, err)
			require.Equal(t, 1, idp.calls())
			assert.Equal(t, test.wantForm, idp.forms[0])
		})
	}
}
