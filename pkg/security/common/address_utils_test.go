// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package common

import (
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
)

func TestGetCmdSocketPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets are not supported on Windows")
	}

	tests := []struct {
		name          string
		socketPath    string
		cmdSocketPath string
		expected      string
		expectErr     bool
	}{
		{
			name:       "unix socket",
			socketPath: "/opt/datadog-agent/run/runtime-security.sock",
			expected:   "/opt/datadog-agent/run/cmd-runtime-security.sock",
		},
		{
			name:       "tcp socket",
			socketPath: "localhost:3335",
			expected:   "localhost:3336",
		},
		{
			name:       "vsock socket defaults to a local unix socket",
			socketPath: "vsock:5678",
			expected:   filepath.Join(defaultpaths.GetInstallPath(), "run", "cmd-runtime-security.sock"),
		},
		{
			name:          "explicit cmd socket",
			socketPath:    "vsock:5678",
			cmdSocketPath: "/tmp/cmd.sock",
			expected:      "/tmp/cmd.sock",
		},
		{
			name:          "explicit vsock cmd socket is refused",
			socketPath:    "/opt/datadog-agent/run/runtime-security.sock",
			cmdSocketPath: "vsock:5679",
			expectErr:     true,
		},
		{
			name:       "tcp socket deriving a vsock address is refused",
			socketPath: "[vsock]:5678",
			expectErr:  true,
		},
		{
			name:      "no socket",
			expectErr: true,
		},
		{
			name:       "invalid tcp port",
			socketPath: "localhost:abc",
			expectErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, err := GetCmdSocketPath(tt.socketPath, tt.cmdSocketPath)
			if tt.expectErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, path)
		})
	}
}
