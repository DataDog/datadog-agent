// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package daemon

import (
	"strings"
	"testing"
	"testing/synctest"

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
