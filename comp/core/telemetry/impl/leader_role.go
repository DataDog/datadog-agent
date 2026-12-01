// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package telemetryimpl

import (
	"slices"
	"sync/atomic"
)

const leaderLabel = "is_leader"

var leaderProvider atomic.Pointer[func() bool]

// SetLeaderProvider supplies the in-memory leadership state for Cluster Agent
// telemetry. Until a provider is set, writes belong to the follower series.
// Other Agent builds do not partition telemetry by leadership.
func SetLeaderProvider(isLeader func() bool) {
	if clusterAgentLeaderTelemetry {
		leaderProvider.Store(&isLeader)
	}
}

func currentLeaderRole() bool {
	provider := leaderProvider.Load()
	return provider != nil && *provider != nil && (*provider)()
}

// roleMetric keeps both series alive across leadership changes. For metrics
// without role partitioning, follower is the only series and isLeader is nil.
type roleMetric[T any] struct {
	follower T
	leader   T
	isLeader func() bool
}

func (m roleMetric[T]) current() T {
	if m.isLeader != nil && m.isLeader() {
		return m.leader
	}
	return m.follower
}

func cumulativeLabels(labels []string, isLeader func() bool) []string {
	if isLeader != nil {
		return append(slices.Clone(labels), leaderLabel)
	}
	return labels
}
