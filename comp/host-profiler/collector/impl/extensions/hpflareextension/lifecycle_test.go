// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package hpflareextension

import (
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/config/confighttp"
	"go.opentelemetry.io/collector/config/confignet"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/collector/extension/extensioncapabilities"
	"go.uber.org/zap"

	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
)

func newTestExtension(t *testing.T, endpoint string) *DDExtension {
	t.Helper()
	cfg := &Config{HTTPConfig: &confighttp.ServerConfig{
		NetAddr: confignet.AddrConfig{Endpoint: endpoint, Transport: confignet.TransportTypeTCP},
	}}
	ext, err := NewExtension(cfg, ipcmock.New(t), component.TelemetrySettings{Logger: zap.NewNop()})
	require.NoError(t, err)
	return ext
}

// freeEndpoint returns a local endpoint that no listener uses.
func freeEndpoint(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	endpoint := l.Addr().String()
	require.NoError(t, l.Close())
	return endpoint
}

// TestExtensionDoesNotHoldPortBeforeStart checks that an extension that the
// collector creates and shuts down without start releases its endpoint.
func TestExtensionDoesNotHoldPortBeforeStart(t *testing.T) {
	endpoint := freeEndpoint(t)

	ext := newTestExtension(t, endpoint)
	require.NoError(t, ext.Shutdown(t.Context()))

	l, err := net.Listen("tcp", endpoint)
	require.NoError(t, err, "the endpoint must be free after shutdown without start")
	require.NoError(t, l.Close())
}

// TestExtensionStartReturnsListenError checks that Start reports a busy endpoint to the collector.
func TestExtensionStartReturnsListenError(t *testing.T) {
	busy, err := net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = busy.Close() })

	ext := newTestExtension(t, busy.Addr().String())
	require.Error(t, ext.Start(t.Context(), componenttest.NewNopHost()))
	require.NoError(t, ext.Shutdown(t.Context()))
}

// TestExtensionStartShutdownReleasesPort checks that the endpoint is free again after shutdown.
// Shutdown right after Start can run before the serve goroutine, so repeat the cycle on one endpoint.
func TestExtensionStartShutdownReleasesPort(t *testing.T) {
	endpoint := freeEndpoint(t)

	for range 20 {
		ext := newTestExtension(t, endpoint)
		require.NoError(t, ext.Start(t.Context(), componenttest.NewNopHost()))
		require.NoError(t, ext.Shutdown(t.Context()))
	}

	l, err := net.Listen("tcp", endpoint)
	require.NoError(t, err)
	require.NoError(t, l.Close())
}

// TestExtensionConfigConcurrentAccess lets the race detector check the config field.
func TestExtensionConfigConcurrentAccess(t *testing.T) {
	ext := newTestExtension(t, "localhost:0")
	snapshot := extensioncapabilities.NewConfigSnapshot(confmap.NewFromStringMap(map[string]any{"a": "b"}), nil)

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			assert.NoError(t, ext.NotifyConfigSnapshot(t.Context(), snapshot))
		}
	})
	wg.Go(func() {
		for range 100 {
			rr := httptest.NewRecorder()
			ext.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
			assert.Equal(t, http.StatusOK, rr.Code)
		}
	})
	wg.Wait()
}
