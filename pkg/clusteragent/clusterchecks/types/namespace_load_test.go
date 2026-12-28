// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package types

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// The shapes of NodeStatus and StatusResponse before NamespaceLoad.
type oldNodeStatus struct {
	LastChange int64    `json:"last_change"`
	NodeType   NodeType `json:"node_type,omitempty"`
	Group      string   `json:"group,omitempty"`
}

type oldStatusResponse struct {
	IsUpToDate bool `json:"isuptodate"`
}

func TestNamespaceLoadWireCompatibility(t *testing.T) {
	report := &NamespaceLoadReport{Kinds: map[string][]NamespaceLoad{"core/Pod": {{Namespace: "a", Objects: 2, Events: 1.5}}}}

	t.Run("new runner without load sends the old payload", func(t *testing.T) {
		newJSON, err := json.Marshal(NodeStatus{LastChange: 3, NodeType: NodeTypeCLCRunner, Group: "g"})
		require.NoError(t, err)
		oldJSON, err := json.Marshal(oldNodeStatus{LastChange: 3, NodeType: NodeTypeCLCRunner, Group: "g"})
		require.NoError(t, err)
		require.JSONEq(t, string(oldJSON), string(newJSON))
	})

	t.Run("old Cluster Agent ignores the load", func(t *testing.T) {
		data, err := json.Marshal(NodeStatus{LastChange: 3, NamespaceLoad: report})
		require.NoError(t, err)
		var old oldNodeStatus
		require.NoError(t, json.Unmarshal(data, &old))
		require.Equal(t, oldNodeStatus{LastChange: 3}, old)
	})

	t.Run("old runner sends no load", func(t *testing.T) {
		var status NodeStatus
		require.NoError(t, json.Unmarshal([]byte(`{"last_change":3,"node_type":1}`), &status))
		require.Nil(t, status.NamespaceLoad)
	})

	t.Run("new runner reads the load", func(t *testing.T) {
		data, err := json.Marshal(NodeStatus{LastChange: 3, NamespaceLoad: report})
		require.NoError(t, err)
		var status NodeStatus
		require.NoError(t, json.Unmarshal(data, &status))
		require.Equal(t, report, status.NamespaceLoad)
	})

	t.Run("responses", func(t *testing.T) {
		data, err := json.Marshal(StatusResponse{IsUpToDate: true})
		require.NoError(t, err)
		require.JSONEq(t, `{"isuptodate":true}`, string(data), "a response without load is unchanged")

		data, err = json.Marshal(StatusResponse{IsUpToDate: true, NamespaceLoad: report})
		require.NoError(t, err)
		var old oldStatusResponse
		require.NoError(t, json.Unmarshal(data, &old))
		require.True(t, old.IsUpToDate, "an old runner ignores the load")

		var fromOld StatusResponse
		require.NoError(t, json.Unmarshal([]byte(`{"isuptodate":true}`), &fromOld))
		require.Nil(t, fromOld.NamespaceLoad, "an old Cluster Agent returns no load")
	})
}

func TestTopNamespaceLoad(t *testing.T) {
	loads := []NamespaceLoad{{Namespace: "b", Objects: 1}, {Namespace: "c", Events: 5}, {Namespace: "a", Objects: 1}}
	require.Equal(t, []NamespaceLoad{{Namespace: "c", Events: 5}, {Namespace: "a", Objects: 1}}, TopNamespaceLoad(loads, 2))
}

type fakeExchanger struct{}

func (fakeExchanger) NamespaceLoadReport() *NamespaceLoadReport    { return nil }
func (fakeExchanger) SetClusterNamespaceLoad(*NamespaceLoadReport) {}

func TestNamespaceLoadExchangerRegistration(t *testing.T) {
	t.Cleanup(func() { SetNamespaceLoadExchanger(nil) })
	require.Nil(t, GetNamespaceLoadExchanger())
	SetNamespaceLoadExchanger(fakeExchanger{})
	require.Equal(t, fakeExchanger{}, GetNamespaceLoadExchanger())
	SetNamespaceLoadExchanger(nil)
	require.Nil(t, GetNamespaceLoadExchanger())
}
