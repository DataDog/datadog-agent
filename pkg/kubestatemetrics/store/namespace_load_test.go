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

	cctypes "github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	"github.com/DataDog/datadog-agent/pkg/kubestatemetrics/sharding"
)

func reportedNamespaces(report *cctypes.NamespaceLoadReport, kind string) map[string]cctypes.NamespaceLoad {
	if report == nil {
		return nil
	}
	loads := make(map[string]cctypes.NamespaceLoad)
	for _, load := range report.Kinds[kind] {
		loads[load.Namespace] = load
	}
	return loads
}

func TestNamespaceLoadDecays(t *testing.T) {
	start := time.Now()
	load := &namespaceLoad{}
	load.recordEvent(opAdd, start)
	load.recordEvent(opUpdate, start)
	require.Equal(t, 1, load.objects)
	require.InDelta(t, 2, load.decayedEvents(start), 1e-9)
	require.InDelta(t, 1, load.decayedEvents(start.Add(namespaceEventHalfLife)), 1e-9, "events halve every half-life")
	require.InDelta(t, 3, load.score(start), 1e-9, "the score adds objects and events")

	load.recordEvent(opDelete, start.Add(namespaceEventHalfLife))
	require.Equal(t, 0, load.objects)
	require.InDelta(t, 2, load.decayedEvents(start.Add(namespaceEventHalfLife)), 1e-9)
	require.False(t, load.gone(start.Add(namespaceEventHalfLife)))
	require.True(t, load.gone(start.Add(5*namespaceEventHalfLife)), "an empty namespace without recent events looks deleted")
}

func TestSharedWatchReportsObservedNamespaceLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := &fakeWatch{}
		manager := newSharedWatchManager(t.Context(), 10*time.Millisecond, time.Hour)
		require.Nil(t, manager.NamespaceLoadReport(), "no watch, no report")

		manager.Subscribe("pods", "core/Pod", watch.start, onlyNamespace("a"), newCountingStore())
		manager.Subscribe("unlabelled", "", (&fakeWatch{}).start, onlyNamespace("a"), newCountingStore())
		run := watch.latest(t)
		require.NoError(t, run.sink.Replace([]interface{}{pod("a", "1"), pod("b", "1"), pod("b", "2")}, "1"))
		require.NoError(t, run.sink.Update(pod("a", "1")))
		require.NoError(t, run.sink.Update(pod("a", "1")))
		synctest.Wait()

		report := manager.NamespaceLoadReport()
		require.Len(t, report.Kinds, 1, "only labelled watches report")
		loads := reportedNamespaces(report, "core/Pod")
		require.Equal(t, cctypes.NamespaceLoad{Namespace: "a", Objects: 1, Events: 2}, loads["a"])
		require.Equal(t, cctypes.NamespaceLoad{Namespace: "b", Objects: 2}, loads["b"])

		// Once b is excluded, its count is frozen and is not reported.
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, []string{"b"}, watch.latest(t).excluded)
		loads = reportedNamespaces(manager.NamespaceLoadReport(), "core/Pod")
		require.Contains(t, loads, "a")
		require.NotContains(t, loads, "b")
	})
}

func TestSharedWatchDropsDeletedNamespaces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := &fakeWatch{}
		manager := newSharedWatchManager(t.Context(), 10*time.Millisecond, time.Hour)
		manager.Subscribe("pods", "core/Pod", watch.start, acceptAll, newCountingStore())
		run := watch.latest(t)
		require.NoError(t, run.sink.Replace([]interface{}{pod("a", "1"), pod("b", "1")}, "1"))
		require.NoError(t, run.sink.Delete(pod("b", "1")))
		synctest.Wait()

		loads := reportedNamespaces(manager.NamespaceLoadReport(), "core/Pod")
		require.Equal(t, cctypes.NamespaceLoad{Namespace: "b", Events: 1}, loads["b"], "a deletion is load until it decays")

		time.Sleep(5 * namespaceEventHalfLife)
		loads = reportedNamespaces(manager.NamespaceLoadReport(), "core/Pod")
		require.NotContains(t, loads, "b", "an empty namespace without events is dropped")
		require.Equal(t, 1, loads["a"].Objects, "a namespace with objects stays")
	})
}

func TestSharedWatchRanksExclusionsWithClusterLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := &fakeWatch{}
		manager := newSharedWatchManager(t.Context(), 10*time.Millisecond, time.Hour)
		manager.maxExcludedNamespaces = 1
		manager.Subscribe("pods", "core/Pod", watch.start, onlyNamespace("a"), newCountingStore())
		require.NoError(t, watch.latest(t).sink.Replace([]interface{}{
			pod("a", "1"), pod("b", "1"), pod("b", "2"), pod("b", "3"), pod("c", "1"),
		}, "1"))
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, []string{"b"}, watch.latest(t).excluded, "without cluster load, local object counts rank")

		// Another runner sees c churn. The change waits for the refresh interval.
		manager.SetClusterNamespaceLoad(&cctypes.NamespaceLoadReport{Kinds: map[string][]cctypes.NamespaceLoad{
			"core/Pod": {{Namespace: "c", Objects: 1, Events: 50}},
		}})
		synctest.Wait()
		require.Len(t, watch.runs(), 2)
		time.Sleep(defaultExclusionRefreshInterval + time.Second)
		synctest.Wait()
		require.Len(t, watch.runs(), 3)
		require.Equal(t, []string{"c"}, watch.latest(t).excluded,
			"the cluster-wide load wins, and b, excluded but unreported, scores 0")

		// Without a fresh cluster-wide load, the ranking falls back to local load.
		time.Sleep(clusterNamespaceLoadTTL)
		manager.SetClusterNamespaceLoad(nil)
		time.Sleep(defaultExclusionRefreshInterval + time.Second)
		synctest.Wait()
		require.Equal(t, []string{"b"}, watch.latest(t).excluded)
	})
}

func TestSharedShardStoresNamespaceLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := &fakeWatch{}
		manager := newSharedWatchManager(t.Context(), 10*time.Millisecond, time.Hour)
		registry := NewStoreFactoryRegistry()
		registry.RegisterWatchSource("core/Pod", "pods", "", ResourceScopeNamespaced, SharedWatchSource{
			Fingerprint: "pods",
			NewStore:    func() cache.Store { return newCountingStore() },
			Start:       watch.start,
		})
		stores := NewSharedShardStores(manager, registry, ShardConfig{ShardCriteria: []string{sharding.CriterionNamespace}, ShardCount: 1}, nil)
		defer stores.Close()
		require.NoError(t, watch.latest(t).sink.Replace([]interface{}{pod("a", "1")}, "1"))
		synctest.Wait()

		loads := stores.NamespaceLoad()
		require.Len(t, loads, 1)
		require.Equal(t, "core/Pod", loads[0].Kind)
		require.Equal(t, sharding.RankedByLocalLoad, loads[0].RankedBy)
		require.Equal(t, []sharding.NamespaceWeight{{Namespace: "a", Objects: 1}}, loads[0].Local)
		require.Empty(t, loads[0].Cluster)

		manager.SetClusterNamespaceLoad(&cctypes.NamespaceLoadReport{Kinds: map[string][]cctypes.NamespaceLoad{
			"core/Pod": {{Namespace: "a", Objects: 3}},
		}})
		loads = stores.NamespaceLoad()
		require.Equal(t, sharding.RankedByClusterLoad, loads[0].RankedBy)
		require.Equal(t, []sharding.NamespaceWeight{{Namespace: "a", Objects: 3}}, loads[0].Cluster)
	})
}
