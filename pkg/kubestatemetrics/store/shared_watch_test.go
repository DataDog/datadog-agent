// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package store

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/kube-state-metrics/v2/pkg/metric"

	"github.com/DataDog/datadog-agent/pkg/kubestatemetrics/sharding"
)

// fakeWatch records every reflector the manager starts, so tests can drive
// the fan-out store the way a reflector would.
type fakeWatch struct {
	mu     sync.Mutex
	starts []fakeRun
}

type fakeRun struct {
	ctx       context.Context
	sink      cache.Store
	namespace string
	excluded  []string
}

func (f *fakeWatch) start(ctx context.Context, sink cache.Store, namespace string, excluded []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, fakeRun{ctx: ctx, sink: sink, namespace: namespace, excluded: excluded})
}

func (f *fakeWatch) runs() []fakeRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRun(nil), f.starts...)
}

func (f *fakeWatch) latest(t *testing.T) fakeRun {
	t.Helper()
	runs := f.runs()
	require.NotEmpty(t, runs)
	return runs[len(runs)-1]
}

func newCountingStore() *MetricsStore {
	return NewMetricsStore(func(interface{}) []metric.FamilyInterface { return nil }, "test")
}

func pod(namespace, name string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: namespace,
		Name:      name,
		UID:       types.UID(namespace + "/" + name),
	}}
}

func node(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name)}}
}

func onlyNamespace(namespace string) AcceptFunc {
	return func(ns string) bool { return ns == namespace }
}

func TestSharedWatchRoutesObjectsToOwners(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := &fakeWatch{}
		manager := newSharedWatchManager(t.Context(), time.Hour, time.Hour)
		a, b := newCountingStore(), newCountingStore()
		subA := manager.Subscribe("pods", "", watch.start, onlyNamespace("a"), a)
		// b joins a running watch; its restart is far in the future here.
		subB := manager.Subscribe("pods", "", watch.start, onlyNamespace("b"), b)

		require.Len(t, watch.runs(), 1, "one reflector serves every subscriber of a key")
		run := watch.latest(t)
		require.Empty(t, run.namespace, "shared watches are cluster-wide")

		require.False(t, subA.HasSynced())
		require.NoError(t, run.sink.Replace([]interface{}{pod("a", "1"), pod("a", "2"), pod("b", "1"), pod("c", "1")}, "1"))
		synctest.Wait()
		require.Equal(t, 2, a.ObjectCount())
		require.Equal(t, 1, b.ObjectCount())
		require.True(t, subA.HasSynced())
		require.True(t, subB.HasSynced())

		require.NoError(t, run.sink.Add(pod("b", "2")))
		synctest.Wait()
		require.NoError(t, run.sink.Delete(pod("a", "1")))
		require.NoError(t, run.sink.Add(pod("c", "2")))
		synctest.Wait()
		require.Equal(t, 1, a.ObjectCount())
		require.Equal(t, 2, b.ObjectCount())

		// A relist with nothing for a subscriber clears its stale objects.
		require.NoError(t, run.sink.Replace([]interface{}{pod("b", "1")}, "2"))
		synctest.Wait()
		require.Zero(t, a.ObjectCount())
		require.Equal(t, 1, b.ObjectCount())

		subB.Unsubscribe()
		require.NoError(t, run.sink.Add(pod("b", "3")))
		synctest.Wait()
		require.Equal(t, 1, b.ObjectCount(), "an unsubscribed sink receives nothing")
	})
}

func TestSharedWatchRoutesTombstonesByKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := &fakeWatch{}
		manager := newSharedWatchManager(t.Context(), time.Hour, time.Hour)
		a := newCountingStore()
		manager.Subscribe("pods", "", watch.start, onlyNamespace("a"), a)
		run := watch.latest(t)

		namespace, ok := objectNamespace(cache.DeletedFinalStateUnknown{Key: "a/1", Obj: pod("a", "1")})
		require.True(t, ok)
		require.Equal(t, "a", namespace)

		namespace, ok = objectNamespace(node("n1"))
		require.True(t, ok)
		require.Empty(t, namespace)

		require.NoError(t, run.sink.Add("not an object"), "objects without metadata are dropped, not fatal")
		synctest.Wait()
	})
}

func TestSharedWatchRestartsOnceForBatchedLateJoiners(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := &fakeWatch{}
		manager := newSharedWatchManager(t.Context(), 20*time.Millisecond, time.Hour)
		a := newCountingStore()
		manager.Subscribe("pods", "", watch.start, onlyNamespace("a"), a)
		first := watch.latest(t)
		require.NoError(t, first.sink.Replace([]interface{}{pod("a", "1")}, "1"))
		synctest.Wait()

		late := make([]*SharedWatchSubscription, 3)
		for i := range late {
			late[i] = manager.Subscribe("pods", "", watch.start, onlyNamespace(fmt.Sprintf("late-%d", i)), newCountingStore())
		}
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		require.Len(t, watch.runs(), 2)
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		require.Len(t, watch.runs(), 2, "late joiners within the delay share one restart")
		require.ErrorIs(t, first.ctx.Err(), context.Canceled)

		// The superseded reflector can no longer change subscriber contents.
		require.NoError(t, first.sink.Add(pod("a", "2")))
		synctest.Wait()
		require.Equal(t, 1, a.ObjectCount())

		second := watch.latest(t)
		require.NoError(t, second.sink.Replace([]interface{}{pod("a", "1"), pod("late-0", "1")}, "2"))
		synctest.Wait()
		require.True(t, late[0].HasSynced())
		require.Equal(t, 1, late[0].Sink().(*MetricsStore).ObjectCount())
	})
}

func TestSharedWatchStopsWhenIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := &fakeWatch{}
		manager := newSharedWatchManager(t.Context(), time.Hour, 10*time.Millisecond)
		sub := manager.Subscribe("pods", "", watch.start, onlyNamespace("a"), newCountingStore())
		run := watch.latest(t)

		sub.Unsubscribe()
		sub.Unsubscribe()
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		require.Zero(t, manager.WatchCount())
		require.ErrorIs(t, run.ctx.Err(), context.Canceled)

		// A new subscriber after the watch stopped starts a fresh reflector.
		manager.Subscribe("pods", "", watch.start, onlyNamespace("a"), newCountingStore())
		require.Len(t, watch.runs(), 2)
		require.NoError(t, watch.latest(t).ctx.Err())
	})
}

func TestSharedWatchStopsWithManagerContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		watch := &fakeWatch{}
		manager := newSharedWatchManager(ctx, time.Hour, time.Hour)
		manager.Subscribe("pods", "", watch.start, onlyNamespace("a"), newCountingStore())
		cancel()
		require.ErrorIs(t, watch.latest(t).ctx.Err(), context.Canceled)
	})
}

func sharedRegistry(watches map[string]*fakeWatch) *FactoryRegistry {
	registry := NewStoreFactoryRegistry()
	for _, factory := range []struct {
		groupKind, apiResource string
		scope                  ResourceScope
	}{
		{"core/Pod", "pods", ResourceScopeNamespaced},
		{"core/Node", "nodes", ResourceScopeCluster},
	} {
		watch := &fakeWatch{}
		watches[factory.groupKind] = watch
		registry.RegisterWatchSource(factory.groupKind, factory.apiResource, "", factory.scope, SharedWatchSource{
			Fingerprint: factory.groupKind,
			NewStore:    func() cache.Store { return newCountingStore() },
			Start:       watch.start,
		})
	}
	return registry
}

func TestSharedShardStoresPartitionObjectsAcrossShards(t *testing.T) {
	for _, criteria := range [][]string{
		{sharding.CriterionNamespace},
		{sharding.CriterionNamespace, sharding.CriterionResource},
		{sharding.CriterionResource},
	} {
		t.Run(fmt.Sprint(criteria), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const shardCount = 3
				watches := make(map[string]*fakeWatch)
				registry := sharedRegistry(watches)
				manager := newSharedWatchManager(t.Context(), time.Hour, time.Hour)

				shards := make([]*SharedShardStores, shardCount)
				for shardID := range shards {
					shards[shardID] = NewSharedShardStores(manager, registry, ShardConfig{
						ShardCriteria: criteria,
						ShardCount:    shardCount,
						ShardID:       shardID,
					}, []string{""})
				}
				require.LessOrEqual(t, manager.WatchCount(), 2, "one watch per collector, whatever the shard count")

				pods := make([]interface{}, 0)
				for i := 0; i < 40; i++ {
					pods = append(pods, pod(fmt.Sprintf("ns-%d", i), "p"))
				}
				require.NoError(t, watches["core/Pod"].latest(t).sink.Replace(pods, "1"))
				require.NoError(t, watches["core/Node"].latest(t).sink.Replace([]interface{}{node("n1"), node("n2")}, "1"))
				synctest.Wait()

				podTotal, nodeOwners := 0, 0
				for shardID, shard := range shards {
					for _, info := range shard.Inventory() {
						require.Equal(t, shardID, info.OwnerShard)
						require.NotNil(t, info.Synced)
						require.True(t, *info.Synced)
						switch info.GroupKind {
						case "core/Pod":
							require.Equal(t, sharding.SharedNamespaces, info.Namespace)
							podTotal += *info.Objects
						case "core/Node":
							require.Empty(t, info.Namespace)
							require.Equal(t, 2, *info.Objects)
							nodeOwners++
						}
					}
				}
				require.Equal(t, len(pods), podTotal, "every pod is owned by exactly one shard")
				require.Equal(t, 1, nodeOwners, "a cluster-scoped collector has one owner")
			})
		})
	}
}

func TestSharedShardStoresMatchPredictedOwnership(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		criteria := []string{sharding.CriterionNamespace, sharding.CriterionResource}
		colocation := map[string]string{"pods": "deployments"}
		const shardCount = 4

		for shardID := 0; shardID < shardCount; shardID++ {
			watches := make(map[string]*fakeWatch)
			registry := sharedRegistry(watches)
			config := ShardConfig{ShardCriteria: criteria, ResourceColocation: colocation, ShardCount: shardCount, ShardID: shardID}
			shared := NewSharedShardStores(newSharedWatchManager(t.Context(), time.Hour, time.Hour), registry, config, []string{""})

			pods := make([]interface{}, 0)
			expected := 0
			for i := 0; i < 50; i++ {
				namespace := fmt.Sprintf("ns-%d", i)
				pods = append(pods, pod(namespace, "p"))
				// Colocation replaces core/Pod with the canonical "deployments",
				// matching what `agent ksm-sharding predict` computes.
				key := sharding.NewHashKey(criteria, namespace, "deployments")
				if sharding.ShardResponsibleForKey(shardCount, key) == shardID {
					expected++
				}
			}
			require.NoError(t, watches["core/Pod"].latest(t).sink.Replace(pods, "1"))
			synctest.Wait()
			for _, entry := range shared.stores {
				if entry.key.groupKind == "core/Pod" {
					require.Equal(t, expected, entry.subscription.Sink().(*MetricsStore).ObjectCount())
				}
			}
		}
	})
}

func TestSharedShardStoresHonorNamespaceAllowlist(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watches := make(map[string]*fakeWatch)
		registry := sharedRegistry(watches)
		shard := NewSharedShardStores(newSharedWatchManager(t.Context(), time.Hour, time.Hour), registry, ShardConfig{
			ShardCriteria: []string{sharding.CriterionNamespace},
			ShardCount:    1,
		}, []string{"allowed"})

		require.NoError(t, watches["core/Pod"].latest(t).sink.Replace([]interface{}{pod("allowed", "1"), pod("other", "1")}, "1"))
		synctest.Wait()
		require.NoError(t, watches["core/Node"].latest(t).sink.Replace([]interface{}{node("n1")}, "1"))
		synctest.Wait()
		for _, info := range shard.Inventory() {
			require.Equal(t, 1, *info.Objects, "%s: only allowed namespaces, and cluster objects regardless", info.GroupKind)
		}

		shard.Close()
		shard.Close()
		require.Empty(t, shard.Snapshot())
	})
}

func TestSharedShardStoresShareWatchAcrossCollectorVariants(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		registry := NewStoreFactoryRegistry()
		watch := &fakeWatch{}
		for _, collector := range []string{"", "pods_extended"} {
			registry.RegisterWatchSource("core/Pod", "pods", collector, ResourceScopeNamespaced, SharedWatchSource{
				Fingerprint: "core/Pod|pods",
				NewStore:    func() cache.Store { return newCountingStore() },
				Start:       watch.start,
			})
		}

		manager := newSharedWatchManager(t.Context(), time.Hour, time.Hour)
		shards := make([]*SharedShardStores, 2)
		for shardID := range shards {
			shards[shardID] = NewSharedShardStores(manager, registry, ShardConfig{
				ShardCriteria: []string{sharding.CriterionNamespace, sharding.CriterionResource},
				ShardCount:    len(shards),
				ShardID:       shardID,
			}, []string{""})
		}
		require.Equal(t, 1, manager.WatchCount(), "pods and pods_extended share one watch")
		require.Len(t, watch.runs(), 1)

		pods := make([]interface{}, 0)
		for i := 0; i < 20; i++ {
			pods = append(pods, pod(fmt.Sprintf("ns-%d", i), "p"))
		}
		require.NoError(t, watch.latest(t).sink.Replace(pods, "1"))
		synctest.Wait()

		total := 0
		for _, shard := range shards {
			counts := make(map[string]int)
			for _, info := range shard.Inventory() {
				counts[info.Collector] = *info.Objects
			}
			require.Len(t, counts, 2, "each shard keeps a store per collector")
			require.Equal(t, counts[""], counts["pods_extended"], "both collectors on a shard see the same owned objects")
			total += counts[""]
		}
		require.Equal(t, len(pods), total)
	})
}

// recordingStore records each store call and holds it until gate is closed,
// standing in for a shard whose metric generation is slow.
type recordingStore struct {
	*MetricsStore
	gate chan struct{}

	mu    sync.Mutex
	calls []string
}

func newRecordingStore() *recordingStore {
	return &recordingStore{MetricsStore: newCountingStore(), gate: make(chan struct{})}
}

func (r *recordingStore) record(call string) {
	r.mu.Lock()
	r.calls = append(r.calls, call)
	r.mu.Unlock()
	<-r.gate
}

func (r *recordingStore) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

func describe(obj interface{}) string {
	p := obj.(*corev1.Pod)
	return p.Namespace + "/" + p.Name + "@" + p.ResourceVersion
}

func (r *recordingStore) Add(obj interface{}) error {
	r.record("add " + describe(obj))
	return r.MetricsStore.Add(obj)
}

func (r *recordingStore) Update(obj interface{}) error {
	r.record("update " + describe(obj))
	return r.MetricsStore.Update(obj)
}

func (r *recordingStore) Delete(obj interface{}) error {
	r.record("delete " + describe(obj))
	return r.MetricsStore.Delete(obj)
}

func (r *recordingStore) Replace(list []interface{}, resourceVersion string) error {
	r.record(fmt.Sprintf("replace %d", len(list)))
	return r.MetricsStore.Replace(list, resourceVersion)
}

func podVersion(namespace, name, resourceVersion string) *corev1.Pod {
	p := pod(namespace, name)
	p.ResourceVersion = resourceVersion
	return p
}

func acceptAll(string) bool { return true }

func TestSharedWatchSlowSubscriberDoesNotDelayOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := &fakeWatch{}
		manager := newSharedWatchManager(t.Context(), time.Hour, time.Hour)
		slow := newRecordingStore()
		fast := newCountingStore()
		manager.Subscribe("pods", "", watch.start, acceptAll, slow)
		manager.Subscribe("pods", "", watch.start, acceptAll, fast)
		run := watch.latest(t)

		// The slow worker is stuck on the first event. Far more events than
		// any fixed queue would hold must still not block the reflector.
		const events = 10000
		for i := 0; i < events; i++ {
			require.NoError(t, run.sink.Add(pod("a", strconv.Itoa(i))))
		}
		synctest.Wait()
		require.Equal(t, events, fast.ObjectCount(), "each subscriber applies events on its own goroutine")
		require.Zero(t, slow.ObjectCount())

		close(slow.gate)
		synctest.Wait()
		require.Equal(t, events, slow.ObjectCount(), "a slow subscriber catches up once unblocked")
	})
}

func TestSharedWatchMergesEventsPerObjectWhileBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := &fakeWatch{}
		manager := newSharedWatchManager(t.Context(), time.Hour, time.Hour)
		slow := newRecordingStore()
		manager.Subscribe("pods", "", watch.start, acceptAll, slow)
		run := watch.latest(t)

		require.NoError(t, run.sink.Add(podVersion("a", "busy", "1")))
		synctest.Wait() // the worker is now stuck applying a/busy

		require.NoError(t, run.sink.Add(podVersion("a", "1", "1")))
		require.NoError(t, run.sink.Update(podVersion("a", "1", "2")))
		require.NoError(t, run.sink.Update(podVersion("a", "1", "3")))
		require.NoError(t, run.sink.Add(podVersion("a", "2", "1")))
		require.NoError(t, run.sink.Delete(podVersion("a", "2", "2")))

		close(slow.gate)
		synctest.Wait()
		calls := slow.recorded()
		require.Equal(t, "add a/busy@1", calls[0])
		require.ElementsMatch(t, []string{"update a/1@3", "delete a/2@2"}, calls[1:],
			"only the latest event per object is applied, and deletes are kept")
		require.Equal(t, 2, slow.ObjectCount())
	})
}

func TestSharedWatchReplaceSupersedesPendingEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := &fakeWatch{}
		manager := newSharedWatchManager(t.Context(), time.Hour, time.Hour)
		slow := newRecordingStore()
		sub := manager.Subscribe("pods", "", watch.start, acceptAll, slow)
		run := watch.latest(t)

		require.NoError(t, run.sink.Add(podVersion("a", "busy", "1")))
		synctest.Wait()

		require.NoError(t, run.sink.Add(podVersion("a", "stale", "1")))
		require.NoError(t, run.sink.Replace([]interface{}{podVersion("a", "1", "5")}, "5"))
		require.NoError(t, run.sink.Add(podVersion("a", "2", "6")))
		require.False(t, sub.HasSynced(), "synced only once the worker has applied the list")

		close(slow.gate)
		synctest.Wait()
		require.Equal(t, []string{"add a/busy@1", "replace 1", "add a/2@6"}, slow.recorded(),
			"a list drops earlier pending events and is applied before later ones")
		require.True(t, sub.HasSynced())
		require.Equal(t, 2, slow.ObjectCount())
	})
}
