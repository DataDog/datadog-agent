// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package store

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/kubestatemetrics/sharding"
)

func TestCollectorVariantsHashOnTheirResource(t *testing.T) {
	standard := hashResource(factoryKey{groupKind: "core/Pod", apiResource: "pods"}, nil)
	extended := hashResource(factoryKey{groupKind: "core/Pod", apiResource: "pods", collector: "pods_extended"}, nil)
	require.Equal(t, "core/Pod", standard)
	require.Equal(t, standard, extended)
}

func TestColocatedResourcesUseCanonicalCollector(t *testing.T) {
	colocation := map[string]string{
		"deployments": "deployments",
		"replicasets": "deployments",
	}

	deployment := hashResource(factoryKey{groupKind: "apps/Deployment", apiResource: "deployments"}, colocation)
	extendedDeployment := hashResource(factoryKey{groupKind: "apps/Deployment", apiResource: "deployments", collector: "deployments_extended"}, colocation)
	replicaSet := hashResource(factoryKey{groupKind: "apps/ReplicaSet", apiResource: "replicasets"}, colocation)

	require.Equal(t, "deployments", deployment)
	require.Equal(t, deployment, extendedDeployment)
	require.Equal(t, deployment, replicaSet)
	require.Equal(t, sharding.HashKey("default|deployments"), sharding.NewHashKey([]string{"namespace", "resource"}, "default", replicaSet))
}

func TestRegistryKeepsCollectorVariants(t *testing.T) {
	registry := NewStoreFactoryRegistry()
	for _, collector := range []string{"", "pods_extended"} {
		registry.RegisterWatchSource("core/Pod", "pods", collector, ResourceScopeNamespaced, SharedWatchSource{Fingerprint: "pods"})
	}
	require.Len(t, registry.factories, 2)
}

func TestSharedShardStoresCopyShardConfig(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := &fakeWatch{}
		registry := NewStoreFactoryRegistry()
		registry.RegisterWatchSource("core/Pod", "pods", "", ResourceScopeNamespaced, SharedWatchSource{
			Fingerprint: "pods",
			NewStore:    func() cache.Store { return newCountingStore() },
			Start:       watch.start,
		})

		criteria := []string{sharding.CriterionNamespace}
		colocation := map[string]string{}
		shard := NewSharedShardStores(newSharedWatchManager(t.Context(), time.Hour, time.Hour), registry, ShardConfig{
			ShardCriteria:      criteria,
			ResourceColocation: colocation,
			ShardCount:         1,
		}, []string{""})

		// Mutating the caller's config must not change which objects the shard owns.
		criteria[0] = sharding.CriterionResource
		colocation["pods"] = "nodes"

		require.NoError(t, watch.latest(t).sink.Replace([]interface{}{pod("a", "1"), pod("b", "1")}, "1"))
		synctest.Wait()
		inventory := shard.Inventory()
		require.Len(t, inventory, 1)
		require.Equal(t, 2, *inventory[0].Objects)
	})
}

func TestSharedShardStoresWithoutManager(t *testing.T) {
	shard := NewSharedShardStores(nil, NewStoreFactoryRegistry(), ShardConfig{ShardCount: 1}, nil)
	require.Empty(t, shard.Snapshot())
	require.Empty(t, shard.Inventory())
	shard.Close()
}
