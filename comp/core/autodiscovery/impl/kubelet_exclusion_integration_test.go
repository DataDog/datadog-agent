// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks && kubeapiserver && test

package autodiscoveryimpl

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/listeners"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/scheduler"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

// A container that stops while its pod keeps running goes through workloadmeta,
// the kubelet listener and AutoConfig to the schedulers: its check is
// unscheduled and its logs config stays scheduled.
func TestKubeletContainerStopUnschedulesOnlyChecks(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("ad_tag_completeness_max_wait", 0)

	synctest.Test(t, func(t *testing.T) {
		deps := createDeps(t)
		wmetaComp, ok := deps.WMeta.Get()
		require.True(t, ok)
		wmeta := wmetaComp.(workloadmetamock.Mock)

		controller := scheduler.NewControllerAndStart()
		checks := &metricsRecordingScheduler{recordingScheduler{
			MockScheduler: MockScheduler{scheduled: make(map[string]integration.Config)},
			scope:         workloadfilter.MetricsFilter,
		}}
		logs := &logsRecordingScheduler{recordingScheduler{
			MockScheduler: MockScheduler{scheduled: make(map[string]integration.Config)},
			scope:         workloadfilter.LogsFilter,
		}}
		controller.Register("checks", checks, false)
		controller.Register("logs", logs, false)

		// stopping AutoConfig also stops the controller
		ac := getAutoConfig(controller, &MockSecretResolver{t: t}, deps.WMeta, deps.TaggerComp, deps.LogsComp, deps.Telemetry, deps.FilterComp)
		t.Cleanup(ac.stop)

		ac.processNewConfig(integration.Config{
			Name:          "redisdb",
			Provider:      names.Kubernetes,
			ADIdentifiers: []string{"redis"},
			Instances:     []integration.Data{integration.Data(`{"host": "%%host%%"}`)},
			LogsConfig:    integration.Data(`[{"source": "redis", "service": "redis"}]`),
		})

		kubelet, err := listeners.NewKubeletListener(listeners.ServiceListernerDeps{
			Telemetry:         ac.telemetryStore,
			Filter:            ac.filterStore,
			Tagger:            ac.taggerComp,
			Wmeta:             ac.wmeta,
			StaticConfigIndex: ac.staticConfigIndex,
		})
		require.NoError(t, err)
		kubelet.Listen(ac.newService, ac.delService, ac.updService)
		t.Cleanup(kubelet.Stop)

		container := &workloadmeta.Container{
			EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b"},
			EntityMeta: workloadmeta.EntityMeta{Name: "redis"},
			Image:      workloadmeta.ContainerImage{RawName: "redis", ShortName: "redis"},
			Runtime:    workloadmeta.ContainerRuntimeContainerd,
			State:      workloadmeta.ContainerState{Running: true, Status: workloadmeta.ContainerStatusRunning},
		}
		startedAt := time.Now().Add(-time.Minute)
		pod := &workloadmeta.KubernetesPod{
			EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "pod-uid"},
			EntityMeta: workloadmeta.EntityMeta{Name: "redis-pod", Namespace: "default"},
			IP:         "10.0.0.1",
			Ready:      true,
			Phase:      "Running",
			Containers: []workloadmeta.OrchestratorContainer{{
				ID:    container.ID,
				Name:  "redis",
				Image: container.Image,
			}},
			ContainerStatuses: []workloadmeta.KubernetesContainerStatus{{
				ContainerID: "containerd://" + container.ID,
				Name:        "redis",
				Ready:       true,
				State: workloadmeta.KubernetesContainerState{
					Running: &workloadmeta.KubernetesContainerStateRunning{StartedAt: startedAt},
				},
			}},
		}
		wmeta.Set(container)
		wmeta.Set(pod)

		synctest.Wait()
		require.Equal(t, 1, checks.scheduledSize(), "the running container's check config was not scheduled")
		require.Equal(t, 1, logs.scheduledSize(), "the running container's logs config was not scheduled")
		checks.mutex.RLock()
		for _, c := range checks.scheduled {
			assert.Equal(t, "containerd://"+container.ID, c.ServiceID)
		}
		checks.mutex.RUnlock()

		// The kubelet reports the container as terminated while the pod stays,
		// for example while it is stuck terminating.
		finishedAt := time.Now()
		stoppedContainer := *container
		stoppedContainer.State = workloadmeta.ContainerState{
			Running:    false,
			Status:     workloadmeta.ContainerStatusStopped,
			FinishedAt: finishedAt,
		}
		stoppedPod := *pod
		stoppedPod.ContainerStatuses = []workloadmeta.KubernetesContainerStatus{{
			ContainerID: "containerd://" + container.ID,
			Name:        "redis",
			State: workloadmeta.KubernetesContainerState{
				Terminated: &workloadmeta.KubernetesContainerStateTerminated{StartedAt: startedAt, FinishedAt: finishedAt},
			},
		}}
		wmeta.Set(&stoppedContainer)
		wmeta.Set(&stoppedPod)

		synctest.Wait()
		require.Equal(t, 0, checks.scheduledSize(), "the stopped container's check is still scheduled")
		assert.Equal(t, 1, checks.unscheduledCount())
		assert.Equal(t, 1, logs.scheduledSize())
		assert.Equal(t, 0, logs.unscheduledCount())
	})
}

type logsRecordingScheduler struct {
	recordingScheduler
}

func (s *logsRecordingScheduler) ExclusionScopes() []workloadfilter.Scope {
	return []workloadfilter.Scope{workloadfilter.LogsFilter}
}
