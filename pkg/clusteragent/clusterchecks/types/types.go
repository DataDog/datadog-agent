// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package types implements the types used by the Cluster checks dispatching
// functionality.
package types

import (
	"errors"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
)

// ErrRebalanceInProgress is returned when a rebalance is requested while
// another one is running.
var ErrRebalanceInProgress = errors.New("a cluster checks rebalance is already in progress, try again later")

const (
	// ExtraHeartbeatLastChangeValue is used to instruct the Cluster Agent that we're still alive
	// despite that the polling loop on CLC side is delayed.
	ExtraHeartbeatLastChangeValue int64 = -1
)

/*
NodeType represents the type of node reporting status to the cluster agent.
It is used to distinguish between CLC runners, node agents, and unknown types.
*/
type NodeType uint8

const (
	// NodeTypeCLCRunner represents a cluster check runner.
	NodeTypeCLCRunner NodeType = 1
	// NodeTypeNodeAgent represents a node agent.
	NodeTypeNodeAgent NodeType = 2
)

// NodeStatus holds the status report from the node-agent
type NodeStatus struct {
	LastChange int64    `json:"last_change"`
	NodeType   NodeType `json:"node_type,omitempty"`
	Group      string   `json:"group,omitempty"`
	// NamespaceLoad is the namespace load observed by hash-sharded KSM, sent
	// at most once a minute. Older Cluster Agents ignore it.
	NamespaceLoad *NamespaceLoadReport `json:"namespace_load,omitempty"`
}

// StatusResponse holds the DCA response for a status report
type StatusResponse struct {
	IsUpToDate bool `json:"isuptodate"`
	// NamespaceLoad is the namespace load merged across runners, only set in
	// reply to a status that carried a NamespaceLoad.
	NamespaceLoad *NamespaceLoadReport `json:"namespace_load,omitempty"`
}

// RebalanceResponse holds the DCA response for a rebalancing request
type RebalanceResponse struct {
	Digest         string `json:"digest"`
	CheckName      string `json:"check_name"`
	SourceNodeName string `json:"source_node_name"`
	DestNodeName   string `json:"dest_node_name"`
}

// ConfigResponse holds the DCA response for a config query
type ConfigResponse struct {
	LastChange int64                `json:"last_change"`
	Configs    []integration.Config `json:"configs"`
}

// InstrumentationConfigResponse holds the DCA response for an instrumentation config query.
type InstrumentationConfigResponse struct {
	ConfigHash uint64               `json:"config_hash"`
	Configs    []integration.Config `json:"configs"`
}

// InstrumentationStatusResponse holds the DCA response for an instrumentation status query.
// It carries only the config hash, allowing node agents to decide whether to fetch the
// full config payload.
type InstrumentationStatusResponse struct {
	ConfigHash uint64 `json:"config_hash"`
}

// StateResponse holds the DCA response for a dispatching state query
type StateResponse struct {
	NotRunning  string               `json:"not_running"` // Reason why not running, empty if leading
	Warmup      bool                 `json:"warmup"`
	Nodes       []StateNodeResponse  `json:"nodes"`
	Dangling    []integration.Config `json:"dangling"`
	Dispatching *DispatchingState    `json:"dispatching,omitempty"`
	// UnassignedReasons explains, per check name, why its dangling configs aren't dispatched.
	UnassignedReasons map[string]string `json:"unassigned_reasons,omitempty"`
	// NamespaceLoad is the namespace load reported by hash-sharded KSM
	// runners, merged across them.
	NamespaceLoad *NamespaceLoadReport `json:"namespace_load,omitempty"`
}

// DispatchingState describes how the Cluster Agent dispatches cluster checks
type DispatchingState struct {
	AdvancedDispatching bool `json:"advanced_dispatching"`
	// AdvancedDispatchingReason explains why advanced dispatching is disabled.
	AdvancedDispatchingReason     string             `json:"advanced_dispatching_reason,omitempty"`
	RebalancePeriod               string             `json:"rebalance_period,omitempty"`
	NodeExpirationSeconds         int64              `json:"node_expiration_seconds,omitempty"`
	ExcludedChecks                []string           `json:"excluded_checks,omitempty"`
	ExcludedChecksFromDispatching []string           `json:"excluded_checks_from_dispatching,omitempty"`
	RunnerGroups                  []RunnerGroupState `json:"runner_groups,omitempty"`
}

// RunnerGroupState is a runner group declared in cluster_checks.runner_groups
type RunnerGroupState struct {
	Name   string   `json:"name"`
	Checks []string `json:"checks"`
}

// StateNodeResponse is a chunk of StateResponse
type StateNodeResponse struct {
	Name     string                  `json:"name"`
	Configs  []ConfigWithInstanceIDs `json:"configs"`
	Stats    CLCRunnersStats         `json:"stats,omitempty"`
	NodeType NodeType                `json:"node_type,omitempty"`
	Group    string                  `json:"group,omitempty"`
	Workers  int                     `json:"workers,omitempty"`
	// Utilization is the share of the runner's workers used by its cluster
	// checks, only known with advanced dispatching.
	Utilization   *float64 `json:"utilization,omitempty"`
	LastHeartbeat int64    `json:"last_heartbeat,omitempty"` // Unix seconds
}

// ConfigWithInstanceIDs pairs a config with its precomputed instance IDs.
// Instance IDs are computed from unscrubbed configs at dispatch time
// so they match the runner's check IDs regardless of config scrubbing.
type ConfigWithInstanceIDs struct {
	InstanceIDs []string           `json:"instance_ids"`
	Config      integration.Config `json:"config"`
}

// Stats holds statistics for the agent status command
type Stats struct {
	// Following
	Follower bool
	LeaderIP string

	// Leading
	Leader            bool
	Active            bool
	NodeCount         int
	ActiveConfigs     int
	DanglingConfigs   int
	UnscheduledChecks int
	TotalConfigs      int
	CheckNames        map[string]struct{}
}

// LeaderIPCallback describes the leader-election method we
// need and allows to inject a custom one for tests
type LeaderIPCallback func() (string, error)

// CLCRunnersStats is used to unmarshall the CLC Runners stats payload
type CLCRunnersStats map[string]CLCRunnerStats

// CLCRunnerStats is used to unmarshall the stats of each CLC Runner
type CLCRunnerStats struct {
	AverageExecutionTime int    `json:"AverageExecutionTime"`
	MetricSamples        int    `json:"MetricSamples"`
	HistogramBuckets     int    `json:"HistogramBuckets"`
	Events               int    `json:"Events"`
	ServiceChecks        int    `json:"ServiceChecks"`
	IsClusterCheck       bool   `json:"IsClusterCheck"`
	LastExecFailed       bool   `json:"LastExecFailed"`
	LastError            string `json:"LastError"`
	TotalRuns            uint64 `json:"TotalRuns"`
	TotalErrors          uint64 `json:"TotalErrors"`
	TotalMetricSamples   uint64 `json:"TotalMetricSamples"`
	TotalEvents          uint64 `json:"TotalEvents"`
	TotalServiceChecks   uint64 `json:"TotalServiceChecks"`
	LastSuccessDate      int64  `json:"LastSuccessDate"`
	LastExecutionDate    int64  `json:"LastExecutionDate"`
}

// Workers is used to unmarshal the workers info of each CLC Runner
type Workers struct {
	Count     int                   `json:"Count"`
	Instances map[string]WorkerInfo `json:"Instances"`
}

// WorkerInfo is used to unmarshal the utilization of each worker
type WorkerInfo struct {
	Utilization float64 `json:"Utilization"`
}
