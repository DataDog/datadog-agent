// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package client

import (
	"os/exec"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildCommandOnLinuxAndMacOS(t *testing.T) {
	tests := []struct {
		name     string
		command  string
		envVar   EnvVar
		expected string
	}{
		{
			name:     "no env variables",
			command:  "echo hello",
			expected: "echo hello",
		},
		{
			name:     "env variables are exported in a stable order",
			command:  "echo hello | cat",
			envVar:   EnvVar{"B": "2", "A": "1"},
			expected: "export A='1'; export B='2'; echo hello | cat",
		},
		{
			name:     "single quotes are escaped",
			command:  "echo hello",
			envVar:   EnvVar{"A": "it's"},
			expected: `export A='it'\''s'; echo hello`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, buildCommandOnLinuxAndMacOS(tt.command, tt.envVar))
		})
	}
}

// TestBuildCommandOnLinuxAndMacOSAppliesToWholeCommandLine runs the built command in a local
// POSIX shell, as sshd does on the remote host, to check that the env variables reach every
// command of the command line and that their values are not interpreted by the shell.
func TestBuildCommandOnLinuxAndMacOSAppliesToWholeCommandLine(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}

	envVar := EnvVar{
		"E2E_CLIENT_TEST_FIRST":  "first",
		"E2E_CLIENT_TEST_SECOND": `it's $HOME; "quoted" $(exit 1)`,
	}
	command := `echo start | sh -c 'cat; echo "$E2E_CLIENT_TEST_FIRST"' && echo "$E2E_CLIENT_TEST_SECOND"`

	out, err := exec.Command("sh", "-c", buildCommandOnLinuxAndMacOS(command, envVar)).CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Equal(t, "start\nfirst\nit's $HOME; \"quoted\" $(exit 1)\n", string(out))
}
