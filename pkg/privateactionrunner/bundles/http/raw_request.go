// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package com_datadoghq_http

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundle-support/httpclient"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/encryptioncontext"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/util"
)

// MaxRawResponseBodyBytes caps the raw response body. Base64 makes it about
// 10.7 MiB in the task result, below the ~15 MB point where agents fail.
const MaxRawResponseBodyBytes = 8 * 1024 * 1024

// MaxRawRequestBodyBytes caps the request body, plain or secret.
const MaxRawRequestBodyBytes = 8 * 1024 * 1024

// rawAllowedRequestHeaders are the caller headers the runner forwards: the ones
// MCP and OAuth clients send. Any other caller header is dropped.
var rawAllowedRequestHeaders = map[string]bool{
	"Accept":               true,
	"Accept-Encoding":      true,
	"Accept-Language":      true,
	"Authorization":        true,
	"Cache-Control":        true,
	"Content-Type":         true,
	"Dpop":                 true,
	"If-None-Match":        true,
	"Last-Event-Id":        true,
	"Mcp-Protocol-Version": true,
	"Mcp-Session-Id":       true,
	"User-Agent":           true,
}

// rawStrippedConnectionHeaders are owned by the runner's own HTTP client and
// never taken from a connection.
var rawStrippedConnectionHeaders = map[string]bool{
	"Connection":          true,
	"Content-Length":      true,
	"Host":                true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Proxy-Connection":    true,
	"Te":                  true,
	"Trailer":             true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
	"Cookie":              true,
	textproto.CanonicalMIMEHeaderKey(HeaderToScrub):    true,
	textproto.CanonicalMIMEHeaderKey(DdSecurityHeader): true,
}

// Cookies set by a private server stay on the runner.
var rawStrippedResponseHeaders = map[string]bool{
	"Set-Cookie": true,
}

// RawSecretInputs is the decrypted encryptedCredentials payload.
type RawSecretInputs struct {
	Headers    map[string][]string `json:"headers,omitempty"`
	BodyBase64 string              `json:"bodyBase64,omitempty"`
}

// RawRequestHandler is a plain HTTP client through the runner: the body is sent
// verbatim, redirects are not followed, and every response is returned.
type RawRequestHandler struct {
	allowIMDSEndpoints bool
	httpTimeout        time.Duration
	httpClientProvider httpclient.Provider
	encryptionStore    *encryptioncontext.Store
}

func NewRawRequestAction(cfg config.Config, encryptionStore *encryptioncontext.Store) *RawRequestHandler {
	return &RawRequestHandler{
		allowIMDSEndpoints: cfg.AllowIMDSEndpoint(),
		httpTimeout:        cfg.HTTPTimeout(),
		httpClientProvider: httpclient.NewDefaultProvider(cfg),
		encryptionStore:    encryptionStore,
	}
}

func (h *RawRequestHandler) WithHttpClientProvider(httpClientProvider httpclient.Provider) *RawRequestHandler {
	h.httpClientProvider = httpClientProvider
	return h
}

type RawRequestInputs struct {
	Verb                    string                              `json:"verb"`
	URL                     string                              `json:"url"`
	RequestHeaders          []Header                            `json:"requestHeaders,omitempty"`
	BodyBase64              string                              `json:"bodyBase64,omitempty"`
	AllowExpiredCertificate *bool                               `json:"allowExpiredCertificate,omitempty"`
	EncryptResponseTo       *encryptioncontext.ResponseKey      `json:"encryptResponseTo,omitempty"`
	EncryptionContext       encryptioncontext.EncryptionContext `json:"encryptionContext,omitempty"`
	EncryptedCredentials    string                              `json:"encryptedCredentials,omitempty"`
}

type RawRequestOutputs struct {
	Status        int         `json:"status"`
	Headers       http.Header `json:"headers"`
	EncryptedBody string      `json:"encryptedBody"`
	BodyTruncated bool        `json:"bodyTruncated,omitempty"`
}

func (h *RawRequestHandler) Run(
	ctx context.Context,
	task *types.Task,
	credential *privateconnection.PrivateCredentials,
) (interface{}, error) {
	inputs, err := types.ExtractInputs[RawRequestInputs](task)
	if err != nil {
		return nil, util.DefaultActionError(err)
	}
	target, err := validateRawURL(inputs)
	if err != nil {
		return nil, util.DefaultActionErrorWithDisplayError(err, err.Error())
	}
	// The response can carry tokens, so it never goes back unsealed.
	if inputs.EncryptResponseTo == nil {
		e := errors.New("encryptResponseTo is required")
		return nil, util.DefaultActionErrorWithDisplayError(e, e.Error())
	}
	responseKey, err := encryptioncontext.ParseResponseKey(*inputs.EncryptResponseTo)
	if err != nil {
		e := fmt.Errorf("invalid encryptResponseTo: %w", err)
		return nil, util.DefaultActionErrorWithDisplayError(e, e.Error())
	}
	inputHeaders := map[string][]string{}
	for _, header := range inputs.RequestHeaders {
		inputHeaders[header.Key] = append(inputHeaders[header.Key], header.Value...)
	}
	if inputs.EncryptedCredentials != "" {
		if err := h.mergeSecretInputs(&inputs, inputHeaders); err != nil {
			return nil, util.DefaultActionErrorWithDisplayError(err, err.Error())
		}
	}
	if base64.StdEncoding.DecodedLen(len(inputs.BodyBase64)) > MaxRawRequestBodyBytes {
		e := errors.New("request body is larger than 8 MiB")
		return nil, util.DefaultActionErrorWithDisplayError(e, e.Error())
	}
	body, err := base64.StdEncoding.DecodeString(inputs.BodyBase64)
	if err != nil {
		e := errors.New("bodyBase64 is not valid base64")
		return nil, util.DefaultActionErrorWithDisplayError(e, e.Error())
	}
	var accessToken string
	// Only the connection's origin gets its token, so no other request spends a refresh.
	if credential != nil && sameOrigin(target, credential.HttpDetails.BaseURL) {
		refresher := oauth2Refresher{allowIMDSEndpoints: h.allowIMDSEndpoints, httpClientProvider: h.httpClientProvider}
		if credential, accessToken, err = refresher.applyOAuth2Refresh(ctx, task, credential); err != nil {
			return nil, err
		}
	}
	connectionHeaders, err := connectionHeadersFor(target, credential, accessToken)
	if err != nil {
		return nil, util.DefaultActionErrorWithDisplayError(err, err.Error())
	}
	connectionBody, err := connectionBodyFor(target, credential)
	if err != nil {
		return nil, util.DefaultActionErrorWithDisplayError(err, err.Error())
	}
	if connectionBody != nil {
		if len(body) > 0 {
			e := errors.New("both the request and the connection set a body")
			return nil, util.DefaultActionErrorWithDisplayError(e, e.Error())
		}
		body = connectionBody.content
	}

	req, err := http.NewRequestWithContext(ctx, inputs.Verb, inputs.URL, bytes.NewReader(body))
	if err != nil {
		return nil, util.DefaultActionErrorWithDisplayError(err, "error creating request")
	}
	if len(body) == 0 {
		req.Body = http.NoBody
	}
	if err := setRawRequestHeaders(req, inputHeaders, connectionHeaders, task.Data.Attributes.SecDatadogHeaderValue); err != nil {
		return nil, util.DefaultActionErrorWithDisplayError(err, err.Error())
	}
	if connectionBody != nil && connectionBody.contentType != "" && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", connectionBody.contentType)
	}

	client, err := h.httpClientProvider.NewClient(&httpclient.RunnerHttpClientConfig{
		AllowIMDSEndpoints: h.allowIMDSEndpoints,
		HTTPTimeout:        h.httpTimeout,
		DisableRedirects:   true,
		Transport: &httpclient.RunnerHttpTransportConfig{
			AllowExpiredCertificate: boolValueOrDefault(inputs.AllowExpiredCertificate, false),
			DisableCompression:      true,
		},
	})
	if err != nil {
		return nil, util.DefaultActionError(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, util.DefaultActionErrorWithDisplayError(err, "failed to make request")
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, MaxRawResponseBodyBytes+1))
	if err != nil {
		return nil, util.DefaultActionError(errors.New("failed to read response body"))
	}
	truncated := len(respBody) > MaxRawResponseBodyBytes
	if truncated {
		respBody = respBody[:MaxRawResponseBodyBytes]
	}

	headers := resp.Header.Clone()
	for name := range rawStrippedResponseHeaders {
		headers.Del(name)
	}
	output := &RawRequestOutputs{Status: resp.StatusCode, Headers: headers, BodyTruncated: truncated}
	if output.EncryptedBody, err = encryptioncontext.SealResponse(responseKey, respBody); err != nil {
		return nil, util.DefaultActionError(err)
	}
	return output, nil
}

func (h *RawRequestHandler) mergeSecretInputs(inputs *RawRequestInputs, inputHeaders map[string][]string) error {
	if h.encryptionStore == nil {
		return errors.New("secret inputs are not supported by this runner")
	}
	secrets, err := encryptioncontext.DecryptInto[RawSecretInputs](h.encryptionStore, inputs.EncryptionContext, inputs.EncryptedCredentials)
	if err != nil {
		return fmt.Errorf("failed to decrypt secret inputs: %w", err)
	}
	for name, values := range secrets.Headers {
		inputHeaders[name] = append(inputHeaders[name], values...)
	}
	if secrets.BodyBase64 != "" {
		if inputs.BodyBase64 != "" {
			return errors.New("both bodyBase64 and the secret body are set")
		}
		inputs.BodyBase64 = secrets.BodyBase64
	}
	return nil
}

func validateRawURL(inputs RawRequestInputs) (*url.URL, error) {
	switch inputs.Verb {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
	default:
		return nil, fmt.Errorf("unsupported verb %q", inputs.Verb)
	}
	parsed, err := url.Parse(inputs.URL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return nil, errors.New("url must be an absolute http or https URL")
	}
	if parsed.User != nil {
		return nil, errors.New("url must not contain user info")
	}
	return parsed, nil
}

type rawConnectionBody struct {
	content     []byte
	contentType string
}

// connectionBodyFor returns the connection's body, its variables filled from the connection's
// tokens, so a body holding secrets never goes through the task inputs. Like connection headers,
// it is only sent to the connection's base URL host.
func connectionBodyFor(target *url.URL, credential *privateconnection.PrivateCredentials) (*rawConnectionBody, error) {
	if credential == nil || credential.HttpDetails.Body.Content == "" {
		return nil, nil
	}
	details := credential.HttpDetails
	if details.BaseURL == "" {
		return nil, errors.New("a connection body requires a base URL to scope it to a host")
	}
	if !sameOrigin(target, details.BaseURL) {
		return nil, errors.New("the connection body is only sent to the connection's base URL host")
	}
	content, err := EvaluateVariable(credential, details.Body.Content)
	if err != nil {
		// The error could quote the template, which may hold secrets.
		return nil, errors.New("cannot evaluate variables in the connection body")
	}
	if len(content) > MaxRawRequestBodyBytes {
		return nil, errors.New("request body is larger than 8 MiB")
	}
	return &rawConnectionBody{content: []byte(content), contentType: details.Body.ContentType}, nil
}

// connectionHeadersFor returns the connection's headers only when the target is
// the connection's base URL host. A refreshed accessToken replaces its Authorization.
func connectionHeadersFor(target *url.URL, credential *privateconnection.PrivateCredentials, accessToken string) (http.Header, error) {
	headers := http.Header{}
	if credential == nil {
		return headers, nil
	}
	details := credential.HttpDetails
	hasHeaders := len(details.Headers) > 0 || credential.Type == privateconnection.BasicAuthType || accessToken != ""
	if details.BaseURL == "" {
		if hasHeaders {
			return nil, errors.New("connection headers require a base URL to scope them to a host")
		}
		return headers, nil
	}
	if !sameOrigin(target, details.BaseURL) {
		return headers, nil
	}

	raw := make(map[string]string, len(details.Headers))
	for _, header := range details.Headers {
		raw[header.Name] = header.Value
	}
	rendered, err := evaluateHeaders(raw, credential)
	if err != nil {
		return nil, errors.New("cannot evaluate variables in connection headers")
	}
	for name, value := range rendered {
		headers.Set(name, value)
	}
	if credential.Type == privateconnection.BasicAuthType {
		username, password, err := credential.GetUsernamePasswordBasicAuth()
		if err != nil {
			return nil, err
		}
		headers.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(username+":"+password)))
	}
	// Set after template rendering, so the access token is never a template input.
	if accessToken != "" {
		headers.Set("Authorization", "Bearer "+accessToken)
	}
	return headers, nil
}

// sameOrigin compares scheme, host and port. An http base URL also accepts https:
// default ports match each other, explicit ports must be equal.
func sameOrigin(target *url.URL, baseURL string) bool {
	base, err := url.Parse(baseURL)
	if err != nil || base.Host == "" {
		return false
	}
	if base.Scheme == "https" && target.Scheme != "https" {
		return false
	}
	if !strings.EqualFold(target.Hostname(), base.Hostname()) {
		return false
	}
	if hasDefaultPort(target) && hasDefaultPort(base) {
		return true
	}
	return effectivePort(target) == effectivePort(base)
}

func hasDefaultPort(u *url.URL) bool {
	port := u.Port()
	return port == "" || (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443")
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if u.Scheme == "http" {
		return "80"
	}
	return "443"
}

// setRawRequestHeaders copies the caller's headers without rendering templates,
// so a caller cannot read connection secrets through them.
func setRawRequestHeaders(
	req *http.Request,
	inputHeaders map[string][]string,
	connectionHeaders http.Header,
	secDatadogHeaderValue string,
) error {
	for name, values := range inputHeaders {
		canonical := textproto.CanonicalMIMEHeaderKey(name)
		if !rawAllowedRequestHeaders[canonical] {
			continue
		}
		for _, value := range values {
			req.Header.Add(canonical, value)
		}
	}
	if req.Header.Get("Authorization") != "" && connectionHeaders.Get("Authorization") != "" {
		return errors.New("both the request and the connection set Authorization")
	}
	for name, values := range connectionHeaders {
		if rawStrippedConnectionHeaders[textproto.CanonicalMIMEHeaderKey(name)] {
			continue
		}
		req.Header[name] = values
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "Datadog")
	}
	req.Header.Set(DdSecurityHeader, secDatadogHeaderValue)
	return nil
}
