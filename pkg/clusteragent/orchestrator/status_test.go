// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package orchestrator

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/status"
)

// TestCacheInformation checks that the status renders the statistics of the last run of each resource.
func TestCacheInformation(t *testing.T) {
	var out bytes.Buffer
	data := map[string]any{"orchestrator": map[string]any{
		"Leader":      true,
		"CacheNumber": 1,
		"CacheInformation": map[string]stats{
			"deployments.apps": {Resource: "deployments.apps", CacheHits: 12, CacheMiss: 1},
		},
	}}
	require.NoError(t, status.RenderText(templatesFS, "orchestrator.tmpl", &out, data))
	require.Contains(t, out.String(), "    deployments.apps\n      Last Run: (Hits: 12 Miss: 1)\n")
}
