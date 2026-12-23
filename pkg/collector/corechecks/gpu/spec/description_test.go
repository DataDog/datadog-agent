// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package spec

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDescriptionLengths checks that every description of gpu_metrics.yaml
// and cluster_metrics.yaml fits in metadata.csv, and that a longer one is
// rejected.
func TestDescriptionLengths(t *testing.T) {
	specs, err := LoadSpecs()
	require.NoError(t, err, "LoadSpecs checks the description lengths")
	require.NoError(t, validateDescriptionLengths(specs.Metrics, specs.ClusterMetrics))

	ok := strings.Repeat("é", MaxMetadataDescriptionLength)
	tooLong := ok + "x"
	spec := func(description string) *MetricsSpec {
		return &MetricsSpec{Metrics: map[string]MetricSpec{"m": {Metadata: &MetricMetadataSpec{Description: description}}}}
	}
	assert.NoError(t, validateDescriptionLengths(spec(ok)), "400 characters, counted as runes")
	assert.ErrorContains(t, validateDescriptionLengths(spec(ok), spec(tooLong)), `metric "m": description has 401 characters`)
}
