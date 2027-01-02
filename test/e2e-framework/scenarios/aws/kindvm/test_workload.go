// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package kindvm

import (
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/cpustress"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/dogstatsd"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/etcd"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/mutatedbyadmissioncontroller"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/nginx"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/prometheus"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/redis"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/tracegen"
	dogstatsdstandalone "github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/dogstatsd-standalone"
)

// TestWorkloadParams configures DeployTestWorkload.
type TestWorkloadParams struct {
	// DependsOnAgent makes the workloads that rely on the Agent (admission controller,
	// DatadogMetric) wait for it.
	DependsOnAgent pulumi.ResourceOption
	// DependsOnVPA makes the workloads that create VerticalPodAutoscalers wait for the VPA CRD.
	DependsOnVPA pulumi.ResourceOption
	// DependsOnArgoRollout makes the Argo Rollout wait for the Argo Rollouts installation.
	DependsOnArgoRollout pulumi.ResourceOption
	// WithDogstatsdStandalone also deploys dogstatsd clients that report to the standalone
	// dogstatsd deployment.
	WithDogstatsdStandalone bool
	// WithAgent deploys the workloads that rely on the CRDs installed by the Agent Helm chart.
	WithAgent bool
	// WithArgoRollout also deploys an Argo Rollout.
	WithArgoRollout bool
}

// DeployTestWorkload deploys the testing workloads of the kind scenario. It's exported so that
// other kind environments, like a local kind cluster, deploy the same workloads.
func DeployTestWorkload(e config.Env, kubeProvider *kubernetes.Provider, p TestWorkloadParams) error {
	// dogstatsd clients that report to the Agent
	if _, err := dogstatsd.K8sAppDefinition(e, kubeProvider, "workload-dogstatsd", 8125, "/var/run/datadog/dsd.socket", p.DependsOnAgent /* for admission */); err != nil {
		return err
	}

	if p.WithDogstatsdStandalone {
		// dogstatsd clients that report to the dogstatsd standalone deployment
		if _, err := dogstatsd.K8sAppDefinition(e, kubeProvider, "workload-dogstatsd-standalone", dogstatsdstandalone.HostPort, dogstatsdstandalone.Socket, p.DependsOnAgent /* for admission */); err != nil {
			return err
		}
	}

	if _, err := tracegen.K8sAppDefinition(e, kubeProvider, "workload-tracegen"); err != nil {
		return err
	}

	if _, err := prometheus.K8sAppDefinition(e, kubeProvider, "workload-prometheus"); err != nil {
		return err
	}

	if _, err := mutatedbyadmissioncontroller.K8sAppDefinition(e, kubeProvider, "workload-mutated", "workload-mutated-lib-injection", p.DependsOnAgent /* for admission */); err != nil {
		return err
	}

	if _, err := etcd.K8sAppDefinition(e, kubeProvider); err != nil {
		return err
	}

	// These workloads can be deployed only if the agent is installed, they rely on CRDs installed by Agent helm chart
	if p.WithAgent {
		if _, err := nginx.K8sAppDefinition(e, kubeProvider, "workload-nginx", 80, "", true, p.DependsOnAgent /* for DDM */, p.DependsOnVPA); err != nil {
			return err
		}

		if _, err := redis.K8sAppDefinition(e, kubeProvider, "workload-redis", true, p.DependsOnAgent /* for DDM */, p.DependsOnVPA); err != nil {
			return err
		}

		if _, err := cpustress.K8sAppDefinition(e, kubeProvider, "workload-cpustress"); err != nil {
			return err
		}
	}

	if p.WithArgoRollout {
		if _, err := nginx.K8sRolloutAppDefinition(e, kubeProvider, "workload-argo-rollout-nginx", 80, p.DependsOnAgent, p.DependsOnArgoRollout); err != nil {
			return err
		}
	}

	return nil
}
