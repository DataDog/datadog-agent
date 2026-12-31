// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux

package docker

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	runnerdef "github.com/DataDog/datadog-agent/comp/healthplatform/runner/def"
	"github.com/DataDog/datadog-agent/pkg/config/env"
)

func TestImpactContext_DockerFeatureAbsent(t *testing.T) {
	c := &checker{
		startedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		detectedFeatures: func() (env.FeatureMap, bool) {
			return env.FeatureMap{env.Podman: {}, env.Containerd: {}}, true
		},
	}

	ctx := c.impactContext()
	assert.Equal(t, "false", ctx[contextKeyDockerFeatureDetected])
	assert.Equal(t, "2026-01-02T03:04:05Z", ctx[contextKeyImpactSince])
	assert.Equal(t, "containerd,podman", ctx[contextKeyOtherContainerRuntimes])
}

func TestImpactContext_ContainerdWithCri(t *testing.T) {
	c := &checker{
		detectedFeatures: func() (env.FeatureMap, bool) {
			return env.FeatureMap{env.Containerd: {}, env.Cri: {}}, true
		},
	}

	ctx := c.impactContext()
	assert.Equal(t, "containerd", ctx[contextKeyOtherContainerRuntimes])
}

func TestImpactContext_DockerFeaturePresent(t *testing.T) {
	c := &checker{
		detectedFeatures: func() (env.FeatureMap, bool) {
			return env.FeatureMap{env.Docker: {}}, true
		},
	}

	ctx := c.impactContext()
	assert.Equal(t, "true", ctx[contextKeyDockerFeatureDetected])
	_, ok := ctx[contextKeyImpactSince]
	assert.False(t, ok)
	assert.Contains(t, ctx, contextKeyOtherContainerRuntimes)
	assert.Equal(t, "", ctx[contextKeyOtherContainerRuntimes])
}

func TestImpactContext_DetectionNotRun(t *testing.T) {
	c := &checker{
		detectedFeatures: func() (env.FeatureMap, bool) {
			return nil, false
		},
	}

	ctx := c.impactContext()
	assert.NotNil(t, ctx)
	assert.Empty(t, ctx)
	assert.Empty(t, (&checker{}).impactContext())
}

func TestApplyImpactContext(t *testing.T) {
	reports := []runnerdef.IssueReport{
		{Context: map[string]string{"socketPaths": "/a", "os": "linux"}},
		{},
	}
	applyImpactContext(reports, map[string]string{contextKeyDockerFeatureDetected: "true"})

	for _, report := range reports {
		assert.Equal(t, "true", report.Context[contextKeyDockerFeatureDetected])
	}
	wantFirst := map[string]string{"socketPaths": "/a", "os": "linux", contextKeyDockerFeatureDetected: "true"}
	wantSecond := map[string]string{contextKeyDockerFeatureDetected: "true"}
	assert.Equal(t, wantFirst, reports[0].Context)
	assert.Equal(t, wantSecond, reports[1].Context)

	applyImpactContext(reports, map[string]string{})
	assert.Equal(t, wantFirst, reports[0].Context)
	assert.Equal(t, wantSecond, reports[1].Context)
}

func TestSafeDetectedFeatures(t *testing.T) {
	env.SetFeatures(t, env.Docker)
	features, ok := safeFeatures(env.GetDetectedFeatures)
	assert.True(t, ok)
	assert.Contains(t, features, env.Docker)

	env.SetFeatures(t)
	features, ok = safeFeatures(env.GetDetectedFeatures)
	assert.True(t, ok)
	assert.Empty(t, features)

	features, ok = safeFeatures(func() env.FeatureMap {
		panic("feature detection did not run")
	})
	assert.Nil(t, features)
	assert.False(t, ok)
}

// shortTempDir returns a short temp dir, since t.TempDir() can exceed the ~104-byte unix socket path limit.
func shortTempDir(t *testing.T) string {
	dir, err := os.MkdirTemp("", "dd-sock")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestClassifySockets(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission checks")
	}

	reachablePath := filepath.Join(shortTempDir(t), "reachable.sock")
	reachableListener, err := net.Listen("unix", reachablePath)
	require.NoError(t, err)
	defer reachableListener.Close()

	permissionPath := filepath.Join(shortTempDir(t), "permission.sock")
	permissionListener, err := net.Listen("unix", permissionPath)
	require.NoError(t, err)
	defer permissionListener.Close()
	require.NoError(t, os.Chmod(permissionPath, 0000))

	unavailablePath := filepath.Join(shortTempDir(t), "unavailable.sock")
	unavailableListener, err := net.Listen("unix", unavailablePath)
	require.NoError(t, err)
	// Leave the socket file on disk to simulate a stale socket (connection refused).
	unavailableListener.(*net.UnixListener).SetUnlinkOnClose(false)
	unavailableListener.Close()

	missingPath := filepath.Join(shortTempDir(t), "missing.sock")

	permissionSockets, unavailableSockets := classifySockets([]string{
		reachablePath, permissionPath, unavailablePath, missingPath,
	})

	assert.Equal(t, []string{permissionPath}, permissionSockets)
	assert.Equal(t, []string{unavailablePath}, unavailableSockets)
}

func TestClassifySockets_AllReachable(t *testing.T) {
	socketPath := filepath.Join(shortTempDir(t), "s.sock")
	listener, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	defer listener.Close()

	permissionSockets, unavailableSockets := classifySockets([]string{socketPath})

	assert.Empty(t, permissionSockets)
	assert.Empty(t, unavailableSockets)
}

func TestMatchingDefaultSocketPath(t *testing.T) {
	socketPaths := []string{"/var/run/docker.sock", "/host/var/run/docker.sock"}

	path, ok := matchingDefaultSocketPath("unix:///var/run/docker.sock", socketPaths)
	assert.True(t, ok, "must match the value detectDocker() auto-sets for the default socket")
	assert.Equal(t, "/var/run/docker.sock", path)

	path, ok = matchingDefaultSocketPath("unix:///host/var/run/docker.sock", socketPaths)
	assert.True(t, ok, "must match the value detectDocker() auto-sets for the host-mounted default socket")
	assert.Equal(t, "/host/var/run/docker.sock", path)

	_, ok = matchingDefaultSocketPath("tcp://remote-docker:2375", socketPaths)
	assert.False(t, ok, "a genuinely custom/remote endpoint must not be mistaken for the auto-set default")

	_, ok = matchingDefaultSocketPath("unix:///some/other/docker.sock", socketPaths)
	assert.False(t, ok, "a custom local socket path must not be mistaken for the auto-set default")
}
