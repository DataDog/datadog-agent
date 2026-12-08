// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/trace/config"
)

type recordedTrackRequest struct {
	path   string
	apiKey string
	body   map[string]any
}

type trackRecorder struct {
	mu       sync.Mutex
	requests []recordedTrackRequest
}

func (r *trackRecorder) server(t *testing.T) *httptest.Server {
	return assertingServer(t, func(req *http.Request, body []byte) error {
		rec := recordedTrackRequest{path: req.URL.Path, apiKey: req.Header.Get("DD-API-KEY")}
		// The normal telemetry forward carries the client's body verbatim (it
		// may be deliberately malformed); only track events must be JSON.
		isTrackEvent := req.URL.Path != "/api/v2/apmtelemetry" &&
			(strings.HasPrefix(req.URL.Path, "/api/v2/") || strings.HasPrefix(req.URL.Path, "/override"))
		if isTrackEvent {
			if err := json.Unmarshal(body, &rec.body); err != nil {
				return err
			}
		}
		r.mu.Lock()
		r.requests = append(r.requests, rec)
		r.mu.Unlock()
		return nil
	})
}

func (r *trackRecorder) byPathPrefix(prefix string) []recordedTrackRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []recordedTrackRequest
	for _, req := range r.requests {
		if strings.HasPrefix(req.path, prefix) {
			out = append(out, req)
		}
	}
	return out
}

const listenerEnvelope = `{
  "api_version": "v2",
  "request_type": "process-listener",
  "runtime_id": "rid-1",
  "host": {"hostname": "vm1"},
  "payload": {
    "kind": "process_listener",
    "pid": 42,
    "port": 8080,
    "command_line": "myapp --password=hunter2 --port 8080",
    "project": "from-payload"
  }
}`

func sendTelemetry(t *testing.T, recv *HTTPReceiver, requestType, body string) {
	req, err := http.NewRequest(http.MethodPost, "/telemetry/proxy/api/v2/apmtelemetry", strings.NewReader(body))
	require.NoError(t, err)
	if requestType != "" {
		req.Header.Set(telemetryRequestTypeHeader, requestType)
	}
	rec := httptest.NewRecorder()
	recv.buildMux().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, recordedStatusCode(rec))
}

// newTrackTestReceiver starts a receiver whose telemetry forwarder the test
// must Stop (Stop drains queued track events before the test asserts).
func newTrackTestReceiver(srvURL string, forwarding config.TelemetryTrackForwarding) *HTTPReceiver {
	cfg := getTestConfig(srvURL)
	cfg.TelemetryConfig.TrackForwarding = forwarding
	recv := newTestReceiverFromConfig(cfg)
	recv.telemetryForwarder.start()
	return recv
}

func TestTrackForwardingToTrackPath(t *testing.T) {
	var rec trackRecorder
	srv := rec.server(t)
	defer srv.Close()

	recv := newTrackTestReceiver(srv.URL, config.TelemetryTrackForwarding{
		RequestTypes: map[string]string{"process-listener": "mytrack"},
		ExtraFields:  map[string]string{"project": "from-config", "run": "r1"},
	})
	sendTelemetry(t, recv, "process-listener", listenerEnvelope)
	recv.telemetryForwarder.Stop()

	assert.Len(t, rec.byPathPrefix("/api/v2/apmtelemetry"), 1, "normal telemetry forward is unchanged")

	track := rec.byPathPrefix("/api/v2/mytrack")
	require.Len(t, track, 1)
	assert.Equal(t, "test_apikey", track[0].apiKey)
	event := track[0].body
	assert.Equal(t, "process_listener", event["kind"])
	assert.Equal(t, float64(8080), event["port"])
	assert.Equal(t, "vm1", event["hostname"], "hostname comes from the envelope")
	assert.Equal(t, "rid-1", event["runtime_id"])
	assert.Equal(t, "from-payload", event["project"], "extra fields never overwrite payload fields")
	assert.Equal(t, "r1", event["run"])
	assert.NotContains(t, event["command_line"], "hunter2")
	assert.Contains(t, event["command_line"], "myapp")
}

func TestTrackForwardingURLOverride(t *testing.T) {
	var rec trackRecorder
	srv := rec.server(t)
	defer srv.Close()

	recv := newTrackTestReceiver(srv.URL, config.TelemetryTrackForwarding{
		RequestTypes: map[string]string{"process-listener": "mytrack"},
		URL:          srv.URL + "/override/path",
	})
	sendTelemetry(t, recv, "process-listener", listenerEnvelope)
	recv.telemetryForwarder.Stop()

	assert.Empty(t, rec.byPathPrefix("/api/v2/mytrack"))
	overridden := rec.byPathPrefix("/override/path")
	require.Len(t, overridden, 1)
	assert.Equal(t, "test_apikey", overridden[0].apiKey)
	assert.Equal(t, "vm1", overridden[0].body["hostname"])
}

func TestTrackForwardingUsesEnvelopeRequestType(t *testing.T) {
	var rec trackRecorder
	srv := rec.server(t)
	defer srv.Close()

	recv := newTrackTestReceiver(srv.URL, config.TelemetryTrackForwarding{
		RequestTypes: map[string]string{"process-listener": "mytrack"},
	})
	sendTelemetry(t, recv, "", listenerEnvelope)
	recv.telemetryForwarder.Stop()

	assert.Len(t, rec.byPathPrefix("/api/v2/mytrack"), 1)
}

func TestTrackForwardingSkipped(t *testing.T) {
	tests := []struct {
		name        string
		forwarding  config.TelemetryTrackForwarding
		requestType string
		body        string
	}{
		{
			name:        "not configured",
			requestType: "process-listener",
			body:        listenerEnvelope,
		},
		{
			name:        "unmapped request type",
			forwarding:  config.TelemetryTrackForwarding{RequestTypes: map[string]string{"process-listener": "mytrack"}},
			requestType: "app-started",
			body:        strings.Replace(listenerEnvelope, "process-listener", "app-started", 1),
		},
		{
			name:        "malformed body",
			forwarding:  config.TelemetryTrackForwarding{RequestTypes: map[string]string{"process-listener": "mytrack"}},
			requestType: "process-listener",
			body:        "not json",
		},
		{
			name:        "missing payload",
			forwarding:  config.TelemetryTrackForwarding{RequestTypes: map[string]string{"process-listener": "mytrack"}},
			requestType: "process-listener",
			body:        `{"request_type":"process-listener"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var rec trackRecorder
			srv := rec.server(t)
			defer srv.Close()

			recv := newTrackTestReceiver(srv.URL, tt.forwarding)
			sendTelemetry(t, recv, tt.requestType, tt.body)
			recv.telemetryForwarder.Stop()

			assert.Len(t, rec.byPathPrefix("/api/v2/apmtelemetry"), 1, "normal telemetry forward is unchanged")
			assert.Empty(t, rec.byPathPrefix("/api/v2/mytrack"))
		})
	}
}
