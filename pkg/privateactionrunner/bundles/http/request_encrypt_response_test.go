// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package com_datadoghq_http

import (
	"context"
	"crypto/ecdh"
	"crypto/hpke"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
)

type recordedRequest struct {
	contentType string
	body        string
}

func newRecordingServer(t *testing.T, status int, responseBody string) (*httptest.Server, *recordedRequest) {
	t.Helper()
	recorded := &recordedRequest{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		recorded.contentType = r.Header.Get("Content-Type")
		recorded.body = string(body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "session=secret")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(responseBody))
	}))
	t.Cleanup(server.Close)
	return server, recorded
}

// tokenRequestConnection is a connection whose body template a token request fills from its tokens.
func tokenRequestConnection(baseURL string) *privateconnection.PrivateCredentials {
	return &privateconnection.PrivateCredentials{
		Type: privateconnection.TokenAuthType,
		Tokens: []privateconnection.PrivateCredentialsToken{
			{Name: "client_id", Value: "client"},
			{Name: "client_secret", Value: "s3cr&t=+value"},
			{Name: "refresh_token", Value: "refresh token"},
		},
		HttpDetails: privateconnection.HttpDetails{
			BaseURL: baseURL,
			Body: privateconnection.HttpDetailsBody{
				ContentType: "application/x-www-form-urlencoded",
				Content:     "grant_type=refresh_token&client_id={{ client_id }}&client_secret={{ client_secret }}&refresh_token={{ refresh_token }}",
			},
		},
	}
}

func newResponseKey(t *testing.T) hpke.PrivateKey {
	t.Helper()
	privateKey, err := hpke.DHKEM(ecdh.P256()).GenerateKey()
	require.NoError(t, err)
	return privateKey
}

func TestRequestSendsAFormBodyFromTheConnection(t *testing.T) {
	server, recorded := newRecordingServer(t, http.StatusOK, `{}`)
	handler := NewHttpRequestAction(newHTTPTestConfig(t, server.URL))

	_, err := handler.Run(context.Background(), newRequestTask(map[string]interface{}{
		"verb": "POST",
		"url":  server.URL + "/token",
	}), tokenRequestConnection(server.URL))

	require.NoError(t, err)
	assert.Equal(t, "application/x-www-form-urlencoded", recorded.contentType)
	form, err := url.ParseQuery(recorded.body)
	require.NoError(t, err, "the body is a form, not a JSON string: %s", recorded.body)
	assert.Equal(t, url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {"client"},
		"client_secret": {"s3cr&t=+value"},
		"refresh_token": {"refresh token"},
	}, form, "token values are escaped, so they can't add form fields")
}

func TestRequestEncryptsTheResponse(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			const tokenResponse = `{"access_token":"new-access-token","refresh_token":"new-refresh-token"}`
			server, _ := newRecordingServer(t, status, tokenResponse)
			handler := NewHttpRequestAction(newHTTPTestConfig(t, server.URL))
			privateKey := newResponseKey(t)

			result, err := handler.Run(context.Background(), newRequestTask(map[string]interface{}{
				"verb":              "POST",
				"url":               server.URL + "/token",
				"encryptResponseTo": responseKeyInput(privateKey),
			}), tokenRequestConnection(server.URL))

			require.NoError(t, err, "the response comes back sealed for every status")
			output := result.(*RequestOutputs)
			assert.Equal(t, status, output.Status)
			assert.Nil(t, output.Body)
			assert.Empty(t, output.Headers.Get("Set-Cookie"))
			assert.Equal(t, tokenResponse, openResponse(t, privateKey, output.EncryptedBody))
		})
	}
}

func TestRequestWithoutEncryptResponseToReturnsThePlainResponse(t *testing.T) {
	server, _ := newRecordingServer(t, http.StatusOK, `{"ok":true}`)
	handler := NewHttpRequestAction(newHTTPTestConfig(t, server.URL))

	result, err := handler.Run(context.Background(), newRequestTask(map[string]interface{}{
		"verb": "GET",
		"url":  server.URL,
	}), nil)

	require.NoError(t, err)
	output := result.(*RequestOutputs)
	assert.Equal(t, map[string]interface{}{"ok": true}, output.Body)
	assert.Empty(t, output.EncryptedBody)
}

func TestRequestRejectsAnInvalidEncryptResponseTo(t *testing.T) {
	server, methods := newMethodRecordingServer(t)
	handler := NewHttpRequestAction(newHTTPTestConfig(t, server.URL))

	_, err := handler.Run(context.Background(), newRequestTask(map[string]interface{}{
		"verb":              "POST",
		"url":               server.URL,
		"encryptResponseTo": map[string]interface{}{"keyType": "unknown", "publicKey": ""},
	}), nil)

	require.ErrorContains(t, err, "invalid encryptResponseTo")
	assert.Empty(t, methods(), "the request isn't sent")
}

func TestRequestStillJSONEncodesOtherBodies(t *testing.T) {
	server, recorded := newRecordingServer(t, http.StatusOK, `{}`)
	handler := NewHttpRequestAction(newHTTPTestConfig(t, server.URL))

	_, err := handler.Run(context.Background(), newRequestTask(map[string]interface{}{
		"verb": "POST",
		"url":  server.URL,
		"body": "plain text",
	}), nil)

	require.NoError(t, err)
	assert.Equal(t, `"plain text"`, recorded.body)
}

func TestRequestSendsAFormBodyWithALowercaseContentTypeHeader(t *testing.T) {
	server, recorded := newRecordingServer(t, http.StatusOK, `{}`)
	handler := NewHttpRequestAction(newHTTPTestConfig(t, server.URL))

	_, err := handler.Run(context.Background(), newRequestTask(map[string]interface{}{
		"verb":           "POST",
		"url":            server.URL,
		"body":           "a=b",
		"requestHeaders": []interface{}{map[string]interface{}{"key": "content-type", "value": []interface{}{"application/x-www-form-urlencoded"}}},
	}), nil)

	require.NoError(t, err)
	assert.Equal(t, "a=b", recorded.body)
}

func TestRequestJoinsFormBodiesWithAnAmpersand(t *testing.T) {
	server, recorded := newRecordingServer(t, http.StatusOK, `{}`)
	handler := NewHttpRequestAction(newHTTPTestConfig(t, server.URL))

	_, err := handler.Run(context.Background(), newRequestTask(map[string]interface{}{
		"verb": "POST",
		"url":  server.URL + "/token",
		"body": "scope=read",
	}), tokenRequestConnection(server.URL))

	require.NoError(t, err)
	form, err := url.ParseQuery(recorded.body)
	require.NoError(t, err)
	assert.Equal(t, "refresh token", form.Get("refresh_token"))
	assert.Equal(t, "read", form.Get("scope"))
}
