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
	csidriver "github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/csi-driver"
	dogstatsdstandalone "github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/dogstatsd-standalone"
	fakeintakeComp "github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/kubernetesagentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/operator"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/operatorparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/docker"
	kubeComp "github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes/argorollouts"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes/cilium"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes/kaischeduler"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes/kueue"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes/mokka"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes/vpa"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/remote"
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

// remoteHostOutputs is implemented by environments that also want the VM running kind
// exported, on top of the regular KubernetesOutputs.
type remoteHostOutputs interface {
	RemoteHostOutput() *remote.HostOutput
}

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
	if params.deployOperator && (len(params.mokkaInstallations) > 0 || params.kaiSchedulerOptions != nil || params.kueueOptions != nil) {
		// The Agent values these need (mokka/kaischeduler/kueue.AgentHelmValues) are only applied to the Helm-deployed Agent.
		return errors.New("WithMokka, WithKAIScheduler and WithKueue are only supported with the Helm-deployed Agent, not with WithDeployOperator")
	}

	if params.withoutVPA && params.deployTestWorkload && len(params.agentOptions) > 0 {
		return errors.New("WithoutVPA can't be combined with WithDeployTestWorkload and Agent options: the nginx and redis test workloads create VerticalPodAutoscalers")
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

	host, err := ec2.NewVM(awsEnv, params.Name, params.vmOptions...)
	if err != nil {
		return err
	}
	// Environments that also need SSH access to the VM running kind (e.g. to side-load
	// locally built images into the kind nodes) opt in by exposing a RemoteHostOutput.
	if hostEnv, ok := env.(remoteHostOutputs); ok {
		if err := host.Export(ctx, hostEnv.RemoteHostOutput()); err != nil {
			return err
		}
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

		_, err = cilium.NewHelmInstallation(&awsEnv, kindCluster, ciliumParams, pulumi.Provider(kubeProvider), pulumi.DeletedWith(kubeProvider))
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

	preAgentWorkloads := make([]pulumi.Resource, 0, len(params.preAgentWorkloadAppFuncs)+len(params.mokkaInstallations)+2)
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
		// The GPU Operator deploys its device plugin on every node Mokka runs on: on the nodes of
		// another installation, it would compete with that installation's device plugin, or operator.
		if mokkaParams.GPUOperator != nil && len(params.mokkaInstallations) > 1 {
			return errors.New("mokka.WithGPUOperator must be used in the only WithMokka installation: the operator manages every Mokka node")
		}
		mokkaComp, err := mokka.NewInstallation(&awsEnv, mokkaParams, kubeProvider)
		if err != nil {
			return err
		}
		preAgentWorkloads = append(preAgentWorkloads, mokkaComp)
	}
	// The Cluster Agent watches KAI PodGroups, whose CRD comes with the KAI chart.
	if params.kaiSchedulerOptions != nil {
		kaiParams, err := kaischeduler.NewParams(params.kaiSchedulerOptions...)
		if err != nil {
			return err
		}
		kaiComp, err := kaischeduler.NewInstallation(&awsEnv, kaiParams, kubeProvider)
		if err != nil {
			return err
		}
		preAgentWorkloads = append(preAgentWorkloads, kaiComp)
	}
	// The Cluster Agent watches Kueue objects, whose CRDs come with the Kueue chart.
	if params.kueueOptions != nil {
		kueueParams, err := kueue.NewParams(params.kueueOptions...)
		if err != nil {
			return err
		}
		kueueComp, err := kueue.NewInstallation(&awsEnv, kueueParams, kubeProvider)
		if err != nil {
			return err
		}
		preAgentWorkloads = append(preAgentWorkloads, kueueComp)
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
		if params.kaiSchedulerOptions != nil {
			newOpts = append(newOpts, kubernetesagentparams.WithHelmValues(kaischeduler.AgentHelmValues()))
			// Older charts silently ignore datadog.kaiScheduler: bump the chart if the default is older.
			if semver.MustParse(agent.HelmVersion).LessThan(semver.MustParse(kaischeduler.MinDatadogChartVersion)) {
				newOpts = append(newOpts, kubernetesagentparams.WithHelmChartVersion(kaischeduler.MinDatadogChartVersion))
			}
		}
		if params.kueueOptions != nil {
			newOpts = append(newOpts, kubernetesagentparams.WithHelmValues(kueue.AgentHelmValues()))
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
		if err := DeployTestWorkload(&awsEnv, kubeProvider, TestWorkloadParams{
			DependsOnAgent:          dependsOnDDAgent,
			DependsOnVPA:            dependsOnVPA,
			DependsOnArgoRollout:    dependsOnArgoRollout,
			WithDogstatsdStandalone: params.deployDogstatsd,
			WithAgent:               len(params.agentOptions) > 0,
			WithArgoRollout:         params.deployArgoRollout,
		}); err != nil {
			return err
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
