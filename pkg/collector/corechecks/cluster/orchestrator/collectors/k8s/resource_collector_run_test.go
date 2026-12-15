// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package k8s

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	orchestratorconfig "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
)

// TestResourceCollectorRunWithoutInit checks that a collector without a source fails instead of sending nothing.
func TestResourceCollectorRunWithoutInit(t *testing.T) {
	collector := MustBuiltinCollector(utilTypes.DeploymentName, utilTypes.DeploymentVersion, registry.Dependencies{})
	rcfg := &collectors.CollectorRunConfig{Config: orchestratorconfig.NewDefaultOrchestratorConfig(nil), MsgGroupRef: atomic.NewInt32(0)}

	result, err := collector.Run(rcfg)

	assert.Nil(t, result)
	assert.EqualError(t, err, "collector apps/v1/deployments has no source: it was not initialized")
}
