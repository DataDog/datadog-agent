// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package macosstartup

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runningJob is `launchctl print` output for a running job, trimmed. The nested sections have their own state lines,
// which the parser must ignore.
const runningJob = `system/com.datadoghq.data-plane = {
	active count = 1
	path = /Library/LaunchDaemons/com.datadoghq.data-plane.plist
	type = LaunchDaemon
	state = running

	program = /opt/datadog-agent/embedded/bin/agent-data-plane
	arguments = {
		/opt/datadog-agent/embedded/bin/agent-data-plane
		run
	}

	runs = 2
	pid = 4321
	last exit code = 0

	endpoints = {
		"com.example.endpoint" = {
			state = inactive
			port = 0x1234
		}
	}

	spawn type = daemon (3)
	jetsam properties = {
		state = 7
	}
}
`

// stoppedJob is `launchctl print` output for a job that exited cleanly and was not relaunched: it has no pid line.
const stoppedJob = `system/com.datadoghq.data-plane = {
	active count = 0
	path = /Library/LaunchDaemons/com.datadoghq.data-plane.plist
	type = LaunchDaemon
	state = not running

	runs = 1
	last exit code = 0
}
`

func TestParseLaunchdPrint(t *testing.T) {
	t.Run("running", func(t *testing.T) {
		job, err := parseLaunchdPrint(runningJob)
		require.NoError(t, err)
		assert.Equal(t, launchdJob{state: "running", pid: 4321, runs: 2}, job)
	})

	t.Run("stopped", func(t *testing.T) {
		job, err := parseLaunchdPrint(stoppedJob)
		require.NoError(t, err)
		assert.Equal(t, launchdJob{state: "not running", pid: 0, runs: 1}, job)
	})

	t.Run("missing runs", func(t *testing.T) {
		_, err := parseLaunchdPrint("system/com.datadoghq.data-plane = {\n\tstate = running\n\tpid = 1\n}\n")
		assert.ErrorContains(t, err, "runs")
	})

	t.Run("missing state", func(t *testing.T) {
		_, err := parseLaunchdPrint("system/com.datadoghq.data-plane = {\n\truns = 1\n}\n")
		assert.ErrorContains(t, err, "state")
	})
}
