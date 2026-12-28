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
	"k8s.io/apimachinery/pkg/fields"
)

func TestNamespaceExclusionFieldSelector(t *testing.T) {
	require.Empty(t, NamespaceExclusionFieldSelector("", nil))
	require.Equal(t, "spec.nodeName=", NamespaceExclusionFieldSelector("spec.nodeName=", nil))
	require.Equal(t, "metadata.namespace!=a,metadata.namespace!=b", NamespaceExclusionFieldSelector("", []string{"a", "b"}))

	selector := NamespaceExclusionFieldSelector("spec.nodeName=", []string{"a", "b"})
	require.Equal(t, "spec.nodeName=,metadata.namespace!=a,metadata.namespace!=b", selector)
	parsed, err := fields.ParseSelector(selector)
	require.NoError(t, err)
	require.True(t, parsed.Matches(fields.Set{"spec.nodeName": "", "metadata.namespace": "c"}))
	require.False(t, parsed.Matches(fields.Set{"spec.nodeName": "", "metadata.namespace": "a"}))
	require.False(t, parsed.Matches(fields.Set{"spec.nodeName": "n1", "metadata.namespace": "c"}))
}

func TestNamespacesToExclude(t *testing.T) {
	counts := map[string]float64{"": 7, "a": 1, "b": 5, "c": 3, "d": 3, "own": 9}
	accepts := []AcceptFunc{onlyNamespace("own"), onlyNamespace("a")}

	require.Equal(t, []string{"b", "c", "d"}, namespacesToExclude(counts, accepts, 10, nil),
		"cluster-scoped objects and owned namespaces are never excluded")
	require.Equal(t, []string{"b", "c"}, namespacesToExclude(counts, accepts, 2, nil),
		"over the limit, the namespaces with the most objects win, ties by name")
	require.Nil(t, namespacesToExclude(counts, nil, 10, nil), "a watch without subscribers excludes nothing")
	require.Nil(t, namespacesToExclude(counts, accepts, 0, nil))
	require.Equal(t, []string{"b", "d"}, namespacesToExclude(counts, accepts, 2, []string{"d"}),
		"an excluded namespace keeps its slot against a slightly busier one")
	require.Equal(t, []string{"b", "c"}, namespacesToExclude(counts, accepts, 2, []string{"a"}),
		"an owned namespace is never excluded, even if it was")
}

func TestSharedWatchExcludesUnownedNamespaces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := &fakeWatch{}
		manager := newSharedWatchManager(t.Context(), 10*time.Millisecond, time.Hour)
		manager.exclusionRefreshInterval = time.Minute
		a := newCountingStore()
		manager.Subscribe("pods", "", watch.start, onlyNamespace("a"), a)

		first := watch.latest(t)
		require.Empty(t, first.excluded, "nothing is known before the first list")
		require.NoError(t, first.sink.Replace([]interface{}{pod("a", "1"), pod("b", "1"), pod("b", "2"), pod("c", "1")}, "1"))
		synctest.Wait()
		require.Equal(t, 1, a.ObjectCount())

		// The first list restarts the watch with the exclusions right away.
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		require.Len(t, watch.runs(), 2)
		second := watch.latest(t)
		require.Equal(t, []string{"b", "c"}, second.excluded)

		// A list without the excluded namespaces does not restart again.
		require.NoError(t, second.sink.Replace([]interface{}{pod("a", "1")}, "2"))
		synctest.Wait()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		require.Len(t, watch.runs(), 2, "excluded namespaces stay known while they are excluded")
		require.Equal(t, 1, a.ObjectCount())

		// A new namespace that no subscriber owns is excluded at the next refresh.
		require.NoError(t, second.sink.Add(pod("d", "1")))
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		require.Len(t, watch.runs(), 3, "the refresh interval has already passed")
		require.Equal(t, []string{"b", "c", "d"}, watch.latest(t).excluded)
	})
}

func TestSharedWatchExclusionRefreshIsRateLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := &fakeWatch{}
		manager := newSharedWatchManager(t.Context(), 10*time.Millisecond, time.Hour)
		manager.exclusionRefreshInterval = time.Minute
		manager.Subscribe("pods", "", watch.start, onlyNamespace("a"), newCountingStore())
		require.NoError(t, watch.latest(t).sink.Replace([]interface{}{pod("a", "1"), pod("b", "1")}, "1"))
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		require.Len(t, watch.runs(), 2)

		require.NoError(t, watch.latest(t).sink.Add(pod("c", "1")))
		synctest.Wait()
		require.Len(t, watch.runs(), 2, "a restart waits for the refresh interval")

		time.Sleep(time.Minute + 10*time.Millisecond)
		synctest.Wait()
		require.Len(t, watch.runs(), 3)
		require.Equal(t, []string{"b", "c"}, watch.latest(t).excluded)
	})
}

func TestSharedWatchExclusionsFollowSubscribers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := &fakeWatch{}
		manager := newSharedWatchManager(t.Context(), 10*time.Millisecond, time.Hour)
		manager.exclusionRefreshInterval = time.Minute
		manager.Subscribe("pods", "", watch.start, onlyNamespace("a"), newCountingStore())
		require.NoError(t, watch.latest(t).sink.Replace([]interface{}{pod("a", "1"), pod("b", "1"), pod("c", "1")}, "1"))
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, []string{"b", "c"}, watch.latest(t).excluded)

		// A subscriber that owns b joins: the restart stops excluding b.
		b := newCountingStore()
		subB := manager.Subscribe("pods", "", watch.start, onlyNamespace("b"), b)
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		run := watch.latest(t)
		require.Equal(t, []string{"c"}, run.excluded)
		require.NoError(t, run.sink.Replace([]interface{}{pod("a", "1"), pod("b", "1")}, "2"))
		synctest.Wait()
		require.Equal(t, 1, b.ObjectCount())
		runs := len(watch.runs())

		// When it leaves, b is excluded again after the refresh interval.
		subB.Unsubscribe()
		synctest.Wait()
		require.Len(t, watch.runs(), runs)
		time.Sleep(time.Minute + 10*time.Millisecond)
		synctest.Wait()
		require.Len(t, watch.runs(), runs+1)
		require.Equal(t, []string{"b", "c"}, watch.latest(t).excluded)
	})
}

func TestSharedWatchNeverExcludesClusterScopedObjects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := &fakeWatch{}
		manager := newSharedWatchManager(t.Context(), 10*time.Millisecond, time.Hour)
		nodes := newCountingStore()
		manager.Subscribe("nodes", "", watch.start, func(string) bool { return true }, nodes)
		require.NoError(t, watch.latest(t).sink.Replace([]interface{}{node("n1"), node("n2")}, "1"))
		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, watch.runs(), 1)
		require.Equal(t, 2, nodes.ObjectCount())
	})
}

func TestSharedWatchCapsExcludedNamespaces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		watch := &fakeWatch{}
		manager := newSharedWatchManager(t.Context(), 10*time.Millisecond, time.Hour)
		manager.maxExcludedNamespaces = 1
		a := newCountingStore()
		manager.Subscribe("pods", "", watch.start, onlyNamespace("a"), a)
		require.NoError(t, watch.latest(t).sink.Replace([]interface{}{pod("a", "1"), pod("b", "1"), pod("c", "1"), pod("c", "2")}, "1"))
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		run := watch.latest(t)
		require.Equal(t, []string{"c"}, run.excluded, "the namespace with the most objects is excluded first")

		// Namespaces beyond the cap still arrive and are dropped.
		require.NoError(t, run.sink.Replace([]interface{}{pod("a", "1"), pod("b", "1")}, "2"))
		synctest.Wait()
		require.Equal(t, 1, a.ObjectCount())
	})
}
