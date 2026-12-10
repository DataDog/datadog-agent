// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package kindprovisioner provides KinD-only Kubernetes provisioners (AWS KinD VM and local KinD)
// for SSI E2E suites that do not need multi-cloud (EKS, AKS, GKE, OpenShift) provisioners.
package kindprovisioner

import (
	"encoding/json"
	"strings"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/kubernetesagentparams"
	kubeComp "github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/kindvm"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners"
	provkindvm "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/kubernetes/kindvm"
	provlocal "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/local/kubernetes"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
)

// Options contains the common options for KinD Kubernetes provisioners.
type Options struct {
	AgentOptions                  []kubernetesagentparams.Option
	WorkloadAppFunc               kubeComp.WorkloadAppFunc
	AgentDependentWorkloadAppFunc kubeComp.AgentDependentWorkloadAppFunc
}

// Provisioner returns a KinD Kubernetes provisioner based on E2E_PROVISIONER and E2E_DEV_LOCAL parameters.
// Supported provisioners: "kind" (default, AWS KinD VM) and "kind-local" (local KinD).
// E2E_DEV_LOCAL=true is a shortcut for E2E_PROVISIONER=kind-local.
func Provisioner(opts Options) provisioners.TypedProvisioner[environments.Kubernetes] {
	if useLocalKind() {
		return LocalProvisioner(opts)
	}
	return AWSProvisioner(opts)
}

// IsLocalMode returns true if E2E_DEV_LOCAL is set to "true" (via env var or config file).
func IsLocalMode() bool {
	devLocal, err := runner.GetProfile().ParamStore().GetBoolWithDefault(parameters.DevLocal, false)
	if err != nil {
		return false
	}
	return devLocal
}

func useLocalKind() bool {
	name := "kind"
	provisioner, err := runner.GetProfile().ParamStore().GetWithDefault(parameters.Provisioner, "")
	if err == nil && provisioner != "" {
		name = strings.ToLower(provisioner)
	}
	return name == "kind-local" || (name == "kind" && IsLocalMode())
}

// LocalProvisioner returns a local KinD provisioner.
func LocalProvisioner(opts Options) provisioners.TypedProvisioner[environments.Kubernetes] {
	var localOpts []provlocal.ProvisionerOption
	if len(opts.AgentOptions) > 0 {
		localOpts = append(localOpts, provlocal.WithAgentOptions(opts.AgentOptions...))
	}
	if opts.WorkloadAppFunc != nil {
		localOpts = append(localOpts, provlocal.WithWorkloadApp(opts.WorkloadAppFunc))
	}
	if opts.AgentDependentWorkloadAppFunc != nil {
		localOpts = append(localOpts, provlocal.WithAgentDependentWorkloadApp(opts.AgentDependentWorkloadAppFunc))
	}
	for _, image := range localAgentImagesFromStackParams() {
		localOpts = append(localOpts, provlocal.WithKindLoadImage(image))
	}
	return provlocal.Provisioner(localOpts...)
}

func localAgentImagesFromStackParams() []string {
	raw, err := runner.GetProfile().ParamStore().GetWithDefault(parameters.StackParameters, "")
	if err != nil || raw == "" {
		return nil
	}
	var params map[string]string
	if err := json.Unmarshal([]byte(raw), &params); err != nil {
		return nil
	}

	var images []string
	for _, key := range []string{
		"ddagent:" + config.DDAgentFullImagePathParamName,
		"ddagent:" + config.DDClusterAgentFullImagePathParamName,
	} {
		if image := params[key]; image != "" {
			images = append(images, image)
		}
	}
	return images
}

// AWSProvisioner returns an AWS KinD VM provisioner.
func AWSProvisioner(opts Options) provisioners.TypedProvisioner[environments.Kubernetes] {
	runOpts := []kindvm.RunOption{
		// TODO: Mirror Kubernetes component and workload images internally.
		kindvm.WithInternetAccess(),
		kindvm.WithFakeintakeOptions(fakeintake.WithMemory(4096)),
	}
	if len(opts.AgentOptions) > 0 {
		runOpts = append(runOpts, kindvm.WithAgentOptions(opts.AgentOptions...))
	}
	if opts.WorkloadAppFunc != nil {
		runOpts = append(runOpts, kindvm.WithWorkloadApp(opts.WorkloadAppFunc))
	}
	if opts.AgentDependentWorkloadAppFunc != nil {
		runOpts = append(runOpts, kindvm.WithAgentDependentWorkloadApp(opts.AgentDependentWorkloadAppFunc))
	}
	return provkindvm.Provisioner(provkindvm.WithRunOptions(runOpts...))
}
