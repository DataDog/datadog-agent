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
	// NetworkPathFor evaluates one CNM connection, schedules a test when policy admits it,
	// and returns the metadata to stamp on that connection. ok is false when Network Path
	// did not evaluate it: the collector is disabled, or the VPC subnets are unavailable.
	NetworkPathFor(sourceHostname string, conn npmodel.NetworkPathConnection) (np model.NetworkPath, ok bool)
	ScheduleNetflowPathTests(conns iter.Seq[npmodel.NetworkPathConnection])
}
