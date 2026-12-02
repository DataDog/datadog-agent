// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package npcollector used to manage network paths
package npcollector

import (
	"iter"

	model "github.com/DataDog/agent-payload/v5/process"

	npmodel "github.com/DataDog/datadog-agent/comp/networkpath/npcollector/model"
)

// team: network-path

// Component is the component type.
type Component interface {
	// ScheduleNetworkPathTests returns nil when it did not evaluate the batch (collector
	// disabled, or the VPC subnet lookup failed). Otherwise it returns one entry per
	// connection consumed from conns, in the same order, so callers pair them by index.
	// TestEligible means policy admitted the path; a test may still not run (basic-mode
	// ranking, full input channel).
	// connCount only sizes the result (0 when unknown); it never limits what is consumed.
	ScheduleNetworkPathTests(sourceHostname string, connCount int, conns iter.Seq[npmodel.NetworkPathConnection]) []model.NetworkPath
	ScheduleNetflowPathTests(conns iter.Seq[npmodel.NetworkPathConnection])
}
