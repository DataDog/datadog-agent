// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package store

import (
	"maps"
	"slices"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/kubestatemetrics/sharding"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

type sharedShardStore struct {
	key          factoryKey
	scope        ResourceScope
	hashKey      sharding.HashKey // set when ownership does not depend on namespace
	subscription *SharedWatchSubscription
}

// SharedShardStores holds one store per collector this shard may own, each fed
// by a process-wide cluster-wide watch from a SharedWatchManager.
type SharedShardStores struct {
	shardID int

	mu     sync.Mutex
	stores []sharedShardStore
}

// NewSharedShardStores subscribes this shard to the shared watches it needs.
// namespaces restricts namespaced objects; a single empty entry allows all.
//
// A collector is skipped when ownership does not depend on namespace and
// another shard owns it, as for cluster-scoped resources or resource-only
// criteria. Otherwise the shard subscribes and filters by namespace.
func NewSharedShardStores(manager *SharedWatchManager, registry *FactoryRegistry, config ShardConfig, namespaces []string) *SharedShardStores {
	s := &SharedShardStores{shardID: config.ShardID}
	if manager == nil || registry == nil {
		log.Error("cannot construct shared shard stores without a watch manager and factory registry")
		return s
	}

	criteria := slices.Clone(config.ShardCriteria)
	colocation := maps.Clone(config.ResourceColocation)
	namespaceSharded := slices.Contains(criteria, sharding.CriterionNamespace)
	allowed := namespaceFilter(namespaces)

	for key, factory := range registry.factories {
		resource := hashResource(key, colocation)
		entry := sharedShardStore{key: key, scope: factory.scope}

		var accept AcceptFunc
		switch {
		case factory.scope == ResourceScopeCluster || !namespaceSharded:
			entry.hashKey = sharding.NewHashKey(criteria, "", resource)
			if sharding.ShardResponsibleForKey(config.ShardCount, entry.hashKey) != config.ShardID {
				continue
			}
			if factory.scope == ResourceScopeCluster {
				accept = func(string) bool { return true }
			} else {
				accept = allowed
			}
		default:
			shardCount, shardID := config.ShardCount, config.ShardID
			accept = func(namespace string) bool {
				if !allowed(namespace) {
					return false
				}
				key := sharding.NewHashKey(criteria, namespace, resource)
				return sharding.ShardResponsibleForKey(shardCount, key) == shardID
			}
		}

		entry.subscription = manager.Subscribe(factory.source.Fingerprint, key.groupKind, factory.source.Start, accept, factory.source.NewStore())
		s.stores = append(s.stores, entry)
	}
	return s
}

func namespaceFilter(namespaces []string) AcceptFunc {
	if len(namespaces) == 0 || (len(namespaces) == 1 && namespaces[0] == corev1.NamespaceAll) {
		return func(string) bool { return true }
	}
	enabled := make(map[string]struct{}, len(namespaces))
	for _, namespace := range namespaces {
		enabled[namespace] = struct{}{}
	}
	return func(namespace string) bool {
		_, found := enabled[namespace]
		return found
	}
}

// Snapshot returns the stores active when the snapshot is taken.
func (s *SharedShardStores) Snapshot() []cache.Store {
	s.mu.Lock()
	defer s.mu.Unlock()
	stores := make([]cache.Store, 0, len(s.stores))
	for _, entry := range s.stores {
		stores = append(stores, entry.subscription.Sink())
	}
	return stores
}

// Inventory describes the stores without copying their contents. Namespaced stores use the
// sharding.SharedNamespaces namespace and an empty hash key when ownership
// varies by namespace.
func (s *SharedShardStores) Inventory() []sharding.StoreInfo {
	s.mu.Lock()
	stores := make([]sharding.StoreInfo, 0, len(s.stores))
	for _, entry := range s.stores {
		info := sharding.StoreInfo{
			GroupKind:   entry.key.groupKind,
			APIResource: entry.key.apiResource,
			Collector:   entry.key.collector,
			HashKey:     entry.hashKey,
			OwnerShard:  s.shardID,
		}
		if entry.scope != ResourceScopeCluster {
			info.Namespace = sharding.SharedNamespaces
		}
		synced := entry.subscription.HasSynced()
		info.Synced = &synced
		if counter, ok := entry.subscription.Sink().(interface{ ObjectCount() int }); ok {
			count := counter.ObjectCount()
			info.Objects = &count
		}
		stores = append(stores, info)
	}
	s.mu.Unlock()
	sortStoreInfos(stores)
	return stores
}

// NamespaceLoad describes the namespace load measured by the shared watches
// feeding these stores, and the namespaces each excludes.
func (s *SharedShardStores) NamespaceLoad() []sharding.WatchNamespaceLoad {
	s.mu.Lock()
	var watches []*sharedWatch
	for _, entry := range s.stores {
		if w := entry.subscription.watch; w.kind != "" && !slices.Contains(watches, w) {
			watches = append(watches, w)
		}
	}
	s.mu.Unlock()
	if len(watches) == 0 {
		return nil
	}

	m := watches[0].manager
	m.mu.Lock()
	now := m.now()
	loads := make([]sharding.WatchNamespaceLoad, 0, len(watches))
	for _, w := range watches {
		loads = append(loads, w.namespaceLoadSnapshot(now))
	}
	m.mu.Unlock()
	slices.SortFunc(loads, func(a, b sharding.WatchNamespaceLoad) int { return strings.Compare(a.Kind, b.Kind) })
	return loads
}

// Close unsubscribes every store. Close is idempotent.
func (s *SharedShardStores) Close() {
	s.mu.Lock()
	stores := s.stores
	s.stores = nil
	s.mu.Unlock()
	for _, entry := range stores {
		entry.subscription.Unsubscribe()
	}
}
