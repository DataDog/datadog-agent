// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package clusteragent

import (
	"crypto/tls"
	"net/http"
	"testing"
)

// SetTransport makes the Cluster Agent client created until the end of the test reach the Cluster Agent with the given
// transport, rather than the one built from the configuration. It resets the global client before and after the test,
// so the client the test gets is built with the transport.
func SetTransport(t testing.TB, transport http.RoundTripper) {
	previous := newTransport
	newTransport = func(*tls.Config) http.RoundTripper { return transport }
	resetGlobalClusterAgentClient()
	t.Cleanup(func() {
		newTransport = previous
		resetGlobalClusterAgentClient()
	})
}
