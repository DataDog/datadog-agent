// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build docker

package docker

import (
	"testing"

	"github.com/moby/moby/api/types/system"
	"github.com/stretchr/testify/assert"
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := containerdStore(tc.info)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}
