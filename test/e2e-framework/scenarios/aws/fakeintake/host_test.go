// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package fakeintake

import (
	"os/exec"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHostDockerCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		// The commands run on Linux hosts, and the default image of the params reads the runner profile, which needs
		// a home directory.
		t.Skip("the on-host fakeintake commands are POSIX shell commands")
	}
	for _, tc := range []struct {
		name       string
		forwarding bool
	}{
		{name: "without dddev forwarding"},
		{name: "with dddev forwarding", forwarding: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := []Option{WithImageURL("registry.example/fakeintake:v1"), WithRetentionPeriod("15m")}
			if tc.forwarding {
				opts = append(opts, WithDDDevForwarding())
			} else {
				opts = append(opts, WithoutDDDevForwarding())
			}
			params, err := NewParams(opts...)
			require.NoError(t, err)

			create, deleteCmd := hostDockerCommands(params)

			assert.Contains(t, create, "--publish 9080:80")
			assert.Contains(t, create, "-retention-period=15m")
			assert.Contains(t, create, "--max-time 5 http://localhost:9080/fakeintake/health")
			assert.Contains(t, create, "deadline=$(($(date +%s) + 120))")
			if tc.forwarding {
				// The key is read from stdin and passed to docker run by name, never by value.
				assert.Contains(t, create, "IFS= read -r DD_API_KEY")
				assert.Contains(t, create, "--env DD_API_KEY ")
				assert.Contains(t, create, "registry.example/fakeintake:v1 --dddev-forward")
				assert.NotContains(t, create, "DD_API_KEY=")
			} else {
				assert.NotContains(t, create, "DD_API_KEY")
				assert.NotContains(t, create, "--dddev-forward")
			}
			// A failed create removes the container, since Pulumi doesn't run the delete of a failed create.
			assert.Contains(t, create, "docker logs --tail 50 fakeintake >&2; docker rm --force fakeintake >/dev/null 2>&1; exit 1")
			assert.Contains(t, create, "|| { docker rm --force fakeintake >/dev/null 2>&1; exit 1; }")
			assert.Contains(t, deleteCmd, "*'No such container'*)")

			// Both commands must be valid POSIX shell.
			for _, cmd := range []string{create, deleteCmd} {
				out, err := exec.Command("sh", "-n", "-c", cmd).CombinedOutput()
				assert.NoError(t, err, "invalid shell command %q: %s", cmd, out)
			}
		})
	}
}
