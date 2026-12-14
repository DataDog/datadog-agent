// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package client

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildCommandOnLinuxAndMacOS(t *testing.T) {
	t.Run("no env variables", func(t *testing.T) {
		assert.Equal(t, "echo hello", buildCommandOnLinuxAndMacOS("echo hello", nil))
	})

	t.Run("env variables are exported before the command", func(t *testing.T) {
		got := buildCommandOnLinuxAndMacOS("echo hello | cat", EnvVar{"A": "1", "B": "2"})
		assert.Contains(t, got, "export A='1'; ")
		assert.Contains(t, got, "export B='2'; ")
		assert.True(t, strings.HasSuffix(got, "; echo hello | cat"), got)
	})

	t.Run("single quotes are escaped", func(t *testing.T) {
		assert.Equal(t, `export A='it'\''s'; echo hello`, buildCommandOnLinuxAndMacOS("echo hello", EnvVar{"A": "it's"}))
	})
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
