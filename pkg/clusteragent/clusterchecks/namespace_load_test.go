// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
)

func loadReport(kind string, loads ...types.NamespaceLoad) *types.NamespaceLoadReport {
	return &types.NamespaceLoadReport{Kinds: map[string][]types.NamespaceLoad{kind: loads}}
}

func TestNamespaceLoadStoreMergesWithMax(t *testing.T) {
	s := newNamespaceLoadStore()
	s.report("runner1", loadReport("core/Pod", types.NamespaceLoad{Namespace: "a", Objects: 10, Events: 1}))
	s.report("runner1", &types.NamespaceLoadReport{Kinds: map[string][]types.NamespaceLoad{
		"core/Pod":       {{Namespace: "a", Objects: 10, Events: 1}},
		"core/ConfigMap": {{Namespace: "x", Objects: 7}},
	}})
	merged := s.report("runner2", loadReport("core/Pod",
		types.NamespaceLoad{Namespace: "a", Objects: 8, Events: 4},
		types.NamespaceLoad{Namespace: "b", Objects: 1},
	))

	require.Equal(t, &types.NamespaceLoadReport{Kinds: map[string][]types.NamespaceLoad{
		"core/Pod": {{Namespace: "a", Objects: 10, Events: 4}, {Namespace: "b", Objects: 1}},
	}}, merged, "each field takes the max across runners; only the reported kinds come back")

	require.Len(t, s.merged().Kinds, 2, "the state lists every kind")
}

func TestNamespaceLoadStoreExpiresRunners(t *testing.T) {
	now := time.Now()
	s := newNamespaceLoadStore()
	s.now = func() time.Time { return now }
	s.report("old", loadReport("core/Pod", types.NamespaceLoad{Namespace: "a", Objects: 100}))

	now = now.Add(namespaceLoadExpiry + time.Second)
	merged := s.report("fresh", loadReport("core/Pod", types.NamespaceLoad{Namespace: "b", Objects: 1}))
	require.Equal(t, []types.NamespaceLoad{{Namespace: "b", Objects: 1}}, merged.Kinds["core/Pod"], "a runner that stopped reporting is dropped")
	require.NotContains(t, s.runners, "old")

	s.remove("fresh")
	require.Nil(t, s.merged())
}

func TestNamespaceLoadStoreBounds(t *testing.T) {
	s := newNamespaceLoadStore()
	kinds := make(map[string][]types.NamespaceLoad)
	for k := 0; k < types.MaxNamespaceLoadKinds+5; k++ {
		var loads []types.NamespaceLoad
		for n := 0; n < types.MaxNamespaceLoadPerKind+5; n++ {
			loads = append(loads, types.NamespaceLoad{Namespace: fmt.Sprintf("ns%d", n), Objects: n})
		}
		kinds[fmt.Sprintf("kind%d", k)] = loads
	}
	merged := s.report("runner", &types.NamespaceLoadReport{Kinds: kinds})
	require.Len(t, merged.Kinds, types.MaxNamespaceLoadKinds)
	for _, loads := range merged.Kinds {
		require.Len(t, loads, types.MaxNamespaceLoadPerKind)
		require.Equal(t, types.MaxNamespaceLoadPerKind+4, loads[0].Objects, "the busiest namespaces are kept")
	}
}

func TestPostStatusExchangesNamespaceLoad(t *testing.T) {
	d := newGroupDispatcher(t, "")
	h := &Handler{dispatcher: d}

	response := h.PostStatus("runner1", "10.0.0.1", types.NodeStatus{NodeType: types.NodeTypeCLCRunner})
	require.Nil(t, response.NamespaceLoad, "a status without load gets the old response")

	response = h.PostStatus("runner1", "10.0.0.1", types.NodeStatus{
		NodeType:      types.NodeTypeCLCRunner,
		NamespaceLoad: loadReport("core/Pod", types.NamespaceLoad{Namespace: "a", Objects: 3}),
	})
	require.Equal(t, loadReport("core/Pod", types.NamespaceLoad{Namespace: "a", Objects: 3}), response.NamespaceLoad)

	state, err := d.getState(false)
	require.NoError(t, err)
	require.Equal(t, response.NamespaceLoad, state.NamespaceLoad, "the merged load is inspectable in the state")

	// An expired runner's load goes with it.
	d.store.nodes["runner1"].heartbeat = 0
	d.expireNodes()
	state, err = d.getState(false)
	require.NoError(t, err)
	require.Nil(t, state.NamespaceLoad)
}
