// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package orchestrator provides functions and stats for container orchestrators
package orchestrator

import (
	"github.com/patrickmn/go-cache"

	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// NodeType is the type of an orchestrator metadata payload. Only the ECS tasks still send one: Kubernetes resources
// only send manifests, which carry their kind and API version instead.
type NodeType int

// CheckName is the cluster check name of the orchestrator check
const CheckName = "orchestrator"

// ExtraLogContext is used to add check name into log context
var ExtraLogContext = []interface{}{"check", CheckName}

// NoExpiration maps to go-cache corresponding value
const NoExpiration = cache.NoExpiration

// The values match the OrchestratorResource enum of the agent payload schema:
// https://github.com/DataDog/agent-payload/blob/master/proto/process/agent.proto
const (
	// UnsetType is the type of a payload that sets none.
	UnsetType NodeType = 0
	// ECSTask represents an ECS Task
	ECSTask NodeType = 150
)

// NodeTypes returns the payload types that the Agent sends.
func NodeTypes() []NodeType {
	return []NodeType{ECSTask}
}

func (n NodeType) String() string {
	switch n {
	case UnsetType:
		return "UnsetType"
	case ECSTask:
		return "ECSTask"
	default:
		_ = log.Errorf("Trying to convert unknown NodeType iota: %d", n)
		return "Unknown"
	}
}

// Orchestrator returns the orchestrator name for a node type.
func (n NodeType) Orchestrator() string {
	if n == ECSTask {
		return "ecs"
	}
	log.Errorf("Unknown NodeType %v", n)
	return ""
}
