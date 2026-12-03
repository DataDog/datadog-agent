// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package path

import (
	"testing"

	"github.com/DataDog/datadog-agent/pkg/security/resolvers/mount"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTrimMountRoot(t *testing.T) {
	assert.Equal(t, "/foo/bar", trimMountRoot("/foo/bar", "/"))
	assert.Equal(t, "/foo/bar", trimMountRoot("/foo/bar", ""))
	assert.Equal(t, "/bar", trimMountRoot("/foo/bar", "/foo"))
	assert.Equal(t, "/", trimMountRoot("/foo", "/foo"))
	assert.Equal(t, "/foobar", trimMountRoot("/foobar", "/foo"))
}

func TestIsStaleMount(t *testing.T) {
	mr, err := mount.NewResolver(nil, nil, mount.ResolverOpts{})
	require.NoError(t, err)

	require.NoError(t, mr.Insert(model.Mount{
		MountID:       76,
		MountPointStr: "/etc/passwd",
		Path:          "/etc/passwd",
		RootStr:       "/etc/passwd",
		FSType:        "ext4",
		Origin:        model.MountOriginProcfs,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:       77,
		MountPointStr: "/mnt/data",
		Path:          "/mnt/data",
		RootStr:       "/",
		FSType:        "ext4",
		Origin:        model.MountOriginProcfs,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:       78,
		MountPointStr: "/",
		Path:          "/",
		RootStr:       "/",
		FSType:        "overlay",
		Origin:        model.MountOriginProcfs,
	}))

	r := NewResolver(nil, mr)

	// 1. Dentry path outside mount root (/etc/passwd) is detected as stale.
	assert.Equal(t, mount.StaleMountReasonRootMismatch, r.staleMountReason(&model.FileFields{PathKey: model.PathKey{MountID: 76}}, 0, "/opt/datadog-agent/run/registry.json.tmp1436701283", "/etc/passwd"))
	assert.True(t, r.isStaleMount(&model.FileFields{PathKey: model.PathKey{MountID: 76}}, 0, "/opt/datadog-agent/run/registry.json.tmp1436701283", "/etc/passwd"))
	assert.False(t, r.isStaleMount(&model.FileFields{PathKey: model.PathKey{MountID: 76}}, 0, "/etc/passwd", "/etc/passwd"))

	// 2. Live eBPF UpperLayer flag (in Flags) on a non-overlay mount is detected as stale even when RootStr == "/".
	assert.Equal(t, mount.StaleMountReasonUpperLayerMismatch, r.staleMountReason(&model.FileFields{PathKey: model.PathKey{MountID: 77}, Flags: model.UpperLayer}, 0, "/app/config.yaml", "/"))
	assert.True(t, r.isStaleMount(&model.FileFields{PathKey: model.PathKey{MountID: 77}, Flags: model.UpperLayer}, 0, "/app/config.yaml", "/"))
	assert.False(t, r.isStaleMount(&model.FileFields{PathKey: model.PathKey{MountID: 78}, Flags: model.UpperLayer}, 0, "/app/config.yaml", "/"))

	// 3. Eviction counters track both bounded reasons.
	assert.Equal(t, int64(0), mr.StaleEvictions(mount.StaleMountReasonRootMismatch))
	assert.Equal(t, int64(0), mr.StaleEvictions(mount.StaleMountReasonUpperLayerMismatch))
	mr.RecordStaleEviction(mount.StaleMountReasonRootMismatch)
	mr.RecordStaleEviction(mount.StaleMountReasonUpperLayerMismatch)
	assert.Equal(t, int64(1), mr.StaleEvictions(mount.StaleMountReasonRootMismatch))
	assert.Equal(t, int64(1), mr.StaleEvictions(mount.StaleMountReasonUpperLayerMismatch))
}
