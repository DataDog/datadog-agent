// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sharding

// SharedNamespaces is the StoreInfo namespace of a namespaced store fed by a
// cluster-wide shared watch: it holds objects from every namespace the shard owns.
const SharedNamespaces = "*"

// StoreInfo describes an existing store, without copying its objects or metrics.
// An empty Namespace denotes a cluster-scoped resource.
type StoreInfo struct {
	Namespace   string  `json:"namespace"`
	GroupKind   string  `json:"group_kind"`
	APIResource string  `json:"api_resource"`
	Collector   string  `json:"collector"`
	HashKey     HashKey `json:"hash_key"`
	OwnerShard  int     `json:"owner_shard"`
	Objects     *int    `json:"objects,omitempty"`
	// Synced is set for stores fed by a shared watch: whether a full list
	// including this store has been delivered.
	Synced *bool `json:"synced,omitempty"`
}

// CheckSnapshot describes one KSM instance's hash-sharded store inventory.
// State distinguishes initialization and eager collection from an empty shard.
type CheckSnapshot struct {
	CheckID       string      `json:"check_id"`
	State         string      `json:"state"`
	ShardID       int         `json:"shard_id"`
	ShardCount    int         `json:"shard_count"`
	ShardCriteria []string    `json:"shard_criteria"`
	Stores        []StoreInfo `json:"stores"`
	// NamespaceLoad describes, per shared watch this instance subscribes
	// to, the namespace load it measures and the namespaces it excludes.
	NamespaceLoad []WatchNamespaceLoad `json:"namespace_load,omitempty"`
}

// Inspector is an optional check interface used by the local Agent API.
type Inspector interface {
	KSMShardingSnapshot() CheckSnapshot
}

// Ways a shared watch ranks the namespaces it may exclude.
const (
	// RankedByClusterLoad ranks with the load merged across runners by the
	// Cluster Agent.
	RankedByClusterLoad = "cluster"
	// RankedByLocalLoad ranks with the load this runner observes, when no
	// recent cluster-wide load is available.
	RankedByLocalLoad = "local"
)

// NamespaceWeight is the load measured in one namespace: its objects and a
// decayed count of its add, update and delete events.
type NamespaceWeight struct {
	Namespace string  `json:"namespace"`
	Objects   int     `json:"objects"`
	Events    float64 `json:"events"`
}

// WatchNamespaceLoad describes how a shared watch ranks the namespaces it
// excludes. Local lists the busiest namespaces it observes, the ones it
// reports to the Cluster Agent; Cluster the load merged across runners.
type WatchNamespaceLoad struct {
	Kind     string            `json:"kind"`
	RankedBy string            `json:"ranked_by"`
	Excluded []string          `json:"excluded"`
	Local    []NamespaceWeight `json:"local"`
	Cluster  []NamespaceWeight `json:"cluster,omitempty"`
}
