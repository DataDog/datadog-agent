// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/cisco-sdwan/client/middleware"
)

// authError is a failed authentication request. It keeps the response status and headers
// so transient failures can be retried with backoff.
type authError struct {
	statusCode int // 0 for network errors
	header     http.Header
	err        error
}

func (e *authError) Error() string { return e.err.Error() }

func (e *authError) Unwrap() error { return e.err }

// transient reports whether the failure is worth retrying with backoff: network errors,
// rate-limiting (429) and server errors (5xx). Other statuses, like invalid credentials, are not.
func (e *authError) transient() bool {
	return e.statusCode == 0 || isRetryable(e.statusCode, nil)
}

// newRequestAuthError wraps the error of an authentication request that could not be sent.
// Rate limiter timeouts are returned as is so they are not retried like network errors.
func newRequestAuthError(err error) error {
	if errors.Is(err, middleware.ErrRateLimitTimeout) {
		return err
	}
	return &authError{err: err}
}

// Login logs in to the Cisco SDWAN API and gets a CSRF prevention token
func (client *Client) login(ctx context.Context) error {
	authPayload := url.Values{}
	authPayload.Set("j_username", client.username)
	authPayload.Set("j_password", client.password)

	// Request to /j_security_check to obtain session cookie
	req, err := client.newRequest(ctx, "POST", "/j_security_check", strings.NewReader(authPayload.Encode()))
	if err != nil {
		return err
	}

	req.Header.Add("Content-Type", "application/x-www-form-urlencoded")
	sessionRes, err := client.httpClient.Do(req)
	if err != nil {
		return newRequestAuthError(err)
	}

	defer sessionRes.Body.Close()

	if sessionRes.StatusCode != 200 {
		return &authError{
			statusCode: sessionRes.StatusCode,
			header:     sessionRes.Header,
			err:        fmt.Errorf("authentication failed, status code: %v", sessionRes.StatusCode),
		}
	}

	bodyBytes, err := io.ReadAll(sessionRes.Body)
	if err != nil {
		return err
	}

	if len(bodyBytes) > 0 {
		return errors.New("invalid credentials")
	}
	// The session exists from here, even if fetching the CSRF token below fails
	client.sessionOpen = true

	// Request to /dataservice/client/token to obtain csrf prevention token
	req, err = client.newRequest(ctx, "GET", "/dataservice/client/token", nil)
	if err != nil {
		return err
	}
	tokenRes, err := client.httpClient.Do(req)
	if err != nil {
		return newRequestAuthError(err)
	}

	defer tokenRes.Body.Close()

	if tokenRes.StatusCode != 200 {
		return &authError{
			statusCode: tokenRes.StatusCode,
			header:     tokenRes.Header,
			err:        fmt.Errorf("failed to retrieve csrf prevention token, status code: %v", tokenRes.StatusCode),
		}
	}

	token, _ := io.ReadAll(tokenRes.Body)
	if string(token) == "" {
		return errors.New("no csrf prevention token in payload")
	}

	client.token = string(token)
	client.tokenExpiry = timeNow().Add(time.Hour * 1)
	return nil
}

// authenticate logins if no token or token is expired
func (client *Client) authenticate(ctx context.Context) error {
	now := timeNow()

	client.authenticationMutex.Lock()
	defer client.authenticationMutex.Unlock()

	if client.token == "" || client.tokenExpiry.Before(now) {
		return client.login(ctx)
	}
	return nil
}

// Logout closes the Cisco SD-WAN API session opened by the last login, so sessions do not
// accumulate on the Cisco Manager until they time out, which can exhaust its maximum number
// of sessions per user. The local auth state is cleared even if the logout request fails,
// so the next API call logs in again. Sessions of partial logins, where fetching the CSRF
// token failed, are closed too. It sends no request if no session was opened.
func (client *Client) Logout(ctx context.Context) error {
	client.authenticationMutex.Lock()
	defer client.authenticationMutex.Unlock()

	// Always start the next login from a clean state, even if no session was fully opened
	defer client.resetCookies()
	token := client.token
	client.token = ""
	if !client.sessionOpen {
		return nil
	}
	client.sessionOpen = false

	// The nocache param prevents the logout response from being served from a cache
	req, err := client.newRequest(ctx, "GET", "/logout?nocache="+strconv.FormatInt(timeNow().UnixNano(), 10), nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("X-XSRF-TOKEN", token)
	}

	res, err := client.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, res.Body)

	// Cisco Manager redirects to the login page after logging out, any non-error status means success
	if res.StatusCode >= 400 {
		return fmt.Errorf("logout failed, status code: %v", res.StatusCode)
	}
	return nil
}

// resetCookies drops the session cookie of a closed session, so it is not sent on the next login
func (client *Client) resetCookies() {
	if jar, err := cookiejar.New(nil); err == nil {
		client.httpClient.Jar = jar
	}
}

// clearAuth clears auth state
func (client *Client) clearAuth() {
	client.authenticationMutex.Lock()
	client.token = ""
	client.authenticationMutex.Unlock()
}

// isAuthenticated determine if a request was successful from the headers
// Cisco returns HTTP 200 when auth is invalid, with the HTML login page
// API calls returns application/json when successful. We assume receiving HTML means we're unauthenticated.
func isAuthenticated(headers http.Header) bool {
	content := headers.Get("content-type")
	return !strings.HasPrefix(content, "text/html")
}
