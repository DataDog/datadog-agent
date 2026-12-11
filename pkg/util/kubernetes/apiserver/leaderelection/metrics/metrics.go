// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package metrics provides telemetry to know who's the leader in Kubernetes
// objects that implement the leader/follower pattern.
package metrics

import (
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
)

const (
	// JoinLeaderLabel represents the join_leader label. It's a static label for label joins (always true)
	JoinLeaderLabel = "join_leader"
	// JoinLeaderValue is the static value of the label join_leader
	JoinLeaderValue = "true"
	// IsLeaderLabel represents the is_leader label
	IsLeaderLabel = "is_leader"
)

// NewLeaderMetric returns the leader_election_is_leader metric
func NewLeaderMetric() telemetry.Gauge {
	return telemetryimpl.GetCompatComponent().NewGaugeWithOpts(
		"leader_election",
		"is_leader",
		[]string{JoinLeaderLabel, IsLeaderLabel}, // join_leader is for label joins, is_leader indicates if the pod is the current leader.
		"The label is_leader is true if the reporting pod is leader, equals false otherwise.",
		telemetry.Options{NoDoubleUnderscoreSep: true},
	)
}
