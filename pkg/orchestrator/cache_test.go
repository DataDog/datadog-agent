// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package orchestrator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/types"
)

func TestKubeCacheHits(t *testing.T) {
	uid := "123-456-789"
	resourceVersion := "123"
	newResourceVersion := "321"
	// we do not have the resource, therefore we do not skip this resource.
	skip := SkipKubernetesResource(types.UID(uid), resourceVersion, K8sPod)
	assert.False(t, skip)

	// we have the resource, therefore we skip this resource.
	skip = SkipKubernetesResource(types.UID(uid), resourceVersion, K8sPod)
	assert.True(t, skip)

	// we have the resource but the version has changed. therefore we do not skip this resource.
	skip = SkipKubernetesResource(types.UID(uid), newResourceVersion, K8sPod)
	assert.False(t, skip)
}

// TestKubeManifestCache checks that the cache of the dedicated manifest pipeline is independent of the existing one,
// records a version only when the pipeline sets it, and keeps entries per resource for the cluster and the kube-system
// namespace, which share their UID.
func TestKubeManifestCache(t *testing.T) {
	KubernetesResourceCache.Flush()
	KubernetesManifestCache().Flush()
	uid := types.UID("kube-system-uid")

	got := []bool{
		SkipKubernetesResource(uid, "1", K8sNamespace),
		IsManifestSent("namespaces", uid, "1"),
		IsManifestSent("namespaces", uid, "1"),
	}
	SetManifestSent("namespaces", uid, "1")
	got = append(got,
		IsManifestSent("clusters", uid, "1"),
		IsManifestSent("namespaces", uid, "1"),
		IsManifestSent("namespaces", uid, "2"),
	)
	assert.Equal(t, []bool{false, false, false, false, true, false}, got)
}
