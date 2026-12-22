// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package agent

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/config"
)

// helmTestEnv is the environment of a Helm installation of the Agent under Pulumi mocks.
type helmTestEnv struct {
	imageTestEnv
}

func (e *helmTestEnv) WithProviders(...config.ProviderID) pulumi.ResourceOption {
	return pulumi.Providers()
}
func (e *helmTestEnv) AgentAPIKey() pulumi.StringOutput {
	return pulumi.String("api-key").ToStringOutput()
}
func (e *helmTestEnv) AgentAPPKey() pulumi.StringOutput {
	return pulumi.String("app-key").ToStringOutput()
}
func (e *helmTestEnv) ImagePullRegistry() string   { return "" }
func (e *helmTestEnv) AgentHelmConfig() string     { return "" }
func (e *helmTestEnv) TestingWorkloadDeploy() bool { return false }

// recordingMocks records the resources registered under Pulumi mocks.
type recordingMocks struct {
	mu        sync.Mutex
	resources []pulumi.MockResourceArgs
}

func (m *recordingMocks) Call(args pulumi.MockCallArgs) (resource.PropertyMap, error) {
	return args.Args, nil
}

func (m *recordingMocks) NewResource(args pulumi.MockResourceArgs) (string, resource.PropertyMap, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resources = append(m.resources, args)
	return args.Name + "-id", args.Inputs, nil
}

// find returns the registered resource of type typeToken named name.
func (m *recordingMocks) find(t *testing.T, typeToken, name string) pulumi.MockResourceArgs {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.resources {
		if string(r.TypeToken) == typeToken && r.Name == name {
			return r
		}
	}
	require.Failf(t, "resource not registered", "%s %s", typeToken, name)
	return pulumi.MockResourceArgs{}
}

// dependsOn reports whether r explicitly depends on the resource of type typeToken named name,
// whose URN ends with its type, after those of its parents, and its name.
func dependsOn(r pulumi.MockResourceArgs, typeToken, name string) bool {
	return slices.ContainsFunc(r.RegisterRPC.GetDependencies(), func(urn string) bool {
		return strings.HasSuffix(urn, typeToken+"::"+name)
	})
}

func TestHelmInstallationConfigMaps(t *testing.T) {
	mocks := &recordingMocks{}
	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		env := &helmTestEnv{imageTestEnv{ctx: ctx, publicRegistry: "public.example.com"}}
		kubeProvider, err := kubernetes.NewProvider(ctx, "kubernetes", nil)
		if err != nil {
			return err
		}
		_, err = NewHelmInstallation(env, HelmInstallationArgs{
			BaseName:                  "dda-a",
			KubeProvider:              kubeProvider,
			Namespace:                 "datadog-a",
			ChartPath:                 "datadog",
			RepoURL:                   "https://helm.datadoghq.com",
			AgentFullImagePath:        "registry.example.com/agent:7.99.0",
			ClusterAgentFullImagePath: "registry.example.com/cluster-agent:7.99.0",
			ConfigMaps: map[string]map[string]string{
				"runner-telemetry": {"conf.yaml": "instances: []"},
			},
		})
		return err
	}, pulumi.WithMocks("project", "stack", mocks))
	require.NoError(t, err)

	configMap := mocks.find(t, "kubernetes:core/v1:ConfigMap", "dda-a-configmap-runner-telemetry")
	metadata := configMap.Inputs["metadata"].ObjectValue()
	assert.Equal(t, "runner-telemetry", metadata["name"].StringValue())
	assert.Equal(t, "datadog-a", metadata["namespace"].StringValue())
	assert.Equal(t, "instances: []", configMap.Inputs["data"].ObjectValue()["conf.yaml"].StringValue())

	// The ConfigMap waits for the namespace, and the release for the ConfigMap, whose pods
	// mount it.
	assert.True(t, dependsOn(configMap, "kubernetes:core/v1:NamespacePatch", "datadog-a"), "the ConfigMap doesn't depend on the namespace: %v", configMap.RegisterRPC.GetDependencies())
	release := mocks.find(t, "kubernetes:helm.sh/v3:Release", "dda-a-linux")
	assert.True(t, dependsOn(release, "kubernetes:core/v1:ConfigMap", "dda-a-configmap-runner-telemetry"), "the release doesn't depend on the ConfigMap: %v", release.RegisterRPC.GetDependencies())
}
