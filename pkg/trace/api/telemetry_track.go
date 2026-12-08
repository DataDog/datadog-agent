// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/DataDog/datadog-agent/pkg/trace/config"
)

// maxTrackForwardQueue bounds the number of telemetry payloads waiting to be
// sent to Event Platform tracks. Payloads beyond it are dropped and counted.
const maxTrackForwardQueue = 100

// maxTrackEventBytes bounds a single forwarded event.
const maxTrackEventBytes = 1 << 20

// trackEvent is one telemetry payload, rewritten as a standalone event, bound
// for an Event Platform track.
type trackEvent struct {
	track string
	body  []byte
}

// trackForRequest returns the Event Platform track configured for a telemetry
// request, if any. The request type comes from the request header, falling
// back to the envelope's request_type.
func (f *TelemetryForwarder) trackForRequest(req *http.Request, envelope *telemetryRequest) (string, bool) {
	forwarding := f.trackForwarding()
	if len(forwarding.RequestTypes) == 0 {
		return "", false
	}
	requestType := req.Header.Get(telemetryRequestTypeHeader)
	if requestType == "" {
		requestType = envelope.RequestType
	}
	track, ok := forwarding.RequestTypes[requestType]
	return track, ok && track != ""
}

func (f *TelemetryForwarder) trackForwarding() config.TelemetryTrackForwarding {
	if f.conf == nil || f.conf.TelemetryConfig == nil {
		return config.TelemetryTrackForwarding{}
	}
	return f.conf.TelemetryConfig.TrackForwarding
}

// enqueueTrackEvent turns a telemetry request into a track event and queues it
// for sending. It never blocks the proxy handler and never affects the normal
// telemetry forward.
func (f *TelemetryForwarder) enqueueTrackEvent(req *http.Request, body []byte) {
	if len(f.trackForwarding().RequestTypes) == 0 {
		return
	}
	var envelope telemetryRequest
	if err := json.Unmarshal(body, &envelope); err != nil {
		return
	}
	track, ok := f.trackForRequest(req, &envelope)
	if !ok {
		return
	}
	event, err := f.buildTrackEvent(&envelope)
	if err != nil {
		f.logger.Error("telemetry proxy: cannot build event for track %s: %v", track, err)
		f.countTrackForward(track, "invalid")
		return
	}
	if len(event) > maxTrackEventBytes {
		f.countTrackForward(track, "too_large")
		return
	}
	select {
	case f.trackEventChan <- trackEvent{track: track, body: event}:
	default:
		f.countTrackForward(track, "queue_full")
	}
}

// buildTrackEvent unwraps the telemetry envelope's payload into a standalone
// event. It adds the envelope's hostname and runtime ID and the configured
// extra fields when the payload does not already carry them, and scrubs
// secrets from command_line.
func (f *TelemetryForwarder) buildTrackEvent(envelope *telemetryRequest) ([]byte, error) {
	event, err := decodeJSONObject(envelope.Payload)
	if err != nil {
		return nil, fmt.Errorf("payload: %w", err)
	}
	if event == nil {
		return nil, errors.New("payload is empty")
	}

	setIfAbsent := func(key, value string) {
		if _, exists := event[key]; exists || value == "" {
			return
		}
		raw, _ := json.Marshal(value) // marshaling a string cannot fail
		event[key] = raw
	}

	if len(envelope.Host) > 0 {
		var host struct {
			Hostname string `json:"hostname"`
		}
		if err := json.Unmarshal(envelope.Host, &host); err == nil {
			setIfAbsent("hostname", host.Hostname)
		}
	}
	setIfAbsent("runtime_id", envelope.RuntimeID)
	for key, value := range f.trackForwarding().ExtraFields {
		setIfAbsent(key, value)
	}

	if raw, ok := event["command_line"]; ok {
		var cmdLine string
		if err := json.Unmarshal(raw, &cmdLine); err == nil {
			if scrubbed := f.scrubCommandLine(cmdLine); scrubbed != cmdLine {
				event["command_line"], _ = json.Marshal(scrubbed)
			}
		}
	}
	return json.Marshal(event)
}

// runTrackForwarder sends queued track events until done is closed, then
// drains what is already queued.
func (f *TelemetryForwarder) runTrackForwarder() {
	defer f.inflightWaiter.Done()
	for {
		select {
		case e := <-f.trackEventChan:
			f.sendTrackEvent(e)
		case <-f.done:
			for {
				select {
				case e := <-f.trackEventChan:
					f.sendTrackEvent(e)
				default:
					return
				}
			}
		}
	}
}

// sendTrackEvent posts one event. With a URL override it is sent once, with
// the main endpoint's API key; otherwise it goes to
// https://<host>/api/v2/<track> on every telemetry endpoint.
func (f *TelemetryForwarder) sendTrackEvent(e trackEvent) {
	if override := f.trackForwarding().URL; override != "" {
		apiKey := ""
		if len(f.endpoints) > 0 {
			apiKey = f.endpoints[0].APIKey
		}
		f.postTrackEvent(e, override, apiKey)
		return
	}
	for _, endpoint := range f.endpoints {
		target := url.URL{Scheme: "https", Host: endpoint.Host, Path: "/api/v2/" + e.track}
		f.postTrackEvent(e, target.String(), endpoint.APIKey)
	}
}

func (f *TelemetryForwarder) postTrackEvent(e trackEvent, target, apiKey string) {
	defer func(now time.Time) {
		_ = f.statsd.Timing("datadog.trace_agent.telemetry_proxy.track_forward.roundtrip_ms",
			time.Since(now), []string{"track:" + e.track}, 1)
	}(time.Now())

	req, err := http.NewRequestWithContext(f.cancelCtx, http.MethodPost, target, bytes.NewReader(e.body))
	if err != nil {
		f.logger.Error("telemetry proxy: bad track forwarding URL: %v", err)
		f.countTrackForward(e.track, "error")
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("DD-EVP-ORIGIN", "trace-agent")
	if apiKey != "" {
		req.Header.Set("DD-API-KEY", apiKey)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		f.logger.Error("telemetry proxy: track forwarding to %s failed: %v", e.track, err)
		f.countTrackForward(e.track, "error")
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		f.logger.Error("telemetry proxy: track %s responded %d", e.track, resp.StatusCode)
		f.countTrackForward(e.track, "rejected")
		return
	}
	f.countTrackForward(e.track, "ok")
}

func (f *TelemetryForwarder) countTrackForward(track, status string) {
	_ = f.statsd.Count("datadog.trace_agent.telemetry_proxy.track_forward", 1,
		[]string{"track:" + track, "status:" + status}, 1)
}
