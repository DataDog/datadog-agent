// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package logssourceimpl

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	logsconfig "github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/service"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

func newContainerADSource(containerID string) *sources.LogSource {
	return sources.NewLogSource("container_collect_all", &logsconfig.LogsConfig{
		Type:       logsconfig.ContainerdType,
		Identifier: containerID,
	})
}

func isSuppressed(sp *sourceProvider, containerID string) bool {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	_, suppressed := sp.suppressedIDs[containerID]
	return suppressed
}

func TestADSourceManagerAddSourceSkipsAgentContainer(t *testing.T) {
	wmeta := newWMetaMock(t)
	wmeta.Set(runningContainer("agent-container", "gcr.io/datadoghq/datadog-agent"))

	logSources := sources.NewLogSources()
	sp := newSourceProvider(wmeta, logSources, nil, nil)
	mgr := newADSourceManager(logSources, service.NewServices(), sp)

	mgr.AddSource(newContainerADSource("agent-container"))

	assert.Empty(t, logSources.GetSources(), "AD/CCA must not bypass the agent-internal log tap gate")
	assert.False(t, isSuppressed(sp, "agent-container"), "skipped Agent AD sources should not suppress future generic decisions")
}

func TestADSourceManagerAddSourceSkipsAgentSidecar(t *testing.T) {
	wmeta := newWMetaMock(t)
	// Standalone/image-name match (e.g., host-profiler / ddot-ebpf without pod owner yet).
	wmeta.Set(runningContainer("profiler-container", "ddot-ebpf"))
	// Sibling sidecar inside the running Agent's DaemonSet pod whose own image name has no agent keyword.
	wmeta.Set(&workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "dd-agent-pod"},
		Owners: []workloadmeta.KubernetesPodOwner{
			{Kind: "DaemonSet", Name: "datadog-agent"},
		},
		Containers: []workloadmeta.OrchestratorContainer{
			{ID: "agent-id", Image: workloadmeta.ContainerImage{ShortName: "agent"}},
			{ID: "sidecar-id", Image: workloadmeta.ContainerImage{ShortName: "custom-helper"}},
		},
	})
	agentCtr := runningContainer("agent-id", "agent")
	agentCtr.Owner = &workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "dd-agent-pod"}
	wmeta.Set(agentCtr)
	sidecar := runningContainer("sidecar-id", "custom-helper")
	sidecar.Owner = &workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "dd-agent-pod"}
	wmeta.Set(sidecar)

	// User app sharing a Deployment pod with a dogstatsd sidecar must still be collected.
	wmeta.Set(&workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "app-pod"},
		Owners: []workloadmeta.KubernetesPodOwner{
			{Kind: "ReplicaSet", Name: "web-abc"},
		},
		Containers: []workloadmeta.OrchestratorContainer{
			{ID: "web-id", Image: workloadmeta.ContainerImage{ShortName: "web"}},
			{ID: "dsd-id", Image: workloadmeta.ContainerImage{ShortName: "dogstatsd"}},
		},
	})
	web := runningContainer("web-id", "web")
	web.Owner = &workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "app-pod"}
	wmeta.Set(web)

	logSources := sources.NewLogSources()
	sp := newSourceProvider(wmeta, logSources, nil, nil)
	sp.selfContainerID = func() (string, error) { return "agent-id", nil }
	mgr := newADSourceManager(logSources, service.NewServices(), sp)

	mgr.AddSource(newContainerADSource("profiler-container"))
	mgr.AddSource(newContainerADSource("sidecar-id"))
	webSrc := newContainerADSource("web-id")
	mgr.AddSource(webSrc)

	got := logSources.GetSources()
	require.Len(t, got, 1, "AD/CCA must skip Agent sidecars while keeping app containers in pods with Agent sidecars")
	assert.Same(t, webSrc, got[0])
	assert.False(t, isSuppressed(sp, "profiler-container"))
	assert.False(t, isSuppressed(sp, "sidecar-id"))
	assert.True(t, isSuppressed(sp, "web-id"))
}

func TestADSourceManagerAddSourceKeepsNonAgentContainer(t *testing.T) {
	wmeta := newWMetaMock(t)
	wmeta.Set(runningContainer("app-container", "nginx"))

	logSources := sources.NewLogSources()
	sp := newSourceProvider(wmeta, logSources, nil, nil)
	mgr := newADSourceManager(logSources, service.NewServices(), sp)

	src := newContainerADSource("app-container")
	mgr.AddSource(src)

	got := logSources.GetSources()
	require.Len(t, got, 1)
	assert.Same(t, src, got[0])
	assert.True(t, isSuppressed(sp, "app-container"), "active AD source should still suppress generic fallback collection")
}

func TestADSourceManagerAddSourceSkipsLogsExcludeAnnotation(t *testing.T) {
	wmeta := &podAnnotationWmeta{
		container: runningContainer("orchestrator-container", "alpine/k8s"),
		pod: &workloadmeta.KubernetesPod{
			EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "pod-uid"},
			EntityMeta: workloadmeta.EntityMeta{
				Name: "gensim-orchestrator-abc",
				Annotations: map[string]string{
					"ad.datadoghq.com/orchestrator.logs_exclude": "true",
				},
			},
		},
	}
	logsFilter := &stubFilterBundle{excluded: true}

	logSources := sources.NewLogSources()
	sp := newSourceProvider(wmeta, logSources, nil, logsFilter)
	mgr := newADSourceManager(logSources, service.NewServices(), sp)

	mgr.AddSource(newContainerADSource("orchestrator-container"))

	assert.Empty(t, logSources.GetSources(), "AD sources must not bypass logs-exclusion annotations")
	assert.False(t, isSuppressed(sp, "orchestrator-container"))
}

func TestADSourceManagerAddSourceKeepsLogsExcludeWhenRecordingDisabled(t *testing.T) {
	wmeta := &podAnnotationWmeta{
		container: runningContainer("orchestrator-container", "alpine/k8s"),
		pod: &workloadmeta.KubernetesPod{
			EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "pod-uid"},
			EntityMeta: workloadmeta.EntityMeta{
				Name: "gensim-orchestrator-abc",
				Annotations: map[string]string{
					"ad.datadoghq.com/orchestrator.logs_exclude": "true",
				},
			},
		},
	}

	logSources := sources.NewLogSources()
	sp := newSourceProvider(wmeta, logSources, nil, nil)
	mgr := newADSourceManager(logSources, service.NewServices(), sp)

	src := newContainerADSource("orchestrator-container")
	mgr.AddSource(src)

	got := logSources.GetSources()
	require.Len(t, got, 1, "non-recording builds must preserve existing AD log collection")
	assert.Same(t, src, got[0])
	assert.True(t, isSuppressed(sp, "orchestrator-container"))
}

func TestADSourceManagerAddSourceKeepsUnknownContainer(t *testing.T) {
	wmeta := newWMetaMock(t)

	logSources := sources.NewLogSources()
	sp := newSourceProvider(wmeta, logSources, nil, nil)
	mgr := newADSourceManager(logSources, service.NewServices(), sp)

	src := newContainerADSource("not-yet-in-workloadmeta")
	mgr.AddSource(src)

	got := logSources.GetSources()
	require.Len(t, got, 1)
	assert.Same(t, src, got[0])
}
