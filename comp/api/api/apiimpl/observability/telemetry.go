// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observability

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/benbjohnson/clock"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
)

const (
	// MetricSubsystem is the subsystem for the metric
	MetricSubsystem = "api_server"
	// MetricName is the name of the metric
	MetricName = "request_duration_seconds"
	metricHelp = "Request duration distribution by server, method, path, status, auth, and source (in seconds)."
)

type telemetryMiddlewareFactory struct {
	requestDuration telemetry.Histogram
	clock           clock.Clock
	authTagGetter   func(r *http.Request) string
}

// TelemetryMiddlewareFactory creates a telemetry middleware tagged with a given server name
type TelemetryMiddlewareFactory interface {
	Middleware(serverName string) func(http.Handler) http.Handler
}

func (th *telemetryMiddlewareFactory) Middleware(serverName string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var statusCode int
			// next is an argument of the MiddlewareFunc, it is defined outside the HandlerFunc so it is shared between calls,
			// and so it must not be updated otherwise every call of the HandlerFunc will add a new layer of middlewares
			// (and the HandlerFunc is called multiple times)
			next := extractStatusCodeHandler(&statusCode)(next)

			var duration time.Duration
			next = timeHandler(th.clock, &duration)(next)

			// Plant a route capture in the context so that WrapWithRouteTemplate (called at
			// handler registration) can fill it with the matched route template. This avoids
			// high-cardinality metric tags from path variables such as /status/section/{component}.
			r, capture := withRouteCapture(r)
			next.ServeHTTP(w, r)

			path := capture.template
			if path == "" && r.Pattern != "" {
				// No route template was planted by a WrapWithRouteTemplate/WithRouteTemplate
				// wrapper; fall back to the pattern matched by the stdlib ServeMux when the
				// telemetry middleware is registered per-route inside it (e.g. the trace agent
				// debug server and the system-probe API). It is empty when the middleware
				// wraps the mux from the outside.
				path = stripMethodFromPattern(r.Pattern)
			}
			if path == "" {
				path = "unknown"
			}

			durationSeconds := duration.Seconds()

			auth := th.authTagGetter(r)

			th.requestDuration.Observe(durationSeconds, serverName, strconv.Itoa(statusCode), boundedMethod(r.Method), path, auth, sourceTag(r))
		})
	}
}

// boundedMethod keeps the histogram's method label finite even for requests
// rejected before routing. It does not modify the method seen by the handler.
func boundedMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions, http.MethodTrace, http.MethodConnect:
		return method
	default:
		return "other"
	}
}

// stripMethodFromPattern removes the leading HTTP method qualifier of a
// ServeMux pattern ("GET /config" -> "/config") so the path tag stays
// consistent with the templates planted by WrapWithRouteTemplate. Patterns
// without a method qualifier start with a path or host and are returned as-is.
func stripMethodFromPattern(pattern string) string {
	if pattern == "" || pattern[0] == '/' {
		// No method qualifier: the pattern is a path (or empty).
		return pattern
	}
	if _, rest, ok := strings.Cut(pattern, " "); ok {
		return rest
	}
	return pattern
}

func newTelemetryMiddlewareFactory(telemetry telemetry.Component, clock clock.Clock, authTagGetter func(r *http.Request) string) TelemetryMiddlewareFactory {
	tags := []string{"servername", "status_code", "method", "path", "auth", "source"}
	var buckets []float64 // use default buckets
	requestDuration := telemetry.NewHistogram(MetricSubsystem, MetricName, tags, metricHelp, buckets)

	return &telemetryMiddlewareFactory{
		requestDuration,
		clock,
		authTagGetter,
	}
}

// NewTelemetryMiddlewareFactory creates a new TelemetryMiddlewareFactory
//
// This function must be called only once for a given telemetry Component,
// as it creates a new metric, and Prometheus panics if the same metric is registered twice.
func NewTelemetryMiddlewareFactory(telemetry telemetry.Component, authTagGetter func(r *http.Request) string) TelemetryMiddlewareFactory {
	return newTelemetryMiddlewareFactory(telemetry, clock.New(), authTagGetter)
}
