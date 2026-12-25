// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build docker

package docker

import (
	"context"
	"slices"

	"github.com/moby/moby/api/types/system"
)

// ContainerdStore is the containerd image store of a Docker daemon.
type ContainerdStore struct {
	// Address is the path of the containerd socket, as the daemon sees it.
	Address string
	// Namespace is the containerd namespace of the daemon's images.
	Namespace string
}

// ContainerdStore returns the containerd image store of the daemon, and false
// when the daemon keeps its images with a graph driver.
func (d *DockerUtil) ContainerdStore(ctx context.Context) (ContainerdStore, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, d.queryTimeout)
	defer cancel()
	info, err := safeInfo(ctx, d.cli)
	if err != nil {
		return ContainerdStore{}, false, err
	}
	store, ok := containerdStore(info)
	return store, ok, nil
}

// containerdStore returns the containerd image store that info describes. A
// daemon with that store reports a containerd snapshotter as its driver.
func containerdStore(info system.Info) (ContainerdStore, bool) {
	if info.Containerd == nil || info.Containerd.Address == "" || info.Containerd.Namespaces.Containers == "" {
		return ContainerdStore{}, false
	}
	if !slices.Contains(info.DriverStatus, [2]string{"driver-type", "io.containerd.snapshotter.v1"}) {
		return ContainerdStore{}, false
	}
	return ContainerdStore{Address: info.Containerd.Address, Namespace: info.Containerd.Namespaces.Containers}, true
}
