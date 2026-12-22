// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package benchmarkeks

import (
	"fmt"
	"strings"

	"github.com/samber/lo"
)

// KSMConfig is a configuration of the kubernetes_state_core check of both Agent
// installations. Each installation keeps a single cluster checks runner, which runs all the
// KSM instances the Cluster Agent dispatches: the Cluster Agent shards the check whatever the
// number of runners, and a single runner leaves no placement to differ between installations.
type KSMConfig struct {
	// Name selects the configuration, e.g. in E2E_BENCHMARKEKS_KSM_CONFIG.
	Name string
	// Description describes the configuration in the report.
	Description string
	// ShardingEnabled sets datadog.kubeStateMetricsCore.shardingEnabled: the Cluster Agent
	// splits the check into a pods, a nodes and an others instance, each a cluster check.
	ShardingEnabled bool
	// PodCollectionMode sets datadog.kubeStateMetricsCore.podCollectionMode. With
	// "node_kubelet", the cluster side leaves the scheduled pods to a pods-only instance on
	// each node Agent, and collects the cluster aggregates in a cluster_aggregates_only
	// instance, which the Cluster Agent attaches to the pods shard.
	PodCollectionMode string
	// RunnerInstances is the number of KSM instances the cluster checks runner runs.
	RunnerInstances int
}

// NodeAgentKSM reports whether the node Agents run a KSM instance of their own, for the pods
// of their node.
func (c KSMConfig) NodeAgentKSM() bool {
	return c.PodCollectionMode == "node_kubelet"
}

// helmValues returns the datadog.kubeStateMetricsCore values setting the configuration.
func (c KSMConfig) helmValues() map[string]any {
	return map[string]any{
		"shardingEnabled":   c.ShardingEnabled,
		"podCollectionMode": lo.CoalesceOrEmpty(c.PodCollectionMode, "default"),
	}
}

const (
	// KSMConfigSingle is the default configuration: one KSM instance.
	KSMConfigSingle = "single"
	// KSMConfigSharded shards KSM by resource type.
	KSMConfigSharded = "sharded"
	// KSMConfigShardedAggregates shards KSM by resource type, with the pods collected by the
	// node Agents and the cluster aggregates by a dedicated instance.
	KSMConfigShardedAggregates = "sharded-aggregates"
)

// KSMConfigs are the supported configurations of the KSM check, the default first.
var KSMConfigs = []KSMConfig{
	{
		Name:            KSMConfigSingle,
		Description:     "a single `kubernetes_state_core` instance",
		RunnerInstances: 1,
	},
	{
		Name:            KSMConfigSharded,
		Description:     "`kubernetes_state_core` sharded into pods, nodes and others instances",
		ShardingEnabled: true,
		RunnerInstances: 3,
	},
	{
		Name:              KSMConfigShardedAggregates,
		Description:       "`kubernetes_state_core` sharded into pods, nodes and others instances, with the scheduled pods collected by the node Agents and the cluster aggregates by a `cluster_aggregates_only` instance",
		ShardingEnabled:   true,
		PodCollectionMode: "node_kubelet",
		// The cluster_unassigned shards, and the cluster_aggregates_only instance.
		RunnerInstances: 4,
	},
}

// GetKSMConfig returns the configuration name, or the default one if name is empty.
func GetKSMConfig(name string) (KSMConfig, error) {
	if name == "" {
		return KSMConfigs[0], nil
	}
	config, found := lo.Find(KSMConfigs, func(config KSMConfig) bool { return config.Name == name })
	if !found {
		return KSMConfig{}, fmt.Errorf("unknown KSM configuration %q, want one of %s", name, strings.Join(KSMConfigNames(), ", "))
	}
	return config, nil
}

// KSMConfigNames returns the names of KSMConfigs.
func KSMConfigNames() []string {
	return lo.Map(KSMConfigs, func(config KSMConfig, _ int) string { return config.Name })
}
