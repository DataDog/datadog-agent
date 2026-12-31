// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package processor

import (
	"time"

	"github.com/patrickmn/go-cache"
	"k8s.io/apimachinery/pkg/types"

	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
)

const (
	defaultExpire = 3 * time.Minute
	defaultPurge  = 30 * time.Second
)

// resourceCache holds the versions of the sent ECS resources.
var resourceCache = cache.New(defaultExpire, defaultPurge)

// SkipResource reports whether the resource was already sent with this version, and records the version otherwise.
// It counts the hits and misses in the orchestrator cache telemetry, like the Kubernetes collection.
func SkipResource(uid types.UID, resourceVersion string, nodeType pkgorchestratormodel.NodeType) bool {
	cacheKey := string(uid)
	value, hit := resourceCache.Get(cacheKey)

	if !hit {
		resourceCache.Set(cacheKey, resourceVersion, 0)
		orchestrator.IncCacheMiss(nodeType)
		return false
	} else if value != resourceVersion {
		orchestrator.IncCacheMiss(nodeType)
		resourceCache.Set(cacheKey, resourceVersion, 0)
		return false
	}
	orchestrator.IncCacheHit(nodeType)
	return true
}
