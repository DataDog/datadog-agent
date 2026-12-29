// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package profile

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	adprotov1 "github.com/DataDog/agent-payload/v5/cws/dumpsv1"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/tags"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

func TestIsInstanceTag(t *testing.T) {
	instanceTags := []string{
		"container_id:deadbeef",
		"container_name:my-container",
		"display_container_name:app_pod-123",
		"rancher_container:rancher-1",
		"pod_name:emissary-abcde",
		"pod_phase:running",
		"kube_ownerref_name:emissary-7f8b9c",
		"kube_job:cron-123456",
		"kube_replica_set:emissary-7f8b9c",
		"oshift_deployment:app-42",
		"task_arn:arn:aws:ecs:us-east-1:123:task/abc",
		"task_definition_arn:arn:aws:ecs:us-east-1:123:task-definition/app:1",
		"daemon_task_definition_arn:arn:aws:ecs:us-east-1:123:task-definition/daemon:1",
		"mesos_task:task-1",
		"kueue_workload:wl-1",
		"kueue_workload_uid:uid-1",
		"job_scheduler_workload:sched-1",
		"kai_pod_group:pg-1",
		"kube_app_instance:app-alpha-v123",
	}
	for _, tag := range instanceTags {
		assert.True(t, IsInstanceTag(tag), "expected %q to be classified as an instance tag", tag)
	}

	versionTags := []string{
		"",
		"image_name:gcr.io/org/emissary",
		"short_image:emissary",
		"image_tag:1.2.3",
		"image_id:sha256:abcdef",
		"docker_image:gcr.io/org/emissary:1.2.3",
		"service:emissary",
		"env:prod",
		"version:1.2.3",
		"kube_namespace:default",
		"kube_deployment:emissary",
		"kube_container_name:emissary",
		"cluster_name:prod-us1",
	}
	for _, tag := range versionTags {
		assert.False(t, IsInstanceTag(tag), "expected %q NOT to be classified as an instance tag", tag)
	}
}

func TestMergeInstanceTags(t *testing.T) {
	got := MergeInstanceTags(nil, []string{
		"image_name:nginx",
		"pod_name:pod-1",
		"pod_phase:pending",
		"container_id:cid-1",
	})
	assert.ElementsMatch(t, []string{"pod_name:pod-1", "pod_phase:pending", "container_id:cid-1"}, got)

	// Transitioning pod_phase updates in place; missing pod_name in the new slice does not erase it.
	got = MergeInstanceTags(got, []string{
		"pod_phase:running",
		"kube_replica_set:rs-1",
		"service:web",
	})
	assert.ElementsMatch(t, []string{
		"pod_name:pod-1",
		"pod_phase:running",
		"container_id:cid-1",
		"kube_replica_set:rs-1",
	}, got)

	// Unchanged instance tags (even mixed with non-instance tags) report no update needed.
	assert.False(t, HasNewInstanceTags(got, []string{
		"image_name:nginx",
		"service:web",
		"pod_name:pod-1",
		"pod_phase:running",
		"container_id:cid-1",
	}))
	assert.True(t, HasNewInstanceTags(got, []string{
		"pod_name:pod-1",
		"pod_phase:succeeded",
	}))

	// Multi-valued instance tags (e.g. multiple kube_ownerref_name ownerReferences on a pod)
	// must all be preserved without overwriting each other, and HasNewInstanceTags must converge.
	multiOwnerRaw := []string{
		"pod_name:pod-1",
		"pod_phase:pending",
		"kube_ownerref_name:rs-owner",
		"kube_ownerref_name:model-owner",
	}
	multi := FilterInstanceTags(multiOwnerRaw)
	assert.False(t, HasNewInstanceTags(multi, multiOwnerRaw))
	multiOwnerRunning := []string{
		"pod_name:pod-1",
		"pod_phase:running",
		"kube_ownerref_name:rs-owner",
		"kube_ownerref_name:model-owner",
	}
	assert.True(t, HasNewInstanceTags(multi, multiOwnerRunning))
	multi = MergeInstanceTags(multi, multiOwnerRunning)
	assert.ElementsMatch(t, []string{
		"pod_name:pod-1",
		"pod_phase:running",
		"kube_ownerref_name:rs-owner",
		"kube_ownerref_name:model-owner",
	}, multi)
	assert.False(t, HasNewInstanceTags(multi, multiOwnerRunning), "HasNewInstanceTags must converge with multi-valued instance tags")
}

func TestVersionContextAddTagsFiltersInstanceTags(t *testing.T) {
	ctx := &VersionContext{}
	ctx.AddTags([]string{
		"image_name:nginx",
		"image_tag:1.27",
		"pod_name:nginx-1",
		"container_id:cid-1",
		"kube_replica_set:nginx-rs-1",
		"service:web",
	})
	assert.ElementsMatch(t, []string{"image_name:nginx", "image_tag:1.27", "service:web"}, ctx.Tags)
	seqAfterInitial := ctx.editSeq
	assert.Equal(t, uint64(1), seqAfterInitial)

	// Adding only instance tags must not modify ctx.Tags or bump editSeq.
	ctx.AddTags([]string{"pod_name:nginx-2", "container_id:cid-2", "kube_job:job-99"})
	assert.ElementsMatch(t, []string{"image_name:nginx", "image_tag:1.27", "service:web"}, ctx.Tags)
	assert.Equal(t, seqAfterInitial, ctx.editSeq, "instance-only tags must not mark the version as edited")
}

func TestSecurityProfileProtoFiltersInstanceTagsOnSaveAndLoad(t *testing.T) {
	selector := cgroupModel.WorkloadSelector{Image: "gcr.io/org/emissary", Tag: "*"}

	t.Run("save never writes instance tags to disk", func(t *testing.T) {
		p := New(WithWorkloadSelector(selector))
		p.EnsureVersion("1.0", []string{
			"image_name:gcr.io/org/emissary",
			"short_image:emissary",
			"image_tag:1.0",
			"pod_name:emissary-1",
			"container_id:cid-1",
		}, 4)
		// Even if an instance is running or ctx.Tags was mutated directly, disk encoding strips instance tags.
		p.versionContexts["1.0"].Tags = append(p.versionContexts["1.0"].Tags, "pod_name:direct-inject")
		p.Instances = append(p.Instances, &tags.Workload{
			Selector: cgroupModel.WorkloadSelector{Image: selector.Image, Tag: "1.0"},
			Tags:     []string{"pod_name:emissary-1", "container_id:cid-1"},
		})

		buf, err := p.EncodeSecurityProfileProtobuf()
		require.NoError(t, err)

		var raw adprotov1.SecurityProfile
		require.NoError(t, raw.UnmarshalVT(buf.Bytes()))
		require.Contains(t, raw.ProfileContexts, "1.0")
		assert.ElementsMatch(t, []string{
			"image_name:gcr.io/org/emissary",
			"short_image:emissary",
			"image_tag:1.0",
		}, raw.ProfileContexts["1.0"].Tags)
	})

	t.Run("load strips instance tags from legacy bloated profiles", func(t *testing.T) {
		legacyTags := []string{
			"image_name:gcr.io/org/emissary",
			"short_image:emissary",
			"image_tag:1.0",
			"env:prod",
		}
		for i := range 1000 {
			legacyTags = append(legacyTags,
				fmt.Sprintf("pod_name:emissary-%d", i),
				fmt.Sprintf("container_id:cid-%d", i),
				fmt.Sprintf("kube_replica_set:emissary-rs-%d", i),
			)
		}

		legacyProto := &adprotov1.SecurityProfile{
			Selector: cgroupModel.WorkloadSelectorToProto(&selector),
			ProfileContexts: map[string]*adprotov1.ProfileContext{
				"1.0": {
					Tags: legacyTags,
				},
			},
		}
		raw, err := legacyProto.MarshalVT()
		require.NoError(t, err)

		loaded := New(WithWorkloadSelector(selector))
		require.NoError(t, loaded.DecodeSecurityProfileProtobuf(bytes.NewReader(raw)))

		ctx, ok := loaded.GetVersionContext("1.0")
		require.True(t, ok)
		assert.ElementsMatch(t, []string{
			"image_name:gcr.io/org/emissary",
			"short_image:emissary",
			"image_tag:1.0",
			"env:prod",
		}, ctx.Tags)
		assert.Equal(t, "emissary", loaded.ShortImage())
	})
}

func TestComputeHeapSizeIncludesTags(t *testing.T) {
	selector := cgroupModel.WorkloadSelector{Image: "gcr.io/org/app", Tag: "*"}
	p := New(WithWorkloadSelector(selector))
	require.Equal(t, int64(0), p.ComputeHeapSize())

	p.EnsureVersion("v1", []string{"image_name:gcr.io/org/app", "image_tag:v1", "service:app"}, 4)
	sizeWithVersionTags := p.ComputeHeapSize()
	assert.Greater(t, sizeWithVersionTags, int64(0), "version tags must contribute to ComputeHeapSize")
	assert.Equal(t, p.tagsHeapSizeLocked(), sizeWithVersionTags, "incremental tagsHeapSize must match full scan")

	// Steady-state EnsureVersion with no new non-instance tags leaves tagsHeapSize unchanged;
	// adding a new non-instance tag updates it accurately across backing-array growth.
	p.EnsureVersion("v1", []string{"image_name:gcr.io/org/app", "image_tag:v1", "service:app", "pod_name:ignored"}, 4)
	assert.Equal(t, sizeWithVersionTags, p.ComputeHeapSize())
	p.EnsureVersion("v1", []string{"env:prod", "team:cws"}, 4)
	sizeWithVersionTags = p.ComputeHeapSize()
	assert.Equal(t, p.tagsHeapSizeLocked(), sizeWithVersionTags)

	ce := cgroupModel.NewCacheEntry(
		model.ContainerContext{ContainerID: "deadbeef0123456789"},
		model.CGroupContext{CGroupID: "/docker/deadbeef0123456789"},
		1,
	)
	instSelector := cgroupModel.WorkloadSelector{Image: selector.Image, Tag: "v1"}
	require.True(t, p.AddOrUpdateInstance(ce, instSelector, []string{"image_name:gcr.io/org/app", "pod_name:app-pod-1", "pod_phase:pending", "container_id:deadbeef0123456789"}))
	sizeWithInstanceTags := p.ComputeHeapSize()
	assert.Greater(t, sizeWithInstanceTags, sizeWithVersionTags, "running instance tags must contribute to ComputeHeapSize")
	assert.Equal(t, p.tagsHeapSizeLocked(), sizeWithInstanceTags)

	// Updating instance tags updates the incremental heap size accurately.
	p.UpdateInstanceTags(ce.GetContainerID(), instSelector, []string{"pod_phase:running", "kube_replica_set:app-rs-1"})
	sizeAfterUpdate := p.ComputeHeapSize()
	assert.Greater(t, sizeAfterUpdate, sizeWithInstanceTags)
	assert.Equal(t, p.tagsHeapSizeLocked(), sizeAfterUpdate)

	// Removing the instance drops its tag footprint back to version tags only.
	removed, remaining := p.RemoveInstance(ce.GetContainerID())
	require.True(t, removed)
	assert.Zero(t, remaining)
	assert.Equal(t, sizeWithVersionTags, p.ComputeHeapSize())
	assert.Equal(t, p.tagsHeapSizeLocked(), p.ComputeHeapSize())

	// Evicting a version subtracts its tag footprint.
	p.EnsureVersion("v2", []string{"image_name:gcr.io/org/app", "image_tag:v2"}, 1)
	assert.Equal(t, p.tagsHeapSizeLocked(), p.ComputeHeapSize())

	// Disabling the profile frees both version and instance tags and brings ComputeHeapSize back to 0.
	require.True(t, p.AddOrUpdateInstance(ce, cgroupModel.WorkloadSelector{Image: selector.Image, Tag: "v2"}, []string{"pod_name:app-pod-2"}))
	inst := p.Instances[0]
	p.Disable()
	assert.Equal(t, int64(0), p.ComputeHeapSize())
	assert.Empty(t, p.versionContexts["v2"].Tags)
	assert.Empty(t, inst.Tags)
}
