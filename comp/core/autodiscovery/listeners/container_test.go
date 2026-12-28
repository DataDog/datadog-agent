// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !serverless && cel

package listeners

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadfilterfxmock "github.com/DataDog/datadog-agent/comp/core/workloadfilter/fx-mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

func TestCreateContainerService(t *testing.T) {
	containerEntityID := workloadmeta.EntityID{
		Kind: workloadmeta.KindContainer,
		ID:   containerID,
	}

	containerEntityMeta := workloadmeta.EntityMeta{
		Name: containerName,
	}

	basicImage := workloadmeta.ContainerImage{
		RawName:   "foobar",
		ShortName: "foobar",
	}

	basicContainer := &workloadmeta.Container{
		EntityID:   containerEntityID,
		EntityMeta: containerEntityMeta,
		Image: workloadmeta.ContainerImage{
			RawName:   "gcr.io/foobar:latest",
			ShortName: "foobar",
		},
		State: workloadmeta.ContainerState{
			Running: true,
		},
		Runtime: workloadmeta.ContainerRuntimeDocker,
	}

	multiplePortsContainer := &workloadmeta.Container{
		EntityID:   containerEntityID,
		EntityMeta: containerEntityMeta,
		Image:      basicImage,
		Ports: []workloadmeta.ContainerPort{
			{
				Name: "http",
				Port: 80,
			},
			{
				Name: "ssh",
				Port: 22,
			},
		},
		State: workloadmeta.ContainerState{
			Running: true,
		},
		Runtime: workloadmeta.ContainerRuntimeDocker,
	}

	runningContainerWithFinishedAtTime := &workloadmeta.Container{
		EntityID:   containerEntityID,
		EntityMeta: containerEntityMeta,
		Image: workloadmeta.ContainerImage{
			RawName:   "gcr.io/foobar:latest",
			ShortName: "foobar",
		},
		State: workloadmeta.ContainerState{
			Running:    true,
			FinishedAt: time.Now().Add(-48 * time.Hour), // Older than default "container_exclude_stopped_age" config
		},
		Runtime: workloadmeta.ContainerRuntimeDocker,
	}

	kubernetesContainer := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   "foo",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "foobar",
			Labels: map[string]string{
				"io.kubernetes.foo": "bar",
			},
		},
		Image: workloadmeta.ContainerImage{
			RawName:   "gcr.io/foobar:latest",
			ShortName: "foobar",
		},
		State: workloadmeta.ContainerState{
			Running: true,
		},
		Runtime: workloadmeta.ContainerRuntimeDocker,
		Owner: &workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesPod,
			ID:   podID,
		},
	}

	kubernetesExcludedContainer := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   "bar",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "barfoo",
			Labels: map[string]string{
				"io.kubernetes.foo": "bar",
			},
		},
		Image: workloadmeta.ContainerImage{
			RawName:   "gcr.io/foobar:latest",
			ShortName: "foobar",
		},
		State: workloadmeta.ContainerState{
			Running: true,
		},
		Runtime: workloadmeta.ContainerRuntimeDocker,
		Owner: &workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesPod,
			ID:   podID,
		},
	}

	pod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesPod,
			ID:   podID,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      podName,
			Namespace: podNamespace,
			Annotations: map[string]string{
				fmt.Sprintf("ad.datadoghq.com/%s.exclude", kubernetesContainer.Name):         `false`,
				fmt.Sprintf("ad.datadoghq.com/%s.exclude", kubernetesExcludedContainer.Name): `true`,
			},
		},
		Containers: []workloadmeta.OrchestratorContainer{
			{
				ID:    kubernetesContainer.ID,
				Name:  kubernetesContainer.Name,
				Image: kubernetesContainer.Image,
			},
			{
				ID:    kubernetesExcludedContainer.ID,
				Name:  kubernetesExcludedContainer.Name,
				Image: kubernetesExcludedContainer.Image,
			},
		},
		IP:    "127.0.0.1",
		Ready: false,
	}

	podWithTolerateUnreadyAnnotation := pod.DeepCopy().(*workloadmeta.KubernetesPod)
	podWithTolerateUnreadyAnnotation.Annotations["ad.datadoghq.com/tolerate-unready"] = "true"

	podWithCheck := pod.DeepCopy().(*workloadmeta.KubernetesPod)
	podWithCheck.Annotations["ad.datadoghq.com/foobar.checks"] = `{"redisdb": {"instances": [{"host": "%%host%%", "port": 6379}]}}`

	// Define a container excluded by the "container_exclude" config setting

	configYaml := `
cel_workload_exclude:
  - products:
      - metrics
      - logs
    rules:
      containers:
        - container.name == 'metrics_logs_excluded_name_cel'
        - container.name == 'some_other_excluded_name'
container_exclude: image:gcr.io/excluded:.*
`
	configmock.NewFromYAML(t, configYaml)

	containerExcludedByContainerExclude := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   "excluded",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "excluded",
		},
		Image: workloadmeta.ContainerImage{
			RawName:   "gcr.io/excluded:latest",
			ShortName: "excluded",
		},
		State: workloadmeta.ContainerState{
			Running: true,
		},
		Runtime: workloadmeta.ContainerRuntimeDocker,
	}

	containerExcludedByCELWorkloadExclude := kubernetesContainer.DeepCopy().(*workloadmeta.Container)
	containerExcludedByCELWorkloadExclude.EntityMeta.Name = "metrics_logs_excluded_name_cel"

	taggerComponent := taggerfxmock.SetupFakeTagger(t)

	tests := []struct {
		name             string
		container        *workloadmeta.Container
		pod              *workloadmeta.KubernetesPod
		expectedServices map[string]wlmListenerSvc
	}{
		{
			name:      "basic container setup",
			container: basicContainer,
			expectedServices: map[string]wlmListenerSvc{
				"container://foobarquux": {
					service: &WorkloadService{
						entity:    basicContainer,
						imageName: "foobar",
						adIdentifiers: []string{
							"docker://foobarquux",
							"gcr.io/foobar",
							"foobar",
						},
						hosts:           map[string]string{},
						ports:           []workloadmeta.ContainerPort{},
						ready:           true,
						metricsExcluded: false,
						logsExcluded:    false,
					},
				},
			},
		},
		{
			name: "old stopped container does not get collected",
			container: &workloadmeta.Container{
				EntityID:   containerEntityID,
				EntityMeta: containerEntityMeta,
				Image:      basicImage,
				State: workloadmeta.ContainerState{
					Running:    false,
					FinishedAt: time.Now().Add(-48 * time.Hour),
				},
				Runtime: workloadmeta.ContainerRuntimeDocker,
			},
			expectedServices: map[string]wlmListenerSvc{},
		},
		{
			name: "non-running container with empty runtime is skipped",
			container: &workloadmeta.Container{
				EntityID:   containerEntityID,
				EntityMeta: containerEntityMeta,
				Image:      basicImage,
				State: workloadmeta.ContainerState{
					Running: false,
				},
				Runtime: "",
			},
			expectedServices: map[string]wlmListenerSvc{},
		},
		{
			// In docker, running containers can have a "finishedAt" time when
			// they have been stopped and then restarted. When that's the case,
			// we want to collect their info.
			name:      "running container with finishedAt time older than the configured threshold is collected",
			container: runningContainerWithFinishedAtTime,
			expectedServices: map[string]wlmListenerSvc{
				"container://foobarquux": {
					service: &WorkloadService{
						entity:    runningContainerWithFinishedAtTime,
						imageName: "foobar",
						adIdentifiers: []string{
							"docker://foobarquux",
							"gcr.io/foobar",
							"foobar",
						},
						hosts:           map[string]string{},
						ports:           []workloadmeta.ContainerPort{},
						ready:           true,
						metricsExcluded: false,
						logsExcluded:    false,
					},
				},
			},
		},
		{
			name:      "container with multiple ports collects them in ascending order",
			container: multiplePortsContainer,
			expectedServices: map[string]wlmListenerSvc{
				"container://foobarquux": {
					service: &WorkloadService{
						entity:    multiplePortsContainer,
						imageName: "foobar",
						adIdentifiers: []string{
							"docker://foobarquux",
							"foobar",
						},
						hosts: map[string]string{},
						ports: []workloadmeta.ContainerPort{
							{
								Port: 22,
								Name: "ssh",
							},
							{
								Port: 80,
								Name: "http",
							},
						},
						ready: true,
					},
				},
			},
		},
		{
			name:      "running in k8s",
			container: kubernetesContainer,
			pod:       pod,
			expectedServices: map[string]wlmListenerSvc{
				"container://foo": {
					service: &WorkloadService{
						entity:    kubernetesContainer,
						imageName: "foobar",
						adIdentifiers: []string{
							"docker://foo",
							"gcr.io/foobar",
							"foobar",
						},
						hosts: map[string]string{"pod": pod.IP},
						ports: []workloadmeta.ContainerPort{},
						ready: false, // Pod not ready and no tolerate-unready annotation
					},
				},
			},
		},
		{
			name:      "pod with tolerate-unready annotation",
			container: kubernetesContainer,
			pod:       podWithTolerateUnreadyAnnotation,
			expectedServices: map[string]wlmListenerSvc{
				"container://foo": {
					service: &WorkloadService{
						entity:    kubernetesContainer,
						imageName: "foobar",
						adIdentifiers: []string{
							"docker://foo",
							"gcr.io/foobar",
							"foobar",
						},
						hosts:           map[string]string{"pod": pod.IP},
						ports:           []workloadmeta.ContainerPort{},
						ready:           true, // Because of the tolerate-unready annotation
						metricsExcluded: false,
						logsExcluded:    false,
					},
				},
			},
		},
		{
			name:             "running in k8s has excluded annotation is excluded",
			container:        kubernetesExcludedContainer,
			pod:              pod,
			expectedServices: map[string]wlmListenerSvc{},
		},
		{
			name:             "excluded by config setting",
			container:        containerExcludedByContainerExclude,
			expectedServices: map[string]wlmListenerSvc{},
		},
		{
			name:      "excluded metrics and logs by CEL workload exclude",
			container: containerExcludedByCELWorkloadExclude,
			pod:       pod,
			expectedServices: map[string]wlmListenerSvc{
				"container://foo": {
					service: &WorkloadService{
						entity:    containerExcludedByCELWorkloadExclude,
						imageName: "foobar",
						adIdentifiers: []string{
							"docker://foo",
							"gcr.io/foobar",
							"foobar",
						},
						hosts:           map[string]string{"pod": pod.IP},
						ports:           []workloadmeta.ContainerPort{},
						ready:           false,
						metricsExcluded: true,
						logsExcluded:    true,
					},
				},
			},
		},
		{
			name:      "pod check annotation added to check names",
			container: kubernetesContainer,
			pod:       podWithCheck,
			expectedServices: map[string]wlmListenerSvc{
				"container://foo": {
					service: &WorkloadService{
						entity:    kubernetesContainer,
						imageName: "foobar",
						adIdentifiers: []string{
							"docker://foo",
							"gcr.io/foobar",
							"foobar",
						},
						hosts:      map[string]string{"pod": podWithCheck.IP},
						ports:      []workloadmeta.ContainerPort{},
						ready:      false,
						checkNames: []string{"redisdb"},
					},
				},
			},
		},
		{
			name:      "pod check id accounted for in check names resolution",
			container: kubernetesContainer,
			pod: &workloadmeta.KubernetesPod{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindKubernetesPod,
					ID:   podID,
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
					Annotations: map[string]string{
						"ad.datadoghq.com/bar.checks":      `{"postgresql": {}}`,
						"ad.datadoghq.com/foobar.check.id": `bar`,
					},
				},
				Containers: []workloadmeta.OrchestratorContainer{
					{
						ID:    kubernetesContainer.ID,
						Name:  kubernetesContainer.Name,
						Image: kubernetesContainer.Image,
					},
				},
				IP:    "127.0.0.1",
				Ready: true,
			},
			expectedServices: map[string]wlmListenerSvc{
				"container://foo": {
					service: &WorkloadService{
						entity:    kubernetesContainer,
						imageName: "foobar",
						adIdentifiers: []string{
							"docker://foo",
							"gcr.io/foobar",
							"foobar",
							"bar",
						},
						hosts:      map[string]string{"pod": "127.0.0.1"},
						ports:      []workloadmeta.ContainerPort{},
						ready:      true,
						checkNames: []string{"postgresql"},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listener, wlm := newContainerListener(t, taggerComponent)

			if tt.container != nil {
				listener.Store().(workloadmetamock.Mock).Set(tt.container)
			}
			if tt.pod != nil {
				listener.Store().(workloadmetamock.Mock).Set(tt.pod)
			}

			listener.createContainerService(tt.container)

			wlm.assertServices(tt.expectedServices)
		})
	}
}

func TestCreateContainerServiceImageName(t *testing.T) {
	taggerComponent := taggerfxmock.SetupFakeTagger(t)

	tests := []struct {
		name     string
		image    workloadmeta.ContainerImage
		expected string
	}{
		{
			name:     "image short name is reported",
			image:    workloadmeta.ContainerImage{RawName: "registry.example/team/webapp:1.2", ShortName: "webapp"},
			expected: "webapp",
		},
		{
			name:     "missing image name is reported as unknown",
			image:    workloadmeta.ContainerImage{},
			expected: unknownContainerImageName,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listener, wlm := newContainerListener(t, taggerComponent)
			container := &workloadmeta.Container{
				EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
				EntityMeta: workloadmeta.EntityMeta{Name: containerName},
				Image:      tt.image,
				State:      workloadmeta.ContainerState{Running: true},
				Runtime:    workloadmeta.ContainerRuntimePodman,
			}
			listener.Store().(workloadmetamock.Mock).Set(container)

			listener.createContainerService(container)

			svc, ok := wlm.services["container://"+containerID]
			require.True(t, ok)
			assert.Equal(t, tt.expected, svc.service.GetImageName())
		})
	}
}

func TestComputeContainerServiceIDs(t *testing.T) {
	type args struct {
		entity string
		image  string
		labels map[string]string
	}
	tests := []struct {
		name string
		args args
		want []string
	}{
		{
			name: "no labels",
			args: args{
				entity: "docker://id",
				image:  "foo/bar:latest",
				labels: map[string]string{"foo": "bar"},
			},
			want: []string{"docker://id", "foo/bar", "bar"},
		},
		{
			name: "new label",
			args: args{
				entity: "docker://id",
				image:  "foo/bar:latest",
				labels: map[string]string{"foo": "bar", "com.datadoghq.ad.check.id": "custom"},
			},
			want: []string{"custom"},
		},
		{
			name: "legacy label",
			args: args{
				entity: "docker://id",
				image:  "foo/bar:latest",
				labels: map[string]string{"foo": "bar", "com.datadoghq.sd.check.id": "custom"},
			},
			want: []string{"custom"},
		},
		{
			name: "new and legacy labels",
			args: args{
				entity: "docker://id",
				image:  "foo/bar:latest",
				labels: map[string]string{"foo": "bar", "com.datadoghq.ad.check.id": "new", "com.datadoghq.sd.check.id": "legacy"},
			},
			want: []string{"new"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, computeContainerServiceIDs(tt.args.entity, tt.args.image, tt.args.labels))
		})
	}
}

func TestContainerAreTagsComplete(t *testing.T) {
	containerEntityID := types.NewEntityID(types.ContainerID, containerID)

	tests := []struct {
		name      string
		container *workloadmeta.Container
		tagInfos  []*types.TagInfo
		expected  bool
	}{
		{
			name: "container complete",
			container: &workloadmeta.Container{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindContainer,
					ID:   containerID,
				},
			},
			tagInfos: []*types.TagInfo{
				{
					Source:      "source",
					EntityID:    containerEntityID,
					LowCardTags: []string{"container_name:agent"},
					IsComplete:  true,
				},
			},
			expected: true,
		},
		{
			name: "container incomplete",
			container: &workloadmeta.Container{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindContainer,
					ID:   containerID,
				},
			},
			tagInfos: []*types.TagInfo{
				{
					Source:      "source",
					EntityID:    containerEntityID,
					LowCardTags: []string{"container_name:agent"},
					IsComplete:  false,
				},
			},
			expected: false,
		},
		{
			name: "container not in tagger",
			container: &workloadmeta.Container{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindContainer,
					ID:   "unknown-container",
				},
			},
			tagInfos: []*types.TagInfo{},
			expected: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			taggerMock := taggerfxmock.SetupFakeTagger(t)
			taggerMock.GetTagStore().ProcessTagInfo(test.tagInfos)
			listener, _ := newContainerListener(t, taggerMock)

			assert.Equal(t, test.expected, listener.areTagsComplete(test.container))
		})
	}
}

func newContainerListener(t *testing.T, tagger tagger.Component) (*ContainerListener, *testWorkloadmetaListener) {
	wlm := newTestWorkloadmetaListener(t)
	filterStore := workloadfilterfxmock.SetupMockFilter(t)

	return &ContainerListener{
		workloadmetaListener: wlm,
		globalFilter:         filterStore.GetContainerAutodiscoveryFilters(workloadfilter.GlobalFilter),
		metricsFilter:        filterStore.GetContainerAutodiscoveryFilters(workloadfilter.MetricsFilter),
		logsFilter:           filterStore.GetContainerAutodiscoveryFilters(workloadfilter.LogsFilter),
		tagger:               tagger,
	}, wlm
}
