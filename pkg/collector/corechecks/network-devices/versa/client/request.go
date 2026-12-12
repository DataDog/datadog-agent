// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// TODO: can we move this to a common package? Cisco SD-WAN and Versa use this
// newRequest creates a new request for this client.
func (client *Client) newRequest(method, uri string, body io.Reader, useSessionAuth bool) (*http.Request, error) {
	// session auth requires token authentication
	if useSessionAuth {
		return http.NewRequestWithContext(context.Background(), method, client.directorEndpoint+uri, body)
	}
	log.Tracef("Endpoint: %s:%d%s", client.directorEndpoint, client.directorAPIPort, uri)
	return http.NewRequestWithContext(context.Background(), method, fmt.Sprintf("%s:%d%s", client.directorEndpoint, client.directorAPIPort, uri), body)
}

// TODO: can we move this to a common package? Cisco SD-WAN and Versa use this
// do exec a request with authentication
func (client *Client) do(req *http.Request, timeout time.Duration) ([]byte, int, error) {
	log.Tracef("Executing Versa api request %s %s", req.Method, req.URL.Path)
	httpClient := client.httpClient
	if timeout > 0 && timeout != httpClient.Timeout {
		// shallow copy shares the transport (TLS config, connection pool) and cookie jar
		withTimeout := *httpClient
		withTimeout.Timeout = timeout
		httpClient = &withTimeout
	}
	diag := isAnalyticsDataPath(req.URL.Path)
	start := time.Now()
	resp, err := httpClient.Do(req)
	if err != nil {
		if diag {
			log.Warnf("[versa-diag] analytics request failed after %s: %v", time.Since(start), withoutURL(err))
		}
		return nil, 0, err
	}
	log.Tracef("Executed Versa api request %d %s %s", resp.StatusCode, req.Method, req.URL.Path)
	if diag {
		log.Infof("[versa-diag] analytics response status=%d content-type=%q elapsed=%s", resp.StatusCode, resp.Header.Get("Content-Type"), time.Since(start))
	}

	defer resp.Body.Close()

	// TODO: should we bring this back with OAuth?
	if !isAuthenticated(resp.Header) {
		if diag {
			log.Warnf("[versa-diag] analytics response treated as unauthenticated (status=%d content-type=%q), returning 401", resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		log.Tracef("Versa api request responded with invalid auth %s %s", req.Method, req.URL.Path)
		// clear auth to trigger re-authentication
		client.clearAuth()
		// Return 401 on auth errors
		return nil, 401, nil
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}

	return body, resp.StatusCode, nil
}

// TODO: can we move this to a common package? Cisco SD-WAN and Versa use similar
// get implementations to execute GET requests to the given endpoint with the given query params
// timeout applies to each attempt
func (client *Client) get(endpoint string, params map[string]string, useSessionAuth bool, timeout time.Duration) ([]byte, error) {
	var bytes []byte
	var statusCode int
	var lastErr error

	for attempts := 0; attempts < client.maxAttempts; attempts++ {
		if useSessionAuth {
			// Always authenticate session for Analytics endpoints
			err := client.authenticateSession()
			if err != nil {
				return nil, err
			}
		} else {
			// Authenticate Director API (OAuth needs pre-auth, Basic doesn't)
			err := client.authenticateDirector()
			if err != nil {
				return nil, err
			}
		}

		// Now create the request with proper authentication
		req, err := client.newRequest("GET", endpoint, nil, useSessionAuth)
		if err != nil {
			return nil, err
		}

		// Set authentication headers AFTER authentication
		if useSessionAuth {
			// use session token for Analytics endpoints
			req.Header.Add("X-CSRF-TOKEN", client.sessionToken)
		} else {
			switch client.authMethod {
			case authMethodOAuth:
				// use OAuth Bearer token for Director API endpoints
				req.Header.Add("Authorization", "Bearer "+client.directorToken)
			case authMethodBasic:
				// use HTTP Basic authentication for Director API endpoints
				req.SetBasicAuth(client.username, client.password)
			default:
				return nil, fmt.Errorf("unsupported authentication method: %s", client.authMethod)
			}
		}

		query := req.URL.Query()
		for key, value := range params {
			query.Add(key, value)
		}
		req.URL.RawQuery = query.Encode()

		bytes, statusCode, err = client.do(req, timeout)

		if err == nil && isValidStatusCode(statusCode) {
			// Got a valid response, stop retrying
			return bytes, nil
		}
		if useSessionAuth {
			log.Warnf("[versa-diag] analytics attempt %d/%d failed: status=%d err=%v, %d bytes", attempts+1, client.maxAttempts, statusCode, withoutURL(err), len(bytes))
			if log.ShouldLog(log.DebugLvl) {
				log.Debugf("[versa-diag] analytics attempt %d/%d body=%s", attempts+1, client.maxAttempts, truncate(bytes, diagBodyMaxBytes))
			}
		}
		lastErr = err
	}

	log.Tracef("%d error code hitting endpoint %q with error %+v and response: %s", statusCode, endpoint, lastErr, string(bytes))
	return nil, fmt.Errorf("%s http responded with %d code and error %v", endpoint, statusCode, lastErr)
}

// TODO: can we move this to a common package? Cisco SD-WAN and Versa use this
// get wraps client.get with generic type content and unmarshalling (methods can't use generics)
func get[T Content](client *Client, endpoint string, params map[string]string, useSessionAuth bool, timeout time.Duration) (*T, error) {
	bytes, err := client.get(endpoint, params, useSessionAuth, timeout)
	if err != nil {
		return nil, err
	}

	var data T

	err = json.Unmarshal(bytes, &data)
	if err != nil {
		log.Tracef("Failed to unmarshal response: %s", err)
		// Log the response body for debugging
		log.Tracef("Response body: %s", string(bytes))
		return nil, err
	}

	return &data, nil
}

func isValidStatusCode(code int) bool {
	return code >= 200 && code < 400
}

// [versa-diag] limits for response bodies written to the log
const (
	diagBodyPreviewBytes = 4 * 1024
	diagBodyMaxBytes     = 64 * 1024
)

// isAnalyticsDataPath reports whether path is an Analytics data query
func isAnalyticsDataPath(path string) bool {
	return strings.Contains(path, "/versa/analytics/v1.0.0/data/")
}

// withoutURL drops the request URL that net/http adds to transport errors
func withoutURL(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// truncate returns b as a string, cut to at most n bytes
func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return fmt.Sprintf("%s...(truncated, %d bytes total)", b[:n], len(b))
}

// getPaginatedAnalytics handles the common pagination pattern for all analytics endpoints
// TODO: perhaps this can be a struct? that way there's no passing around of arguments through
// layers of stuff
func getPaginatedAnalytics[T any](
	client *Client,
	cfg EndpointConfig,
	tenant string,
	feature string,
	lookback string,
	query string,
	filterQuery string,
	joinQuery string,
	metrics []string,
	parser func([][]interface{}) ([]T, error),
) ([]T, error) {
	var allMetrics []T

	// Paginate through the results
	for page := 0; page < cfg.MaxPages; page++ {
		fromCount := page * cfg.MaxCount
		analyticsURL := buildAnalyticsPath(tenant, feature, lookback, query, "tableData", filterQuery, joinQuery, metrics, cfg.MaxCount, fromCount)

		start := time.Now()
		body, err := client.get(analyticsURL, nil, true, cfg.Timeout)
		if err != nil {
			log.Warnf("[versa-diag] analytics page %d failed after %s", page+1, time.Since(start))
			return nil, fmt.Errorf("failed to get analytics metrics page %d: %v", page+1, err)
		}

		var resp AnalyticsMetricsResponse
		if err = json.Unmarshal(body, &resp); err != nil {
			log.Warnf("[versa-diag] analytics page %d unmarshal failed: %v, %d bytes", page+1, err, len(body))
			if log.ShouldLog(log.DebugLvl) {
				log.Debugf("[versa-diag] analytics page %d body=%s", page+1, truncate(body, diagBodyMaxBytes))
			}
			return nil, fmt.Errorf("failed to get analytics metrics page %d: %v", page+1, err)
		}

		log.Infof("[versa-diag] analytics page %d took %s: %d bytes, qTime=%d iTotalRecords=%d iTotalDisplayRecords=%d rows=%d",
			page+1, time.Since(start), len(body), resp.QTime, resp.ITotalRecords, resp.ITotalDisplayRecords, len(resp.AaData))
		// query and payload contain customer network data, so only log them at debug level
		if log.ShouldLog(log.DebugLvl) {
			// log the full body when no rows came back, otherwise only a preview
			preview := diagBodyPreviewBytes
			if len(resp.AaData) == 0 {
				preview = diagBodyMaxBytes
			}
			log.Debugf("[versa-diag] analytics page %d url=%s body=%s", page+1, analyticsURL, truncate(body, preview))
		}

		metrics, err := parser(resp.AaData)
		if err != nil {
			return nil, fmt.Errorf("failed to parse analytics metrics page %d: %v", page+1, err)
		}

		allMetrics = append(allMetrics, metrics...)

		// If we got fewer results than maxCount, we've reached the end
		if len(metrics) < cfg.MaxCount {
			break
		}
	}

	return allMetrics, nil
}
