// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package kindvm

import (
	"fmt"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentwithoperatorparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/kubernetesagentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/operatorparams"
	kubecomp "github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes/cilium"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes/mokka"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/resources/aws"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/optional"
)

const defaultKindName = "kind"
const csiDriverCommitSHA = "d91af776a15382b030035129e3b93dc8620d787e"

// RunParams collects parameters for the Kind-on-VM scenario
type RunParams struct {
	Name                     string
	vmOptions                []ec2.VMOption
	agentOptions             []kubernetesagentparams.Option
	fakeintakeOptions        []fakeintake.Option
	ciliumOptions            []cilium.Option
	preAgentWorkloadAppFuncs []kubecomp.WorkloadAppFunc
	workloadAppFuncs         []kubecomp.WorkloadAppFunc
	depWorkloadAppFuncs      []kubecomp.AgentDependentWorkloadAppFunc

	deployOperator     bool
	operatorDDAOptions []agentwithoperatorparams.Option
	operatorOptions    []operatorparams.Option
	deployDogstatsd    bool
	deployTestWorkload bool
	deployArgoRollout  bool

	// mokkaInstallations holds one set of options per Mokka installation (simulated GPU pool).
	// See WithMokka.
	mokkaInstallations [][]mokka.Option

	// standaloneDdotFunc, when non-nil, deploys a standalone DDOT (Datadog
	// Distribution of OpenTelemetry) agent DaemonSet using raw Kubernetes
	// resources instead of the Datadog Helm chart.
	// See StandaloneDdotDeployFunc and WithStandaloneOTelAgent.
	standaloneDdotFunc StandaloneDdotDeployFunc

	// workerNodes configures the kind cluster worker nodes with custom labels and taints.
	// When empty the cluster uses the default single worker node.
	workerNodes []kubecomp.KindWorkerNode

	// mountDockerSocket bind-mounts /var/run/docker.sock from the EC2 host into
	// each kind node, surfacing the host's dockerd inside the cluster.
	mountDockerSocket bool

	// fakeintakeOnHost runs the fakeintake as a Docker container on the kind VM instead of on ECS Fargate.
	// See WithFakeintakeOnHost.
	fakeintakeOnHost bool

	// withoutVPA skips the VerticalPodAutoscaler CRD. See WithoutVPA.
	withoutVPA bool

	// withoutCSIDriver skips the Datadog CSI driver deployed with the operator DatadogAgent. See WithoutCSIDriver.
	withoutCSIDriver bool

	// kubernetesResourcesDeletedWithVM skips the deletion of the Kubernetes resources through the API when the
	// VM is deleted. See WithKubernetesResourcesDeletedWithVM.
	kubernetesResourcesDeletedWithVM bool
}

type RunOption = func(*RunParams) error

func GetRunParams(opts ...RunOption) *RunParams {
	p := &RunParams{
		Name:                     defaultKindName,
		vmOptions:                []ec2.VMOption{ec2.WithOS(os.UbuntuKindDefault)},
		agentOptions:             nil, // nil by default - Agent is only deployed when options are explicitly provided
		fakeintakeOptions:        []fakeintake.Option{},
		preAgentWorkloadAppFuncs: []kubecomp.WorkloadAppFunc{},
		workloadAppFuncs:         []kubecomp.WorkloadAppFunc{},
		depWorkloadAppFuncs:      []kubecomp.AgentDependentWorkloadAppFunc{},
		operatorOptions:          []operatorparams.Option{},
		operatorDDAOptions:       nil, // nil by default - DDA is only deployed when options are explicitly provided
		deployDogstatsd:          false,
		deployOperator:           false,
		workerNodes:              []kubecomp.KindWorkerNode{},
	}
	if err := optional.ApplyOptions(p, opts); err != nil {
		panic(fmt.Errorf("unable to apply RunOption, err: %w", err))
	}
	return p
}

// ParamsFromEnvironment maps the environment to default Kind scenario parameters
func ParamsFromEnvironment(e aws.Environment) *RunParams {
	p := &RunParams{
		Name: defaultKindName,
	}

	osDesc := os.DescriptorFromString(e.InfraOSDescriptor(), os.UbuntuKindDefault)
	p.vmOptions = append(p.vmOptions, ec2.WithOS(osDesc))

	// Agent defaults
	if e.AgentDeploy() && !e.AgentDeployWithOperator() {
		p.agentOptions = append(p.agentOptions, kubernetesagentparams.WithNamespace("datadog"))
	}

	// Fakeintake
	if e.AgentDeploy() && e.AgentUseFakeintake() {
		fi := []fakeintake.Option{fakeintake.WithMemory(2048)}
		if e.InfraShouldDeployFakeintakeWithLB() {
			fi = append(fi, fakeintake.WithLoadBalancer())
		}
		if e.AgentUseDualShipping() {
			fi = append(fi, fakeintake.WithoutDDDevForwarding())
		}
		if retention := e.AgentFakeintakeRetentionPeriod(); retention != "" {
			fi = append(fi, fakeintake.WithRetentionPeriod(retention))
		}
		p.fakeintakeOptions = fi
	}

	p.deployOperator = e.AgentDeployWithOperator()
	p.deployDogstatsd = e.DogstatsdDeploy()
	p.deployTestWorkload = e.TestingWorkloadDeploy()
	return p
}

// WithName sets scenario name
func WithName(name string) RunOption { return func(p *RunParams) error { p.Name = name; return nil } }

// WithVMOptions sets VM options
func WithVMOptions(opts ...ec2.VMOption) RunOption {
	return func(p *RunParams) error { p.vmOptions = append(p.vmOptions, opts...); return nil }
}

// WithoutInternetAccess opts the Kind VM out of internet access: the account's default
// security groups are replaced with the ones configured to block internet access (see
// ec2.WithoutInternetAccess). The Kubernetes test provisioner applies this by default;
// direct scenario callers must opt in.
func WithoutInternetAccess() RunOption {
	return WithVMOptions(ec2.WithoutInternetAccess())
}

// WithInternetAccess explicitly opts the Kind VM into internet access, overriding a
// WithoutInternetAccess option set earlier in the options list.
func WithInternetAccess() RunOption {
	return WithVMOptions(ec2.WithInternetAccess())
}

// WithAgentOptions sets agent options
func WithAgentOptions(opts ...kubernetesagentparams.Option) RunOption {
	return func(p *RunParams) error { p.agentOptions = append(p.agentOptions, opts...); return nil }
}

// WithFakeintakeOptions sets fakeintake options
func WithFakeintakeOptions(opts ...fakeintake.Option) RunOption {
	return func(p *RunParams) error { p.fakeintakeOptions = append(p.fakeintakeOptions, opts...); return nil }
}

// WithoutFakeIntake disables fakeintake creation
func WithoutFakeIntake() RunOption {
	return func(p *RunParams) error { p.fakeintakeOptions = nil; return nil }
}

// WithCiliumOptions sets cilium options
func WithCiliumOptions(opts ...cilium.Option) RunOption {
	return func(p *RunParams) error { p.ciliumOptions = append(p.ciliumOptions, opts...); return nil }
}

// WithDeployOperator enables operator path
func WithDeployOperator() RunOption {
	return func(p *RunParams) error { p.deployOperator = true; return nil }
}

// WithOperatorDDAOptions sets DDA options for operator path.
// When called, the DatadogAgent custom resource will be deployed with these options.
func WithOperatorDDAOptions(opts ...agentwithoperatorparams.Option) RunOption {
	return func(p *RunParams) error {
		if p.operatorDDAOptions == nil {
			p.operatorDDAOptions = opts
		} else {
			p.operatorDDAOptions = append(p.operatorDDAOptions, opts...)
		}
		return nil
	}
}

// WithoutDDA removes the DatadogAgent custom resource deployment.
// Use this to deploy only the operator without a DDA instance.
func WithoutDDA() RunOption {
	return func(p *RunParams) error {
		p.operatorDDAOptions = nil
		return nil
	}
}

// WithDeployDogstatsd enables dogstatsd deployment
func WithDeployDogstatsd() RunOption {
	return func(p *RunParams) error { p.deployDogstatsd = true; return nil }
}

// WithDeployTestWorkload enables test workloads
func WithDeployTestWorkload() RunOption {
	return func(p *RunParams) error { p.deployTestWorkload = true; return nil }
}

// WithPreAgentWorkloadApp adds a workload app that must be ready before the Agent is installed.
func WithPreAgentWorkloadApp(appFunc kubecomp.WorkloadAppFunc) RunOption {
	return func(p *RunParams) error {
		p.preAgentWorkloadAppFuncs = append(p.preAgentWorkloadAppFuncs, appFunc)
		return nil
	}
}

// WithWorkloadApp adds a workload app to the environment
func WithWorkloadApp(appFunc kubecomp.WorkloadAppFunc) RunOption {
	return func(p *RunParams) error { p.workloadAppFuncs = append(p.workloadAppFuncs, appFunc); return nil }
}

// WithAgentDependentWorkloadApp adds a workload app to the environment with the agent passed in
func WithAgentDependentWorkloadApp(appFunc kubecomp.AgentDependentWorkloadAppFunc) RunOption {
	return func(p *RunParams) error {
		p.depWorkloadAppFuncs = append(p.depWorkloadAppFuncs, appFunc)
		return nil
	}
}

// WithDeployArgoRollout enables Argo Rollout deployment
func WithDeployArgoRollout() RunOption {
	return func(p *RunParams) error { p.deployArgoRollout = true; return nil }
}

// WithMokka installs Mokka (NVIDIA nvml-mock) and the NVIDIA device plugin before the Agent,
// so that the kind nodes expose simulated NVIDIA GPUs (nvidia.com/gpu) on a CPU-only VM.
// The Helm-deployed Agent is configured to see the mock GPUs (see mokka.AgentHelmValues).
//
// Call it once per GPU pool, giving each installation its own mokka.WithName and
// mokka.WithNodeSelector, e.g. to combine a T4 pool and a GB200 pool in the same cluster
// (untested: no suite combines several pools yet, and the chart may not support several releases
// in one namespace). Duplicate names are rejected.
//
// Mokka and the device plugin are pulled from ghcr.io and nvcr.io, so the VM needs internet
// access (WithInternetAccess) until those images are mirrored in the internal registry.
func WithMokka(opts ...mokka.Option) RunOption {
	return func(p *RunParams) error {
		p.mokkaInstallations = append(p.mokkaInstallations, opts)
		return nil
	}
}

// WithOperatorOptions sets operator options
func WithOperatorOptions(opts ...operatorparams.Option) RunOption {
	return func(p *RunParams) error { p.operatorOptions = append(p.operatorOptions, opts...); return nil }
}

// WithStandaloneOTelAgent sets a callback that deploys a standalone agent DaemonSet
// (e.g. otel-agent with DD_OTEL_STANDALONE=true) using raw Kubernetes resources,
// bypassing the Datadog Helm chart.
func WithStandaloneOTelAgent(fn StandaloneDdotDeployFunc) RunOption {
	return func(p *RunParams) error { p.standaloneDdotFunc = fn; return nil }
}

// WithKindWorkerNodes configures the kind cluster worker nodes: their labels, taints, kubelet flags and mounts.
// Use this to test workloads that depend on node topology (e.g. spot vs on-demand capacity types).
func WithKindWorkerNodes(nodes ...kubecomp.KindWorkerNode) RunOption {
	return func(p *RunParams) error {
		p.workerNodes = append(p.workerNodes, nodes...)
		return nil
	}
}

// WithMountDockerSocket bind-mounts /var/run/docker.sock from the EC2 host into
// each kind node. Use this to reproduce environments (e.g. GKE COS) where the
// kubelet runs on containerd but a separate dockerd is still reachable.
func WithMountDockerSocket() RunOption {
	return func(p *RunParams) error { p.mountDockerSocket = true; return nil }
}

// WithFakeintakeOnHost runs the fakeintake as a Docker container on the kind VM, published on port
// fakeintake.HostDockerPort of the VM private IP, instead of on ECS Fargate (see fakeintake.NewHostDockerInstance).
//
// It takes the ECS service off the critical path of the stack up and of the stack destroy, which saves minutes: the
// VM no longer waits for Fargate to schedule and health-check the task, and the fakeintake goes away with the VM.
// The kind pods and the machine running the tests reach the fakeintake on the VM private IP, like the kind API
// server, so the VM security groups must allow inbound TCP connections on that port.
//
// It has no effect with WithoutFakeIntake. The fakeintake options apply, except the Fargate-only ones (load
// balancer, CPU and task family name). dddev forwarding is disabled by default: enable it with
// fakeintake.WithDDDevForwarding on a VM with internet access only, see WithInternetAccess.
func WithFakeintakeOnHost() RunOption {
	return func(p *RunParams) error { p.fakeintakeOnHost = true; return nil }
}

// WithoutVPA skips the deployment of the VerticalPodAutoscaler CRD, for suites that don't use it.
// It can't be combined with WithDeployTestWorkload and Agent options (WithAgentOptions): the nginx and redis test
// workloads deployed with the Agent create VerticalPodAutoscalers.
func WithoutVPA() RunOption {
	return func(p *RunParams) error { p.withoutVPA = true; return nil }
}

// WithoutCSIDriver skips the deployment of the Datadog CSI driver, which is otherwise deployed along with the
// DatadogAgent of WithOperatorDDAOptions.
func WithoutCSIDriver() RunOption {
	return func(p *RunParams) error { p.withoutCSIDriver = true; return nil }
}

// WithKubernetesResourcesDeletedWithVM makes the stack destroy skip the deletion of the Kubernetes resources through
// the API: they go away with the VM and the kind cluster on it. It saves the time it takes to delete them one by one,
// including the CRDs, which wait for their custom resources to be deleted.
//
// It applies to every Kubernetes resource registered in the Pulumi program after RunWithEnv starts, including those
// of WithWorkloadApp, WithPreAgentWorkloadApp and WithAgentDependentWorkloadApp, by marking them deleted with the VM
// (pulumi.DeletedWith). A resource removed from the program while the VM stays, for example by UpdateEnv, is still
// deleted through the API. The VM replaces the DeletedWith the resources set themselves, such as the Kubernetes
// provider: if UpdateEnv replaces the provider while the VM stays, its resources are deleted through the API instead
// of being skipped.
//
// It can't reach the children of multi-language components, which the Kubernetes provider registers itself, such as
// those of helm/v4.Chart, kustomize/v2.Directory and yaml/v2.ConfigGroup: they are still deleted through the API.
// Prefer helm/v3.Release, kustomize.Directory and yaml.ConfigGroup, whose resources the program registers.
// Don't use it if the Pulumi program also creates Kubernetes resources in another cluster: they would no longer be
// deleted either.
func WithKubernetesResourcesDeletedWithVM() RunOption {
	return func(p *RunParams) error { p.kubernetesResourcesDeletedWithVM = true; return nil }
}
