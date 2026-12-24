// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package orchestrator

import (
	"expvar"
	"strings"
	"time"

	"github.com/patrickmn/go-cache"
	"k8s.io/apimachinery/pkg/types"

	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
)

const (
	defaultExpire = 3 * time.Minute
	defaultPurge  = 30 * time.Second

	// kubernetes is the orchestrator name of the Kubernetes resources in the telemetry.
	kubernetes = "k8s"
)

var (
	// cacheExpVars counts the unchanged resources, which the checks skip, per resource.
	cacheExpVars = expvar.NewMap("orchestrator-cache")
	// sendExpVars counts the sent resources, per resource.
	sendExpVars = expvar.NewMap("orchestrator-sends")

	// KubernetesResourceCache stores the versions of the sent resources.
	KubernetesResourceCache = NewKubernetesResourceCache()

	// Telemetry
	tlmCacheHits   = telemetryimpl.GetCompatComponent().NewCounter("orchestrator", "cache_hits", []string{"orchestrator", "resource"}, "Number of cache hits")
	tlmCacheMisses = telemetryimpl.GetCompatComponent().NewCounter("orchestrator", "cache_misses", []string{"orchestrator", "resource"}, "Number of cache misses")
)

// NewKubernetesResourceCache creates a new in-memory cache for kubernetes resources.
// This is used for testing purposes.
func NewKubernetesResourceCache() *cache.Cache {
	return cache.New(defaultExpire, defaultPurge)
}

// SkipKubernetesResource reports whether a resource of a metadata payload type was already sent with this version, and
// records the version otherwise.
func SkipKubernetesResource(uid types.UID, resourceVersion string, nodeType pkgorchestratormodel.NodeType) bool {
	key, orchestrator, resource := string(uid), nodeType.Orchestrator(), nodeType.String()
	if isSent(key, resourceVersion, orchestrator, resource) {
		return true
	}
	setSent(key, resourceVersion, orchestrator, resource)
	return false
}

// IsManifestSent reports whether the manifest of a Kubernetes resource was already sent with this version. The entries
// are per resource, because the cluster and the kube-system namespace share a UID.
func IsManifestSent(resource string, uid types.UID, resourceVersion string) bool {
	value, hit := KubernetesResourceCache.Get(manifestKey(resource, uid))
	return hit && value == resourceVersion
}

// SetManifestSent records the version of a sent manifest. The builder calls it once the manifest is built, so that an
// object that fails to build is tried again on the next run.
func SetManifestSent(resource string, uid types.UID, resourceVersion string) {
	KubernetesResourceCache.Set(manifestKey(resource, uid), resourceVersion, 0)
}

func manifestKey(resource string, uid types.UID) string {
	return resource + "/" + string(uid)
}

func isSent(key, resourceVersion, orchestrator, resource string) bool {
	if value, hit := KubernetesResourceCache.Get(key); hit && value == resourceVersion {
		cacheExpVars.Add(resource, 1)
		tlmCacheHits.Inc(orchestrator, strings.ToLower(resource))
		return true
	}
	return false
}

func setSent(key, resourceVersion, orchestrator, resource string) {
	KubernetesResourceCache.Set(key, resourceVersion, 0)
	sendExpVars.Add(resource, 1)
	tlmCacheMisses.Inc(orchestrator, strings.ToLower(resource))
}

// IncCacheHit counts a cache hit of a resource, which the ECS check also counts for its own cache.
func IncCacheHit(nodeType pkgorchestratormodel.NodeType) {
	cacheExpVars.Add(nodeType.String(), 1)
	tlmCacheHits.Inc(nodeType.Orchestrator(), strings.ToLower(nodeType.String()))
}

// IncCacheMiss counts a cache miss of a resource, which the ECS check also counts for its own cache.
func IncCacheMiss(nodeType pkgorchestratormodel.NodeType) {
	sendExpVars.Add(nodeType.String(), 1)
	tlmCacheMisses.Inc(nodeType.Orchestrator(), strings.ToLower(nodeType.String()))
}
