// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package com_datadoghq_http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	parconfigmock "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config/mock"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
)

func newMethodRecordingServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	return server, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), methods...)
	}
}

func newHTTPTestConfig(t *testing.T, serverURL string) config.Config {
	t.Helper()
	target, err := url.Parse(serverURL)
	require.NoError(t, err)
	return config.New(parconfigmock.New(map[string]any{"private_action_runner.http_timeout_seconds": 5,
		"private_action_runner.http_allowlist": []string{target.Hostname()}}))
}

func newRequestTask(inputs map[string]interface{}) *types.Task {
	task := &types.Task{}
	task.Data.Attributes = &types.Attributes{
		BundleID: "com.datadoghq.http",
		Name:     "request",
		Inputs:   inputs,
	}
	return task
}

func TestRequestVerb(t *testing.T) {
	for _, test := range []struct {
		name       string
		verb       interface{}
		wantMethod string
		wantError  string
	}{
		{name: "HEAD", verb: "HEAD", wantMethod: http.MethodHead},
		{name: "GET", verb: "GET", wantMethod: http.MethodGet},
		{name: "PUT", verb: "PUT", wantMethod: http.MethodPut},
		{name: "POST", verb: "POST", wantMethod: http.MethodPost},
		{name: "DELETE", verb: "DELETE", wantMethod: http.MethodDelete},
		{name: "PATCH", verb: "PATCH", wantMethod: http.MethodPatch},
		{name: "lowercase is canonicalized", verb: "patch", wantMethod: http.MethodPatch},
		{name: "mixed case is canonicalized", verb: "Delete", wantMethod: http.MethodDelete},
		{name: "empty defaults to GET", verb: "", wantMethod: http.MethodGet},
		{name: "missing defaults to GET", wantMethod: http.MethodGet},
		{name: "TRACE is rejected", verb: "TRACE", wantError: `unsupported HTTP verb "TRACE"`},
		{name: "OPTIONS is rejected", verb: "OPTIONS", wantError: `unsupported HTTP verb "OPTIONS"`},
		{name: "CONNECT is rejected", verb: "CONNECT", wantError: `unsupported HTTP verb "CONNECT"`},
		{name: "extension method is rejected", verb: "PROPFIND", wantError: `unsupported HTTP verb "PROPFIND"`},
		{name: "lowercase extension method is rejected", verb: "mkcol", wantError: `unsupported HTTP verb "mkcol"`},
		{name: "padded verb is rejected", verb: " GET", wantError: `unsupported HTTP verb " GET"`},
		{name: "verb with suffix is rejected", verb: "GETX", wantError: `unsupported HTTP verb "GETX"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, methods := newMethodRecordingServer(t)
			inputs := map[string]interface{}{"url": server.URL + "/resource"}
			if test.verb != nil {
				inputs["verb"] = test.verb
			}
			handler := NewHttpRequestAction(newHTTPTestConfig(t, server.URL))

			output, err := handler.Run(context.Background(), newRequestTask(inputs), nil)

			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				require.Nil(t, output)
				require.Empty(t, methods())
				return
			}
			require.NoError(t, err)
			response, ok := output.(*RequestOutputs)
			require.True(t, ok)
			require.Equal(t, http.StatusOK, response.Status)
			require.Equal(t, []string{test.wantMethod}, methods())
		})
	}
}

func TestRequestVerbRejectedWithBodyAndFormData(t *testing.T) {
	for _, test := range []struct {
		name   string
		inputs map[string]interface{}
	}{
		{name: "body", inputs: map[string]interface{}{"body": map[string]interface{}{"key": "value"}}},
		{name: "form data", inputs: map[string]interface{}{"formData": []interface{}{map[string]interface{}{"key": "k", "value": "v"}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, methods := newMethodRecordingServer(t)
			test.inputs["verb"] = "PROPPATCH"
			test.inputs["url"] = server.URL + "/resource"
			handler := NewHttpRequestAction(newHTTPTestConfig(t, server.URL))

			_, err := handler.Run(context.Background(), newRequestTask(test.inputs), nil)

			require.ErrorContains(t, err, `unsupported HTTP verb "PROPPATCH"`)
			require.Empty(t, methods())
		})
	}
}

func TestTestConnectionVerb(t *testing.T) {
	for _, test := range []struct {
		name       string
		verb       string
		wantMethod string
		wantError  string
	}{
		{name: "configured verb", verb: "POST", wantMethod: http.MethodPost},
		{name: "empty defaults to GET", verb: "", wantMethod: http.MethodGet},
		{name: "unsupported verb is rejected", verb: "TRACE", wantError: `unsupported HTTP verb "TRACE"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, methods := newMethodRecordingServer(t)
			credential := &privateconnection.PrivateCredentials{
				HttpDetails: privateconnection.HttpDetails{
					BaseURL: server.URL,
					Testing: &privateconnection.HttpDetailsTesting{Path: "/health", Verb: test.verb},
				},
			}
			task := newRequestTask(nil)
			task.Data.Attributes.Name = "testConnection"
			handler := NewTestConnectionHandler(newHTTPTestConfig(t, server.URL))

			_, err := handler.Run(context.Background(), task, credential)

			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				require.Empty(t, methods())
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{test.wantMethod}, methods())
		})
	}
}

func TestActionsRefuseRedirectOutsideHTTPAllowlist(t *testing.T) {
	target, methods := newMethodRecordingServer(t)
	targetURL, err := url.Parse(target.URL)
	require.NoError(t, err)
	host := targetURL.Hostname()
	// Same listener, named by a hostname that only the widened allowlist lists.
	renamed := strings.Replace(target.URL, host, "localhost", 1)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, renamed+"/resource", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirector.Close)
	newConfig := func(allowlist ...string) config.Config {
		return config.New(parconfigmock.New(map[string]any{"private_action_runner.http_timeout_seconds": 5,
			"private_action_runner.http_allowlist": allowlist}))
	}
	requestTask := func() *types.Task {
		return newRequestTask(map[string]interface{}{"verb": "POST", "url": redirector.URL, "body": map[string]interface{}{"key": "value"}})
	}
	checksumTask := &types.Task{}
	checksumTask.Data.Attributes = &types.Attributes{
		BundleID: "com.datadoghq.http",
		Name:     "getChecksumFromURL",
		Inputs:   map[string]interface{}{"url": redirector.URL},
	}

	t.Run("request", func(t *testing.T) {
		_, err := NewHttpRequestAction(newConfig(host)).Run(context.Background(), requestTask(), nil)
		require.ErrorContains(t, err, "not allowed by runner policy")
		require.Empty(t, methods())
	})

	t.Run("getChecksumFromURL", func(t *testing.T) {
		_, err := NewGetChecksumFromURLHandler(newConfig(host)).Run(context.Background(), checksumTask, nil)
		require.ErrorContains(t, err, "not allowed by runner policy")
		require.Empty(t, methods())
	})

	t.Run("request follows redirect to listed host", func(t *testing.T) {
		output, err := NewHttpRequestAction(newConfig(host, "localhost")).Run(context.Background(), requestTask(), nil)
		require.NoError(t, err)
		response, ok := output.(*RequestOutputs)
		require.True(t, ok)
		require.Equal(t, http.StatusOK, response.Status)
		require.Equal(t, []string{http.MethodPost}, methods())
	})
}

func TestRequestRendersOnlyConnectionHeaders(t *testing.T) {
	var mu sync.Mutex
	var received http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		received = r.Header.Clone()
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	credential := &privateconnection.PrivateCredentials{
		Type:   privateconnection.TokenAuthType,
		Tokens: []privateconnection.PrivateCredentialsToken{{Name: "token", Value: "connection-value-7f3a"}},
		HttpDetails: privateconnection.HttpDetails{
			BaseURL: server.URL,
			Headers: []privateconnection.PrivateCredentialsToken{{Name: "Authorization", Value: "Bearer {{ token }}"}},
		},
	}
	run := func(t *testing.T, credential *privateconnection.PrivateCredentials, headers map[string]string) http.Header {
		t.Helper()
		var requestHeaders []map[string]interface{}
		for key, value := range headers {
			requestHeaders = append(requestHeaders, map[string]interface{}{"key": key, "value": []string{value}})
		}
		task := newRequestTask(map[string]interface{}{"url": server.URL + "/resource", "requestHeaders": requestHeaders})
		output, err := NewHttpRequestAction(newHTTPTestConfig(t, server.URL)).Run(context.Background(), task, credential)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, output.(*RequestOutputs).Status)
		mu.Lock()
		defer mu.Unlock()
		return received
	}

	t.Run("connection header is rendered and overrides action header", func(t *testing.T) {
		got := run(t, credential, map[string]string{"Authorization": "action-value"})
		require.Equal(t, "Bearer connection-value-7f3a", got.Get("Authorization"))
	})

	t.Run("action header values are sent as given", func(t *testing.T) {
		got := run(t, credential, map[string]string{"X-Token": "{{ token }}", "X-Credentials": "{{ Credentials }}", "X-Dollar": "{{ $credentials }}"})
		require.Equal(t, "{{ token }}", got.Get("X-Token"))
		require.Equal(t, "{{ Credentials }}", got.Get("X-Credentials"))
		require.Equal(t, "{{ $credentials }}", got.Get("X-Dollar"))
		require.Equal(t, "Bearer connection-value-7f3a", got.Get("Authorization"))
	})

	t.Run("unterminated action template is sent as given", func(t *testing.T) {
		got := run(t, credential, map[string]string{"X-Literal": "{{ token"})
		require.Equal(t, "{{ token", got.Get("X-Literal"))
	})

	t.Run("replaced connection header values are not rendered", func(t *testing.T) {
		basicAuth := &privateconnection.PrivateCredentials{
			Type: privateconnection.BasicAuthType,
			Tokens: []privateconnection.PrivateCredentialsToken{
				{Name: privateconnection.UsernameTokenName, Value: "user"},
				{Name: privateconnection.PasswordTokenName, Value: "pass"},
			},
			HttpDetails: privateconnection.HttpDetails{
				BaseURL: server.URL,
				Headers: []privateconnection.PrivateCredentialsToken{
					{Name: "Authorization", Value: "{{ password"},
					{Name: "User-Agent", Value: "{{ username"},
					{Name: "X-Dup", Value: "{{ username"},
					{Name: "X-Dup", Value: "user={{ username }}"},
				},
			},
		}
		got := run(t, basicAuth, nil)
		require.Equal(t, "Basic dXNlcjpwYXNz", got.Get("Authorization"))
		require.Equal(t, "Datadog", got.Get("User-Agent"))
		require.Equal(t, "user=user", got.Get("X-Dup"))
	})
}
