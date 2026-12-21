// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package logssourceimpl

import (
	"errors"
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

func TestADSourceManagerRejectedSourceKeepsGenericSource(t *testing.T) {
	wmeta := newWMetaMock(t)
	wmeta.Set(runningContainer("app-container", "nginx"))

	logSources := sources.NewLogSources(func(*sources.LogSource) error {
		return errors.New("ottl does not compile")
	})
	sp := newSourceProvider(wmeta, logSources, nil, nil)
	mgr := newADSourceManager(logSources, service.NewServices(), sp)

	generic := sources.NewLogSource("generic", &logsconfig.LogsConfig{Type: "file", Path: "/tmp/x.log"})
	sp.mu.Lock()
	sp.activeSources["app-container"] = generic
	sp.mu.Unlock()

	rejected := newContainerADSource("app-container")
	mgr.AddSource(rejected)

	assert.False(t, isSuppressed(sp, "app-container"), "rejected AD source must not suppress the generic source")
	sp.mu.Lock()
	active := sp.activeSources["app-container"]
	sp.mu.Unlock()
	assert.Same(t, generic, active, "generic source must stay active")

	// Removing a rejected source must not release or re-create anything.
	mgr.RemoveSource(rejected)
	assert.False(t, isSuppressed(sp, "app-container"))
}

func TestADSourceManagerAcceptedSourceOwnsSuppression(t *testing.T) {
	wmeta := newWMetaMock(t)
	wmeta.Set(runningContainer("app-container", "nginx"))

	// Reject only sources named "rejected", so one container can have both.
	logSources := sources.NewLogSources(func(src *sources.LogSource) error {
		if src.Name == "rejected" {
			return errors.New("ottl does not compile")
		}
		return nil
	})
	sp := newSourceProvider(wmeta, logSources, nil, nil)
	mgr := newADSourceManager(logSources, service.NewServices(), sp)

	generic := sources.NewLogSource("generic", &logsconfig.LogsConfig{Type: "file", Path: "/tmp/x.log"})
	sp.mu.Lock()
	sp.activeSources["app-container"] = generic
	sp.mu.Unlock()
	activeSource := func() *sources.LogSource {
		sp.mu.Lock()
		defer sp.mu.Unlock()
		return sp.activeSources["app-container"]
	}

	accepted := newContainerADSource("app-container")
	mgr.AddSource(accepted)
	require.True(t, isSuppressed(sp, "app-container"), "an accepted AD source takes over the container")
	require.Nil(t, activeSource(), "the generic source is evicted once the AD source is accepted")

	// A rejected duplicate for the same container must not release the
	// suppression the accepted source owns when it is removed.
	rejected := sources.NewLogSource("rejected", &logsconfig.LogsConfig{Type: logsconfig.ContainerdType, Identifier: "app-container"})
	mgr.AddSource(rejected)
	mgr.RemoveSource(rejected)
	require.True(t, isSuppressed(sp, "app-container"))
	require.Nil(t, activeSource())

	// Removing the accepted source restores the generic source right away.
	mgr.RemoveSource(accepted)
	require.False(t, isSuppressed(sp, "app-container"))
	require.NotNil(t, activeSource(), "the generic source is re-created for the running container")
}
