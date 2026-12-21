// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package logssourceimpl

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/goleak"

	compConfig "github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func newTestSourceProvider() (*sourceProvider, *sources.LogSources) {
	ls := sources.NewLogSources()
	sp := newSourceProvider(nil, ls, nil, nil)
	return sp, ls
}

func runningContainer(id, image string) *workloadmeta.Container {
	return &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: id},
		Image:    workloadmeta.ContainerImage{ShortName: image},
		Runtime:  workloadmeta.ContainerRuntimeContainerd,
		State:    workloadmeta.ContainerState{Running: true},
		Owner: &workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesPod,
			ID:   "test-pod-uid",
		},
	}
}

func runningDockerContainer(id, image string) *workloadmeta.Container {
	return &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: id},
		Image:    workloadmeta.ContainerImage{ShortName: image},
		Runtime:  workloadmeta.ContainerRuntimeDocker,
		State:    workloadmeta.ContainerState{Running: true},
	}
}

func TestIsPauseContainer(t *testing.T) {
	sp, _ := newTestSourceProvider()
	cases := []struct {
		image string
		want  bool
	}{
		{"pause", true},
		{"k8s.gcr.io/pause", true},
		{"registry.k8s.io/pause:3.9", true},
		{"PAUSE", true},
		{"nginx", false},
		{"my-pause-proxy", true},
		{"", false},
	}
	for _, tc := range cases {
		c := &workloadmeta.Container{
			Image: workloadmeta.ContainerImage{ShortName: tc.image},
		}
		assert.Equal(t, tc.want, sp.isPauseContainer(c), "image=%q", tc.image)
	}
}

func TestIsAgentContainer(t *testing.T) {
	sp, _ := newTestSourceProvider()

	cases := []struct {
		shortName string
		fullName  string
		want      bool
	}{
		{shortName: "datadog-agent", want: true},
		{shortName: "gcr.io/datadoghq/datadog-agent", want: true},
		{shortName: "agent", fullName: "gcr.io/datadoghq/agent", want: true},
		{shortName: "agent", fullName: "datadog/agent", want: true},
		{shortName: "dd-agent", want: true},
		{shortName: "DD-AGENT", want: true},
		{shortName: "cluster-agent", want: true},
		{shortName: "otel-agent", want: true},
		{shortName: "agent-ddot", want: true},
		{shortName: "ddot-collector", want: true},
		{shortName: "registry.datadoghq.com/ddot-collector", want: true},
		{shortName: "agent-data-plane", want: true},
		{shortName: "host-profiler", want: true},
		{shortName: "dd-otel-host-profiler", want: true},
		{shortName: "ddot-ebpf", want: true},
		{shortName: "gcr.io/datadoghq/ddot-ebpf", want: true},
		{shortName: "dogstatsd", want: true},
		{shortName: "gcr.io/datadoghq/dogstatsd", want: true},
		{shortName: "system-probe", want: true},
		{shortName: "my-datadog-agent-sidecar", want: true},
		{shortName: "nginx", want: false},
		{shortName: "vault-agent", fullName: "hashicorp/vault-agent", want: false},
		{shortName: "consul-agent", fullName: "hashicorp/consul-agent", want: false},
		{shortName: "travel-agent", fullName: "acme/travel-agent", want: false},
		{shortName: "agent", fullName: "mycompany/agent", want: false},
	}
	for _, tc := range cases {
		c := &workloadmeta.Container{
			Image: workloadmeta.ContainerImage{
				ShortName: tc.shortName,
				Name:      tc.fullName,
			},
		}
		assert.Equal(t, tc.want, sp.isAgentContainer(c), "shortName=%q fullName=%q", tc.shortName, tc.fullName)
	}
}

func TestIsAgentContainer_PodSidecar(t *testing.T) {
	store := newWMetaMock(t)
	sp, _ := newTestSourceProvider()
	sp.wmeta = store
	sp.selfContainerID = func() (string, error) { return "agent-id", nil }

	// Agent's own DaemonSet pod (no special pod labels required): sibling sidecar is excluded.
	agentPod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesPod,
			ID:   "pod-123",
		},
		Owners: []workloadmeta.KubernetesPodOwner{
			{Kind: "DaemonSet", Name: "custom-dd-ds"},
		},
		Containers: []workloadmeta.OrchestratorContainer{
			{
				ID:    "agent-id",
				Image: workloadmeta.ContainerImage{ShortName: "custom-build"},
			},
			{
				ID:    "sidecar-id",
				Image: workloadmeta.ContainerImage{ShortName: "unknown-sidecar"},
			},
		},
	}
	store.Set(agentPod)

	cSelf := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "agent-id"},
		Image:    workloadmeta.ContainerImage{ShortName: "custom-build"},
		Owner:    &workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "pod-123"},
	}
	cSidecar := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "sidecar-id"},
		Image:    workloadmeta.ContainerImage{ShortName: "unknown-sidecar"},
		Owner:    &workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "pod-123"},
	}
	store.Set(cSelf)
	store.Set(cSidecar)

	assert.True(t, sp.isAgentContainer(cSelf), "self container should be excluded even with custom image name")
	assert.True(t, sp.isAgentContainer(cSidecar), "sidecar in the running Agent's DaemonSet pod should be excluded")

	// Non-DaemonSet pod where Agent itself runs as an injected sidecar (e.g. EKS Fargate):
	// the app container must still be preserved.
	fargatePod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesPod,
			ID:   "pod-fargate",
		},
		Owners: []workloadmeta.KubernetesPodOwner{
			{Kind: "ReplicaSet", Name: "checkout-abc"},
		},
		Containers: []workloadmeta.OrchestratorContainer{
			{ID: "fargate-agent-id", Image: workloadmeta.ContainerImage{ShortName: "agent"}},
			{ID: "fargate-app-id", Image: workloadmeta.ContainerImage{ShortName: "checkout"}},
		},
	}
	store.Set(fargatePod)
	cFargateApp := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "fargate-app-id"},
		Image:    workloadmeta.ContainerImage{ShortName: "checkout"},
		Owner:    &workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "pod-fargate"},
	}
	store.Set(cFargateApp)

	spFargate, _ := newTestSourceProvider()
	spFargate.wmeta = store
	spFargate.selfContainerID = func() (string, error) { return "fargate-agent-id", nil }
	assert.False(t, spFargate.isAgentContainer(cFargateApp), "app container sharing a non-DaemonSet pod with an Agent sidecar must not be excluded")

	// Unrelated DaemonSet pod on the same node: never excluded.
	otherDSPod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesPod,
			ID:   "pod-other-ds",
		},
		Owners: []workloadmeta.KubernetesPodOwner{
			{Kind: "DaemonSet", Name: "node-helper"},
		},
		Containers: []workloadmeta.OrchestratorContainer{
			{ID: "helper-id", Image: workloadmeta.ContainerImage{ShortName: "node-helper"}},
			{ID: "vault-agent-id", Image: workloadmeta.ContainerImage{ShortName: "vault-agent"}},
		},
	}
	store.Set(otherDSPod)
	cHelper := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "helper-id"},
		Image:    workloadmeta.ContainerImage{ShortName: "node-helper"},
		Owner:    &workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "pod-other-ds"},
	}
	assert.False(t, sp.isAgentContainer(cHelper), "container in another DaemonSet pod must not be excluded")
}

func TestHandleSet_AddsRunningContainer(t *testing.T) {
	sp, ls := newTestSourceProvider()
	sp.handleSet(runningContainer("abc", "nginx"))
	assert.Len(t, ls.GetSources(), 1)
}

func TestHandleSet_SkipsNonRunning(t *testing.T) {
	sp, ls := newTestSourceProvider()
	c := runningContainer("abc", "nginx")
	c.State.Running = false
	sp.handleSet(c)
	assert.Empty(t, ls.GetSources())
}

func TestHandleSet_SkipsPauseImage(t *testing.T) {
	sp, ls := newTestSourceProvider()
	sp.handleSet(runningContainer("abc", "pause"))
	assert.Empty(t, ls.GetSources())
}

func TestHandleSet_SkipsAgentImage(t *testing.T) {
	sp, ls := newTestSourceProvider()
	sp.handleSet(runningContainer("abc", "datadog-agent"))
	assert.Empty(t, ls.GetSources(), "agent container must be excluded to prevent self-tail feedback loop")
}

func TestHandleSet_SkipsLogsExcludeAnnotation(t *testing.T) {
	wmeta := &podAnnotationWmeta{pod: &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "pod-uid"},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "gensim-orchestrator-abc",
			Annotations: map[string]string{
				"ad.datadoghq.com/orchestrator.logs_exclude": "true",
			},
		},
	}}
	logsFilter := &stubFilterBundle{excluded: true}

	ls := sources.NewLogSources()
	sp := newSourceProvider(wmeta, ls, nil, logsFilter)
	container := runningContainer("orchestrator-container", "alpine/k8s")
	container.Name = "orchestrator"
	sp.handleSet(container)

	assert.Empty(t, ls.GetSources())
	assert.Equal(t, map[string]string{"ad.datadoghq.com/orchestrator.logs_exclude": "true"}, logsFilter.annotations)
	assert.Equal(t, "orchestrator", logsFilter.name)
}

func TestHandleSet_DockerContainerNoPodOwner(t *testing.T) {
	sp, ls := newTestSourceProvider()
	sp.handleSet(runningDockerContainer("abc", "nginx"))
	assert.Len(t, ls.GetSources(), 1, "Docker containers need no pod owner")
}

func TestHandleSet_ContainerdContainerNoPodOwner(t *testing.T) {
	sp, ls := newTestSourceProvider()
	c := runningContainer("abc", "nginx")
	c.Owner = nil
	sp.handleSet(c)
	assert.Empty(t, ls.GetSources(), "containerd containers without a pod owner must wait for kubelet enrichment")
}

func TestHandleSet_Idempotent(t *testing.T) {
	sp, ls := newTestSourceProvider()
	c := runningContainer("abc", "nginx")
	sp.handleSet(c)
	sp.handleSet(c)
	assert.Len(t, ls.GetSources(), 1, "duplicate Set must not add a second LogSource")
}

func TestHandleUnset_RemovesSource(t *testing.T) {
	sp, ls := newTestSourceProvider()
	c := runningContainer("abc", "nginx")
	sp.handleSet(c)
	require.Len(t, ls.GetSources(), 1)
	sp.handleUnset(c)
	assert.Empty(t, ls.GetSources())
}

func TestHandleUnset_UnknownContainerIsNoop(t *testing.T) {
	sp, ls := newTestSourceProvider()
	sp.handleUnset(runningContainer("unknown", "nginx"))
	assert.Empty(t, ls.GetSources())
}

func TestHandleUnset_AllowsReAdd(t *testing.T) {
	sp, ls := newTestSourceProvider()
	c := runningContainer("abc", "nginx")
	sp.handleSet(c)
	sp.handleUnset(c)
	sp.handleSet(c)
	assert.Len(t, ls.GetSources(), 1)
}

func TestHandleSet_ConfigSourceSetToRuntime(t *testing.T) {
	sp, ls := newTestSourceProvider()
	sp.handleSet(runningContainer("abc", "nginx"))
	srcs := ls.GetSources()
	require.Len(t, srcs, 1)
	assert.Equal(t, "containerd", srcs[0].Config.Source, "Config.Source must equal the container runtime")
}

// stubWmeta is a no-op wmetaStore for tests that don't need workloadmeta
// behaviour. It starts no background goroutines, keeping the leak check clean.
type stubWmeta struct{}

func (s *stubWmeta) Subscribe(_ string, _ workloadmeta.SubscriberPriority, _ *workloadmeta.Filter) chan workloadmeta.EventBundle {
	return make(chan workloadmeta.EventBundle, 1)
}
func (s *stubWmeta) Unsubscribe(ch chan workloadmeta.EventBundle) { close(ch) }
func (s *stubWmeta) GetContainer(_ string) (*workloadmeta.Container, error) {
	return nil, nil
}
func (s *stubWmeta) GetKubernetesPodForContainer(_ string) (*workloadmeta.KubernetesPod, error) {
	return nil, nil
}

type podAnnotationWmeta struct {
	stubWmeta
	container *workloadmeta.Container
	pod       *workloadmeta.KubernetesPod
}

func (w *podAnnotationWmeta) GetContainer(_ string) (*workloadmeta.Container, error) {
	return w.container, nil
}

func (w *podAnnotationWmeta) GetKubernetesPodForContainer(_ string) (*workloadmeta.KubernetesPod, error) {
	return w.pod, nil
}

type stubFilterBundle struct {
	excluded    bool
	name        string
	annotations map[string]string
}

func (f *stubFilterBundle) IsExcluded(obj workloadfilter.Filterable) bool {
	f.name = obj.GetName()
	f.annotations = obj.GetAnnotations()
	return f.excluded
}

func (f *stubFilterBundle) GetResult(obj workloadfilter.Filterable) workloadfilter.Result {
	if f.IsExcluded(obj) {
		return workloadfilter.Excluded
	}
	return workloadfilter.Unknown
}

func (f *stubFilterBundle) GetErrors() []error { return nil }

func newWMetaMock(t *testing.T) workloadmetamock.Mock {
	t.Helper()
	return fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() compConfig.Component { return compConfig.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
}

func TestSourceProvider_GoRoutineExitsCleanly(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	ls := sources.NewLogSources()
	sp := newSourceProvider(&stubWmeta{}, ls, nil, nil)

	ctx, cancel := context.WithCancel(context.Background())
	sp.run(ctx)
	cancel()
	sp.wait()
}
