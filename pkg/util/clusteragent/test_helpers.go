// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package clusteragent

import "net/http"

// NewDCAClientWithTransport returns a Cluster Agent client, not the global one, that reaches the Cluster Agent with the
// given transport
func NewDCAClientWithTransport(transport http.RoundTripper) (*DCAClient, error) {
	c := newDCAClient(transport)
	if err := c.initRetry.TriggerRetry(); err != nil {
		return nil, err
	}
	return c, nil
}
