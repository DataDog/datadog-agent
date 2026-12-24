// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package orchestrator

import (
	"expvar"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/patrickmn/go-cache"
	"k8s.io/apimachinery/pkg/types"

	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	defaultExpire = 3 * time.Minute
	expireJitter  = 30 * time.Second
	defaultPurge  = 30 * time.Second

	// ClusterAgeCacheKey is the key name for the orchestrator cluster age in the agent in-mem cache
	ClusterAgeCacheKey = "orchestratorClusterAge"
)

var (
	// cache hit
	cacheExpVars = expvar.NewMap("orchestrator-cache")
	cacheHits    = map[pkgorchestratormodel.NodeType]*expvar.Int{}

	// cache miss, send to backend
	sendExpVars = expvar.NewMap("orchestrator-sends")
	cacheMiss   = map[pkgorchestratormodel.NodeType]*expvar.Int{}

	// KubernetesResourceCache provides an in-memory key:value store similar to memcached for kubernetes resources.
	KubernetesResourceCache = NewKubernetesResourceCache()

	// KubernetesManifestCache returns the cache of sent resources of the dedicated manifest pipeline. It is created on
	// first use, so that an agent without that pipeline does not run its cleanup.
	KubernetesManifestCache = sync.OnceValue(NewKubernetesResourceCache)

	// Telemetry
	tlmCacheHits   = telemetryimpl.GetCompatComponent().NewCounter("orchestrator", "cache_hits", []string{"orchestrator", "resource"}, "Number of cache hits")
	tlmCacheMisses = telemetryimpl.GetCompatComponent().NewCounter("orchestrator", "cache_misses", []string{"orchestrator", "resource"}, "Number of cache misses")
)

func init() {
	for _, nodeType := range pkgorchestratormodel.NodeTypes() {
		cacheHits[nodeType] = &expvar.Int{}
		cacheMiss[nodeType] = &expvar.Int{}
		cacheExpVars.Set(nodeType.String(), cacheHits[nodeType])
		sendExpVars.Set(nodeType.String(), cacheMiss[nodeType])
	}
}

// NewKubernetesResourceCache creates a new in-memory cache for kubernetes resources.
// This is used for testing purposes.
func NewKubernetesResourceCache() *cache.Cache {
	return cache.New(defaultExpire, defaultPurge)
}

// jitteredExpire spreads the expirations, so that the resources first sent together are not all resent in the same run.
func jitteredExpire() time.Duration {
	return defaultExpire + rand.N(expireJitter)
}

// SkipKubernetesResource checks with a global kubernetes cache whether the resource was already reported.
// It will return true in case the UID is in the cache and the resourceVersion did not change. Else it will return false.
func SkipKubernetesResource(uid types.UID, resourceVersion string, nodeType pkgorchestratormodel.NodeType) bool {
	cacheKey := string(uid)
	value, hit := KubernetesResourceCache.Get(cacheKey)

	if !hit {
		KubernetesResourceCache.Set(cacheKey, resourceVersion, jitteredExpire())
		incCacheMiss(nodeType)
		return false
	} else if value != resourceVersion {
		incCacheMiss(nodeType)
		KubernetesResourceCache.Set(cacheKey, resourceVersion, jitteredExpire())
		return false
	}
	incCacheHit(nodeType)
	return true
}

// IsManifestSent reports whether the dedicated manifest pipeline already sent the manifest of a resource with this
// version. The entries are per resource, because the cluster and the kube-system namespace share a UID.
func IsManifestSent(resource string, uid types.UID, resourceVersion string) bool {
	value, hit := KubernetesManifestCache().Get(manifestKey(resource, uid))
	return hit && value == resourceVersion
}

// SetManifestSent records the version of a sent manifest of a resource.
func SetManifestSent(resource string, uid types.UID, resourceVersion string) {
	KubernetesManifestCache().Set(manifestKey(resource, uid), resourceVersion, jitteredExpire())
}

func manifestKey(resource string, uid types.UID) string {
	return resource + "/" + string(uid)
}

func incCacheHit(nodeType pkgorchestratormodel.NodeType) {
	if nodeType.String() == "" {
		log.Errorf("Unknown NodeType %v will not update cache hits", nodeType)
		return
	}
	e := cacheHits[nodeType]
	e.Add(1)
	tlmCacheHits.Inc(nodeType.TelemetryTags()...)
}

func incCacheMiss(nodeType pkgorchestratormodel.NodeType) {
	if nodeType.String() == "" {
		log.Errorf("Unknown NodeType %v will not update cache misses", nodeType)
		return
	}
	e := cacheMiss[nodeType]
	e.Add(1)
	tlmCacheMisses.Inc(nodeType.TelemetryTags()...)
}
