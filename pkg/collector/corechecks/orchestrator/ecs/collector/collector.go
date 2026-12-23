// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package collector defines the collectors of the ECS check. It is a copy of the parts of the Kubernetes collectors
// that the ECS check uses, so that ECS shares no code with the Kubernetes collection.
package collector

import (
	"go.uber.org/atomic"

	model "github.com/DataDog/agent-payload/v5/process"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	processors "github.com/DataDog/datadog-agent/pkg/collector/corechecks/orchestrator/ecs/processor"
	"github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
)

// Collector is the collection process of a resource type.
type Collector interface {
	// Init is where the collector initialization happens.
	Init(*CollectorRunConfig)

	// Metadata is used to access information describing the collector.
	Metadata() *CollectorMetadata

	// Run triggers the collection process given a configuration and returns the
	// collection result. Returns an error if the collection failed.
	Run(*CollectorRunConfig) (*CollectorRunResult, error)

	// Process is used to process the list of resources and return the result.
	Process(rcfg *CollectorRunConfig, list interface{}) (*CollectorRunResult, error)
}

// CollectorMetadata contains information about a collector.
type CollectorMetadata struct {
	Name          string
	NodeType      pkgorchestratormodel.NodeType
	IsSkipped     bool
	SkippedReason string
}

// FullName returns the collector name. ECS collectors have no API group or version.
func (cm CollectorMetadata) FullName() string {
	return cm.Name
}

// ECSCollectorRunConfig is the configuration used to initialize or run the ECS collector.
type ECSCollectorRunConfig struct {
	WorkloadmetaStore workloadmeta.Component
	AWSAccountID      string
	Region            string
	ClusterName       string
	SystemInfo        *model.SystemInfo
	HostName          string
}

// CollectorRunConfig is the configuration used to initialize or run the
// collector.
type CollectorRunConfig struct {
	ECSCollectorRunConfig
	ClusterID    string
	Config       *config.OrchestratorConfig
	MsgGroupRef  *atomic.Int32
	AgentVersion *model.AgentVersion
}

// CollectorRunResult contains information about what the collector has done.
type CollectorRunResult struct {
	Result             processors.ProcessResult
	ResourcesListed    int
	ResourcesProcessed int
}
