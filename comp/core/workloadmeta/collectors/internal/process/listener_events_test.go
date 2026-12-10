// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && systemprobechecks

package process

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/discovery/model"
	"github.com/DataDog/datadog-agent/pkg/process/procutil"
)

func testListenerReporter(url string) *listenerReporter {
	return &listenerReporter{
		queue:    make(chan listenerEvent, listenerQueueSize),
		client:   &http.Client{Timeout: 5 * time.Second},
		url:      url,
		hostname: "host1",
		bootID:   "boot1",
	}
}

func TestListenerReporterReportsNewServicePorts(t *testing.T) {
	r := testListenerReporter("http://unused")
	procs := map[int32]*procutil.Process{
		10: {Pid: 10, Cmdline: []string{"python3", "-m", "http.server"}, Exe: "/usr/bin/python3",
			Stats: &procutil.Stats{CreateTime: 1000}},
		20: {Pid: 20, Cmdline: []string{"sleep", "100"}, Stats: &procutil.Stats{CreateTime: 2000}},
	}
	pidsToService := map[int32]*model.Service{
		10: {PID: 10, TCPPorts: []uint16{8080, 8443}},
		20: nil, // no service data
	}
	r.report([]int32{10, 20}, pidsToService, procs, time.UnixMilli(5000))

	require.Len(t, r.queue, 2)
	first, second := <-r.queue, <-r.queue
	assert.Equal(t, uint16(8080), first.Port)
	assert.Equal(t, uint16(8443), second.Port)
	assert.Equal(t, "process_listener", first.Kind)
	assert.Equal(t, "agent_discovery", first.Source)
	assert.Equal(t, int32(10), first.PID)
	assert.Equal(t, "python3 -m http.server", first.CommandLine)
	assert.Equal(t, "/usr/bin/python3", first.Exe)
	assert.Equal(t, int64(1000), first.StartTimeMs)
	assert.Equal(t, int64(5000), first.ObservedAtMs)
	assert.NotEqual(t, first.EventID, second.EventID)
	assert.Equal(t, first.EventID, listenerEventID("boot1", 10, 1000, 8080), "IDs are stable")
}

func TestListenerReporterNilIsNoop(t *testing.T) {
	var r *listenerReporter
	r.report([]int32{1}, map[int32]*model.Service{1: {PID: 1, TCPPorts: []uint16{80}}}, nil, time.Now())
	r.run(context.Background()) // returns immediately
}

func TestListenerReporterDeliversEnvelopeWithRetry(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		assert.Equal(t, listenerRequestType, req.Header.Get("DD-Telemetry-Request-Type"))
		b, _ := io.ReadAll(req.Body)
		var m map[string]any
		assert.NoError(t, json.Unmarshal(b, &m))
		bodies = append(bodies, m)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	r := testListenerReporter(srv.URL)
	r.deliver(context.Background(), listenerEvent{Kind: "process_listener", Port: 8080, Hostname: "host1", ObservedAtMs: 5000})

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 2, calls, "one 503, then success")
	require.Len(t, bodies, 1)
	assert.Equal(t, listenerRequestType, bodies[0]["request_type"])
	assert.Equal(t, map[string]any{"hostname": "host1"}, bodies[0]["host"])
	payload := bodies[0]["payload"].(map[string]any)
	assert.Equal(t, float64(8080), payload["port"])
}
