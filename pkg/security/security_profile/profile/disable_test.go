// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package profile holds profile related files
package profile

import (
	"bytes"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	adprotov1 "github.com/DataDog/agent-payload/v5/cws/dumpsv1"
	"github.com/DataDog/datadog-agent/pkg/security/config"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	activity_tree "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree"
)

// processNodes returns n flat root process nodes. They are intentionally minimal: the
// max-size safeguard reacts to node counts (via ApproximateSize) once stats are computed,
// so the exact per-node content doesn't matter here.
func processNodes(n int) []*activity_tree.ProcessNode {
	nodes := make([]*activity_tree.ProcessNode, 0, n)
	for i := 0; i < n; i++ {
		nodes = append(nodes, &activity_tree.ProcessNode{
			NodeBase: activity_tree.NewNodeBase(),
			Process: activity_tree.ProcessInfo{
				FileEvent: model.FileEvent{
					PathnameStr: "/usr/bin/proc" + strconv.Itoa(i),
					BasenameStr: "proc" + strconv.Itoa(i),
				},
			},
		})
	}
	return nodes
}

// TestProfile_DisabledStateIsPersisted verifies the disabled state round-trips through the
// SecurityProfile protobuf: a profile disabled before encoding decodes back as disabled, and an
// enabled one decodes back as enabled. This is what lets a max-size-disabled workload reload as
// disabled instead of coming back enabled and re-learning.
func TestProfile_DisabledStateIsPersisted(t *testing.T) {
	selector := cgroupModel.WorkloadSelector{Image: "img", Tag: "v1"}

	t.Run("disabled survives encode/decode and preserves short_image", func(t *testing.T) {
		src := New(WithWorkloadSelector(selector))
		src.PrepareNewVersion("v1", []string{"image_name:gcr.io/org/app", "image_tag:v1", "short_image:app", "custom_tag:drop-me"}, 4, 1)
		src.Disable()
		require.False(t, src.IsEnabled())
		require.Equal(t, "app", src.ShortImage())

		buf, err := src.Encode(config.Profile)
		require.NoError(t, err)
		rawBytes := buf.Bytes()

		var raw adprotov1.SecurityProfile
		require.NoError(t, raw.UnmarshalVT(rawBytes))
		assert.Equal(t, "app", ShortImageFromProto(&raw), "startup directory scan must still recover short_image from a disabled profile")
		assert.Equal(t, []string{"short_image:app"}, raw.ProfileContexts["v1"].Tags, "disabled profile should persist only short_image")

		loaded := New(WithWorkloadSelector(selector))
		require.NoError(t, loaded.DecodeFromReader(bytes.NewReader(rawBytes), config.Profile))
		assert.False(t, loaded.IsEnabled(), "a disabled profile must decode as disabled")
		assert.Equal(t, "app", loaded.ShortImage(), "a reloaded disabled profile must preserve short_image")
		assert.Zero(t, loaded.ComputeHeapSize())
		ctx, ok := loaded.GetVersionContext("v1")
		require.True(t, ok)
		assert.Empty(t, ctx.Tags, "a reloaded disabled profile must not retain tag slices in memory")
	})

	t.Run("enabled survives encode/decode", func(t *testing.T) {
		src := New(WithWorkloadSelector(selector))
		require.True(t, src.IsEnabled())

		buf, err := src.Encode(config.Profile)
		require.NoError(t, err)

		loaded := New(WithWorkloadSelector(selector))
		require.NoError(t, loaded.DecodeFromReader(buf, config.Profile))
		assert.True(t, loaded.IsEnabled(), "an enabled profile must decode as enabled")
	})
}

// TestProfile_DisableFreesMemory is the focused unit for the RAM guarantee: disabling a live
// profile drops its activity tree so the tracked footprint goes back to zero.
func TestProfile_DisableFreesMemory(t *testing.T) {
	p := New(WithWorkloadSelector(cgroupModel.WorkloadSelector{Image: "img", Tag: "v1"}))
	p.ActivityTree.ProcessNodes = processNodes(64)
	p.ActivityTree.ComputeActivityTreeStats()
	require.Greater(t, p.ComputeHeapSize(), int64(0))

	p.Disable()

	assert.False(t, p.IsEnabled())
	assert.True(t, p.ActivityTree.IsEmpty(), "disable must reset the activity tree")
	assert.Equal(t, int64(0), p.ComputeHeapSize(), "disable must free the tracked size")
}
