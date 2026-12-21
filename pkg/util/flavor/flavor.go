// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package flavor defines the various flavors of the agent
package flavor

import (
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
)

const (
	// DefaultAgent is the default Agent flavor
	DefaultAgent = "agent"
	// IotAgent is the IoT Agent flavor
	IotAgent = "iot_agent"
	// ClusterAgent is the Cluster Agent flavor
	ClusterAgent = "cluster_agent"
	// Dogstatsd is the DogStatsD flavor
	Dogstatsd = "dogstatsd"
	// SecurityAgent is the Security Agent flavor
	SecurityAgent = "security_agent"
	// ServerlessAgent is an Agent running in a serverless environment
	ServerlessAgent = "serverless_agent"
	// HerokuAgent is the Heroku Agent flavor
	HerokuAgent = "heroku_agent"
	// ProcessAgent is the Process Agent flavor
	ProcessAgent = "process_agent"
	// TraceAgent is the Trace Agent flavor
	TraceAgent = "trace_agent"
	// OTelAgent is the OpenTelemetry Collector flavor
	OTelAgent = "otel_agent"
	// SystemProbe is the System Probe flavor
	SystemProbe = "system_probe"
	// HostProfiler is the Host Profiler flavor
	HostProfiler = "host_profiler"
	// PrivateActionRunner is the Private Action Runner flavor
	PrivateActionRunner = "private_action_runner"
)

var agentFlavors = map[string]string{
	DefaultAgent:        "Agent",
	IotAgent:            "IoT Agent",
	ClusterAgent:        "Cluster Agent",
	Dogstatsd:           "DogStatsD",
	SecurityAgent:       "Security Agent",
	ServerlessAgent:     "Serverless Agent",
	HerokuAgent:         "Heroku Agent",
	ProcessAgent:        "Process Agent",
	TraceAgent:          "Trace Agent",
	OTelAgent:           "OpenTelemetry Collector",
	SystemProbe:         "System Probe",
	HostProfiler:        "Host Profiler",
	PrivateActionRunner: "Private Action Runner",
}

const unknownAgent = "Unknown Agent"

var agentFlavor = DefaultAgent

// SetFlavor sets the Agent flavor
func SetFlavor(flavor string) {
	agentFlavor = flavor

	if agentFlavor == IotAgent {
		pkgconfigsetup.Datadog().Set("iot_host", true, pkgconfigmodel.SourceAgentRuntime)
	}

	// The standalone DogStatsD and IoT Agent packages do not ship Agent Data
	// Plane, so the data_plane.enabled default must not hand DogStatsD to it.
	pkgconfigsetup.SetBinaryShipsDataPlane(shipsDataPlane(agentFlavor))
}

// shipsDataPlane reports whether binaries of the given flavor are packaged with
// Agent Data Plane.
func shipsDataPlane(flavor string) bool {
	return flavor != IotAgent && flavor != Dogstatsd
}

// GetFlavor gets the running Agent flavor.
// It returns IotAgent if either the flavor was set to IotAgent at startup or
// the iot_host config key is true (which allows a non-IoT binary to report as IoT).
// It MUST NOT be called before the main package is initialized;
// e.g. in init functions or to initialize package constants or variables.
func GetFlavor() string {
	if agentFlavor != IotAgent && pkgconfigsetup.Datadog().GetBool("iot_host") {
		return IotAgent
	}
	return agentFlavor
}

// GetHumanReadableFlavor gets the running Agent flavor in a human readable form
func GetHumanReadableFlavor() string {
	if val, ok := agentFlavors[agentFlavor]; ok {
		return val
	}

	return unknownAgent
}
