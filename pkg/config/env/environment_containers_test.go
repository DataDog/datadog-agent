// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux || windows

package env

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/config/model"
)

// boolReader is a config that only knows booleans.
type boolReader struct {
	model.Reader
	values map[string]bool
}

func (b boolReader) GetBool(key string) bool { return b.values[key] }

func TestDetectJobSchedulerEvents(t *testing.T) {
	tests := []struct {
		name       string
		kubernetes bool
		values     map[string]bool
		want       bool
	}{
		{"all off", true, nil, false},
		{"kueue events without kueue", true, map[string]bool{"cluster_agent.kueue.events.enabled": true}, false},
		{"kueue and its events", true, map[string]bool{"cluster_agent.kueue.enabled": true, "cluster_agent.kueue.events.enabled": true}, true},
		{"kai and its events", true, map[string]bool{"cluster_agent.kai_scheduler.enabled": true, "cluster_agent.kai_scheduler.events.enabled": true}, true},
		{"kai without its events", true, map[string]bool{"cluster_agent.kai_scheduler.enabled": true}, false},
		{"not kubernetes", false, map[string]bool{"cluster_agent.kueue.enabled": true, "cluster_agent.kueue.events.enabled": true}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.kubernetes {
				t.Setenv("KUBERNETES", "yes")
			} else {
				t.Setenv("KUBERNETES", "")
				t.Setenv("KUBERNETES_SERVICE_PORT", "")
			}
			features := FeatureMap{}
			detectKubernetes(features, boolReader{values: tt.values})
			_, got := features[JobSchedulerEvents]
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDetectGPUTopology(t *testing.T) {
	tests := []struct {
		name       string
		kubernetes bool
		values     map[string]bool
		want       bool
	}{
		{"all off", true, nil, false},
		{"gpu topology without a scheduler", true, map[string]bool{"gpu.schedulers.topology.enabled": true}, false},
		{"gpu topology and kueue", true, map[string]bool{"gpu.schedulers.topology.enabled": true, "cluster_agent.kueue.enabled": true}, true},
		{"gpu topology and kai", true, map[string]bool{"gpu.schedulers.topology.enabled": true, "cluster_agent.kai_scheduler.enabled": true}, true},
		{"kueue only", true, map[string]bool{"cluster_agent.kueue.enabled": true}, false},
		{"kai only", true, map[string]bool{"cluster_agent.kai_scheduler.enabled": true}, false},
		{"not kubernetes", false, map[string]bool{"gpu.schedulers.topology.enabled": true, "cluster_agent.kueue.enabled": true}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.kubernetes {
				t.Setenv("KUBERNETES", "yes")
			} else {
				t.Setenv("KUBERNETES", "")
				t.Setenv("KUBERNETES_SERVICE_PORT", "")
			}
			features := FeatureMap{}
			detectKubernetes(features, boolReader{values: tt.values})
			_, got := features[GPUTopology]
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDetectJobSchedulerGoodput(t *testing.T) {
	tests := []struct {
		name   string
		values map[string]bool
		want   bool
	}{
		{"all off", nil, false},
		{"kueue goodput without kueue", map[string]bool{"cluster_agent.kueue.goodput.enabled": true}, false},
		{"kueue and its goodput", map[string]bool{"cluster_agent.kueue.enabled": true, "cluster_agent.kueue.goodput.enabled": true}, true},
		{"kai and its goodput", map[string]bool{"cluster_agent.kai_scheduler.enabled": true, "cluster_agent.kai_scheduler.goodput.enabled": true}, true},
		{"events only", map[string]bool{"cluster_agent.kueue.enabled": true, "cluster_agent.kueue.events.enabled": true}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KUBERNETES", "yes")
			features := FeatureMap{}
			detectKubernetes(features, boolReader{values: tt.values})
			_, got := features[JobSchedulerGoodput]
			assert.Equal(t, tt.want, got)
		})
	}
}

func Test_merge(t *testing.T) {
	tests := []struct {
		name string
		s1   []string
		s2   []string
		want []string
	}{
		{
			name: "nominal case",
			s1:   []string{"foo", "bar"},
			s2:   []string{"baz", "tar"},
			want: []string{"foo", "bar", "baz", "tar"},
		},
		{
			name: "empty s1",
			s1:   []string{},
			s2:   []string{"baz", "tar"},
			want: []string{"baz", "tar"},
		},
		{
			name: "empty s2",
			s1:   []string{"foo", "bar"},
			s2:   []string{},
			want: []string{"foo", "bar"},
		},
		{
			name: "dedupe 1",
			s1:   []string{"foo", "bar"},
			s2:   []string{"baz", "foo"},
			want: []string{"foo", "bar", "baz"},
		},
		{
			name: "dedupe 2",
			s1:   []string{"foo", "foo"},
			s2:   []string{"foo", "foo"},
			want: []string{"foo"},
		},
		{
			name: "dedupe 3",
			s1:   []string{"foo", "foo"},
			s2:   []string{"baz", "tar"},
			want: []string{"foo", "baz", "tar"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.EqualValues(t, tt.want, merge(tt.s1, tt.s2))
		})
	}
}

func TestGetDefaultNvmlPathsIncludesSupportedLinuxArchitectures(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("NVML default paths are only defined on Linux")
	}

	t.Setenv("HOST_ROOT", "/host")

	assert.Equal(t, []string{
		"/host/usr/lib/x86_64-linux-gnu/libnvidia-ml.so.1",
		"/host/run/nvidia/driver/usr/lib/x86_64-linux-gnu/libnvidia-ml.so.1",
		"/host/usr/lib/aarch64-linux-gnu/libnvidia-ml.so.1",
		"/host/run/nvidia/driver/usr/lib/aarch64-linux-gnu/libnvidia-ml.so.1",
	}, getDefaultNvmlPaths())
}

func TestDetectPodmanInHomeDir(t *testing.T) {
	tmp := t.TempDir()

	t.Run("detects podman when storage dir exists under home", func(t *testing.T) {
		userStoragePath := filepath.Join(tmp, "testuser", ".local", "share", "containers", "storage")
		require.NoError(t, os.MkdirAll(userStoragePath, 0o755))

		features := make(FeatureMap)
		detectPodmanInHomeDir(tmp, features)

		_, found := features[Podman]
		assert.True(t, found, "Podman feature should be detected")
	})

	t.Run("no detection when storage dir does not exist", func(t *testing.T) {
		emptyDir := filepath.Join(tmp, "empty")
		require.NoError(t, os.MkdirAll(emptyDir, 0o755))

		features := make(FeatureMap)
		detectPodmanInHomeDir(emptyDir, features)

		_, found := features[Podman]
		assert.False(t, found, "Podman feature should not be detected")
	})

	t.Run("no detection when home base does not exist", func(t *testing.T) {
		features := make(FeatureMap)
		detectPodmanInHomeDir(filepath.Join(tmp, "nonexistent"), features)

		_, found := features[Podman]
		assert.False(t, found, "Podman feature should not be detected")
	})
}

func TestIsReachable(t *testing.T) {
	assert.False(t, isReachable(false, nil), "must never be reachable when the path doesn't exist")
	assert.True(t, isReachable(true, nil), "must be reachable when there is no dial error")
	assert.False(t, isReachable(true, os.ErrPermission), "must never be reachable on a permission error")

	nonPermissionErr := errors.New("connection refused")
	if runtime.GOOS == "windows" {
		assert.False(t, isReachable(true, nonPermissionErr),
			"Windows socket.IsAvailable also surfaces busy/timeout dial errors this way; only a clean dial should count as reachable")
	} else {
		assert.True(t, isReachable(true, nonPermissionErr),
			"a stale/refused socket should still count as reachable so the associated health check module gets wired up")
	}
}
