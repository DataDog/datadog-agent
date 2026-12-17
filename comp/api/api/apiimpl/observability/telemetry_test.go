// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observability

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/cmd/agent/subcommands/launchgui/guisource"
	"github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	mocktelemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func TestTelemetryMiddleware(t *testing.T) {
	testCases := []struct {
		method   string
		path     string
		code     int
		duration time.Duration
	}{
		{
			method:   http.MethodGet,
			path:     "/test/1",
			code:     http.StatusOK,
			duration: 0,
		},
		{
			method:   http.MethodPost,
			path:     "/test/2",
			code:     http.StatusInternalServerError,
			duration: time.Millisecond,
		},
		{
			method:   http.MethodHead,
			path:     "/test/3",
			code:     http.StatusNotFound,
			duration: time.Second,
		},
	}

	serverName := "test"
	for _, tc := range testCases {
		testName := fmt.Sprintf("%s %s %d %s", tc.method, tc.path, tc.code, tc.duration)
		t.Run(testName, func(t *testing.T) {
			clock := clock.NewMock()
			telemetry := fxutil.Test[telemetry.Mock](t, mocktelemetry.Module())
			tm := newTelemetryMiddlewareFactory(telemetry, clock, NoopAuthTagGetter)
			telemetryHandler := tm.Middleware(serverName)

			var tcHandler http.HandlerFunc = func(w http.ResponseWriter, _ *http.Request) {
				clock.Add(tc.duration)
				w.WriteHeader(tc.code)
			}

			// Use WrapWithRouteTemplate so the telemetry middleware resolves the route
			// template instead of the raw request path for the metric tag.
			mux := http.NewServeMux()
			WrapWithRouteTemplate(mux, tc.method, tc.path, tcHandler)
			server := httptest.NewServer(telemetryHandler(mux))
			defer server.Close()

			url := url.URL{
				Scheme: "http",
				Host:   server.Listener.Addr().String(),
				Path:   tc.path,
			}

			req, err := http.NewRequest(tc.method, url.String(), nil)
			require.NoError(t, err)

			resp, err := server.Client().Do(req)
			require.NoError(t, err)
			resp.Body.Close()

			observabilityMetric, err := telemetry.GetHistogramMetric(MetricSubsystem, MetricName)
			require.NoError(t, err)

			require.Len(t, observabilityMetric, 1)

			metric := observabilityMetric[0]
			assert.EqualValues(t, tc.duration.Seconds(), metric.Value())

			labels := metric.Tags()

			expected := map[string]string{
				"servername":  serverName,
				"status_code": strconv.Itoa(tc.code),
				"method":      tc.method,
				"path":        tc.path,
				"auth":        "none",
				"source":      "",
			}
			assert.Equal(t, expected, labels)
		})
	}
}

func TestTelemetryMiddlewareBoundsMethodLabels(t *testing.T) {
	telemetry := fxutil.Test[telemetry.Mock](t, mocktelemetry.Module())
	var seen []string
	handler := NewTelemetryMiddlewareFactory(telemetry, NoopAuthTagGetter).Middleware("GUI")(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen = append(seen, r.Method)
			w.WriteHeader(http.StatusUnauthorized)
		}))
	server := httptest.NewServer(handler)
	defer server.Close()

	methods := []string{http.MethodGet, "CUSTOM-1", "CUSTOM-2"}
	for _, method := range methods {
		req, err := http.NewRequest(method, server.URL+"/agent/ping", nil)
		require.NoError(t, err)
		resp, err := server.Client().Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	}
	assert.Equal(t, methods, seen, "telemetry must not change the method seen by handlers")

	metrics, err := telemetry.GetHistogramMetric(MetricSubsystem, MetricName)
	require.NoError(t, err)
	require.Len(t, metrics, 2, "different custom methods must share one series")
	labels := map[string]map[string]string{}
	for _, metric := range metrics {
		labels[metric.Tags()["method"]] = metric.Tags()
	}
	assert.Equal(t, map[string]string{
		"servername": "GUI", "status_code": "401", "method": "other", "path": "unknown", "auth": "none", "source": "",
	}, labels["other"])
	assert.Contains(t, labels, http.MethodGet)
}

func TestTelemetryMiddlewareUnmatchedRouteUsesUnknown(t *testing.T) {
	telemetry := fxutil.Test[telemetry.Mock](t, mocktelemetry.Module())
	tm := newTelemetryMiddlewareFactory(telemetry, clock.NewMock(), NoopAuthTagGetter)
	telemetryHandler := tm.Middleware("test")

	// No routes registered — no WrapWithRouteTemplate wrapping, so template stays empty.
	mux := http.NewServeMux()
	server := httptest.NewServer(telemetryHandler(mux))
	defer server.Close()

	resp, err := server.Client().Get(server.URL + "/arbitrary/user/input")
	require.NoError(t, err)
	resp.Body.Close()

	observabilityMetric, err := telemetry.GetHistogramMetric(MetricSubsystem, MetricName)
	require.NoError(t, err)
	require.Len(t, observabilityMetric, 1)

	assert.Equal(t, "unknown", observabilityMetric[0].Tags()["path"])
}

func TestTelemetryMiddlewareDuration(t *testing.T) {
	telemetry := fxutil.Test[telemetry.Mock](t, mocktelemetry.Module())
	telemetryHandler := NewTelemetryMiddlewareFactory(telemetry, NoopAuthTagGetter).Middleware("test")

	var tcHandler http.HandlerFunc = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}
	server := httptest.NewServer(telemetryHandler(tcHandler))
	defer server.Close()

	start := time.Now()

	resp, err := server.Client().Get(server.URL)
	require.NoError(t, err)
	resp.Body.Close()

	duration := time.Since(start).Milliseconds()
	require.LessOrEqual(t, duration, 100*time.Millisecond)
}

func TestTelemetryMiddlewareTwice(t *testing.T) {
	telemetry := fxutil.Test[telemetry.Mock](t, mocktelemetry.Module())
	tm := NewTelemetryMiddlewareFactory(telemetry, NoopAuthTagGetter)

	// test that we can create multiple middleware instances
	// Prometheus metrics can be registered only once, this test enforces that the metric
	// is not created in the Middleware itself
	_ = tm.Middleware("test1")
	_ = tm.Middleware("test2")
}

func NoopAuthTagGetter(_ *http.Request) string {
	return "none"
}

// TestTelemetryMiddlewareServeMuxPatternFallback checks that when the telemetry
// middleware is registered per-route on a stdlib http.ServeMux without a
// WrapWithRouteTemplate wrapper (e.g. the trace agent debug server), the path
// tag falls back to the pattern matched by the mux instead of "unknown".
func TestTelemetryMiddlewareServeMuxPatternFallback(t *testing.T) {
	telemetry := fxutil.Test[telemetry.Mock](t, mocktelemetry.Module())
	tm := newTelemetryMiddlewareFactory(telemetry, clock.NewMock(), NoopAuthTagGetter)

	// The telemetry middleware wraps the handler inside the mux registration:
	// the stdlib mux sets r.Pattern before the chain runs.
	mux := http.NewServeMux()
	mux.Handle("GET /route/{id}", tm.Middleware("test")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))
	server := httptest.NewServer(mux)
	defer server.Close()

	resp, err := server.Client().Get(server.URL + "/route/42")
	require.NoError(t, err)
	resp.Body.Close()

	observabilityMetric, err := telemetry.GetHistogramMetric(MetricSubsystem, MetricName)
	require.NoError(t, err)
	require.Len(t, observabilityMetric, 1)
	assert.Equal(t, "/route/{id}", observabilityMetric[0].Tags()["path"])
}

// TestTelemetryMiddlewareWithRouteTemplate checks that a handler wrapped with
// WithRouteTemplate (used where the registration site is not an http.ServeMux,
// e.g. the trace agent debug server's AddRoute) reports the route template in
// the path tag.
func TestTelemetryMiddlewareWithRouteTemplate(t *testing.T) {
	telemetry := fxutil.Test[telemetry.Mock](t, mocktelemetry.Module())
	tm := newTelemetryMiddlewareFactory(telemetry, clock.NewMock(), NoopAuthTagGetter)

	// The telemetry middleware sits above a handler wrapped with
	// WithRouteTemplate, itself registered on the mux.
	mux := http.NewServeMux()
	mux.Handle("GET /config", tm.Middleware("test")(WithRouteTemplate("/config", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))))
	server := httptest.NewServer(mux)
	defer server.Close()

	resp, err := server.Client().Get(server.URL + "/config")
	require.NoError(t, err)
	resp.Body.Close()

	observabilityMetric, err := telemetry.GetHistogramMetric(MetricSubsystem, MetricName)
	require.NoError(t, err)
	require.Len(t, observabilityMetric, 1)
	assert.Equal(t, "/config", observabilityMetric[0].Tags()["path"])
}

// TestTelemetryMiddlewareSourceTag checks that the source tag is set from the source query
// parameter only for known sources, so a client cannot create arbitrary tag values.
func TestTelemetryMiddlewareSourceTag(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		want  string
	}{
		{name: "known source", query: "?source=" + guisource.TrayIcon, want: guisource.TrayIcon},
		{name: "missing source", query: "", want: ""},
		{name: "unknown source", query: "?source=something-else", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			telemetry := fxutil.Test[telemetry.Mock](t, mocktelemetry.Module())
			tm := newTelemetryMiddlewareFactory(telemetry, clock.NewMock(), NoopAuthTagGetter)

			mux := http.NewServeMux()
			WrapWithRouteTemplate(mux, http.MethodGet, "/gui/intent", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			server := httptest.NewServer(tm.Middleware("test")(mux))
			defer server.Close()

			resp, err := server.Client().Get(server.URL + "/gui/intent" + tc.query)
			require.NoError(t, err)
			resp.Body.Close()

			observabilityMetric, err := telemetry.GetHistogramMetric(MetricSubsystem, MetricName)
			require.NoError(t, err)
			require.Len(t, observabilityMetric, 1)
			assert.Equal(t, tc.want, observabilityMetric[0].Tags()["source"])
		})
	}
}
