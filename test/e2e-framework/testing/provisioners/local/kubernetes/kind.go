// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package localkubernetes contains the provisioner for the local Kubernetes based environments
package localkubernetes

import (
	"fmt"
	"os/exec"
	"strings"

	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/command"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agent"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agent/helm"
	fakeintakeComp "github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/kubernetesagentparams"
	kubeComp "github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes"
	"github.com/DataDog/datadog-agent/test/e2e-framework/resources/local"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/optional"
)

const (
	provisionerBaseID = "local-kind-"
	defaultVMName     = "kind"
)

// ProvisionerParams contains all the parameters needed to create the environment
type ProvisionerParams struct {
	name                string
	agentOptions        []kubernetesagentparams.Option
	preAgentHooks       []PreAgentHook
	fakeintakeOptions   []fakeintake.Option
	extraConfigParams   runner.ConfigMap
	workloadAppFuncs    []kubeComp.WorkloadAppFunc
	depWorkloadAppFuncs []kubeComp.AgentDependentWorkloadAppFunc
	// fakeintakeWorkloadAppFuncs are workloads that need the fakeintake, e.g. to send it data.
	fakeintakeWorkloadAppFuncs []FakeintakeWorkloadAppFunc
	// standaloneDdotFunc, when non-nil, deploys a standalone DDOT (Datadog
	// Distribution of OpenTelemetry) agent DaemonSet in addition to (or instead
	// of) the Datadog Helm chart. See StandaloneDdotDeployFunc.
	standaloneDdotFunc StandaloneDdotDeployFunc
	// agentOptionsSet is true once WithAgentOptions or WithoutAgent has been called
	// explicitly. It lets KindRunFunc distinguish "caller wants the Helm agent deployed
	// alongside a standalone DDOT agent" from "agentOptions is just its non-nil zero value".
	agentOptionsSet bool
	workerNodes     []kubeComp.KindWorkerNode
	imagesToLoad    []string
}

func newProvisionerParams() *ProvisionerParams {
	return &ProvisionerParams{
		name:              defaultVMName,
		agentOptions:      []kubernetesagentparams.Option{},
		preAgentHooks:     []PreAgentHook{},
		fakeintakeOptions: []fakeintake.Option{},
		extraConfigParams: runner.ConfigMap{},
	}
}

// ProvisionerOption is a function that modifies the ProvisionerParams
type ProvisionerOption func(*ProvisionerParams) error

// PreAgentHook is executed after the Kubernetes provider is ready but before the agent is installed.
// It is called during the Pulumi program registration phase to register additional resources
// (e.g. RBAC bindings) that must be created before the agent is deployed.
type PreAgentHook func(e config.Env, kubeProvider *kubernetes.Provider) error

// StandaloneDdotDeployFunc is a callback invoked by KindRunFunc to deploy a
// standalone DDOT (Datadog Distribution of OpenTelemetry) agent DaemonSet
// (e.g. otel-agent with DD_OTEL_STANDALONE=true) after the cluster and
// fakeintake have been provisioned.
type StandaloneDdotDeployFunc func(e config.Env, kubeProvider *kubernetes.Provider, fakeIntake *fakeintakeComp.Fakeintake) (*agent.KubernetesAgent, error)

// FakeintakeWorkloadAppFunc deploys a workload that needs the fakeintake, e.g. a standalone
// dogstatsd that sends it metrics. fakeIntake is nil when the environment has no fakeintake.
type FakeintakeWorkloadAppFunc func(e config.Env, kubeProvider *kubernetes.Provider, fakeIntake *fakeintakeComp.Fakeintake) (*kubeComp.Workload, error)

// WithName sets the name of the provisioner
func WithName(name string) ProvisionerOption {
	return func(params *ProvisionerParams) error {
		params.name = name
		return nil
	}
}

// WithAgentOptions adds options to the agent
func WithAgentOptions(opts ...kubernetesagentparams.Option) ProvisionerOption {
	return func(params *ProvisionerParams) error {
		// Ensure non-nil so calling WithAgentOptions() (with zero opts) never disables agent deployment.
		params.agentOptions = append([]kubernetesagentparams.Option{}, opts...)
		params.agentOptionsSet = true
		return nil
	}
}

// WithPreAgentHook adds a hook that runs before the agent installation.
func WithPreAgentHook(hook PreAgentHook) ProvisionerOption {
	return func(params *ProvisionerParams) error {
		params.preAgentHooks = append(params.preAgentHooks, hook)
		return nil
	}
}

// WithoutFakeIntake removes the fake intake
func WithoutFakeIntake() ProvisionerOption {
	return func(params *ProvisionerParams) error {
		params.fakeintakeOptions = nil
		return nil
	}
}

// WithoutAgent removes the agent
func WithoutAgent() ProvisionerOption {
	return func(params *ProvisionerParams) error {
		params.agentOptions = nil
		params.agentOptionsSet = true
		return nil
	}
}

// WithExtraConfigParams adds extra config parameters to the environment
func WithExtraConfigParams(configMap runner.ConfigMap) ProvisionerOption {
	return func(params *ProvisionerParams) error {
		params.extraConfigParams = configMap
		return nil
	}
}

// WithWorkloadApp adds a workload app to the environment
func WithWorkloadApp(appFunc kubeComp.WorkloadAppFunc) ProvisionerOption {
	return func(params *ProvisionerParams) error {
		params.workloadAppFuncs = append(params.workloadAppFuncs, appFunc)
		return nil
	}
}

// WithAgentDependentWorkloadApp adds a workload app to the environment with the agent passed in
func WithAgentDependentWorkloadApp(appFunc kubeComp.AgentDependentWorkloadAppFunc) ProvisionerOption {
	return func(params *ProvisionerParams) error {
		params.depWorkloadAppFuncs = append(params.depWorkloadAppFuncs, appFunc)
		return nil
	}
}

// WithFakeintakeWorkloadApp adds a workload app to the environment with the fakeintake passed in
func WithFakeintakeWorkloadApp(appFunc FakeintakeWorkloadAppFunc) ProvisionerOption {
	return func(params *ProvisionerParams) error {
		params.fakeintakeWorkloadAppFuncs = append(params.fakeintakeWorkloadAppFuncs, appFunc)
		return nil
	}
}

// WithStandaloneOTelAgent sets a callback that deploys a standalone agent DaemonSet
// (e.g. otel-agent with DD_OTEL_STANDALONE=true) using raw Kubernetes resources.
// By default this replaces the Datadog Helm chart; combine with an explicit
// WithAgentOptions call to deploy both side by side (e.g. to test that a standalone
// otel-agent doesn't conflict with a co-located core Agent).
func WithStandaloneOTelAgent(fn StandaloneDdotDeployFunc) ProvisionerOption {
	return func(params *ProvisionerParams) error {
		params.standaloneDdotFunc = fn
		return nil
	}
}

// WithKindWorkerNodes sets the worker nodes for the kind cluster.
func WithKindWorkerNodes(nodes ...kubeComp.KindWorkerNode) ProvisionerOption {
	return func(params *ProvisionerParams) error {
		params.workerNodes = nodes
		return nil
	}
}

// WithKindLoadImage pre-loads a Docker image into the kind cluster before the agent is deployed.
// This is required when using locally-built images that are not available in any registry;
// pair it with imagePullPolicy: Never in Helm values.
// The image must be present in the local Docker daemon before running the test.
// The Agent and Cluster Agent images given with --agent-image and --cluster-agent-image don't
// need it: the provisioner loads local builds of them itself (see kindImagesToLoad).
// An image rebuilt under the same tag isn't loaded again into an existing cluster: use a new tag
// for each build.
func WithKindLoadImage(image string) ProvisionerOption {
	return func(params *ProvisionerParams) error {
		params.imagesToLoad = append(params.imagesToLoad, image)
		return nil
	}
}

// IsKindLocal returns true when the tests should run on a local kind cluster instead of a kind
// cluster on an EC2 VM. That's the case when E2E_DEV_LOCAL=true or E2E_PROVISIONER=kind-local.
func IsKindLocal() bool {
	devLocal, err := runner.GetProfile().ParamStore().GetBoolWithDefault(parameters.DevLocal, false)
	if err == nil && devLocal {
		return true
	}
	provisioner, err := runner.GetProfile().ParamStore().GetWithDefault(parameters.Provisioner, "")
	return err == nil && strings.EqualFold(provisioner, "kind-local")
}

// Provisioner creates a new provisioner
func Provisioner(opts ...ProvisionerOption) provisioners.TypedProvisioner[environments.Kubernetes] {
	// We ALWAYS need to make a deep copy of `params`, as the provisioner can be called multiple times.
	// and it's easy to forget about it, leading to hard to debug issues.
	params := newProvisionerParams()
	_ = optional.ApplyOptions(params, opts)

	provisioner := provisioners.NewTypedPulumiProvisioner(provisionerBaseID+params.name, func(ctx *pulumi.Context, env *environments.Kubernetes) error {
		// We ALWAYS need to make a deep copy of `params`, as the provisioner can be called multiple times.
		// and it's easy to forget about it, leading to hard to debug issues.
		params := newProvisionerParams()
		_ = optional.ApplyOptions(params, opts)

		return KindRunFunc(ctx, env, params)
	}, params.extraConfigParams)

	return provisioner
}

// KindRunFunc is the Pulumi run function that runs the provisioner
func KindRunFunc(ctx *pulumi.Context, env *environments.Kubernetes, params *ProvisionerParams) error {

	localEnv, err := local.NewEnvironment(ctx)
	if err != nil {
		return err
	}

	kindCluster, err := kubeComp.NewLocalKindClusterWithConfig(&localEnv, params.name, localEnv.KubernetesVersion(), kubeComp.KindConfigFlags{
		WorkerNodes: params.workerNodes,
	})
	if err != nil {
		return err
	}

	err = kindCluster.Export(ctx, &env.KubernetesCluster.ClusterOutput)
	if err != nil {
		return err
	}

	kubeProvider, err := kubernetes.NewProvider(ctx, localEnv.CommonNamer().ResourceName("k8s-provider"), &kubernetes.ProviderArgs{
		EnableServerSideApply: pulumi.Bool(true),
		Kubeconfig:            kindCluster.KubeConfig,
	})
	if err != nil {
		return err
	}

	// Execute pre-agent hooks to allow callers to register additional Pulumi resources
	// (e.g. RBAC bindings) that must exist before the agent is installed.
	for _, hook := range params.preAgentHooks {
		if err := hook(&localEnv, kubeProvider); err != nil {
			return err
		}
	}

	// deployHelmAgent decides whether the Datadog Helm chart is installed. It's always
	// installed when the caller didn't request a standalone DDOT agent (preserving the
	// pre-existing default). When a standalone DDOT agent is requested, the Helm chart is
	// only installed on top of it if the caller explicitly opted in via WithAgentOptions
	// (or WithoutAgent) - otherwise standaloneDdotFunc alone continues to mean
	// "standalone DDOT agent only", matching prior behavior.
	deployHelmAgent := params.agentOptions != nil && (params.standaloneDdotFunc == nil || params.agentOptionsSet)

	// Only load the configured images when the Helm chart is deployed: it's the only deployment
	// that waits for the load commands. The standalone DDOT agent also runs the --agent-image
	// image, but it doesn't wait for them, so it could start before the image is loaded. In a
	// DDOT-only suite the image isn't loaded and the cluster pulls it from its registry.
	var configuredImages []string
	if deployHelmAgent {
		configuredImages = []string{localEnv.AgentFullImagePath(), localEnv.ClusterAgentFullImagePath()}
	}

	// Load images into kind cluster before agent deployment.
	// Creates a Pulumi local.Command resource for each image that depends on the cluster being up.
	// The agent deployment will depend on these commands to ensure images are loaded first.
	var imageLoadOptions []kubernetesagentparams.Option
	imagesToLoad := kindImagesToLoad(params.imagesToLoad, configuredImages, localImageExists)
	if len(imagesToLoad) > 0 {
		localRunner := command.NewLocalRunner(&localEnv, command.LocalRunnerArgs{
			OSCommand: command.NewUnixOSCommand(),
		})
		var imageLoadDeps []pulumi.Resource
		for i, img := range imagesToLoad {
			img := img // capture for closure
			loadCmd, loadErr := localRunner.Command(
				fmt.Sprintf("kind-load-image-%d", i),
				&command.Args{
					Create: kindCluster.ClusterName.ApplyT(func(clusterName string) string {
						return fmt.Sprintf("kind load docker-image %s --name %s", img, clusterName)
					}).(pulumi.StringOutput),
					// Trigger re-run when the cluster is recreated. KubeConfig changes on
					// every new cluster (new TLS certs), so this ensures the image is
					// reloaded into the replacement cluster even when the cluster name and
					// image haven't changed.
					Triggers: pulumi.Array{kindCluster.KubeConfig},
				},
				utils.PulumiDependsOn(kindCluster),
			)
			if loadErr != nil {
				return loadErr
			}
			imageLoadDeps = append(imageLoadDeps, loadCmd)
		}
		imageLoadOptions = append(imageLoadOptions, kubernetesagentparams.WithPulumiResourceOptions(utils.PulumiDependsOn(imageLoadDeps...)))
	}

	var fakeIntake *fakeintakeComp.Fakeintake

	if params.fakeintakeOptions != nil {
		var hostFakeIntake *fakeintakeComp.Fakeintake
		fakeIntake, hostFakeIntake, err = fakeintakeComp.NewLocalKindFakeintake(&localEnv, "fakeintake", kindCluster)
		if err != nil {
			return err
		}
		err = hostFakeIntake.Export(ctx, &env.FakeIntake.FakeintakeOutput)
		if err != nil {
			return err
		}

		if params.agentOptions != nil {
			newOpts := []kubernetesagentparams.Option{kubernetesagentparams.WithFakeintake(fakeIntake)}
			params.agentOptions = append(newOpts, params.agentOptions...)
		}
	} else {
		env.FakeIntake = nil
	}

	if deployHelmAgent {
		kindClusterName := ctx.Stack()
		helmValues := `
datadog:
  kubelet:
    tlsVerify: false
agents:
  useHostNetwork: true
`

		newOpts := []kubernetesagentparams.Option{
			kubernetesagentparams.WithHelmValues(helmValues),
			// Like the kind VM scenario. Use the cluster name instead of ctx.Stack(): the cluster
			// name is truncated when the stack name is long, and the tests match the tags against it.
			kubernetesagentparams.WithClusterName(kindCluster.ClusterName),
			kubernetesagentparams.WithStackIDTag(kindCluster.ClusterName),
		}
		params.agentOptions = append(newOpts, params.agentOptions...)
		params.agentOptions = append(params.agentOptions, imageLoadOptions...)
		agent, err := helm.NewKubernetesAgent(&localEnv, kindClusterName, kubeProvider, params.agentOptions...)
		if err != nil {
			return err
		}
		err = agent.Export(ctx, &env.Agent.KubernetesAgentOutput)
		if err != nil {
			return err
		}
		dependsOnDDAgent := utils.PulumiDependsOn(agent)
		for _, appFunc := range params.depWorkloadAppFuncs {
			_, err := appFunc(&localEnv, kubeProvider, dependsOnDDAgent)
			if err != nil {
				return err
			}
		}
	} else if params.standaloneDdotFunc == nil {
		env.Agent = nil
	}

	// The standalone DDOT agent is deployed after (and, when both are present, exported
	// after) the Helm agent so env.Agent resolves to the standalone DDOT agent - mirroring
	// scenarios/aws/kindvm/run.go's ordering for the AWS KinD scenario.
	if params.standaloneDdotFunc != nil {
		standaloneDdot, err := params.standaloneDdotFunc(&localEnv, kubeProvider, fakeIntake)
		if err != nil {
			return err
		}
		if err := standaloneDdot.Export(ctx, &env.Agent.KubernetesAgentOutput); err != nil {
			return err
		}
	}

	for _, appFunc := range params.workloadAppFuncs {
		_, err := appFunc(&localEnv, kubeProvider)
		if err != nil {
			return err
		}
	}

	for _, appFunc := range params.fakeintakeWorkloadAppFuncs {
		_, err := appFunc(&localEnv, kubeProvider, fakeIntake)
		if err != nil {
			return err
		}
	}

	return nil
}

// kindImagesToLoad returns the images to load into the kind cluster, each one once:
//   - requested: the images given with WithKindLoadImage. They're always included, so that a
//     missing image makes `kind load` fail instead of the pods failing to pull it later.
//   - configured: the Agent and Cluster Agent images given with --agent-image and
//     --cluster-agent-image. They're only included when they don't name a registry and exist in
//     the local Docker daemon, like a local build such as agent:dev. Otherwise, the cluster pulls
//     them from their registry, like a released image. `kind load` can fail on images pulled
//     into Docker from a registry: Docker may keep only the local platform of a multi-platform
//     image, and kind imports all platforms.
//
// localImageExists is a parameter so that tests can fake the Docker lookup.
func kindImagesToLoad(requested, configured []string, localImageExists func(image string) bool) []string {
	var images []string
	seen := make(map[string]bool)

	for _, image := range requested {
		if seen[image] {
			continue
		}
		seen[image] = true
		images = append(images, image)
	}

	for _, image := range configured {
		if image == "" || seen[image] || namesRegistry(image) || !localImageExists(image) {
			continue
		}
		seen[image] = true
		images = append(images, image)
	}

	return images
}

// namesRegistry reports whether image starts with a registry host, like gcr.io/datadoghq/agent
// or localhost:5000/agent. It follows Docker's rule: the part before the first "/" is a registry
// when it contains a "." or a ":", or is "localhost".
func namesRegistry(image string) bool {
	first, _, found := strings.Cut(image, "/")
	if !found {
		return false
	}
	return strings.ContainsAny(first, ".:") || first == "localhost"
}

// localImageExists reports whether image exists in the local Docker daemon.
func localImageExists(image string) bool {
	return exec.Command("docker", "image", "inspect", image).Run() == nil
}
