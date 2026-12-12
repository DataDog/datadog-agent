// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package trainium

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/trainium/datastore"
	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
)

// fakeNeuronModule serves the system-probe API on a unix socket: the readiness
// endpoint, and the neuron module's /processes with handler.
func fakeNeuronModule(t *testing.T, handler http.HandlerFunc) *sysprobeProcesses {
	// A short path: unix socket paths are limited to 108 bytes.
	dir, err := os.MkdirTemp("", "neuron")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "sp.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/stats", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) })
	mux.HandleFunc("/neuron/processes", handler)
	server := httptest.NewUnstartedServer(mux)
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	return &sysprobeProcesses{client: sysprobeclient.GetCheckClient(
		sysprobeclient.WithSocketPath(socket),
		sysprobeclient.WithCheckTimeout(5*time.Second),
		sysprobeclient.WithStartupCheckTimeout(5*time.Second),
	)}
}

func TestSysprobeProcessesWireFormat(t *testing.T) {
	var got map[string]any
	source := fakeNeuronModule(t, func(w http.ResponseWriter, req *http.Request) {
		assert.Equal(t, http.MethodPost, req.Method)
		assert.NoError(t, json.NewDecoder(req.Body).Decode(&got))
		_, _ = w.Write([]byte(`{"devices":[{"index":3,"processes":[{"pid":42,"start_time":7,"busy_ps":[1,2],"device_memory":1024}]}]}`))
	})
	byDevice, err := source.processes([]datastore.Device{{Index: 3, Cores: 2}}, 15*time.Second)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"devices": []any{map[string]any{"index": 3.0, "cores": 2.0}}, "interval_seconds": 15.0}, got)
	assert.Equal(t, map[int][]datastore.Process{3: {{PID: 42, StartTime: 7, BusyPS: []uint64{1, 2}, DeviceMemory: 1024}}}, byDevice)
}

func TestSysprobeProcessesStatusCodes(t *testing.T) {
	for status, kind := range map[int]string{
		http.StatusNotFound:            "module_not_loaded",
		http.StatusNotImplemented:      "no_devices",
		http.StatusTooManyRequests:     "busy",
		http.StatusInternalServerError: "other",
	} {
		source := fakeNeuronModule(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		_, err := source.processes([]datastore.Device{{Index: 0, Cores: 8}}, 15*time.Second)
		var statusErr *sysprobeclient.StatusCodeError
		require.True(t, errors.As(err, &statusErr), "status %d", status)
		assert.Equal(t, status, statusErr.StatusCode)
		c := &Check{loggedProcessErrors: map[string]bool{}}
		c.logProcessesError(err)
		assert.Equal(t, map[string]bool{kind: true}, c.loggedProcessErrors, "status %d", status)
	}
}
