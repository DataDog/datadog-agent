// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build docker

package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/system"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContainerdStore(t *testing.T) {
	snapshotter := [][2]string{{"driver-type", "io.containerd.snapshotter.v1"}}
	containerd := func(ns string) *system.ContainerdInfo {
		return &system.ContainerdInfo{
			Address:    "/run/containerd/containerd.sock",
			Namespaces: system.ContainerdNamespaces{Containers: ns, Plugins: "plugins.moby"},
		}
	}
	for _, tc := range []struct {
		name string
		info system.Info
		want ContainerdStore
		ok   bool
	}{
		{
			name: "containerd image store",
			info: system.Info{Driver: "overlayfs", DriverStatus: snapshotter, Containerd: containerd("moby")},
			want: ContainerdStore{Address: "/run/containerd/containerd.sock", Namespace: "moby"},
			ok:   true,
		},
		{
			name: "user namespace remapping",
			info: system.Info{Driver: "overlayfs", DriverStatus: snapshotter, Containerd: containerd("moby-100000.100000")},
			want: ContainerdStore{Address: "/run/containerd/containerd.sock", Namespace: "moby-100000.100000"},
			ok:   true,
		},
		{
			name: "overlay2 graph driver",
			info: system.Info{Driver: "overlay2", DriverStatus: [][2]string{{"Backing Filesystem", "extfs"}}, Containerd: containerd("moby")},
		},
		{
			name: "daemon without containerd",
			info: system.Info{Driver: "overlayfs", DriverStatus: snapshotter},
		},
		{
			name: "overlayfs driver without the snapshotter driver type",
			info: system.Info{Driver: "overlayfs", DriverStatus: [][2]string{{"Backing Filesystem", "extfs"}}, Containerd: containerd("moby")},
		},
		{
			name: "containerd without address",
			info: system.Info{Driver: "overlayfs", DriverStatus: snapshotter, Containerd: &system.ContainerdInfo{Namespaces: system.ContainerdNamespaces{Containers: "moby"}}},
		},
		{
			name: "containerd without namespace",
			info: system.Info{Driver: "overlayfs", DriverStatus: snapshotter, Containerd: containerd("")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := containerdStore(tc.info)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestDockerUtilContainerdStore checks the containerd image store that a
// Docker 29 daemon reports in /info.
func TestDockerUtilContainerdStore(t *testing.T) {
	body := `{
		"Driver": "overlayfs",
		"DriverStatus": [["driver-type", "io.containerd.snapshotter.v1"]],
		"Containerd": {"Address": "/run/containerd/containerd.sock", "Namespaces": {"Containers": "moby", "Plugins": "plugins.moby"}}
	}`
	server := fakeDockerDaemon(t, body, http.StatusOK)
	defer server.Close()
	d := &DockerUtil{cli: newTestDockerClient(t, server.URL), queryTimeout: 30 * time.Second}

	store, ok, err := d.ContainerdStore(t.Context())
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, ContainerdStore{Address: "/run/containerd/containerd.sock", Namespace: "moby"}, store)
}

// TestDockerUtilContainerdStoreTimeout checks that a daemon whose /info hangs
// fails the lookup after the query timeout, or when the caller gives up.
func TestDockerUtilContainerdStoreTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/info") {
			<-r.Context().Done()
			return
		}
		w.Header().Set("API-Version", "1.54")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	d := &DockerUtil{cli: newTestDockerClient(t, server.URL), queryTimeout: 50 * time.Millisecond}

	_, ok, err := d.ContainerdStore(t.Context())
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, ok)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, ok, err = d.ContainerdStore(ctx)
	assert.ErrorIs(t, err, context.Canceled)
	assert.False(t, ok)
}
