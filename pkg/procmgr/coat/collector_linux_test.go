// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package coat

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsS6ServiceUp(t *testing.T) {
	tests := []struct {
		name   string
		script string
		want   bool
	}{
		{"up", `echo "up (pid 453) 25 seconds"`, true},
		{"down", `echo "down (exitcode 0) 25 seconds, normally up"`, false},
		// A directory left on a shared volume, with no s6-supervise running on it.
		{"stale directory", `echo "s6-svstat: fatal: s6-supervise not running" >&2; exit 1`, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bin := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(bin, "s6-svstat"), []byte("#!/bin/sh\n"+test.script+"\n"), 0o755))
			t.Setenv("PATH", bin)

			assert.Equal(t, test.want, isS6ServiceUp(t.Context(), t.TempDir()))
		})
	}

	t.Run("missing directory", func(t *testing.T) {
		bin := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(bin, "s6-svstat"), []byte("#!/bin/sh\necho \"up (pid 453) 25 seconds\"\n"), 0o755))
		t.Setenv("PATH", bin)

		assert.False(t, isS6ServiceUp(t.Context(), filepath.Join(t.TempDir(), "agent")))
	})
}

func TestS6RunsService(t *testing.T) {
	tests := []struct {
		split string
		id    string
		want  bool
	}{
		{"", privateActionRunnerServiceID, true},
		{"false", privateActionRunnerServiceID, true},
		{"true", privateActionRunnerServiceID, false},
		{"true", coreAgentServiceID, true},
		{"", "par-control", false},
	}
	for _, test := range tests {
		t.Run(test.id+" split="+test.split, func(t *testing.T) {
			t.Setenv(parSplitEnabledEnv, test.split)
			service, ok := serviceByID(test.id)
			require.True(t, ok)
			assert.Equal(t, test.want, s6RunsService(service))
		})
	}
}
