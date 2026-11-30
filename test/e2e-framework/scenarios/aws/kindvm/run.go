// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package kindvm

import (
	_ "embed"
	"errors"
	"fmt"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agent"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agent/helm"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentwithoperatorparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/cpustress"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/dogstatsd"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/etcd"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/mutatedbyadmissioncontroller"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/nginx"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/prometheus"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/redis"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/tracegen"
	csidriver "github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/csi-driver"
	dogstatsdstandalone "github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/dogstatsd-standalone"
	fakeintakeComp "github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/kubernetesagentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/operator"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/operatorparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/docker"
	kubeComp "github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/remote"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes/argorollouts"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes/cilium"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes/mokka"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes/vpa"
	resAws "github.com/DataDog/datadog-agent/test/e2e-framework/resources/aws"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/outputs"

	"github.com/Masterminds/semver/v3"
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

//go:embed agent_helm_values.yaml
var agentHelmValues string

// StandaloneDdotDeployFunc is a callback invoked by RunWithEnv to deploy a
// standalone DDOT (Datadog Distribution of OpenTelemetry) agent (e.g. otel-agent
// in DD_OTEL_STANDALONE mode) after the cluster and fakeintake have been
// provisioned. Using a callback keeps the otelstandalone package out of the
// kindvm import graph, avoiding OOM-kills in the e2e-framework unit-test CI
// job when compiling large cloud SDKs.
type StandaloneDdotDeployFunc func(e config.Env, kubeProvider *kubernetes.Provider, fakeIntake *fakeintakeComp.Fakeintake) (*agent.KubernetesAgent, error)

// Run is the entry point for the scenario when run via pulumi.
// It uses outputs.Kubernetes which is lightweight and doesn't pull in test dependencies.
func Run(ctx *pulumi.Context) error {
	awsEnv, err := resAws.NewEnvironment(ctx)
	if err != nil {
		return err
	}

	env := outputs.NewKubernetes()

	params := ParamsFromEnvironment(awsEnv)
	return RunWithEnv(ctx, awsEnv, env, params)
}

// RunWithEnv deploys a KIND-on-EC2 environment using a provided env and params.
// It accepts KubernetesOutputs interface, enabling reuse between provisioners and direct Pulumi runs.
func RunWithEnv(ctx *pulumi.Context, awsEnv resAws.Environment, env outputs.KubernetesOutputs, params *RunParams) error {
	if len(params.preAgentWorkloadAppFuncs) > 0 && params.standaloneDdotFunc != nil {
		return errors.New("pre-agent workloads are not supported with a standalone OTel Agent")
	}
	if len(params.mokkaInstallations) > 0 && params.deployOperator {
		// The Agent values Mokka needs (mokka.AgentHelmValues) are only applied to the Helm-deployed Agent.
		return errors.New("WithMokka is only supported with the Helm-deployed Agent, not with WithDeployOperator")
	}

	if params.withoutVPA && params.deployTestWorkload && len(params.agentOptions) > 0 {
		return errors.New("WithoutVPA can't be combined with WithDeployTestWorkload and Agent options: the nginx and redis test workloads create VerticalPodAutoscalers")
	}

	// The VM, set once created.
	var host *remote.Host
	if params.kubernetesResourcesDeletedWithVM {
		// Terminating the VM deletes the kind cluster and everything in it. Registered before any resource, so that
		// every resource inherits it, including the children of the Kubernetes provider.
		err := ctx.RegisterStackTransformation(kubeComp.DeletedWithTransformation(func() pulumi.Resource {
			if host == nil {
				return nil
			}
			return host
		}))
		if err != nil {
			return err
		}
	}

	var err error
	var fakeIntake *fakeintakeComp.Fakeintake
	if params.fakeintakeOptions != nil && !params.fakeintakeOnHost {
		fakeIntake, err = fakeintake.NewECSFargateInstance(awsEnv, params.Name, params.fakeintakeOptions...)
		if err != nil {
			return err
		}
		if err := useFakeintake(ctx, env, params, fakeIntake); err != nil {
			return err
		}
		// Destroy the VM, and the Agent on it, before the fakeintake, so that the Agent doesn't send payloads to a
		// fakeintake of another stack that gets the same IP.
		params.vmOptions = append(params.vmOptions, ec2.WithPulumiResourceOptions(utils.PulumiDependsOn(fakeIntake)))
	} else if params.fakeintakeOptions == nil {
		env.DisableFakeIntake()
	}

	host, err = ec2.NewVM(awsEnv, params.Name, params.vmOptions...)
	if err != nil {
		return err
	}

	installEcrCredsHelperCmd, err := docker.SetupECRDockerAuth(awsEnv.Namer, host)
	if err != nil {
		return err
	}

	var kindCluster *kubeComp.Cluster
	if len(params.ciliumOptions) > 0 {
		kindCluster, err = cilium.NewKindCluster(&awsEnv, host, params.Name, awsEnv.KubernetesVersion(), params.ciliumOptions, utils.PulumiDependsOn(installEcrCredsHelperCmd))
	} else {
		kindCluster, err = kubeComp.NewKindClusterWithConfig(&awsEnv, host, params.Name, awsEnv.KubernetesVersion(),
			kubeComp.KindConfigFlags{WorkerNodes: params.workerNodes, MountDockerSocket: params.mountDockerSocket},
			utils.PulumiDependsOn(installEcrCredsHelperCmd))
	}

	if err != nil {
		return err
	}

	err = kindCluster.Export(ctx, env.KubernetesClusterOutput())
	if err != nil {
		return err
	}

	if params.fakeintakeOptions != nil && params.fakeintakeOnHost {
		// After the kind cluster, which restarts the Docker daemon when it sets it up.
		fakeIntake, err = fakeintake.NewHostDockerInstance(awsEnv, host, params.Name, params.fakeintakeOptions, utils.PulumiDependsOn(kindCluster))
		if err != nil {
			return err
		}
		if err := useFakeintake(ctx, env, params, fakeIntake); err != nil {
			return err
		}
	}

	// If InitOnly is set, return after creating the cluster.
	if awsEnv.InitOnly() {
		return nil
	}

	kubeProvider, err := kubernetes.NewProvider(ctx, awsEnv.Namer.ResourceName("k8s-provider"), &kubernetes.ProviderArgs{
		EnableServerSideApply: pulumi.Bool(true),
		Kubeconfig:            kindCluster.KubeConfig,
	})
	if err != nil {
		return err
	}

	var dependsOnVPA pulumi.ResourceOption
	if !params.withoutVPA {
		vpaCrd, err := vpa.DeployCRD(&awsEnv, kubeProvider)
		if err != nil {
			return err
		}
		dependsOnVPA = utils.PulumiDependsOn(vpaCrd)
	}

	if len(params.ciliumOptions) > 0 {
		// deploy cilium
		ciliumParams, err := cilium.NewParams(params.ciliumOptions...)
		if err != nil {
			return err
		}

		_, err = cilium.NewHelmInstallation(&awsEnv, kindCluster, ciliumParams, pulumi.Provider(kubeProvider))
		if err != nil {
			return err
		}
	}

	var dependsOnArgoRollout pulumi.ResourceOption
	if params.deployArgoRollout {
		var argoOpts []argorollouts.Option
		// argo-rollouts chart >= 2.40.8 uses x-kubernetes-validations in CRDs,
		// which requires K8s >= 1.25. Pin to last compatible version for older clusters.
		kubeVer, err := semver.NewVersion(utils.ParseKubernetesVersion(awsEnv.KubernetesVersion()))
		if err == nil && kubeVer.LessThan(semver.MustParse("1.25.0")) {
			argoOpts = append(argoOpts, argorollouts.WithVersion("2.40.7"))
		}
		argoParams, err := argorollouts.NewParams(argoOpts...)
		if err != nil {
			return err
		}
		argoHelm, err := argorollouts.NewHelmInstallation(&awsEnv, argoParams, kubeProvider)
		if err != nil {
			return err
		}
		dependsOnArgoRollout = utils.PulumiDependsOn(argoHelm)
	}

	preAgentWorkloads := make([]pulumi.Resource, 0, len(params.preAgentWorkloadAppFuncs)+len(params.mokkaInstallations))
	// Mokka must be running before the Agent starts: its NRI plugin only injects the mock GPU
	// driver into containers created after it, so it is handled like a pre-Agent workload.
	mokkaNames := make(map[string]struct{}, len(params.mokkaInstallations))
	for _, mokkaOpts := range params.mokkaInstallations {
		mokkaParams, err := mokka.NewParams(mokkaOpts...)
		if err != nil {
			return err
		}
		// Fail here with the cause, instead of a Pulumi duplicate URN error from the second install.
		if _, duplicate := mokkaNames[mokkaParams.Name]; duplicate {
			return fmt.Errorf("several WithMokka installations are named %q: give each one its own mokka.WithName", mokkaParams.Name)
		}
		mokkaNames[mokkaParams.Name] = struct{}{}
		mokkaComp, err := mokka.NewInstallation(&awsEnv, mokkaParams, kubeProvider)
		if err != nil {
			return err
		}
		preAgentWorkloads = append(preAgentWorkloads, mokkaComp)
	}
	for _, appFunc := range params.preAgentWorkloadAppFuncs {
		workload, err := appFunc(&awsEnv, kubeProvider)
		if err != nil {
			return err
		}
		preAgentWorkloads = append(preAgentWorkloads, workload)
	}
	if len(preAgentWorkloads) > 0 {
		dependsOnPreAgentWorkloads := utils.PulumiDependsOn(preAgentWorkloads...)
		if len(params.agentOptions) > 0 {
			params.agentOptions = append(params.agentOptions,
				kubernetesagentparams.WithPulumiResourceOptions(dependsOnPreAgentWorkloads))
		}
		if params.deployOperator {
			params.operatorOptions = append(params.operatorOptions,
				operatorparams.WithPulumiResourceOptions(dependsOnPreAgentWorkloads))
			if params.operatorDDAOptions != nil {
				params.operatorDDAOptions = append(params.operatorDDAOptions,
					agentwithoperatorparams.WithPulumiResourceOptions(dependsOnPreAgentWorkloads))
			}
		}
	}

	var dependsOnDDAgent pulumi.ResourceOption
	if len(params.agentOptions) > 0 && !params.deployOperator {
		newOpts := []kubernetesagentparams.Option{
			kubernetesagentparams.WithHelmValues(agentHelmValues),
			kubernetesagentparams.WithClusterName(kindCluster.ClusterName),
			// Use the cluster name for the stackid tag instead of ctx.Stack(): the cluster name is
			// truncated when the stack name is long, and the tests match the tag against it.
			kubernetesagentparams.WithStackIDTag(kindCluster.ClusterName),
		}
		if len(params.mokkaInstallations) > 0 {
			// Before the test options, so that a suite can still override these values.
			newOpts = append(newOpts, kubernetesagentparams.WithHelmValues(mokka.AgentHelmValues()))
		}
		params.agentOptions = append(newOpts, params.agentOptions...)
		agent, err := helm.NewKubernetesAgent(&awsEnv, "kind", kubeProvider, params.agentOptions...)
		if err != nil {
			return err
		}
		err = agent.Export(ctx, env.KubernetesAgentOutput())
		if err != nil {
			return err
		}
		dependsOnDDAgent = utils.PulumiDependsOn(agent)
	}

	if params.deployOperator {
		operatorOpts := make([]operatorparams.Option, 0)
		operatorOpts = append(
			operatorOpts,
			params.operatorOptions...,
		)

		operatorComp, err := operator.NewOperator(&awsEnv, awsEnv.Namer.ResourceName("dd-operator"), kubeProvider, operatorOpts...)
		if err != nil {
			return err
		}
		err = operatorComp.Export(ctx, nil)
		if err != nil {
			return err
		}
		dependsOnDDAgent = utils.PulumiDependsOn(operatorComp)
	}

	if params.deployDogstatsd {
		if _, err := dogstatsdstandalone.K8sAppDefinition(&awsEnv, kubeProvider, "dogstatsd-standalone", "/run/containerd/containerd.sock", fakeIntake, false, ctx.Stack()); err != nil {
			return err
		}
	}

	if params.standaloneDdotFunc != nil {
		standaloneDdot, err := params.standaloneDdotFunc(&awsEnv, kubeProvider, fakeIntake)
		if err != nil {
			return err
		}
		if err := standaloneDdot.Export(ctx, env.KubernetesAgentOutput()); err != nil {
			return err
		}
	}

	// Deploy testing workload
	if params.deployTestWorkload {
		// dogstatsd clients that report to the Agent
		if _, err := dogstatsd.K8sAppDefinition(&awsEnv, kubeProvider, "workload-dogstatsd", 8125, "/var/run/datadog/dsd.socket", dependsOnDDAgent /* for admission */); err != nil {
			return err
		}

		if params.deployDogstatsd {
			// dogstatsd clients that report to the dogstatsd standalone deployment
			if _, err := dogstatsd.K8sAppDefinition(&awsEnv, kubeProvider, "workload-dogstatsd-standalone", dogstatsdstandalone.HostPort, dogstatsdstandalone.Socket, dependsOnDDAgent /* for admission */); err != nil {
				return err
			}
		}

		if _, err := tracegen.K8sAppDefinition(&awsEnv, kubeProvider, "workload-tracegen"); err != nil {
			return err
		}

		if _, err := prometheus.K8sAppDefinition(&awsEnv, kubeProvider, "workload-prometheus"); err != nil {
			return err
		}

		if _, err := mutatedbyadmissioncontroller.K8sAppDefinition(&awsEnv, kubeProvider, "workload-mutated", "workload-mutated-lib-injection", dependsOnDDAgent /* for admission */); err != nil {
			return err
		}

		if _, err := etcd.K8sAppDefinition(&awsEnv, kubeProvider); err != nil {
			return err
		}

		// These workloads can be deployed only if the agent is installed, they rely on CRDs installed by Agent helm chart
		if len(params.agentOptions) > 0 {
			if _, err := nginx.K8sAppDefinition(&awsEnv, kubeProvider, "workload-nginx", 80, "", true, dependsOnDDAgent /* for DDM */, dependsOnVPA); err != nil {
				return err
			}

			if _, err := redis.K8sAppDefinition(&awsEnv, kubeProvider, "workload-redis", true, dependsOnDDAgent /* for DDM */, dependsOnVPA); err != nil {
				return err
			}

			if _, err := cpustress.K8sAppDefinition(&awsEnv, kubeProvider, "workload-cpustress"); err != nil {
				return err
			}
		}

		if params.deployArgoRollout {
			if _, err := nginx.K8sRolloutAppDefinition(&awsEnv, kubeProvider, "workload-argo-rollout-nginx", 80, dependsOnDDAgent, dependsOnArgoRollout); err != nil {
				return err
			}
		}
	}

	if dependsOnDDAgent != nil {
		for _, appFunc := range params.depWorkloadAppFuncs {
			_, err := appFunc(&awsEnv, kubeProvider, dependsOnDDAgent)
			if err != nil {
				return err
			}
		}
	}

	for _, appFunc := range params.workloadAppFuncs {
		_, err := appFunc(&awsEnv, kubeProvider)
		if err != nil {
			return err
		}
	}

	if params.deployOperator && len(params.operatorDDAOptions) > 0 {
		if !params.withoutCSIDriver {
			if err := csidriver.NewDatadogCSIDriver(&awsEnv, kubeProvider, csiDriverCommitSHA); err != nil {
				return err
			}
		}
		ddaWithOperatorComp, err := agent.NewDDAWithOperator(&awsEnv, awsEnv.CommonNamer().ResourceName("kind-with-operator"), kubeProvider, params.operatorDDAOptions...)
		if err != nil {
			return err
		}

		if err := ddaWithOperatorComp.Export(ctx, env.KubernetesAgentOutput()); err != nil {
			return err
		}

	}

	if len(params.agentOptions) == 0 && len(params.operatorDDAOptions) == 0 && params.standaloneDdotFunc == nil {
		env.DisableAgent()
	}

	return nil
}

// useFakeintake exports fakeIntake and configures the Agent and the DatadogAgent of params to send to it.
func useFakeintake(ctx *pulumi.Context, env outputs.KubernetesOutputs, params *RunParams, fakeIntake *fakeintakeComp.Fakeintake) error {
	if err := fakeIntake.Export(ctx, env.FakeIntakeOutput()); err != nil {
		return err
	}
	if len(params.agentOptions) > 0 {
		newOpts := []kubernetesagentparams.Option{kubernetesagentparams.WithFakeintake(fakeIntake)}
		params.agentOptions = append(newOpts, params.agentOptions...)
	}
	if params.operatorDDAOptions != nil {
		newDdaOpts := []agentwithoperatorparams.Option{agentwithoperatorparams.WithFakeIntake(fakeIntake)}
		params.operatorDDAOptions = append(newDdaOpts, params.operatorDDAOptions...)
	}
	return nil
}
