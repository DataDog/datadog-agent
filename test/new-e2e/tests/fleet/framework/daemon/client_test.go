// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package daemon

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
)

type fakeHost struct {
	installerPIDs []string
	pidReads      int
	commands      []string
}

func (h *fakeHost) Execute(command string, _ ...client.ExecuteOption) (string, error) {
	switch {
	case strings.Contains(command, "MainPID datadog-agent-installer-exp.service"):
		return "0\n", nil
	case strings.Contains(command, "MainPID datadog-agent-installer.service"):
		pid := h.installerPIDs[min(h.pidReads, len(h.installerPIDs)-1)]
		h.pidReads++
		return pid + "\n", nil
	}
	h.commands = append(h.commands, command)
	return "", nil
}

func TestRestartWait(t *testing.T) {
	for _, tc := range []struct {
		name          string
		opts          []Option
		installerPIDs []string
		wantErr       bool
	}{
		{name: "no wait unless asked", installerPIDs: []string{"100"}},
		{name: "new PID", opts: []Option{WithRestartWait()}, installerPIDs: []string{"100", "200"}},
		{name: "PID reused after stop", opts: []Option{WithRestartWait()}, installerPIDs: []string{"100", "0", "100"}},
		{name: "never restarted", opts: []Option{WithRestartWait()}, installerPIDs: []string{"100"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				host := &fakeHost{installerPIDs: tc.installerPIDs}
				c := &Client{t: func() *testing.T { return t }, host: host, osFamily: e2eos.LinuxFamily}
				err := c.StopExperiment("datadog-agent", tc.opts...)
				if tc.wantErr {
					require.ErrorContains(t, err, "error waiting for daemon to restart")
					return
				}
				require.NoError(t, err)
				require.Contains(t, host.commands, "sudo datadog-installer daemon stop-experiment 'datadog-agent'")
				if tc.opts == nil {
					require.Zero(t, host.pidReads)
				}
			})
		})
	}
}

// windowsFakeHost serves the daemon process from successive "PID@start time" entries, one per
// service PID read.
type windowsFakeHost struct {
	processes []string
	reads     int
	startTime string
}

func (h *windowsFakeHost) Execute(command string, _ ...client.ExecuteOption) (string, error) {
	switch {
	case strings.Contains(command, "Win32_Service"):
		pid, startTime, _ := strings.Cut(h.processes[min(h.reads, len(h.processes)-1)], "@")
		h.reads++
		h.startTime = startTime
		return pid + "\r\n", nil
	case strings.Contains(command, "Get-Process"):
		return h.startTime + "\r\n", nil
	}
	return "", nil
}

func TestWaitForStop(t *testing.T) {
	for _, tc := range []struct {
		name      string
		processes []string
		tries     int
		interval  time.Duration
		wantErr   string
		wantReads int
	}{
		{name: "seen stopped", processes: []string{"100@1", "100@1", "0"}, tries: 10, interval: time.Second, wantReads: 3},
		{name: "service gone", processes: []string{"100@1", ""}, tries: 10, interval: time.Second, wantReads: 2},
		{name: "new PID", processes: []string{"100@1", "200@2"}, tries: 10, interval: time.Second, wantReads: 2},
		{name: "PID reused", processes: []string{"100@1", "100@2"}, tries: 10, interval: time.Second, wantReads: 2},
		{name: "budget beyond backoff's 15 minute default", processes: []string{"100@1"}, tries: 40, interval: 30 * time.Second, wantErr: "error waiting for daemon to stop", wantReads: 41},
		{name: "non-positive tries", processes: []string{"100@1"}, tries: 0, interval: time.Second, wantErr: "invalid stop wait budget"},
		{name: "non-positive interval", processes: []string{"100@1"}, tries: 1, interval: 0, wantErr: "invalid stop wait budget"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				host := &windowsFakeHost{processes: tc.processes}
				c := &Client{t: func() *testing.T { return t }, host: host, osFamily: e2eos.WindowsFamily}
				err := c.WaitForStop(func() {}, tc.tries, tc.interval)
				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, tc.wantReads, host.reads)
			})
		})
	}
}

func TestCheckNoRestart(t *testing.T) {
	for _, tc := range []struct {
		name      string
		processes []string
		wantErr   bool
	}{
		{name: "same process", processes: []string{"100@1"}},
		{name: "PID reused", processes: []string{"100@1", "100@2"}, wantErr: true},
		{name: "stopped", processes: []string{"100@1", "0"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{t: func() *testing.T { return t }, host: &windowsFakeHost{processes: tc.processes}, osFamily: e2eos.WindowsFamily}
			err := c.CheckNoRestart(func() {})
			if tc.wantErr {
				require.ErrorContains(t, err, "daemon restarted")
				return
			}
			require.NoError(t, err)
		})
	}
}
