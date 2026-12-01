// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build dca_leader_telemetry && !serverless

package telemetryimpl

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
)

func TestLeadershipForEarlyMetrics(t *testing.T) {
	tel := GetCompatComponent()
	t.Cleanup(tel.Reset)
	t.Cleanup(func() { SetLeaderProvider(nil) })

	// Metrics created before the engine is initialized keep their follower
	// total and use the provider on subsequent writes.
	counter := tel.NewSimpleCounter("test", "early", "early requests")
	gauge := tel.NewSimpleGauge("test", "gauge", "regular gauge")
	counter.Add(3)
	SetLeaderProvider(func() bool { return true })
	counter.Inc()
	SetLeaderProvider(nil)
	counter.Inc()
	gauge.Set(7)

	text, err := tel.GatherText(telemetry.StaticMetricFilter("test__early", "test__gauge"))
	require.NoError(t, err)
	assert.Contains(t, text, "test__early{is_leader=\"false\"} 4\n")
	assert.Contains(t, text, "test__early{is_leader=\"true\"} 1\n")
	assert.Contains(t, text, "test__gauge 7\n")
}
