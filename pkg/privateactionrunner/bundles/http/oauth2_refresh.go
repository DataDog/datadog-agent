// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package com_datadoghq_http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	log "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/logging"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundle-support/httpclient"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/encryptioncontext"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/util"
	aperrorpb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/errorcode"
)

const (
	oauth2RefreshTimeout = 15 * time.Second
	// maxOAuth2TokenResponseBytes caps the token endpoint body the runner reads. It
	// leaves room for JSON escaping and HPKE overhead under maxSealedOAuth2TokensBytes.
	maxOAuth2TokenResponseBytes = 11 * 1024
	// maxSealedOAuth2TokensBytes is the largest sealed response Datadog accepts.
	maxSealedOAuth2TokensBytes = 16 * 1024

	oauth2RefreshRejectedMessage = "The identity provider rejected the refresh token. Sign in to the connection again."
	oauth2RefreshFailedMessage   = "The OAuth2 access token of this connection could not be refreshed. Check that the runner can reach the connection's token URL, then sign in to the connection again."

	oauth2ClientAssertionRejectedMessage = "The connection's token endpoint refused the client assertion Datadog signed. Check that the connection's OAuth client is approved."
	oauth2ClientAssertionExpiredMessage  = "The task waited too long to request the connection's OAuth2 access token. Run the task again."
	oauth2ClientAssertionFailedMessage   = "The OAuth2 access token of this connection could not be requested. Check that the runner can reach the connection's token URL."

	oauth2ClientAssertionType = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"
)

// oauth2TokenResponseHPKEInfo keeps sealed OAuth2 token responses from opening as
// other sealed payloads. It must match the opening side (wf-actions-server) byte-for-byte.
var oauth2TokenResponseHPKEInfo = []byte("dd-par-oauth2-token-response")

// oauth2TokenResponseVersion is the version of oauth2TokenResponse.
const oauth2TokenResponseVersion = 1

// oauth2TokenResponse is the plaintext of a sealed OAuth2 token endpoint response.
// TaskID binds it to the task that refreshed the token.
type oauth2TokenResponse struct {
	Version int    `json:"v"`
	TaskID  string `json:"task_id"`
	Status  int    `json:"status"`
	Body    string `json:"body"`
}

// Refresh errors are fixed strings: the token endpoint body and the request carry secrets.
var (
	errOAuth2RefreshFailed   = errors.New("OAuth2 token refresh failed")
	errOAuth2RefreshRejected = errors.New("the identity provider rejected the OAuth2 grant")
	// errOAuth2RefreshUnavailable means the token endpoint could not answer.
	errOAuth2RefreshUnavailable = errors.New("OAuth2 token endpoint is unavailable")
	// errOAuth2RefreshSkipped means the runner could not return the new tokens.
	errOAuth2RefreshSkipped = errors.New("OAuth2 token refresh was skipped")
	// errOAuth2RefreshExpired means the task's refresh window, not_after, passed.
	errOAuth2RefreshExpired = errors.New("OAuth2 token refresh window passed")
)

// refreshOAuth2AccessToken runs the connection's OAuth2 grant and returns the new
// access token. The token endpoint response is sealed for Datadog as soon as it
// is read, whatever its status, so a rotated refresh token reaches Datadog.
func (h *Handler) refreshOAuth2AccessToken(ctx context.Context, task *types.Task, refresh *privateconnection.OAuth2Refresh) (string, error) {
	systemsOutput := task.SystemsOutput()
	if systemsOutput == nil {
		return "", errOAuth2RefreshSkipped
	}
	// A refresh still running after not_after could spend a refresh token another task now holds.
	if !time.Now().Add(oauth2RefreshTimeout).Before(refresh.NotAfter) {
		return "", errOAuth2RefreshExpired
	}
	resultKey, err := encryptioncontext.ParseResponseKey(refresh.ResultKey)
	if err != nil {
		return "", errOAuth2RefreshFailed
	}
	tokenURL, err := url.Parse(refresh.TokenURL)
	if err != nil || tokenURL.Host == "" || tokenURL.User != nil || (tokenURL.Scheme != "https" && tokenURL.Scheme != "http") {
		return "", errOAuth2RefreshFailed
	}

	form := refreshTokenForm(refresh)
	if refresh.GrantType == privateconnection.OAuth2GrantClientCredentials {
		form = clientAssertionForm(refresh)
	}
	if refresh.Scope != "" {
		form.Set("scope", refresh.Scope)
	}

	ctx, cancel := context.WithTimeout(ctx, oauth2RefreshTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return "", errOAuth2RefreshFailed
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Datadog")
	req.Header.Set(DdSecurityHeader, task.Data.Attributes.SecDatadogHeaderValue)

	client, err := h.httpClientProvider.NewClient(&httpclient.RunnerHttpClientConfig{
		AllowIMDSEndpoints: h.allowIMDSEndpoints,
		HTTPTimeout:        oauth2RefreshTimeout,
		DisableRedirects:   true,
		Transport:          &httpclient.RunnerHttpTransportConfig{DisableCompression: true},
	})
	if err != nil {
		return "", errOAuth2RefreshFailed
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", errOAuth2RefreshUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuth2TokenResponseBytes+1))
	if err != nil {
		return "", errOAuth2RefreshUnavailable
	}
	if len(body) > maxOAuth2TokenResponseBytes {
		return "", unsealableResponseError(resp.StatusCode)
	}

	plaintext, err := json.Marshal(oauth2TokenResponse{
		Version: oauth2TokenResponseVersion,
		TaskID:  task.Data.ID,
		Status:  resp.StatusCode,
		Body:    string(body),
	})
	if err != nil {
		return "", errOAuth2RefreshFailed
	}
	sealed, err := encryptioncontext.Seal(resultKey, oauth2TokenResponseHPKEInfo, plaintext)
	if err != nil {
		return "", errOAuth2RefreshFailed
	}
	if len(sealed) > maxSealedOAuth2TokensBytes {
		return "", unsealableResponseError(resp.StatusCode)
	}
	systemsOutput.SealedOAuth2Tokens = sealed

	switch {
	// Datadog stores only a 200 response, so any other status must not be used either.
	case resp.StatusCode == http.StatusOK:
		return parseOAuth2AccessToken(body, refresh.AccessTokenField)
	case resp.StatusCode >= 500:
		return "", errOAuth2RefreshUnavailable
	case resp.StatusCode >= 400 && isOAuth2CredentialRejection(body):
		return "", errOAuth2RefreshRejected
	default:
		return "", errOAuth2RefreshFailed
	}
}

func refreshTokenForm(refresh *privateconnection.OAuth2Refresh) url.Values {
	form := url.Values{
		"grant_type":    {privateconnection.OAuth2GrantRefreshToken},
		"refresh_token": {refresh.RefreshToken},
		"client_id":     {refresh.ClientID},
	}
	if refresh.ClientSecret != "" {
		form.Set("client_secret", refresh.ClientSecret)
	}
	return form
}

// clientAssertionForm authenticates with private_key_jwt (RFC 7523 section 2.2): the runner holds no key.
func clientAssertionForm(refresh *privateconnection.OAuth2Refresh) url.Values {
	return url.Values{
		"grant_type":            {privateconnection.OAuth2GrantClientCredentials},
		"client_id":             {refresh.ClientID},
		"client_assertion_type": {oauth2ClientAssertionType},
		"client_assertion":      {refresh.ClientAssertion},
	}
}

// unsealableResponseError reports a 5xx too large to seal as unavailable, not failed: Datadog never stores a 5xx.
func unsealableResponseError(status int) error {
	if status >= http.StatusInternalServerError {
		return errOAuth2RefreshUnavailable
	}
	return errOAuth2RefreshFailed
}

func parseOAuth2AccessToken(body []byte, field string) (string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return "", errOAuth2RefreshFailed
	}
	var token string
	if err := json.Unmarshal(fields[field], &token); err != nil || token == "" {
		return "", errOAuth2RefreshFailed
	}
	for _, c := range token {
		if c < 0x21 || c > 0x7e {
			return "", errOAuth2RefreshFailed
		}
	}
	return token, nil
}

// isOAuth2CredentialRejection reports an RFC 6749 section 5.2 error that a retry can't fix.
func isOAuth2CredentialRejection(body []byte) bool {
	var response struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return false
	}
	return response.Error == "invalid_grant" || response.Error == "invalid_client"
}

// applyOAuth2Refresh returns the credential to build the request with and the
// access token to send, if the refresh produced one.
func (h *Handler) applyOAuth2Refresh(ctx context.Context, task *types.Task, credential *privateconnection.PrivateCredentials) (*privateconnection.PrivateCredentials, string, error) {
	if credential == nil || credential.OAuth2Refresh == nil {
		return credential, "", nil
	}
	token, err := h.refreshOAuth2AccessToken(ctx, task, credential.OAuth2Refresh)
	if err == nil {
		return withoutAuthorizationHeader(credential), token, nil
	}
	// Datadog seals the current access token only while it is still valid, so it
	// is usable whatever the refresh error.
	fallBack := hasAuthorizationHeader(credential)
	// Refresh errors are fixed strings, so they are safe to log.
	log.FromContext(ctx).Warn("OAuth2 token refresh did not complete", log.ErrorField(err), log.Bool("uses_current_token", fallBack))
	if fallBack {
		return credential, "", nil
	}
	if credential.OAuth2Refresh.GrantType == privateconnection.OAuth2GrantClientCredentials {
		return nil, "", clientAssertionError(err)
	}
	return nil, "", refreshTokenError(err)
}

func refreshTokenError(err error) error {
	if errors.Is(err, errOAuth2RefreshRejected) {
		return util.NewPARErrorWithDisplayError(aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR, err, oauth2RefreshRejectedMessage)
	}
	return util.NewPARErrorWithDisplayError(aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR, errOAuth2RefreshFailed, oauth2RefreshFailedMessage)
}

// clientAssertionError never asks to sign in: Datadog signs a new assertion for each task.
func clientAssertionError(err error) error {
	switch {
	case errors.Is(err, errOAuth2RefreshRejected):
		return util.NewPARErrorWithDisplayError(aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR, err, oauth2ClientAssertionRejectedMessage)
	case errors.Is(err, errOAuth2RefreshExpired):
		return util.NewPARErrorWithDisplayError(aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR, err, oauth2ClientAssertionExpiredMessage)
	default:
		return util.NewPARErrorWithDisplayError(aperrorpb.ActionPlatformErrorCode_CONNECTION_ERROR, errOAuth2RefreshFailed, oauth2ClientAssertionFailedMessage)
	}
}

func hasAuthorizationHeader(credential *privateconnection.PrivateCredentials) bool {
	for _, header := range credential.HttpDetails.Headers {
		if strings.EqualFold(header.Name, "Authorization") {
			return true
		}
	}
	return false
}

func withoutAuthorizationHeader(credential *privateconnection.PrivateCredentials) *privateconnection.PrivateCredentials {
	stripped := *credential
	stripped.HttpDetails.Headers = nil
	for _, header := range credential.HttpDetails.Headers {
		if !strings.EqualFold(header.Name, "Authorization") {
			stripped.HttpDetails.Headers = append(stripped.HttpDetails.Headers, header)
		}
	}
	return &stripped
}
