// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package clientimpl

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	mocktelemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/pkg/languagedetection/languagemodels"
	pbgo "github.com/DataDog/datadog-agent/pkg/proto/pbgo/process"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

type MockDCAClient struct {
	respCh chan *pbgo.ParentLanguageAnnotationRequest
}

func (m *MockDCAClient) PostLanguageMetadata(_ context.Context, request *pbgo.ParentLanguageAnnotationRequest) error {
	go func() { m.respCh <- request }()
	return nil
}

func newTestClient(t *testing.T) (*languageDetectionClientImpl, chan *pbgo.ParentLanguageAnnotationRequest) {
	respCh := make(chan *pbgo.ParentLanguageAnnotationRequest)
	mockDCAClient := &MockDCAClient{respCh: respCh}

	cfg := config.NewMockWithOverrides(t, map[string]interface{}{
		"language_detection.reporting.enabled":       "true",
		"language_detection.enabled":                 "true",
		"cluster_agent.enabled":                      "true",
		"language_detection.reporting.buffer_period": "50ms",
	})
	tel := fxutil.Test[telemetry.Component](t, mocktelemetry.Module())
	wm := fxutil.Test[workloadmeta.Component](t, workloadmetafxmock.MockModule(workloadmeta.NewParams()),
		fx.Provide(func() config.Component { return cfg }),
		fx.Provide(func() log.Component { return logmock.New(t) }),
	)

	reqs := Requires{
		Lifecycle:    compdef.NewTestLifecycle(t),
		Config:       cfg,
		Log:          logmock.New(t),
		Telemetry:    tel,
		Workloadmeta: wm,
	}

	provides, _ := NewComponent(reqs)
	optComponent := provides.Comp
	comp, _ := optComponent.Get()
	cl := comp.(*languageDetectionClientImpl)
	cl.langDetectionCl = mockDCAClient

	return cl, respCh
}

func TestClientEnabled(t *testing.T) {
	testCases := []struct {
		languageDetectionEnabled          string
		languageDetectionReportingEnabled string
		clusterAgentEnabled               string
		isSet                             bool
	}{
		{"true", "true", "true", true},
		{"true", "true", "false", false},
		{"false", "true", "true", false},
		{"false", "true", "false", false},
		{"true", "false", "true", false},
		{"true", "false", "false", false},
		{"false", "false", "true", false},
		{"false", "false", "false", false},
	}

	tel := fxutil.Test[telemetry.Component](t, mocktelemetry.Module())
	wm := fxutil.Test[workloadmeta.Component](t, workloadmetafxmock.MockModule(workloadmeta.NewParams()),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Provide(func() log.Component { return logmock.New(t) }),
	)

	for _, testCase := range testCases {
		t.Run(fmt.Sprintf(
			"language_enabled=%s, language_detection_reporting_enabled=%s, cluster_agent_enabled=%s",
			testCase.languageDetectionEnabled,
			testCase.languageDetectionReportingEnabled,
			testCase.clusterAgentEnabled),
			func(t *testing.T) {
				cfg := config.NewMockWithOverrides(t, map[string]interface{}{
					"language_detection.enabled":           testCase.languageDetectionEnabled,
					"language_detection.reporting.enabled": testCase.languageDetectionReportingEnabled,
					"cluster_agent.enabled":                testCase.clusterAgentEnabled,
				})
				reqs := Requires{
					Lifecycle:    compdef.NewTestLifecycle(t),
					Config:       cfg,
					Log:          logmock.New(t),
					Telemetry:    tel,
					Workloadmeta: wm,
				}
				provides, _ := NewComponent(reqs)
				optionalCl := provides.Comp
				_, ok := optionalCl.Get()
				assert.Equal(t, testCase.isSet, ok)
			})
	}
}

func TestClientSend(t *testing.T) {
	client, respCh := newTestClient(t)
	containers := languagemodels.ContainersLanguages{
		languagemodels.Container{
			Name: "java-cont",
			Init: false,
		}: {
			"java": {},
		},
		languagemodels.Container{
			Name: "go-cont",
			Init: true,
		}: {
			"go": {},
		},
	}

	podInfo := &podInfo{
		namespace:     "default",
		containerInfo: containers,
		ownerRef: &workloadmeta.KubernetesPodOwner{
			Name: "dummyrs",
			Kind: "replicaset",
			ID:   "dummyid",
		},
		containers: map[languagemodels.Container]struct{}{
			{
				Name: "java-cont",
				Init: false,
			}: {},
			{
				Name: "go-cont",
				Init: true,
			}: {},
		},
	}
	podName := "nginx"
	client.currentBatch[podName] = podInfo

	client.send(context.Background(), client.currentBatch.toProto())

	// wait that the mock dca client processes the message
	req := <-respCh

	containerDetails, initContainerDetails := podInfo.containerInfo.ToProto()
	assert.Equal(t, &pbgo.ParentLanguageAnnotationRequest{
		PodDetails: []*pbgo.PodLanguageDetails{
			{
				Name:                 podName,
				Namespace:            podInfo.namespace,
				ContainerDetails:     containerDetails,
				InitContainerDetails: initContainerDetails,
				Ownerref: &pbgo.KubeOwnerInfo{
					Name: "dummyrs",
					Kind: "replicaset",
					Id:   "dummyid",
				},
			},
		},
	}, req)
	// make sure we didn't touch the current batch
	assert.Equal(t, client.currentBatch, batch{podName: podInfo})
}

func TestClientSendFreshPods(t *testing.T) {
	client, _ := newTestClient(t)
	containers := languagemodels.ContainersLanguages{
		languagemodels.Container{
			Name: "java-cont",
			Init: false,
		}: {
			"java": {},
		},
		languagemodels.Container{
			Name: "go-cont",
			Init: true,
		}: {
			"go": {},
		},
	}

	podInfo := &podInfo{
		namespace:     "default",
		containerInfo: containers,
		ownerRef: &workloadmeta.KubernetesPodOwner{
			Name: "dummyrs",
			Kind: "replicaset",
			ID:   "dummyid",
		},
		containers: map[languagemodels.Container]struct{}{
			{
				Name: "java-cont",
				Init: false,
			}: {},
			{
				Name: "go-cont",
				Init: true,
			}: {},
		},
	}
	podName := "nginx"
	client.currentBatch[podName] = podInfo

	// since `freshlyUpdatedPods` is empty, `getFreshBatchProto` should return Nil
	freshData := client.getFreshBatchProto()
	assert.Nil(t, freshData)

	client.freshlyUpdatedPods = map[string]struct{}{"nginx": {}}

	freshData = client.getFreshBatchProto()

	containerDetails, initContainerDetails := podInfo.containerInfo.ToProto()
	expectedFreshData := &pbgo.ParentLanguageAnnotationRequest{
		PodDetails: []*pbgo.PodLanguageDetails{
			{
				Name:                 podName,
				Namespace:            podInfo.namespace,
				ContainerDetails:     containerDetails,
				InitContainerDetails: initContainerDetails,
				Ownerref: &pbgo.KubeOwnerInfo{
					Name: "dummyrs",
					Kind: "replicaset",
					Id:   "dummyid",
				},
			},
		},
	}

	assert.Equal(t, expectedFreshData, freshData)
	// make sure we didn't touch the current batch
	assert.Equal(t, client.currentBatch, batch{podName: podInfo})
}

func TestClientSendContainerWithoutLanguage(t *testing.T) {
	client, respCh := newTestClient(t)
	containers := languagemodels.ContainersLanguages{
		languagemodels.Container{
			Name: "undetectedable-language-container",
			Init: false,
		}: languagemodels.LanguageSet{},
	}

	podInfo := &podInfo{
		namespace:     "default",
		containerInfo: containers,
		ownerRef: &workloadmeta.KubernetesPodOwner{
			Name: "dummyrs",
			Kind: "replicaset",
			ID:   "dummyid",
		},
	}
	podName := "nginx"
	client.currentBatch[podName] = podInfo

	// No event should be sent for pod with unsupported languages
	assert.Nil(t, client.currentBatch.toProto())
	client.send(context.Background(), client.currentBatch.toProto())
	assert.Empty(t, respCh)
}

func TestClientProcessEvent_EveryEntityStored(t *testing.T) {
	client, _ := newTestClient(t)

	container := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			ID:   "nginx-cont-id",
			Kind: workloadmeta.KindContainer,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "nginx-cont-name",
		},
		Owner: &workloadmeta.EntityID{
			ID:   "nginx-pod-id",
			Kind: workloadmeta.KindKubernetesPod,
		},
	}

	initContainer := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			ID:   "init-nginx-cont-id",
			Kind: workloadmeta.KindContainer,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "nginx-cont-name",
		},
		Owner: &workloadmeta.EntityID{
			ID:   "nginx-pod-id",
			Kind: workloadmeta.KindKubernetesPod,
		},
	}

	pod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{
			ID:   "nginx-pod-id",
			Kind: workloadmeta.KindKubernetesPod,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      "nginx-pod-name",
			Namespace: "nginx-pod-namespace",
		},
		Containers: []workloadmeta.OrchestratorContainer{
			{
				ID:   container.ID,
				Name: container.Name,
			},
		},
		InitContainers: []workloadmeta.OrchestratorContainer{
			{
				ID:   initContainer.ID,
				Name: initContainer.Name,
			},
		},
		Owners: []workloadmeta.KubernetesPodOwner{
			{
				ID:   "nginx-replicaset-id",
				Name: "nginx-replicaset-name",
				Kind: "replicaset",
			},
		},
	}

	process := &workloadmeta.Process{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindProcess,
			ID:   "123",
		},
		Language: &languagemodels.Language{
			Name: "java",
		},
		ContainerID: container.ID,
	}

	initProcess := &workloadmeta.Process{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindProcess,
			ID:   "1234",
		},
		Language: &languagemodels.Language{
			Name: "go",
		},
		ContainerID: initContainer.ID,
	}

	eventBundle := workloadmeta.EventBundle{
		Events: []workloadmeta.Event{
			{
				Entity: initProcess,
				Type:   workloadmeta.EventTypeSet,
			},
			{
				Entity: process,
				Type:   workloadmeta.EventTypeSet,
			},
		},
		Ch: make(chan struct{}),
	}

	collectorEvents := []workloadmeta.CollectorEvent{
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: pod,
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: container,
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: initContainer,
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: initProcess,
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: process,
		},
	}

	client.store.Notify(collectorEvents)

	client.handleEvent(eventBundle)

	assert.NotEmpty(t, client.currentBatch)
	assert.Equal(t,
		batch{
			"nginx-pod-name": {
				namespace: "nginx-pod-namespace",
				containerInfo: languagemodels.ContainersLanguages{
					languagemodels.Container{
						Name: "nginx-cont-name",
						Init: false,
					}: {
						"java": {},
					},

					languagemodels.Container{
						Name: "nginx-cont-name",
						Init: true,
					}: {
						"go": {},
					},
				},
				ownerRef: &workloadmeta.KubernetesPodOwner{
					ID:   "nginx-replicaset-id",
					Name: "nginx-replicaset-name",
					Kind: "replicaset",
				},
				containers: map[languagemodels.Container]struct{}{
					{
						Name: "nginx-cont-name",
						Init: false,
					}: {},
				},
			},
		},
		client.currentBatch,
	)
	assert.Empty(t, client.processesWithoutPod)
	assert.Equal(t, client.freshlyUpdatedPods, map[string]struct{}{"nginx-pod-name": {}})

	unsetPodEventBundle := workloadmeta.EventBundle{
		Events: []workloadmeta.Event{
			{
				Entity: pod,
				Type:   workloadmeta.EventTypeUnset,
			},
		},
		Ch: make(chan struct{}),
	}

	client.handleEvent(unsetPodEventBundle)
	assert.Empty(t, client.currentBatch)
	assert.Empty(t, client.freshlyUpdatedPods)
}

// This test checks that the client does not send over the language information
// for a pod if we don't have the detected language information for all the containers
func TestClientProcessEvent_IncompleteContainerProcessInfo(t *testing.T) {
	client, _ := newTestClient(t)

	container1 := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			ID:   "nginx-cont-id1",
			Kind: workloadmeta.KindContainer,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "nginx-cont-name1",
		},
		Owner: &workloadmeta.EntityID{
			ID:   "nginx-pod-id",
			Kind: workloadmeta.KindKubernetesPod,
		},
	}

	container2 := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			ID:   "nginx-cont-id2",
			Kind: workloadmeta.KindContainer,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "nginx-cont-name2",
		},
		Owner: &workloadmeta.EntityID{
			ID:   "nginx-pod-id",
			Kind: workloadmeta.KindKubernetesPod,
		},
	}

	pod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{
			ID:   "nginx-pod-id",
			Kind: workloadmeta.KindKubernetesPod,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      "nginx-pod-name",
			Namespace: "nginx-pod-namespace",
		},
		Containers: []workloadmeta.OrchestratorContainer{
			{
				ID:   container1.ID,
				Name: container1.Name,
			},
			{
				ID:   container2.ID,
				Name: container2.Name,
			},
		},
		Owners: []workloadmeta.KubernetesPodOwner{
			{
				ID:   "nginx-replicaset-id",
				Name: "nginx-replicaset-name",
				Kind: "replicaset",
			},
		},
	}

	process1 := &workloadmeta.Process{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindProcess,
			ID:   "123",
		},
		Language: &languagemodels.Language{
			Name: "java",
		},
		ContainerID: container1.ID,
	}

	process2 := &workloadmeta.Process{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindProcess,
			ID:   "1234",
		},
		Language: &languagemodels.Language{
			Name: "go",
		},
		ContainerID: container2.ID,
	}

	eventBundle1 := workloadmeta.EventBundle{
		Events: []workloadmeta.Event{
			{
				Entity: process1,
				Type:   workloadmeta.EventTypeSet,
			},
		},
		Ch: make(chan struct{}),
	}

	eventBundle2 := workloadmeta.EventBundle{
		Events: []workloadmeta.Event{
			{
				Entity: process2,
				Type:   workloadmeta.EventTypeSet,
			},
		},
		Ch: make(chan struct{}),
	}

	collectorEvents1 := []workloadmeta.CollectorEvent{
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: pod,
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: container1,
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: process1,
		},
	}

	collectorEvents2 := []workloadmeta.CollectorEvent{
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: container2,
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: process2,
		},
	}

	// Pod is scheduled and the init container process starts and is collected
	client.store.Notify(collectorEvents1)
	client.handleEvent(eventBundle1)

	assert.NotEmpty(t, client.currentBatch)
	assert.Empty(t, client.processesWithoutPod)
	assert.Equal(t, client.freshlyUpdatedPods, map[string]struct{}{"nginx-pod-name": {}})
	// The pod's container process info is not complete yet, so we don't not send anything
	assert.Empty(t, client.getFreshBatchProto())
	assert.False(t, client.currentBatch[pod.Name].hasCompleteLanguageInfo())

	// Container process starts and is collected
	client.store.Notify(collectorEvents2)
	client.handleEvent(eventBundle2)

	// The pod's container process info is complete now, so we would send the data
	assert.NotEmpty(t, client.getFreshBatchProto())
	assert.True(t, client.currentBatch[pod.Name].hasCompleteLanguageInfo())
}

func TestClientProcessEvent_PodMissing(t *testing.T) {
	client, _ := newTestClient(t)

	container := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			ID:   "nginx-cont-id",
			Kind: workloadmeta.KindContainer,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "nginx-cont-name",
		},
		Owner: &workloadmeta.EntityID{
			ID:   "nginx-pod-id",
			Kind: workloadmeta.KindKubernetesPod,
		},
	}

	initContainer := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			ID:   "init-nginx-cont-id",
			Kind: workloadmeta.KindContainer,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "nginx-cont-name",
		},
		Owner: &workloadmeta.EntityID{
			ID:   "nginx-pod-id",
			Kind: workloadmeta.KindKubernetesPod,
		},
	}

	pod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{
			ID:   "nginx-pod-id",
			Kind: workloadmeta.KindKubernetesPod,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      "nginx-pod-name",
			Namespace: "nginx-pod-namespace",
		},
		Containers: []workloadmeta.OrchestratorContainer{
			{
				ID:   container.ID,
				Name: container.Name,
			},
		},
		InitContainers: []workloadmeta.OrchestratorContainer{
			{
				ID:   initContainer.ID,
				Name: initContainer.Name,
			},
		},
		Owners: []workloadmeta.KubernetesPodOwner{
			{
				ID:   "nginx-replicaset-id",
				Name: "nginx-replicaset-name",
				Kind: "replicaset",
			},
		},
	}

	process := &workloadmeta.Process{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindProcess,
			ID:   "123",
		},
		Language: &languagemodels.Language{
			Name: "java",
		},
		ContainerID: "nginx-cont-id",
	}

	initProcess := &workloadmeta.Process{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindProcess,
			ID:   "012",
		},
		Language: &languagemodels.Language{
			Name: "go",
		},
		ContainerID: "init-nginx-cont-id",
	}

	eventBundle := workloadmeta.EventBundle{
		Events: []workloadmeta.Event{
			{
				Entity: initProcess,
				Type:   workloadmeta.EventTypeSet,
			},
			{
				Entity: process,
				Type:   workloadmeta.EventTypeSet,
			},
		},
		Ch: make(chan struct{}),
	}

	collectorEvents := []workloadmeta.CollectorEvent{
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: container,
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: initContainer,
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: initProcess,
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: process,
		},
	}

	// store everything but the pod
	client.store.Notify(collectorEvents)

	// process the events
	client.handleEvent(eventBundle)

	// make sure the current batch is not updated
	assert.Empty(t, client.currentBatch)

	// make sure the events are added in `processesWithoutPod` so processing can be retried
	assert.Len(t, client.processesWithoutPod, 2)
	assert.Empty(t, client.freshlyUpdatedPods)

	// add the pod in workloadmeta
	client.store.Notify([]workloadmeta.CollectorEvent{
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: pod,
		},
	})

	// retry processing processes without pod
	client.retryProcessEventsWithoutPod([]string{"init-nginx-cont-id", "nginx-cont-id"})
	assert.Equal(t,
		batch{
			"nginx-pod-name": {
				namespace: "nginx-pod-namespace",
				containerInfo: languagemodels.ContainersLanguages{
					languagemodels.Container{
						Name: "nginx-cont-name",
						Init: false,
					}: {
						"java": {},
					},
					languagemodels.Container{
						Name: "nginx-cont-name",
						Init: true,
					}: {
						"go": {},
					},
				},
				ownerRef: &workloadmeta.KubernetesPodOwner{
					ID:   "nginx-replicaset-id",
					Name: "nginx-replicaset-name",
					Kind: "replicaset",
				},
				containers: map[languagemodels.Container]struct{}{
					{
						Name: "nginx-cont-name",
						Init: false,
					}: {},
				},
			},
		},
		client.currentBatch,
	)
	assert.Empty(t, client.processesWithoutPod)
	assert.Equal(t, client.freshlyUpdatedPods, map[string]struct{}{"nginx-pod-name": {}})

	unsetPodEventBundle := workloadmeta.EventBundle{
		Events: []workloadmeta.Event{
			{
				Entity: pod,
				Type:   workloadmeta.EventTypeUnset,
			},
		},
		Ch: make(chan struct{}),
	}

	client.handleEvent(unsetPodEventBundle)
	assert.Empty(t, client.currentBatch)
	assert.Empty(t, client.freshlyUpdatedPods)
}

// This test checks that the client does send over the language information
// including in cases where no language is detected on some of the container processes
func TestClientProcessEvent_PartialContainersWithUnsupportedLang(t *testing.T) {
	client, _ := newTestClient(t)

	container1 := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			ID:   "nginx-cont-id1",
			Kind: workloadmeta.KindContainer,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "nginx-cont-name1",
		},
		Owner: &workloadmeta.EntityID{
			ID:   "nginx-pod-id",
			Kind: workloadmeta.KindKubernetesPod,
		},
	}
	container2 := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			ID:   "nginx-cont-id2",
			Kind: workloadmeta.KindContainer,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "nginx-cont-name2",
		},
		Owner: &workloadmeta.EntityID{
			ID:   "nginx-pod-id",
			Kind: workloadmeta.KindKubernetesPod,
		},
	}

	pod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{
			ID:   "nginx-pod-id",
			Kind: workloadmeta.KindKubernetesPod,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      "nginx-pod-name",
			Namespace: "nginx-pod-namespace",
		},
		Containers: []workloadmeta.OrchestratorContainer{
			{
				ID:   container1.ID,
				Name: container1.Name,
			},
			{
				ID:   container2.ID,
				Name: container2.Name,
			},
		},
		Owners: []workloadmeta.KubernetesPodOwner{
			{
				ID:   "nginx-replicaset-id",
				Name: "nginx-replicaset-name",
				Kind: "replicaset",
			},
		},
	}

	process1 := &workloadmeta.Process{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindProcess,
			ID:   "123",
		},
		Language: &languagemodels.Language{
			Name: "",
		},
		ContainerID: container1.ID,
	}
	process2 := &workloadmeta.Process{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindProcess,
			ID:   "1234",
		},
		Language:    nil,
		ContainerID: container1.ID,
	}
	process3 := &workloadmeta.Process{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindProcess,
			ID:   "12345",
		},
		Language: &languagemodels.Language{
			Name: "java",
		},
		ContainerID: container2.ID,
	}

	eventBundle := workloadmeta.EventBundle{
		Events: []workloadmeta.Event{
			{
				Entity: process1,
				Type:   workloadmeta.EventTypeSet,
			},
			{
				Entity: process2,
				Type:   workloadmeta.EventTypeSet,
			},
			{
				Entity: process3,
				Type:   workloadmeta.EventTypeSet,
			},
		},
		Ch: make(chan struct{}),
	}

	collectorEvents := []workloadmeta.CollectorEvent{
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: pod,
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: container1,
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: container2,
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: process1,
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: process2,
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: process3,
		},
	}

	client.store.Notify(collectorEvents)
	client.handleEvent(eventBundle)

	assert.NotEmpty(t, client.currentBatch)
	assert.Empty(t, client.processesWithoutPod)
	assert.Equal(t, map[string]struct{}{"nginx-pod-name": {}}, client.freshlyUpdatedPods)

	// Ensure that the client sends the data even if we receive a container and its processes
	// but no language is detected one some of the containers
	assert.NotEmpty(t, client.getFreshBatchProto())
	assert.NotEmpty(t, client.getCurrentBatchProto())
	assert.True(t, client.currentBatch[pod.Name].hasCompleteLanguageInfo())
}

func TestClientProcessEvent_ContainerWithUnsupportedLang(t *testing.T) {
	client, _ := newTestClient(t)

	container := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			ID:   "nginx-cont-id",
			Kind: workloadmeta.KindContainer,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "nginx-cont-name",
		},
		Owner: &workloadmeta.EntityID{
			ID:   "nginx-pod-id",
			Kind: workloadmeta.KindKubernetesPod,
		},
	}

	process := &workloadmeta.Process{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindProcess,
			ID:   "123",
		},
		ContainerID: container.ID,
		// Process check failed to detect the language
		Language: &languagemodels.Language{Name: ""},
	}

	pod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{
			ID:   "nginx-pod-id",
			Kind: workloadmeta.KindKubernetesPod,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      "nginx-pod-name",
			Namespace: "nginx-pod-namespace",
		},
		Containers: []workloadmeta.OrchestratorContainer{
			{
				ID:   container.ID,
				Name: container.Name,
			},
		},
		Owners: []workloadmeta.KubernetesPodOwner{
			{
				ID:   "nginx-replicaset-id",
				Name: "nginx-replicaset-name",
				Kind: "replicaset",
			},
		},
	}

	eventBundle := workloadmeta.EventBundle{
		Events: []workloadmeta.Event{
			{
				Entity: process,
				Type:   workloadmeta.EventTypeSet,
			},
		},
		Ch: make(chan struct{}),
	}

	collectorEvents := []workloadmeta.CollectorEvent{
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: pod,
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: container,
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceAll,
			Entity: process,
		},
	}

	client.store.Notify(collectorEvents)
	client.handleEvent(eventBundle)

	assert.NotEmpty(t, client.currentBatch)
	assert.Empty(t, client.processesWithoutPod)
	assert.Empty(t, client.freshlyUpdatedPods)

	assert.Empty(t, client.getFreshBatchProto())
	assert.Empty(t, client.getCurrentBatchProto())
}

func TestGetContainerInfoFromPod(t *testing.T) {
	tests := []struct {
		name            string
		ContainerID     string
		pod             *workloadmeta.KubernetesPod
		expectedName    string
		isInitContainer bool
		found           bool
	}{
		{
			name:        "not found",
			ContainerID: "cid",
			pod: &workloadmeta.KubernetesPod{
				Containers: []workloadmeta.OrchestratorContainer{
					{
						ID:   "java-id",
						Name: "java-name",
					},
				},
				InitContainers: []workloadmeta.OrchestratorContainer{
					{
						ID:   "java-id-2",
						Name: "java-name",
					},
				},
			},
			expectedName:    "",
			isInitContainer: false,
			found:           false,
		},
		{
			name:        "init container",
			ContainerID: "java-id-2",
			pod: &workloadmeta.KubernetesPod{
				Containers: []workloadmeta.OrchestratorContainer{
					{
						ID:   "java-id",
						Name: "java-name",
					},
				},
				InitContainers: []workloadmeta.OrchestratorContainer{
					{
						ID:   "java-id-2",
						Name: "java-name-2",
					},
				},
			},
			expectedName:    "java-name-2",
			isInitContainer: true,
			found:           true,
		},
		{
			name:        "normal container",
			ContainerID: "java-id",
			pod: &workloadmeta.KubernetesPod{
				Containers: []workloadmeta.OrchestratorContainer{
					{
						ID:   "java-id",
						Name: "java-name",
					},
				},
				InitContainers: []workloadmeta.OrchestratorContainer{
					{
						ID:   "java-id-2",
						Name: "java-name-2",
					},
				},
			},
			expectedName:    "java-name",
			isInitContainer: false,
			found:           true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, isInitContainer, ok := getContainerInfoFromPod(tt.ContainerID, tt.pod)
			assert.Equal(t, tt.expectedName, name)
			assert.Equal(t, tt.isInitContainer, isInitContainer)
			assert.Equal(t, tt.found, ok)
		})
	}
}

func TestPodHasOwner(t *testing.T) {
	tests := []struct {
		name     string
		pod      *workloadmeta.KubernetesPod
		expected bool
	}{
		{
			name: "has one owner",
			pod: &workloadmeta.KubernetesPod{
				Owners: []workloadmeta.KubernetesPodOwner{
					{
						ID:   "id",
						Name: "name",
						Kind: "kind",
					},
				},
			},
			expected: true,
		},
		{
			name: "has two owners",
			pod: &workloadmeta.KubernetesPod{
				Owners: []workloadmeta.KubernetesPodOwner{
					{
						ID:   "id",
						Name: "name",
						Kind: "kind",
					},
					{
						ID:   "id-2",
						Name: "name-2",
						Kind: "kind",
					},
				},
			},
			expected: true,
		},
		{
			name:     "owner is nil",
			pod:      &workloadmeta.KubernetesPod{},
			expected: false,
		},
		{
			name:     "owner is empty",
			pod:      &workloadmeta.KubernetesPod{Owners: []workloadmeta.KubernetesPodOwner{}},
			expected: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hasOwner := podHasOwner(tt.pod)
			assert.Equal(t, tt.expected, hasOwner)
		})
	}
}

func TestCleanUpProcesssesWithoutPod(t *testing.T) {
	ttl := 1 * time.Minute

	now := time.Now()
	past := now.Add(-ttl)
	future := now.Add(ttl)

	tests := []struct {
		name                string
		time                time.Time
		processesWithoutPod map[string]*eventsToRetry
		expected            map[string]*eventsToRetry
	}{
		{
			name: "has not expired",
			time: now,
			processesWithoutPod: map[string]*eventsToRetry{
				"a": {
					expirationTime: future,
				},
			},
			expected: map[string]*eventsToRetry{
				"a": {
					expirationTime: future,
				},
			},
		},
		{
			name: "has expired",
			time: now,
			processesWithoutPod: map[string]*eventsToRetry{
				"a": {
					expirationTime: past,
				},
			},
			expected: map[string]*eventsToRetry{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, _ := newTestClient(t)
			client.processesWithoutPod = tt.processesWithoutPod
			client.cleanUpProcesssesWithoutPod(tt.time)
			assert.Equal(t, tt.expected, client.processesWithoutPod)
		})
	}
}

// TestRun checks that the client runs as expected and will help to identify potential data races
func TestRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, respCh := newTestClient(t)
		client.freshDataPeriod = 50 * time.Millisecond
		client.periodicalFlushPeriod = 1 * time.Second
		client.processesWithoutPodCleanupPeriod = 100 * time.Millisecond

		err := client.start(context.Background())
		require.NoError(t, err)
		// Stop the client on any exit path so its goroutines cannot outlive the bubble.
		t.Cleanup(func() { client.stop(context.Background()) })

		container1 := &workloadmeta.Container{
			EntityID: workloadmeta.EntityID{
				ID:   "nginx-cont-id1",
				Kind: workloadmeta.KindContainer,
			},
			EntityMeta: workloadmeta.EntityMeta{
				Name: "nginx-cont-name1",
			},
			Owner: &workloadmeta.EntityID{
				ID:   "nginx-pod-id1",
				Kind: workloadmeta.KindKubernetesPod,
			},
		}

		container2 := &workloadmeta.Container{
			EntityID: workloadmeta.EntityID{
				ID:   "nginx-cont-id2",
				Kind: workloadmeta.KindContainer,
			},
			EntityMeta: workloadmeta.EntityMeta{
				Name: "nginx-cont-name-2",
			},
			Owner: &workloadmeta.EntityID{
				ID:   "nginx-pod-id2",
				Kind: workloadmeta.KindKubernetesPod,
			},
		}

		container3 := &workloadmeta.Container{
			EntityID: workloadmeta.EntityID{
				ID:   "python-cont-id3",
				Kind: workloadmeta.KindContainer,
			},
			EntityMeta: workloadmeta.EntityMeta{
				Name: "python-cont-name3",
			},
			Owner: &workloadmeta.EntityID{
				ID:   "python-pod-id3",
				Kind: workloadmeta.KindKubernetesPod,
			},
		}

		pod1 := &workloadmeta.KubernetesPod{
			EntityID: workloadmeta.EntityID{
				ID:   "nginx-pod-id1",
				Kind: workloadmeta.KindKubernetesPod,
			},
			EntityMeta: workloadmeta.EntityMeta{
				Name:      "nginx-pod-name1",
				Namespace: "nginx-pod-namespace1",
			},
			Containers: []workloadmeta.OrchestratorContainer{
				{
					ID:   "nginx-cont-id1",
					Name: "nginx-cont-name1",
				},
			},
			Owners: []workloadmeta.KubernetesPodOwner{
				{
					ID:   "nginx-replicaset-id1",
					Name: "nginx-replicaset-name1",
					Kind: "replicaset",
				},
			},
		}

		pod2 := &workloadmeta.KubernetesPod{
			EntityID: workloadmeta.EntityID{
				ID:   "nginx-pod-id2",
				Kind: workloadmeta.KindKubernetesPod,
			},
			EntityMeta: workloadmeta.EntityMeta{
				Name:      "nginx-pod-name2",
				Namespace: "nginx-pod-namespace2",
			},
			Containers: []workloadmeta.OrchestratorContainer{
				{
					ID:   "nginx-cont-id2",
					Name: "nginx-cont-name2",
				},
			},
			Owners: []workloadmeta.KubernetesPodOwner{
				{
					ID:   "nginx-replicaset-id2",
					Name: "nginx-replicaset-name2",
					Kind: "replicaset",
				},
			},
		}

		pod3 := &workloadmeta.KubernetesPod{
			EntityID: workloadmeta.EntityID{
				ID:   "python-pod-id3",
				Kind: workloadmeta.KindKubernetesPod,
			},
			EntityMeta: workloadmeta.EntityMeta{
				Name:      "python-pod-name3",
				Namespace: "python-pod-namespace3",
			},
			Containers: []workloadmeta.OrchestratorContainer{
				{
					ID:   "python-cont-id3",
					Name: "python-cont-name3",
				},
			},
			Owners: []workloadmeta.KubernetesPodOwner{
				{
					ID:   "python-replicaset-id3",
					Name: "python-replicaset-name3",
					Kind: "replicaset",
				},
			},
		}

		process1 := &workloadmeta.Process{
			EntityID: workloadmeta.EntityID{
				Kind: workloadmeta.KindProcess,
				ID:   "123",
			},
			Language: &languagemodels.Language{
				Name: "java",
			},
			ContainerID: "nginx-cont-id1",
		}

		process2 := &workloadmeta.Process{
			EntityID: workloadmeta.EntityID{
				Kind: workloadmeta.KindProcess,
				ID:   "012",
			},
			Language: &languagemodels.Language{
				Name: "go",
			},
			ContainerID: "nginx-cont-id2",
		}

		process3 := &workloadmeta.Process{
			EntityID: workloadmeta.EntityID{
				Kind: workloadmeta.KindProcess,
				ID:   "1234",
			},
			Language: &languagemodels.Language{
				Name: "python",
			},
			ContainerID: "python-cont-id3",
		}

		collectorEvents1 := []workloadmeta.CollectorEvent{
			{
				Type:   workloadmeta.EventTypeSet,
				Source: workloadmeta.SourceAll,
				Entity: container1,
			},
			{
				Type:   workloadmeta.EventTypeSet,
				Source: workloadmeta.SourceAll,
				Entity: pod1,
			},
			{
				Type:   workloadmeta.EventTypeSet,
				Source: workloadmeta.SourceAll,
				Entity: process1,
			},
			{
				Type:   workloadmeta.EventTypeSet,
				Source: workloadmeta.SourceAll,
				Entity: container1,
			},
			// Process 3 set event is here received before the set event of container 3 and pod 3
			{
				Type:   workloadmeta.EventTypeSet,
				Source: workloadmeta.SourceAll,
				Entity: process3,
			},
		}

		client.store.Notify(collectorEvents1)

		expectedBatch := batch{
			"nginx-pod-name1": {
				namespace: "nginx-pod-namespace1",
				containerInfo: languagemodels.ContainersLanguages{
					languagemodels.Container{
						Name: "nginx-cont-name1",
						Init: false,
					}: {"java": {}},
				},
				ownerRef: &workloadmeta.KubernetesPodOwner{
					ID:   "nginx-replicaset-id1",
					Name: "nginx-replicaset-name1",
					Kind: "replicaset",
				},
			},
		}

		// The entire batch should be sent with the first event, we can wait only once
		req := <-respCh
		assert.True(t, expectedBatch.equals(protoToBatch(req)))

		collectorEvents2 := []workloadmeta.CollectorEvent{
			{
				Type:   workloadmeta.EventTypeSet,
				Source: workloadmeta.SourceAll,
				Entity: pod2,
			},
			{
				Type:   workloadmeta.EventTypeSet,
				Source: workloadmeta.SourceAll,
				Entity: container2,
			},
			{
				Type:   workloadmeta.EventTypeSet,
				Source: workloadmeta.SourceAll,
				Entity: process2,
			},
			// Now we receive the set events of container 3 and pod 3.
			// This should lead to retrying processing the process set event
			{
				Type:   workloadmeta.EventTypeSet,
				Source: workloadmeta.SourceAll,
				Entity: container3,
			},
			{
				Type:   workloadmeta.EventTypeSet,
				Source: workloadmeta.SourceAll,
				Entity: pod3,
			},
		}

		client.store.Notify(collectorEvents2)

		b := batch{
			"nginx-pod-name2": {
				namespace: "nginx-pod-namespace2",
				containerInfo: languagemodels.ContainersLanguages{
					languagemodels.Container{
						Name: "nginx-cont-name2",
						Init: false,
					}: {"go": {}},
				},
				ownerRef: &workloadmeta.KubernetesPodOwner{
					ID:   "nginx-replicaset-id2",
					Name: "nginx-replicaset-name2",
					Kind: "replicaset",
				},
			},
			"nginx-pod-name1": {
				namespace: "nginx-pod-namespace1",
				containerInfo: languagemodels.ContainersLanguages{
					languagemodels.Container{
						Name: "nginx-cont-name1",
						Init: false,
					}: {"java": {}},
				},
				ownerRef: &workloadmeta.KubernetesPodOwner{
					ID:   "nginx-replicaset-id1",
					Name: "nginx-replicaset-name1",
					Kind: "replicaset",
				},
			},
			"python-pod-name3": {
				namespace: "python-pod-namespace3",
				containerInfo: languagemodels.ContainersLanguages{
					languagemodels.Container{
						Name: "python-cont-name3",
						Init: false,
					}: {"python": {}},
				},
				ownerRef: &workloadmeta.KubernetesPodOwner{
					ID:   "python-replicaset-id3",
					Name: "python-replicaset-name3",
					Kind: "replicaset",
				},
			},
		}

		// the periodic flush mechanism should send the entire data every 100ms.
		// A plain select (not Eventually) so that a failed wait reports a clean
		// timeout: an Eventually condition blocked on respCh would be abandoned
		// mid-receive and keep the bubble from ever finishing.
		waitForBatch := func() {
			deadline := time.Now().Add(10 * time.Second)
			for {
				select {
				case req := <-respCh:
					if a := protoToBatch(req); a.equals(b) {
						return
					}
				case <-time.After(time.Until(deadline)):
					t.Fatal("the periodic flush never sent the expected batch")
				}
			}
		}
		waitForBatch()

		unsetPodEvent := []workloadmeta.CollectorEvent{
			{
				Type:   workloadmeta.EventTypeUnset,
				Source: workloadmeta.SourceAll,
				Entity: pod2,
			},
			{
				Type:   workloadmeta.EventTypeUnset,
				Source: workloadmeta.SourceAll,
				Entity: pod3,
			},
		}

		client.store.Notify(unsetPodEvent)

		// the periodic flush mechanism should send the up to date data after removing the pod
		b = batch{
			"nginx-pod-name1": {
				namespace: "nginx-pod-namespace1",
				containerInfo: languagemodels.ContainersLanguages{
					languagemodels.Container{
						Name: "nginx-cont-name1",
						Init: false,
					}: {"java": {}},
				},
				ownerRef: &workloadmeta.KubernetesPodOwner{
					ID:   "nginx-replicaset-id1",
					Name: "nginx-replicaset-name1",
					Kind: "replicaset",
				},
			},
		}

		waitForBatch()
	})
}

func protoToBatch(protoMessage *pbgo.ParentLanguageAnnotationRequest) batch {
	res := make(batch)

	for _, podDetail := range protoMessage.PodDetails {
		cInfo := make(languagemodels.ContainersLanguages)

		for _, container := range podDetail.ContainerDetails {
			languageSet := make(languagemodels.LanguageSet)
			for _, lang := range container.Languages {
				languageSet.Add(languagemodels.LanguageName(lang.Name))
			}
			cInfo[*languagemodels.NewContainer(container.ContainerName)] = languageSet
		}

		for _, container := range podDetail.InitContainerDetails {
			languageSet := make(languagemodels.LanguageSet)
			for _, lang := range container.Languages {
				languageSet.Add(languagemodels.LanguageName(lang.Name))
			}
			cInfo[*languagemodels.NewContainer(container.ContainerName)] = languageSet
		}

		podInfo := podInfo{
			namespace: podDetail.Namespace,
			ownerRef: &workloadmeta.KubernetesPodOwner{
				Kind: podDetail.Ownerref.Kind,
				ID:   podDetail.Ownerref.Id,
				Name: podDetail.Ownerref.Name,
			},
			containerInfo: cInfo,
		}

		res[podDetail.Name] = &podInfo
	}

	return res
}

func (b batch) equals(other batch) bool {
	if len(b) != len(other) {
		return false
	}
	for podName, podInfo := range b {
		otherPodInfo, ok := other[podName]
		if !ok {
			return false
		}
		if !podInfo.equals(otherPodInfo) {
			return false
		}
	}
	return true
}

func (p *podInfo) equals(other *podInfo) bool {
	if p == other {
		return true
	}
	if p == nil || other == nil {
		return false
	}
	if p.namespace != other.namespace || !(*p.ownerRef == *other.ownerRef) || !reflect.DeepEqual(p.containerInfo, other.containerInfo) {
		return false
	}
	return true
}

// newTestClientWithTelemetry builds a test client and returns the telemetry mock
// so tests can inspect the registered Prometheus series.
func newTestClientWithTelemetry(t *testing.T) (*languageDetectionClientImpl, telemetry.Mock) {
	cfg := config.NewMockWithOverrides(t, map[string]interface{}{
		"language_detection.reporting.enabled": "true",
		"language_detection.enabled":           "true",
		"cluster_agent.enabled":                "true",
	})
	tel := fxutil.Test[telemetry.Mock](t, mocktelemetry.Module())
	wm := fxutil.Test[workloadmeta.Component](t, workloadmetafxmock.MockModule(workloadmeta.NewParams()),
		fx.Provide(func() config.Component { return cfg }),
		fx.Provide(func() log.Component { return logmock.New(t) }),
	)

	reqs := Requires{
		Lifecycle:    compdef.NewTestLifecycle(t),
		Config:       cfg,
		Log:          logmock.New(t),
		Telemetry:    tel,
		Workloadmeta: wm,
	}

	provides, _ := NewComponent(reqs)
	comp, _ := provides.Comp.Get()
	return comp.(*languageDetectionClientImpl), tel
}

// countProcessedEventsSeries returns the number of processed_events series tagged with the given pod.
func countProcessedEventsSeries(t *testing.T, tel telemetry.Mock, podName string) int {
	families, err := tel.GetRegistry().Gather()
	require.NoError(t, err)

	count := 0
	for _, mf := range families {
		if !strings.Contains(mf.GetName(), "processed_events") {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "scanned_pod" && lp.GetValue() == podName {
					count++
				}
			}
		}
	}
	return count
}

// TestProcessedEventsCleanedUpOnPodUnset verifies that the per-pod processed_events
// series are evicted when the pod is deleted, preventing unbounded cardinality growth.
func TestProcessedEventsCleanedUpOnPodUnset(t *testing.T) {
	client, tel := newTestClientWithTelemetry(t)

	container := &workloadmeta.Container{
		EntityID:   workloadmeta.EntityID{ID: "nginx-cont-id", Kind: workloadmeta.KindContainer},
		EntityMeta: workloadmeta.EntityMeta{Name: "nginx-cont-name"},
		Owner:      &workloadmeta.EntityID{ID: "nginx-pod-id", Kind: workloadmeta.KindKubernetesPod},
	}

	pod := &workloadmeta.KubernetesPod{
		EntityID:   workloadmeta.EntityID{ID: "nginx-pod-id", Kind: workloadmeta.KindKubernetesPod},
		EntityMeta: workloadmeta.EntityMeta{Name: "nginx-pod-name", Namespace: "nginx-pod-namespace"},
		Containers: []workloadmeta.OrchestratorContainer{{ID: container.ID, Name: container.Name}},
		Owners:     []workloadmeta.KubernetesPodOwner{{ID: "rs-id", Name: "rs-name", Kind: "replicaset"}},
	}

	process := &workloadmeta.Process{
		EntityID:    workloadmeta.EntityID{Kind: workloadmeta.KindProcess, ID: "123"},
		Language:    &languagemodels.Language{Name: "java"},
		ContainerID: container.ID,
	}

	client.store.Notify([]workloadmeta.CollectorEvent{
		{Type: workloadmeta.EventTypeSet, Source: workloadmeta.SourceAll, Entity: pod},
		{Type: workloadmeta.EventTypeSet, Source: workloadmeta.SourceAll, Entity: container},
	})

	// Process the event: a processed_events series is created for the pod.
	client.handleEvent(workloadmeta.EventBundle{
		Events: []workloadmeta.Event{{Entity: process, Type: workloadmeta.EventTypeSet}},
		Ch:     make(chan struct{}),
	})
	require.Equal(t, 1, countProcessedEventsSeries(t, tel, pod.Name))

	// Unset the pod: the series must be evicted.
	client.handleEvent(workloadmeta.EventBundle{
		Events: []workloadmeta.Event{{Entity: pod, Type: workloadmeta.EventTypeUnset}},
		Ch:     make(chan struct{}),
	})
	assert.Equal(t, 0, countProcessedEventsSeries(t, tel, pod.Name))
}
