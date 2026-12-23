// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package store

import (
	"slices"
	"strings"

	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/kubestatemetrics/sharding"
)

// ResourceScope describes whether a Kubernetes resource is namespaced or
// cluster-scoped.
type ResourceScope uint8

const (
	// ResourceScopeUnknown indicates that discovery did not determine the scope.
	ResourceScopeUnknown ResourceScope = iota
	// ResourceScopeNamespaced indicates that the resource exists within a namespace.
	ResourceScopeNamespaced
	// ResourceScopeCluster indicates that the resource exists once per cluster.
	ResourceScopeCluster
)

// SharedWatchSource describes how a collector's stores are created and fed,
// so a single reflector can feed stores owned by several shards.
type SharedWatchSource struct {
	// Fingerprint identifies the watched data. Factories with equal
	// fingerprints must list, watch and decode identical objects; they then
	// share one reflector, and each keeps its own store.
	Fingerprint string
	// NewStore returns an empty store that generates this check's metrics.
	NewStore func() cache.Store
	// Start runs a reflector feeding a store until its context is cancelled.
	Start StartWatchFunc
}

type storeFactory struct {
	scope  ResourceScope
	source SharedWatchSource
}

// factoryKey distinguishes collectors that watch the same Kubernetes
// GroupKind. apiResource is used for colocation lookups, while collector
// keeps factories such as pods and pods_extended from replacing each other.
type factoryKey struct {
	groupKind   string
	apiResource string
	collector   string
}

// FactoryRegistry collects the enabled KSM collectors before a shard
// subscribes to their watches.
type FactoryRegistry struct {
	factories map[factoryKey]storeFactory
}

// NewStoreFactoryRegistry returns an empty store factory registry.
func NewStoreFactoryRegistry() *FactoryRegistry {
	return &FactoryRegistry{
		factories: make(map[factoryKey]storeFactory),
	}
}

// RegisterWatchSource adds a collector to the registry. Collector may be
// empty for the standard collector, or identify a custom collector for the
// same GroupKind, such as pods_extended.
func (r *FactoryRegistry) RegisterWatchSource(groupKind, apiResource, collector string, scope ResourceScope, source SharedWatchSource) {
	r.factories[factoryKey{groupKind: groupKind, apiResource: apiResource, collector: collector}] = storeFactory{
		scope:  scope,
		source: source,
	}
}

// ShardConfig describes the ownership rules for one hash shard.
type ShardConfig struct {
	ShardCriteria      []string
	ResourceColocation map[string]string
	ShardCount         int
	ShardID            int
}

// hashResource returns the resource portion of a hash key: the canonical
// collector of the factory's colocation group, or its GroupKind. Collector
// variants of a resource share it, so they always share an owner.
func hashResource(key factoryKey, resourceColocation map[string]string) string {
	if colocatedResource, found := resourceColocation[key.apiResource]; found {
		return colocatedResource
	}
	return key.groupKind
}

func sortStoreInfos(stores []sharding.StoreInfo) {
	slices.SortFunc(stores, func(a, b sharding.StoreInfo) int {
		if a.Namespace != b.Namespace {
			return strings.Compare(a.Namespace, b.Namespace)
		}
		if a.GroupKind != b.GroupKind {
			return strings.Compare(a.GroupKind, b.GroupKind)
		}
		if a.APIResource != b.APIResource {
			return strings.Compare(a.APIResource, b.APIResource)
		}
		return strings.Compare(a.Collector, b.Collector)
	})
}
