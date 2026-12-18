// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package resolvedenvimpl

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	resolvedenv "github.com/DataDog/datadog-agent/comp/core/resolvedenv/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	"github.com/DataDog/datadog-agent/pkg/util/installinfo"
)

var testInstallSignature = installinfo.InstallSignature{
	InstallID:   "0b6c2a1e-6f3c-4c55-9d7e-8a3f8f2f0c11",
	InstallType: "docker_manual",
	InstallTime: 1700000000,
}

// fakeHostname is a hostname component that returns a fixed result.
type fakeHostname struct {
	data hostnameinterface.Data
	err  error
}

func (f *fakeHostname) Get(_ context.Context) (string, error) { return f.data.Hostname, f.err }

func (f *fakeHostname) GetSafe(_ context.Context) string { return f.data.Hostname }

func (f *fakeHostname) GetWithProvider(_ context.Context) (hostnameinterface.Data, error) {
	return f.data, f.err
}

// mustGet returns the resolved environment of r, and fails the test on an error.
func mustGet(t *testing.T, r resolvedenv.Component) *pb.ResolvedEnvironment {
	t.Helper()
	got, err := r.Get(context.Background())
	require.NoError(t, err)
	return got
}

// testResolvers returns resolvers for a node Agent on Kubernetes that resolves every value.
func testResolvers() resolvers {
	return resolvers{
		detectedFeatures: func() env.FeatureMap {
			return env.FeatureMap{env.Kubernetes: {}, env.Docker: {}}
		},
		isSidecar:       func() bool { return false },
		clusterName:     func(_ context.Context, _ string) string { return "my-cluster" },
		clusterID:       func() (string, error) { return "d801b2b1-4811-11ea-8618-121d4d0938a3", nil },
		cachedClusterID: func() (string, bool) { return "", false },
		agentVersion:    func() string { return "7.99.0" },
		agentFlavor:     func() string { return "agent" },
		staticTags: func(_ context.Context) []string {
			return []string{"kube_cluster_name:my-cluster", "eks_fargate_node:my-node"}
		},
		configuredInstall: func() *pb.InstallInfo { return nil },
		installSignature:  func() (installinfo.InstallSignature, error) { return testInstallSignature, nil },
	}
}

func TestGetAllPresent(t *testing.T) {
	hostname := &fakeHostname{data: hostnameinterface.Data{Hostname: "my-host", Provider: "configuration"}}
	r := newResolvedEnv(hostname, testResolvers())

	got := mustGet(t, r)

	require.NotNil(t, got.Host.Hostname)
	assert.Equal(t, "my-host", got.Host.GetHostname())
	require.NotNil(t, got.Host.HostnameProvider)
	assert.Equal(t, "configuration", got.Host.GetHostnameProvider())

	require.NotNil(t, got.Kubernetes)
	require.NotNil(t, got.Kubernetes.ClusterName)
	assert.Equal(t, "my-cluster", got.Kubernetes.GetClusterName())
	require.NotNil(t, got.Kubernetes.ClusterId)
	assert.Equal(t, "d801b2b1-4811-11ea-8618-121d4d0938a3", got.Kubernetes.GetClusterId())

	assert.Equal(t, []string{"docker", "kubernetes"}, got.Deployment.GetDetectedFeatures())
	require.NotNil(t, got.Deployment.IsSidecar)
	assert.False(t, got.Deployment.GetIsSidecar())

	require.NotNil(t, got.Agent.Version)
	assert.Equal(t, "7.99.0", got.Agent.GetVersion())
	require.NotNil(t, got.Agent.Flavor)
	assert.Equal(t, "agent", got.Agent.GetFlavor())

	assert.Equal(t, []string{"kube_cluster_name:my-cluster", "eks_fargate_node:my-node"}, got.GetStaticTags())

	require.NotNil(t, got.Install)
	assert.Equal(t, "0b6c2a1e-6f3c-4c55-9d7e-8a3f8f2f0c11", got.Install.GetInstallId())
	assert.Equal(t, "docker_manual", got.Install.GetInstallType())
	require.NotNil(t, got.Install.InstallTime)
	assert.Equal(t, int64(1700000000), got.Install.GetInstallTime())
}

func TestGetClusterNameUsesResolvedHostname(t *testing.T) {
	hostname := &fakeHostname{data: hostnameinterface.Data{Hostname: "my-host", Provider: "os"}}
	res := testResolvers()
	var gotHostname string
	res.clusterName = func(_ context.Context, h string) string {
		gotHostname = h
		return "my-cluster"
	}

	mustGet(t, newResolvedEnv(hostname, res))

	assert.Equal(t, "my-host", gotHostname)
}

func TestGetAbsentFields(t *testing.T) {
	hostname := &fakeHostname{err: errors.New("no hostname")}
	res := testResolvers()
	res.clusterName = func(_ context.Context, _ string) string { return "" }
	res.clusterID = func() (string, error) { return "", errors.New("no cluster agent") }
	res.agentVersion = func() string { return "" }
	res.agentFlavor = func() string { return "" }
	res.staticTags = func(_ context.Context) []string { return nil }
	res.installSignature = func() (installinfo.InstallSignature, error) {
		return installinfo.InstallSignature{}, errors.New("read-only configuration directory")
	}

	got := mustGet(t, newResolvedEnv(hostname, res))

	// A hostname that doesn't resolve is absent, not empty.
	require.NotNil(t, got.Host)
	assert.Nil(t, got.Host.Hostname)
	assert.Nil(t, got.Host.HostnameProvider)

	// A cluster name or a cluster ID that doesn't resolve is absent, not empty.
	require.NotNil(t, got.Kubernetes)
	assert.Nil(t, got.Kubernetes.ClusterName)
	assert.Nil(t, got.Kubernetes.ClusterId)

	assert.Nil(t, got.Agent.Version)
	assert.Nil(t, got.Agent.Flavor)

	// No static tags is an empty list.
	assert.Empty(t, got.GetStaticTags())
	// An install signature that can't be read or created is absent.
	assert.Nil(t, got.Install)
}

func TestGetStaticTagsResolvedOnce(t *testing.T) {
	hostname := &fakeHostname{data: hostnameinterface.Data{Hostname: "my-host", Provider: "os"}}
	res := testResolvers()
	calls := 0
	res.staticTags = func(_ context.Context) []string {
		calls++
		return []string{"provider_kind:gke-autopilot"}
	}
	r := newResolvedEnv(hostname, res)

	first := mustGet(t, r)
	// Changing a response doesn't change later responses.
	first.StaticTags[0] = "changed:value"
	second := mustGet(t, r)

	assert.Equal(t, []string{"provider_kind:gke-autopilot"}, second.GetStaticTags())
	assert.Equal(t, 1, calls)
}

func TestGetWaitsForStaticTags(t *testing.T) {
	hostname := &fakeHostname{data: hostnameinterface.Data{Hostname: "my-host", Provider: "os"}}
	res := testResolvers()
	release := make(chan struct{})
	res.staticTags = func(ctx context.Context) []string {
		// The static tags are resolved in the background, not with the context of a request.
		assert.NoError(t, ctx.Err())
		<-release
		return []string{"provider_kind:gke-autopilot"}
	}
	r := newResolvedEnv(hostname, res)

	// A request that ends before the static tags are resolved fails.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := r.Get(ctx)
	assert.ErrorIs(t, err, context.Canceled)

	// A later request gets them once they are resolved.
	close(release)
	got := mustGet(t, r)
	assert.Equal(t, []string{"provider_kind:gke-autopilot"}, got.GetStaticTags())
}

func TestStaticTagsResolvedAtStart(t *testing.T) {
	env.SetFeatures(t)
	hostname := &fakeHostname{data: hostnameinterface.Data{Hostname: "my-host", Provider: "os"}}
	lc := compdef.NewTestLifecycle(t)
	r := NewComponent(Requires{Lc: lc, Config: config.NewMock(t), Hostname: hostname}).Comp.(*resolvedEnv)
	calls := 0
	r.resolvers.staticTags = func(_ context.Context) []string {
		calls++
		return []string{"provider_kind:gke-autopilot"}
	}

	// The Agent start resolves the static tags, before any request.
	require.NoError(t, lc.Start(context.Background()))
	<-r.staticTagsReady
	assert.Equal(t, 1, calls)

	got := mustGet(t, r)
	assert.Equal(t, []string{"provider_kind:gke-autopilot"}, got.GetStaticTags())
	assert.Equal(t, 1, calls)
}

func TestGetInstallFromConfiguration(t *testing.T) {
	hostname := &fakeHostname{data: hostnameinterface.Data{Hostname: "my-host", Provider: "os"}}
	dir := t.TempDir()
	configFile := filepath.Join(dir, "datadog.yaml")
	// Kubernetes deployments set these through DD_INSTRUMENTATION_INSTALL_ID and DD_INSTRUMENTATION_INSTALL_TYPE.
	// The install time isn't set, so it is absent.
	yaml := "api_key: abc\napm_config:\n  install_id: 605a4072-1697-4123-b313-5a8533f8002e\n  install_type: k8s_manual\n"
	require.NoError(t, os.WriteFile(configFile, []byte(yaml), 0644))
	cfg := config.NewMockFromYAMLFile(t, configFile)
	res := defaultResolvers(cfg)

	got := newResolvedEnv(hostname, res).install()

	require.NotNil(t, got)
	assert.Equal(t, "605a4072-1697-4123-b313-5a8533f8002e", got.GetInstallId())
	assert.Equal(t, "k8s_manual", got.GetInstallType())
	assert.Nil(t, got.InstallTime)
	// The Agent doesn't create the install signature file.
	assert.NoFileExists(t, filepath.Join(dir, installinfo.InstallSignatureFileName))
}

func TestGetInstallRetriedUntilResolved(t *testing.T) {
	hostname := &fakeHostname{data: hostnameinterface.Data{Hostname: "my-host", Provider: "os"}}
	res := testResolvers()
	calls := 0
	res.installSignature = func() (installinfo.InstallSignature, error) {
		calls++
		if calls == 1 {
			return installinfo.InstallSignature{}, errors.New("transient error")
		}
		return testInstallSignature, nil
	}
	r := newResolvedEnv(hostname, res)

	assert.Nil(t, mustGet(t, r).Install)
	assert.Equal(t, "0b6c2a1e-6f3c-4c55-9d7e-8a3f8f2f0c11", mustGet(t, r).Install.GetInstallId())
	// Once resolved, the install signature is cached.
	assert.Equal(t, "0b6c2a1e-6f3c-4c55-9d7e-8a3f8f2f0c11", mustGet(t, r).Install.GetInstallId())
	assert.Equal(t, 2, calls)
}

func TestGetNotKubernetes(t *testing.T) {
	hostname := &fakeHostname{data: hostnameinterface.Data{Hostname: "my-host", Provider: "os"}}
	res := testResolvers()
	res.detectedFeatures = func() env.FeatureMap { return env.FeatureMap{} }
	res.clusterName = func(_ context.Context, _ string) string {
		t.Fatal("the cluster name must not be resolved outside Kubernetes")
		return ""
	}
	res.clusterID = func() (string, error) {
		t.Fatal("the cluster ID must not be resolved outside Kubernetes")
		return "", nil
	}

	got := mustGet(t, newResolvedEnv(hostname, res))

	assert.Nil(t, got.Kubernetes)
	// No detected features is an empty list.
	assert.Empty(t, got.Deployment.GetDetectedFeatures())
}

func TestGetSidecar(t *testing.T) {
	// On a sidecar, the hostname resolves to empty, from the fargate provider.
	hostname := &fakeHostname{data: hostnameinterface.Data{Hostname: "", Provider: hostnameinterface.FargateProvider}}
	res := testResolvers()
	res.detectedFeatures = func() env.FeatureMap {
		return env.FeatureMap{env.Kubernetes: {}, env.EKSFargate: {}}
	}
	res.isSidecar = func() bool { return true }
	var gotHostname string
	res.clusterName = func(_ context.Context, h string) string {
		gotHostname = h
		return "my-cluster"
	}
	res.clusterID = func() (string, error) {
		t.Fatal("a sidecar must only read the cached cluster ID")
		return "", nil
	}
	res.cachedClusterID = func() (string, bool) { return "d801b2b1-4811-11ea-8618-121d4d0938a3", true }

	got := mustGet(t, newResolvedEnv(hostname, res))

	// The hostname is present and empty.
	require.NotNil(t, got.Host.Hostname)
	assert.Equal(t, "", got.Host.GetHostname())
	assert.Equal(t, hostnameinterface.FargateProvider, got.Host.GetHostnameProvider())

	assert.Equal(t, "", gotHostname)
	assert.Equal(t, "my-cluster", got.Kubernetes.GetClusterName())
	assert.Equal(t, "d801b2b1-4811-11ea-8618-121d4d0938a3", got.Kubernetes.GetClusterId())

	assert.Equal(t, []string{"eksfargate", "kubernetes"}, got.Deployment.GetDetectedFeatures())
	require.NotNil(t, got.Deployment.IsSidecar)
	assert.True(t, got.Deployment.GetIsSidecar())
}

func TestGetSidecarClusterIDNotCached(t *testing.T) {
	hostname := &fakeHostname{data: hostnameinterface.Data{Hostname: "", Provider: hostnameinterface.FargateProvider}}
	res := testResolvers()
	res.isSidecar = func() bool { return true }
	res.clusterID = func() (string, error) {
		t.Fatal("a sidecar must only read the cached cluster ID")
		return "", nil
	}

	got := mustGet(t, newResolvedEnv(hostname, res))

	assert.Nil(t, got.Kubernetes.ClusterId)
}

func TestGetClusterIDResolvesOnLaterCall(t *testing.T) {
	hostname := &fakeHostname{data: hostnameinterface.Data{Hostname: "my-host", Provider: "os"}}
	res := testResolvers()
	calls := 0
	res.clusterID = func() (string, error) {
		calls++
		if calls == 1 {
			return "", errors.New("the Cluster Agent isn't ready")
		}
		return "d801b2b1-4811-11ea-8618-121d4d0938a3", nil
	}
	r := newResolvedEnv(hostname, res)

	first := mustGet(t, r)
	assert.Nil(t, first.Kubernetes.ClusterId)

	second := mustGet(t, r)
	require.NotNil(t, second.Kubernetes.ClusterId)
	assert.Equal(t, "d801b2b1-4811-11ea-8618-121d4d0938a3", second.Kubernetes.GetClusterId())
	assert.Equal(t, 2, calls)
}

func TestDefaultResolvers(t *testing.T) {
	// The default resolvers read the detected features, which the Agent sets when it loads its configuration.
	env.SetFeatures(t, env.Docker)
	t.Setenv("DOCKER_DD_AGENT", "true")
	t.Setenv("DD_APM_ENABLED", "")
	hostname := &fakeHostname{data: hostnameinterface.Data{Hostname: "my-host", Provider: "os"}}
	dir := t.TempDir()
	configFile := filepath.Join(dir, "datadog.yaml")
	require.NoError(t, os.WriteFile(configFile, []byte("api_key: abc\n"), 0644))
	cfg := config.NewMockFromYAMLFile(t, configFile)

	r := NewComponent(Requires{Lc: compdef.NewTestLifecycle(t), Config: cfg, Hostname: hostname}).Comp
	got := mustGet(t, r)

	assert.Equal(t, "my-host", got.Host.GetHostname())
	assert.Nil(t, got.Kubernetes)
	assert.Equal(t, []string{"docker"}, got.Deployment.GetDetectedFeatures())
	require.NotNil(t, got.Deployment.IsSidecar)
	require.NotNil(t, got.Agent.Flavor)
	assert.Empty(t, got.GetStaticTags())

	// The Agent creates the install signature file next to its configuration file, and later requests read it.
	require.NotNil(t, got.Install)
	assert.Len(t, got.Install.GetInstallId(), 36)
	assert.Equal(t, "docker_manual", got.Install.GetInstallType())
	sig, err := installinfo.ReadOrCreateInstallSignature(dir, "other")
	require.NoError(t, err)
	assert.Equal(t, sig.InstallID, got.Install.GetInstallId())
	assert.Equal(t, sig.InstallTime, got.Install.GetInstallTime())
}

func TestDefaultResolversNoConfigFile(t *testing.T) {
	env.SetFeatures(t)
	hostname := &fakeHostname{data: hostnameinterface.Data{Hostname: "my-host", Provider: "os"}}
	cfg := config.NewMock(t)
	require.Empty(t, cfg.ConfigFileUsed())

	got := mustGet(t, NewComponent(Requires{Lc: compdef.NewTestLifecycle(t), Config: cfg, Hostname: hostname}).Comp)

	// Without a configuration file, the Agent has no directory for the install signature file.
	assert.Nil(t, got.Install)
}
