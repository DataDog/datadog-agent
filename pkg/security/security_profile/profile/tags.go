// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package profile

import (
	"slices"
	"unsafe"

	coretags "github.com/DataDog/datadog-agent/comp/core/tagger/tags"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

// instanceTagKeys lists tag keys that identify a specific running workload instance
// (container, pod, task, job, or rollout) rather than the image version as a whole.
// These tags are stored on live Profile.Instances instead of VersionContext.Tags so they
// are never persisted to disk and never accumulate across terminated workloads.
var instanceTagKeys = map[string]struct{}{
	// Per-container tags (HighCardinality in tagger)
	coretags.ContainerID:          {},
	coretags.ContainerName:        {},
	coretags.DisplayContainerName: {},
	coretags.RancherContainer:     {},

	// Per-pod / per-task / per-job / per-rollout tags (OrchestratorCardinality and ephemeral pod/rollout tags)
	coretags.KubePod:                 {},
	coretags.PodPhase:                {},
	coretags.KubeOwnerRefName:        {},
	coretags.KubeJob:                 {},
	coretags.KubeReplicaSet:          {},
	coretags.OpenshiftDeployment:     {},
	coretags.TaskARN:                 {},
	coretags.TaskDefinitionARN:       {},
	coretags.DaemonTaskDefinitionARN: {},
	coretags.MesosTask:               {},
	coretags.KueueWorkload:           {},
	coretags.KueueWorkloadUID:        {},
	coretags.SchedulerWorkload:       {},
	coretags.KAIPodGroup:             {},
	coretags.KubeAppInstance:         {},
}

// IsInstanceTag reports whether tag describes a specific running workload instance
// rather than the image version as a whole.
func IsInstanceTag(tag string) bool {
	if tag == "" {
		return false
	}
	_, ok := instanceTagKeys[utils.GetTagName(tag)]
	return ok
}

// FilterInstanceTags returns a new slice containing only the non-empty instance tags from tags,
// deduplicated.
func FilterInstanceTags(tags []string) []string {
	var out []string
	for _, tag := range tags {
		if IsInstanceTag(tag) && !slices.Contains(out, tag) {
			out = append(out, tag)
		}
	}
	return out
}

// FilterOutInstanceTags returns a new slice containing only the non-empty non-instance tags
// from tags, deduplicated.
func FilterOutInstanceTags(tags []string) []string {
	var out []string
	for _, tag := range tags {
		if tag != "" && !IsInstanceTag(tag) && !slices.Contains(out, tag) {
			out = append(out, tag)
		}
	}
	return out
}

// HasNewInstanceTags reports whether rawTags contains any instance tag not already present
// in existing. It performs no allocations and is used as a hot-path guard before taking
// write locks or merging tags.
func HasNewInstanceTags(existing []string, rawTags []string) bool {
	for _, tag := range rawTags {
		if IsInstanceTag(tag) && !slices.Contains(existing, tag) {
			return true
		}
	}
	return false
}

// MergeInstanceTags merges instance tags into dst for a single workload instance.
// pod_phase transitions in place so stale phases are not retained; all other instance tags
// are deduplicated by full "key:value" so multi-valued keys (such as multiple
// kube_ownerref_name entries on a pod) are preserved and HasNewInstanceTags converges.
func MergeInstanceTags(dst []string, tags []string) []string {
	for _, tag := range tags {
		if tag == "" {
			continue
		}
		key := utils.GetTagName(tag)
		if _, ok := instanceTagKeys[key]; !ok {
			continue
		}
		if slices.Contains(dst, tag) {
			continue
		}
		if key == coretags.PodPhase {
			replaced := false
			for i, existing := range dst {
				if utils.GetTagName(existing) == coretags.PodPhase {
					dst[i] = tag
					replaced = true
					break
				}
			}
			if replaced {
				continue
			}
		}
		dst = append(dst, tag)
	}
	return dst
}

func appendMissingNonInstanceTags(dst []string, tags []string) []string {
	for _, tag := range tags {
		if tag != "" && !IsInstanceTag(tag) && !slices.Contains(dst, tag) {
			dst = append(dst, tag)
		}
	}
	return dst
}

// stringSliceBytes returns the estimated heap bytes used by a []string: backing array + string contents.
func stringSliceBytes(ss []string) int64 {
	if cap(ss) == 0 {
		return 0
	}
	n := int64(cap(ss)) * int64(unsafe.Sizeof(""))
	for _, s := range ss {
		n += int64(len(s))
	}
	return n
}

// stringSliceAppendBytes returns the heap-size delta after appending elements to a []string
// that previously had length beforeLen and capacity beforeCap (existing elements unchanged).
func stringSliceAppendBytes(ss []string, beforeLen, beforeCap int) int64 {
	if len(ss) == beforeLen {
		return 0
	}
	delta := int64(cap(ss)-beforeCap) * int64(unsafe.Sizeof(""))
	for _, s := range ss[beforeLen:] {
		delta += int64(len(s))
	}
	return delta
}
