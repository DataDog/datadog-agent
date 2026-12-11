// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package procmgr

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProcessParsesDescribeJSON(t *testing.T) {
	var process Process
	require.NoError(t, json.Unmarshal([]byte(`{"name":"datadog-agent-ddot","uuid":"u-1","state":"Running","pid":4242,"auto_start":true}`), &process))
	assert.Equal(t, Process{Name: "datadog-agent-ddot", State: "Running", PID: 4242}, process)
}

func TestRunningWindow(t *testing.T) {
	type observation struct {
		at      time.Duration
		process Process
		err     error
		stable  bool
	}
	running := func(pid int) Process { return Process{State: "Running", PID: pid} }
	for name, observations := range map[string][]observation{
		"stable once the same PID has run for the window": {
			{at: 0, process: running(10)},
			{at: 19 * time.Second, process: running(10)},
			{at: 20 * time.Second, process: running(10), stable: true},
		},
		"PID change restarts the window": {
			{at: 0, process: running(10)},
			{at: 15 * time.Second, process: running(11)},
			{at: 30 * time.Second, process: running(11)},
			{at: 35 * time.Second, process: running(11), stable: true},
		},
		"leaving Running restarts the window": {
			{at: 0, process: running(10)},
			{at: 10 * time.Second, process: Process{State: "Stopped"}},
			{at: 25 * time.Second, process: running(10)},
			{at: 45 * time.Second, process: running(10), stable: true},
		},
		"Running without a PID restarts the window": {
			{at: 0, process: running(10)},
			{at: 10 * time.Second, process: Process{State: "Running"}},
			{at: 25 * time.Second, process: running(10)},
			{at: 45 * time.Second, process: running(10), stable: true},
		},
		"describe error restarts the window": {
			{at: 0, process: running(10)},
			{at: 10 * time.Second, err: errors.New("describe failed")},
			{at: 25 * time.Second, process: running(10)},
			{at: 45 * time.Second, process: running(10), stable: true},
		},
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			window := runningWindow{name: "p", length: 20 * time.Second}
			for _, o := range observations {
				err := window.observe(start.Add(o.at), o.process, o.err)
				assert.Equal(t, o.stable, err == nil, "at %s: %v", o.at, err)
			}
		})
	}
}

func TestCheckNotRunning(t *testing.T) {
	assert.Error(t, checkNotRunning("p", Process{State: "Running", PID: 1}, nil))
	assert.Error(t, checkNotRunning("p", Process{State: "Starting"}, nil))
	assert.NoError(t, checkNotRunning("p", Process{State: "Stopped"}, nil))
	assert.NoError(t, checkNotRunning("p", Process{State: "Skipped"}, nil))
	assert.NoError(t, checkNotRunning("p", Process{}, errors.New("process not registered")))
}
