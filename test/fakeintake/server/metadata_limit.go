// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"

	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	"github.com/DataDog/datadog-agent/test/fakeintake/api"
)

// metadataLimits holds the metadata limits configured per endpoint, and their stats.
type metadataLimits struct {
	mu         sync.Mutex
	byEndpoint map[string]*endpointLimit
	// afterDecode, when set, runs in check once the payload is decoded, outside the lock. Tests
	// use it to set a limit while a payload is being checked.
	afterDecode func()
}

type endpointLimit struct {
	limit api.MetadataLimit
	stats api.MetadataLimitStats
}

func newMetadataLimits() *metadataLimits {
	return &metadataLimits{byEndpoint: map[string]*endpointLimit{}}
}

// set configures the limit of an endpoint and resets its stats. A limit with neither an
// uncompressed limit nor a header removes the limit of the endpoint.
func (m *metadataLimits) set(l api.MetadataLimit) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l.Uncompressed <= 0 && l.Header == "" {
		delete(m.byEndpoint, l.Endpoint)
		return
	}
	m.byEndpoint[l.Endpoint] = &endpointLimit{limit: l, stats: api.MetadataLimitStats{Endpoint: l.Endpoint}}
}

func (m *metadataLimits) get(endpoint string) (api.MetadataLimitStats, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.byEndpoint[endpoint]
	if !ok {
		return api.MetadataLimitStats{}, false
	}
	return e.stats, true
}

// check applies the limit of an endpoint, if any, to a payload received on it. It returns the
// header value to advertise, empty when the endpoint has no limit, and whether the payload is
// rejected. The payload is decoded outside the lock, so that a large payload doesn't hold up the
// other endpoints.
func (m *metadataLimits) check(endpoint string, payload []byte, encoding string) (header string, rejected bool, err error) {
	m.mu.Lock()
	entry, ok := m.byEndpoint[endpoint]
	var limit api.MetadataLimit
	if ok {
		limit = entry.limit
	}
	m.mu.Unlock()
	if !ok {
		return "", false, nil
	}
	header = limit.HeaderValue()
	size, err := aggregator.InflatedSize(payload, encoding)
	if err != nil {
		return header, false, fmt.Errorf("cannot decompress the %s payload: %w", encoding, err)
	}
	if m.afterDecode != nil {
		m.afterDecode()
	}
	over := (limit.Uncompressed > 0 && size > limit.Uncompressed) ||
		(limit.Compressed > 0 && len(payload) > limit.Compressed)
	rejected = over && limit.Mode == api.MetadataLimitModeEnforce

	m.mu.Lock()
	defer m.mu.Unlock()
	// The stats count against the limit the payload was checked with: a limit set meanwhile, even
	// with the same values, starts with fresh stats.
	if m.byEndpoint[endpoint] == entry {
		s := &entry.stats
		s.MaxUncompressed = max(s.MaxUncompressed, size)
		s.MaxCompressed = max(s.MaxCompressed, len(payload))
		switch {
		case rejected:
			s.OverLimit++
			s.Rejected++
		case over:
			s.OverLimit++
			s.Accepted++
		default:
			s.Accepted++
		}
	}
	return header, rejected, nil
}

// handleConfigureMetadataLimit configures the metadata limit of an endpoint.
func (fi *Server) handleConfigureMetadataLimit(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		writeHTTPResponse(w, buildErrorResponse(fmt.Errorf("invalid request method %s", req.Method)))
		return
	}
	var limit api.MetadataLimit
	if err := json.NewDecoder(req.Body).Decode(&limit); err != nil {
		writeHTTPResponse(w, buildErrorResponse(err))
		return
	}
	if limit.Endpoint == "" {
		writeHTTPResponse(w, buildErrorResponse(errors.New("missing endpoint")))
		return
	}
	log.Printf("Configuring metadata limit %q on endpoint %s", limit.HeaderValue(), limit.Endpoint)
	fi.metadataLimits.set(limit)
	writeHTTPResponse(w, httpResponse{statusCode: http.StatusOK})
}

// handleGetMetadataLimitStats returns the stats of the metadata limit of an endpoint.
func (fi *Server) handleGetMetadataLimitStats(w http.ResponseWriter, req *http.Request) {
	endpoint := req.URL.Query().Get("endpoint")
	stats, ok := fi.metadataLimits.get(endpoint)
	if !ok {
		writeHTTPResponse(w, httpResponse{statusCode: http.StatusNotFound})
		return
	}
	writeHTTPResponse(w, updateResponseFromData(httpResponse{
		statusCode:  http.StatusOK,
		contentType: "application/json",
		data:        stats,
	}))
}

// withHeader returns a copy of a response with a header added, replacing any header of the same
// name whatever its case.
func withHeader(r httpResponse, name, value string) httpResponse {
	headers := make(map[string]string, len(r.headers)+1)
	for k, v := range r.headers {
		headers[http.CanonicalHeaderKey(k)] = v
	}
	headers[http.CanonicalHeaderKey(name)] = value
	r.headers = headers
	return r
}
