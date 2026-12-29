// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package orchestrator

import (
	"strconv"
	"testing"
	"time"

	"github.com/patrickmn/go-cache"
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

func TestKubeCacheExpirationJitter(t *testing.T) {
	const resources = 100
	tests := map[string]struct {
		cache *cache.Cache
		add   func(uid types.UID)
	}{
		"new resource": {
			cache: KubernetesResourceCache,
			add:   func(uid types.UID) { SkipKubernetesResource(uid, "1", K8sPod) },
		},
		"changed resource": {
			cache: KubernetesResourceCache,
			add: func(uid types.UID) {
				KubernetesResourceCache.Set(string(uid), "1", cache.NoExpiration)
				SkipKubernetesResource(uid, "2", K8sPod)
			},
		},
		"sent manifest": {
			cache: KubernetesManifestCache(),
			add:   func(uid types.UID) { SetManifestSent("pods", uid, "1") },
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			tt.cache.Flush()
			t.Cleanup(tt.cache.Flush)

			before := time.Now()
			for i := range resources {
				tt.add(types.UID(strconv.Itoa(i)))
			}
			after := time.Now()

			items := tt.cache.Items()
			assert.Len(t, items, resources)
			expirations := map[int64]struct{}{}
			for _, item := range items {
				assert.GreaterOrEqual(t, item.Expiration, before.Add(3*time.Minute).UnixNano())
				assert.Less(t, item.Expiration, after.Add(3*time.Minute+30*time.Second).UnixNano())
				expirations[item.Expiration/int64(time.Second)] = struct{}{}
			}
			assert.Greater(t, len(expirations), 5, "the expirations should be spread")
		})
	}
}
