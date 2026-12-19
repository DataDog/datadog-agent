// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package gcp

import "github.com/DataDog/datadog-agent/test/e2e-framework/common/config"

const (
	agentSandboxEnv = "gcp/agent-sandbox"
	agentQaEnv      = "gcp/agent-qa"
)

type environmentDefault struct {
	gcp     gcpProvider
	ddInfra ddInfra
}

type gcpProvider struct {
	project string
	region  string
	zone    string
}

type ddInfra struct {
	defaultInstanceType     string
	defaultGKENodeCount     int
	defaultNetworkName      string
	defaultSubnetName       string
	defaultInternalRegistry         string
	defaultPullThroughCacheRegistry string
	defaultVMServiceAccount         string
	gke                     ddInfraGKE
	openshift               ddInfraOpenShift
}

type ddInfraGKE struct {
	autopilot bool
}

type ddInfraOpenShift struct {
	nestedVirtualization bool
}

// DefaultProjectAndZone returns the GCP project and zone the VMs of the GCP environment of envNames
// are created in.
func DefaultProjectAndZone(envNames []string) (project, zone string) {
	envDefault := getEnvironmentDefault(config.FindEnvironmentName(envNames, gcpNamerNamespace))
	return envDefault.gcp.project, envDefault.gcp.zone
}

func getEnvironmentDefault(envName string) environmentDefault {
	switch envName {
	case agentSandboxEnv:
		return agentSandboxDefault()
	case agentQaEnv:
		return agentQaDefault()
	default:
		panic("Unknown environment: " + envName)
	}
}

func agentSandboxDefault() environmentDefault {
	return environmentDefault{
		gcp: gcpProvider{
			project: "datadog-agent-sandbox",
			region:  "us-central1",
			zone:    "us-central1-a",
		},
		ddInfra: ddInfra{
			defaultInstanceType:     "e2-standard-2",
			defaultGKENodeCount:     1,
			defaultNetworkName:      "datadog-agent-sandbox-us-central1",
			defaultSubnetName:       "datadog-agent-sandbox-us-central1-private",
			defaultInternalRegistry: "us-central1-docker.pkg.dev/datadog-agent-qa/agent-qa",
			defaultVMServiceAccount: "vmserviceaccount@datadog-agent-sandbox.iam.gserviceaccount.com",
			gke:                     ddInfraGKE{autopilot: false},
			openshift:               ddInfraOpenShift{nestedVirtualization: false},
		},
	}
}

func agentQaDefault() environmentDefault {
	return environmentDefault{
		gcp: gcpProvider{
			project: "datadog-agent-qa",
			region:  "us-central1",
			zone:    "us-central1-a",
		},
		ddInfra: ddInfra{
			defaultInstanceType:     "e2-standard-2",
			defaultGKENodeCount:     1,
			defaultNetworkName:      "datadog-agent-qa-us-central1",
			defaultSubnetName:       "datadog-agent-qa-us-central1-private",
			defaultInternalRegistry: "us-central1-docker.pkg.dev/datadog-agent-qa/agent-qa",
			defaultVMServiceAccount: "vmserviceaccount@datadog-agent-qa.iam.gserviceaccount.com",
			gke:                     ddInfraGKE{autopilot: false},
			openshift:               ddInfraOpenShift{nestedVirtualization: false},
		},
	}
}
