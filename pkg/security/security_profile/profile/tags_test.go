// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package profile

import (
	"testing"

	"github.com/stretchr/testify/assert"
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
