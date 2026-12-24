// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package openmetrics contains the scrape path shared by the CSI and Cluster Agent checks.
package openmetrics

import (
	"fmt"
	"io"
	"net/http"

	"github.com/DataDog/datadog-agent/pkg/util/prometheus"
)

// BodyError reports a read or parse failure after a successful HTTP response.
type BodyError struct {
	err error
}

func (e *BodyError) Error() string { return e.err.Error() }
func (e *BodyError) Unwrap() error { return e.err }

// Scrape fetches and parses a Prometheus text endpoint.
// A positive maxBytes limits the size of the response read by the parser.
func Scrape(client *http.Client, req *http.Request, maxBytes int64) ([]prometheus.MetricFamily, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %d from %s", resp.StatusCode, req.URL)
	}

	var body io.Reader = resp.Body
	if maxBytes > 0 {
		body = http.MaxBytesReader(nil, resp.Body, maxBytes)
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return nil, &BodyError{fmt.Errorf("read response body: %w", err)}
	}

	families, err := prometheus.ParseMetrics(data)
	if err != nil {
		return nil, &BodyError{fmt.Errorf("parse prometheus metrics: %w", err)}
	}
	return families, nil
}
