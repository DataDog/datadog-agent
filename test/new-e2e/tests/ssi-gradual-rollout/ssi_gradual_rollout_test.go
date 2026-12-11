// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package ssigradualrollout provides end-to-end tests for the SSI gradual rollout image
// resolver. It deploys an in-cluster mock container registry and asserts that the
// cluster-agent's admission webhook injects digest-based lib images for every
// default-language target when gradual rollout is enabled (the default).
package ssigradualrollout

import (
	"crypto/sha256"
	_ "embed"
	"fmt"
	"testing"

	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/ssi/testutils"
	"github.com/DataDog/datadog-agent/test/e2e-framework/common/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/kubernetesagentparams"
	compkube "github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/kindvm"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners"
	provkindvm "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/kubernetes/kindvm"
	provlocal "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/local/kubernetes"
)

//go:embed testdata/base.yaml
var baseHelmValues string

//go:embed testdata/default_opt_in.yaml
var defaultOptInHelmValues string

type provisionerOptions struct {
	agentOptions                  []kubernetesagentparams.Option
	workloadAppFunc               compkube.WorkloadAppFunc
	agentDependentWorkloadAppFunc compkube.AgentDependentWorkloadAppFunc
}

func kindProvisioner(opts provisionerOptions) provisioners.TypedProvisioner[environments.Kubernetes] {
	if provlocal.IsKindLocal() {
		var localOpts []provlocal.ProvisionerOption
		if len(opts.agentOptions) > 0 {
			localOpts = append(localOpts, provlocal.WithAgentOptions(opts.agentOptions...))
		}
		if opts.workloadAppFunc != nil {
			localOpts = append(localOpts, provlocal.WithWorkloadApp(opts.workloadAppFunc))
		}
		if opts.agentDependentWorkloadAppFunc != nil {
			localOpts = append(localOpts, provlocal.WithAgentDependentWorkloadApp(opts.agentDependentWorkloadAppFunc))
		}
		return provlocal.Provisioner(localOpts...)
	}

	runOpts := []kindvm.RunOption{
		// TODO: Mirror Kubernetes component and workload images internally.
		kindvm.WithInternetAccess(),
		kindvm.WithFakeintakeOptions(fakeintake.WithMemory(4096)),
	}
	if len(opts.agentOptions) > 0 {
		runOpts = append(runOpts, kindvm.WithAgentOptions(opts.agentOptions...))
	}
	if opts.workloadAppFunc != nil {
		runOpts = append(runOpts, kindvm.WithWorkloadApp(opts.workloadAppFunc))
	}
	if opts.agentDependentWorkloadAppFunc != nil {
		runOpts = append(runOpts, kindvm.WithAgentDependentWorkloadApp(opts.agentDependentWorkloadAppFunc))
	}
	return provkindvm.Provisioner(provkindvm.WithRunOptions(runOpts...))
}

type ssiGradualRolloutSuite struct {
	e2e.BaseSuite[environments.Kubernetes]
}

func TestSSIGradualRolloutSuite(t *testing.T) {
	e2e.Run(t, &ssiGradualRolloutSuite{}, e2e.WithProvisioner(kindProvisioner(provisionerOptions{
		agentOptions: []kubernetesagentparams.Option{
			kubernetesagentparams.WithHelmValues(baseHelmValues),
		},
		workloadAppFunc: func(e config.Env, kubeProvider *kubernetes.Provider) (*compkube.Workload, error) {
			return nil, deployMockRegistry(e, kubeProvider)
		},
	})))
}

// Mirrors supportedLanguages in
// pkg/clusteragent/admission/mutate/autoinstrumentation/language_versions.go. With no
// ddTraceVersions in the target config, the cluster-agent injects all of these.
var defaultSSILanguages = []string{"java", "js", "python", "dotnet", "ruby", "php"}

func (v *ssiGradualRolloutSuite) TestDefaultOptIn() {
	const (
		scenarioNamespace = "gradual-rollout-default"
		appName           = "gradual-rollout-app"
	)

	// Force a cluster-agent restart when the CA rotates: its cert pool is snapshotted
	// at startup, and in E2E_DEV_MODE the cluster persists across binary invocations
	// while sync.Once regenerates certs each run. No-op in CI.
	caCertPEM, _, _, err := getCerts()
	require.NoError(v.T(), err)
	certHash := fmt.Sprintf("%x", sha256.Sum256(caCertPEM))

	v.UpdateEnv(kindProvisioner(provisionerOptions{
		agentOptions: []kubernetesagentparams.Option{
			kubernetesagentparams.WithHelmValues(baseHelmValues),
			kubernetesagentparams.WithHelmValues(defaultOptInHelmValues),
			kubernetesagentparams.WithHelmValues(fmt.Sprintf(
				"clusterAgent:\n  podAnnotations:\n    checksum/mock-registry-ca: %q\n",
				certHash[:16],
			)),
		},
		workloadAppFunc: func(e config.Env, kubeProvider *kubernetes.Provider) (*compkube.Workload, error) {
			return nil, deployMockRegistry(e, kubeProvider)
		},
		agentDependentWorkloadAppFunc: func(e config.Env, kubeProvider *kubernetes.Provider, dependsOnAgent pulumi.ResourceOption) (*compkube.Workload, error) {
			return nil, deployTestWorkload(e, kubeProvider, scenarioNamespace, appName, dependsOnAgent)
		},
	}))

	k8s := v.Env().KubernetesCluster.Client()
	pod := findMutatedPod(v.T(), k8s, scenarioNamespace, appName)
	// The exact mock digest proves the resolver used the mock registry.
	expected := make(map[string]string, len(defaultSSILanguages))
	for _, lang := range defaultSSILanguages {
		expected[lang] = fakeRegistryDigest
	}
	testutils.NewPodValidator(pod, testutils.InjectionModeAuto).RequireLibraryVersions(v.T(), expected)
}
