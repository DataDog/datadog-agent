// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package orchestrator

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/status"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
)

// TestCacheInformation checks that the status renders the statistics of both pipelines, and that the existing
// pipeline keeps its JSON fields.
func TestCacheInformation(t *testing.T) {
	existing := map[string]stats{
		"DeploymentsStats": {
			CheckStats: orchestrator.CheckStats{CacheHits: 12, CacheMiss: 1, NodeType: pkgorchestratormodel.K8sDeployment},
			NodeType:   "Deployment",
			TotalHits:  1415,
			TotalMiss:  25,
		},
	}
	dedicated := map[string]resourceStats{
		"deployments.apps": {Resource: "deployments.apps", CacheHits: 12, CacheMiss: 1},
	}
	render := func(key string, cacheInformation any) string {
		var out bytes.Buffer
		data := map[string]any{"orchestrator": map[string]any{
			"Leader":      true,
			"CacheNumber": 1,
			key:           cacheInformation,
		}}
		require.NoError(t, status.RenderText(templatesFS, "orchestrator.tmpl", &out, data))
		return out.String()
	}

	require.Contains(t, render("CacheInformation", existing), "    Deployment\n      Last Run: (Hits: 12 Miss: 1) | Total: (Hits: 1415 Miss: 25)\n")
	require.Contains(t, render("ResourceCacheInformation", dedicated), "    deployments.apps\n      Last Run: (Hits: 12 Miss: 1)\n")

	content, err := json.Marshal(existing)
	require.NoError(t, err)
	require.JSONEq(t, `{"DeploymentsStats":{"CacheHits":12,"CacheMiss":1,"NodeType":"Deployment","TotalHits":1415,"TotalMiss":25}}`, string(content))
}
