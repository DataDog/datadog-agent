// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package benchmarkeks

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetKSMConfig(t *testing.T) {
	config, err := GetKSMConfig("")
	require.NoError(t, err)
	assert.Equal(t, KSMConfigSingle, config.Name)

	for _, name := range KSMConfigNames() {
		config, err := GetKSMConfig(name)
		require.NoError(t, err)
		assert.Equal(t, name, config.Name)
		assert.Positive(t, config.RunnerInstances, name)
		assert.NotEmpty(t, config.Description, name)
	}

	_, err = GetKSMConfig("auto")
	assert.ErrorContains(t, err, `unknown KSM configuration "auto", want one of single, sharded, sharded-aggregates`)
}

func TestKSMConfigHelmValues(t *testing.T) {
	single, err := GetKSMConfig(KSMConfigSingle)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"shardingEnabled": false, "podCollectionMode": "default"}, single.helmValues())
	assert.False(t, single.NodeAgentKSM())

	aggregates, err := GetKSMConfig(KSMConfigShardedAggregates)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"shardingEnabled": true, "podCollectionMode": "node_kubelet"}, aggregates.helmValues())
	assert.True(t, aggregates.NodeAgentKSM())
}

func TestWithKSMConfig(t *testing.T) {
	assert.Equal(t, KSMConfigSingle, GetRunParams().ksm.Name)
	assert.Equal(t, KSMConfigSharded, GetRunParams(WithKSMConfig(KSMConfigSharded)).ksm.Name)
	assert.Panics(t, func() { GetRunParams(WithKSMConfig("auto")) })
}

func TestRunnerTelemetryCheck(t *testing.T) {
	check := runnerTelemetryCheck(VariantB)
	assert.NotContains(t, check, "cluster_check")
	assert.Contains(t, check, "kube_cluster_name:%%env_DD_CLUSTER_NAME%%")
	assert.Contains(t, check, "kube_namespace:datadog-b")
	assert.Contains(t, check, AgentVariantTag+":b")
}
