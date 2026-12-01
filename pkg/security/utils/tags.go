// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package utils holds utils related files
package utils

import (
	"strings"
)

// GetTagValue returns the value of the given tag in the given list
func GetTagValue(tagName string, tags []string) string {
	for _, tag := range tags {
		key, value, found := strings.Cut(tag, ":")
		if !found {
			continue
		}

		if key == tagName {
			return value
		}
	}
	return ""
}

// GetTagName returns the key of a tag in the tag_name:tag_value format
func GetTagName(tag string) string {
	key, _, found := strings.Cut(tag, ":")
	if !found {
		return ""
	}

	return key
}

// GetContainerFilterTags returns the tags used for container filtering
func GetContainerFilterTags(tags []string) (string, string, string) {
	containerName := GetTagValue("container_name", tags)
	if containerName == "" {
		// CWS resolves workload tags at orchestrator cardinality, which drops the
		// high cardinality `container_name` tag. Fall back to the low cardinality
		// `kube_container_name` tag so that `name:` include/exclude filters still
		// apply to Kubernetes containers.
		containerName = GetTagValue("kube_container_name", tags)
	}
	imageName := GetTagValue("image_name", tags)
	kubeNamespace := GetTagValue("kube_namespace", tags)

	return containerName, imageName, kubeNamespace
}

// GetWorkloadNameAndVersion returns the name and the version identifying a workload in its tags: the image name and
// tag of a container, or the service and version of a cgroup that isn't a container.
func GetWorkloadNameAndVersion(isContainer bool, tags []string) (string, string) {
	if isContainer {
		return GetTagValue("image_name", tags), GetTagValue("image_tag", tags)
	}
	return GetTagValue("service", tags), GetTagValue("version", tags)
}
