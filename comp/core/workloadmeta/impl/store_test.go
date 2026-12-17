// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package workloadmetaimpl

import (
	"context"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/DataDog/datadog-agent/comp/core/config"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util"
	wmdef "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	"github.com/DataDog/datadog-agent/pkg/errors"
	"github.com/DataDog/datadog-agent/pkg/languagedetection/languagemodels"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
	"github.com/DataDog/datadog-agent/pkg/util/retry"
)

const (
	dummySubscriber = "subscriber"
	fooSource       = "foo"
	barSource       = "bar"
)

func newWorkloadmetaObject(t *testing.T) *workloadmeta {
	deps := Dependencies{
		Lc:     compdef.NewTestLifecycle(t),
		Log:    logmock.New(t),
		Config: config.NewMock(t),
		Params: wmdef.NewParams(),
	}

	return NewComponent(deps).Comp.(*workloadmeta)
}

func TestHandleEvents(t *testing.T) {
	s := newWorkloadmetaObject(t)

	container := &wmdef.Container{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindContainer,
			ID:   "deadbeef",
		},
	}

	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeSet,
			Source: fooSource,
			Entity: container,
		},
	})

	gotContainer, err := s.GetContainer(container.ID)
	if err != nil {
		t.Errorf("expected to find container %q, not found", container.ID)
	}

	if !reflect.DeepEqual(container, gotContainer) {
		t.Errorf("expected container %q to match the one in the store", container.ID)
	}

	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeUnset,
			Source: fooSource,
			Entity: container,
		},
	})

	_, err = s.GetContainer(container.ID)
	if err == nil || !errors.IsNotFound(err) {
		t.Errorf("expected container %q to be absent. found or had errors. err: %q", container.ID, err)
	}
}

func TestSubscribe(t *testing.T) {
	fooContainer := &wmdef.Container{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindContainer,
			ID:   "foo",
		},
		EntityMeta: wmdef.EntityMeta{
			Name: "foo-name-might-be-overridden",
		},
		Hostname: "foo",
	}

	fooContainerToMerge := &wmdef.Container{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindContainer,
			ID:   "foo",
		},
		EntityMeta: wmdef.EntityMeta{
			Name: "foo-name-override",
		},
		PID: 1001001,
	}

	fooContainerMerged := &wmdef.Container{
		EntityID: fooContainer.EntityID,
		EntityMeta: wmdef.EntityMeta{
			Name: fooContainerToMerge.Name,
		},
		Hostname: fooContainer.Hostname,
		PID:      fooContainerToMerge.PID,
	}

	barContainer := &wmdef.Container{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindContainer,
			ID:   "bar",
		},
	}

	bazContainer := &wmdef.Container{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindContainer,
			ID:   "baz",
		},
	}

	testNodeMetadata := wmdef.KubernetesNode{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindKubernetesNode,
			ID:   "test-node",
		},
		EntityMeta: wmdef.EntityMeta{
			Name: "test-node",
			Labels: map[string]string{
				"test-label": "test-value",
			},
			Annotations: map[string]string{
				"test-annotation": "test-value",
			},
		},
	}

	tests := []struct {
		name       string
		preEvents  []wmdef.CollectorEvent
		postEvents [][]wmdef.CollectorEvent
		filter     *wmdef.Filter
		expected   []wmdef.EventBundle
	}{
		{
			// will receive events for entities that are currently
			// in the store. entities that were deleted before the
			// subscription should not generate events.
			name: "receive events for entities in the store pre-subscription",
			preEvents: []wmdef.CollectorEvent{
				{
					Type:   wmdef.EventTypeSet,
					Source: fooSource,
					Entity: fooContainer,
				},
				{
					Type:   wmdef.EventTypeSet,
					Source: fooSource,
					Entity: barContainer,
				},
				{
					Type:   wmdef.EventTypeUnset,
					Source: fooSource,
					Entity: barContainer,
				},
			},
			expected: []wmdef.EventBundle{
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     fooContainer,
							IsComplete: true,
						},
					},
				},
			},
		},
		{
			// if the filter has type "wmdef.EventTypeUnset", it does not receive
			// events for entities that are currently in the store.
			name:   "do not receive events for entities in the store pre-subscription if filter type is EventTypeUnset",
			filter: wmdef.NewFilterBuilder().SetSource(fooSource).SetEventType(wmdef.EventTypeUnset).Build(),
			preEvents: []wmdef.CollectorEvent{
				{
					Type:   wmdef.EventTypeSet,
					Source: fooSource,
					Entity: fooContainer,
				},
			},
			expected: []wmdef.EventBundle{
				{},
			},
		},
		{
			// will receive events for entities that are currently
			// in the store, and match a filter by source. entities
			// that don't match the filter at all should not
			// generate an event.
			name:   "receive events for entities in the store pre-subscription with filter",
			filter: wmdef.NewFilterBuilder().SetSource(fooSource).Build(),
			preEvents: []wmdef.CollectorEvent{
				// set container with two sources, delete one source
				{
					Type:   wmdef.EventTypeSet,
					Source: fooSource,
					Entity: fooContainer,
				},
				{
					Type:   wmdef.EventTypeSet,
					Source: barSource,
					Entity: fooContainer,
				},
				{
					Type:   wmdef.EventTypeUnset,
					Source: barSource,
					Entity: fooContainer,
				},

				// set container with two sources, keep them
				{
					Type:   wmdef.EventTypeSet,
					Source: fooSource,
					Entity: barContainer,
				},
				{
					Type:   wmdef.EventTypeSet,
					Source: barSource,
					Entity: barContainer,
				},

				// set a container for source that should be
				// filtered out
				{
					Type:   wmdef.EventTypeSet,
					Source: barSource,
					Entity: bazContainer,
				},
			},
			expected: []wmdef.EventBundle{
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     barContainer,
							IsComplete: true,
						},
						{
							Type:       wmdef.EventTypeSet,
							Entity:     fooContainer,
							IsComplete: true,
						},
					},
				},
			},
		},
		{
			// same as previous test, but now after the subscription started
			name: "merges entities from different sources post-subscription",
			postEvents: [][]wmdef.CollectorEvent{
				{
					{
						Type:   wmdef.EventTypeSet,
						Source: fooSource,
						Entity: fooContainer,
					},
				},
				{
					{
						Type:   wmdef.EventTypeSet,
						Source: barSource,
						Entity: fooContainerToMerge,
					},
				},
			},
			expected: []wmdef.EventBundle{
				{},
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     fooContainer,
							IsComplete: true,
						},
					},
				},
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     fooContainerMerged,
							IsComplete: true,
						},
					},
				},
			},
		},
		{
			// an event about an entity generated from two
			// different sources gets merged into a single entity
			// containing data from both events
			name: "merges entities from different sources pre-subscription",
			preEvents: []wmdef.CollectorEvent{
				{
					Type:   wmdef.EventTypeSet,
					Source: fooSource,
					Entity: fooContainer,
				},
				{
					Type:   wmdef.EventTypeSet,
					Source: barSource,
					Entity: fooContainerToMerge,
				},
			},
			expected: []wmdef.EventBundle{
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     fooContainerMerged,
							IsComplete: true,
						},
					},
				},
			},
		},
		{
			name: "sets and unsets an entity",
			postEvents: [][]wmdef.CollectorEvent{
				{
					{
						Type:   wmdef.EventTypeSet,
						Source: fooSource,
						Entity: fooContainer,
					},
				},
				{
					{
						Type:   wmdef.EventTypeUnset,
						Source: fooSource,
						Entity: fooContainer,
					},
				},
			},
			expected: []wmdef.EventBundle{
				{},
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     fooContainer,
							IsComplete: true,
						},
					},
				},
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeUnset,
							Entity:     fooContainer,
							IsComplete: true,
						},
					},
				},
			},
		},
		{
			// setting an entity from two different sources, but
			// unsetting from only one (that matches the filter)
			// correctly generates an unset event
			name:   "sets and unsets an entity with source filters",
			filter: wmdef.NewFilterBuilder().SetSource(fooSource).Build(),
			postEvents: [][]wmdef.CollectorEvent{
				{
					{
						Type:   wmdef.EventTypeSet,
						Source: fooSource,
						Entity: fooContainer,
					},
				},
				{
					{
						Type:   wmdef.EventTypeSet,
						Source: barSource,
						Entity: fooContainer,
					},
				},
				{
					{
						Type:   wmdef.EventTypeUnset,
						Source: fooSource,
						Entity: fooContainer,
					},
				},
			},
			expected: []wmdef.EventBundle{
				{},
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     fooContainer,
							IsComplete: true,
						},
					},
				},
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeUnset,
							Entity:     fooContainer,
							IsComplete: true,
						},
					},
				},
			},
		},
		{
			// setting an entity from two different sources, and
			// unsetting one of them, correctly generates a three
			// sets and no unsets
			name:   "sets and unsets an entity from different sources",
			filter: nil,
			postEvents: [][]wmdef.CollectorEvent{
				{
					{
						Type:   wmdef.EventTypeSet,
						Source: fooSource,
						Entity: fooContainer,
					},
				},
				{
					{
						Type:   wmdef.EventTypeSet,
						Source: barSource,
						Entity: fooContainer,
					},
				},
				{
					{
						Type:   wmdef.EventTypeUnset,
						Source: fooSource,
						Entity: fooContainer,
					},
				},
			},
			expected: []wmdef.EventBundle{
				{},
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     fooContainer,
							IsComplete: true,
						},
					},
				},
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     fooContainer,
							IsComplete: true,
						},
					},
				},
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     fooContainer,
							IsComplete: true,
						},
					},
				},
			},
		},
		{
			// unsetting an unknown entity should generate no events
			name:   "unsets unknown entity",
			filter: nil,
			postEvents: [][]wmdef.CollectorEvent{
				{
					{
						Type:   wmdef.EventTypeUnset,
						Source: fooSource,
						Entity: fooContainer,
					},
				},
			},
			expected: []wmdef.EventBundle{
				{},
			},
		},
		{
			// unsetting an entity with a non-empty state (as in,
			// emitting data in other fields instead of just a
			// wrapped EntityID) merges that with the last known
			// state of the entity before deletion.
			name:   "unsetting entity merges last known state",
			filter: nil,
			postEvents: [][]wmdef.CollectorEvent{
				{
					{
						Type:   wmdef.EventTypeSet,
						Source: fooSource,
						Entity: fooContainer,
					},
					{
						Type:   wmdef.EventTypeUnset,
						Source: fooSource,
						Entity: fooContainerToMerge,
					},
				},
			},
			expected: []wmdef.EventBundle{
				{},
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     fooContainer,
							IsComplete: true,
						},
						{
							Type: wmdef.EventTypeUnset,
							Entity: &wmdef.Container{
								EntityID: fooContainer.EntityID,
								EntityMeta: wmdef.EntityMeta{
									Name: fooContainer.Name,
								},
								Hostname: fooContainer.Hostname,
								PID:      fooContainerToMerge.PID,
							},
							IsComplete: true,
						},
					},
				},
			},
		},
		{
			name:   "filters by event type",
			filter: wmdef.NewFilterBuilder().SetEventType(wmdef.EventTypeUnset).Build(),
			postEvents: [][]wmdef.CollectorEvent{
				{
					{
						Type:   wmdef.EventTypeSet,
						Source: fooSource,
						Entity: fooContainer,
					},
				},
				{
					{
						Type:   wmdef.EventTypeUnset,
						Source: fooSource,
						Entity: fooContainer,
					},
				},
			},
			expected: []wmdef.EventBundle{
				{},
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeUnset,
							Entity:     fooContainer,
							IsComplete: true,
						},
					},
				},
			},
		},
		{
			name:      "sets unchanged entity twice",
			preEvents: []wmdef.CollectorEvent{},
			postEvents: [][]wmdef.CollectorEvent{
				{
					{
						Type:   wmdef.EventTypeSet,
						Source: fooSource,
						Entity: fooContainer,
					},
					{
						Type:   wmdef.EventTypeSet,
						Source: fooSource,
						// DeepCopy to ensure we're not
						// just comparing pointers, as
						// collectors return a freshly
						// built object every time
						Entity: fooContainer.DeepCopy(),
					},
				},
			},
			filter: nil,
			expected: []wmdef.EventBundle{
				{},
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     fooContainer,
							IsComplete: true,
						},
					},
				},
			},
		},
		{
			name: "set and unset with a filter that matches entities",
			// The purpose of this test is to check that a filter that matches
			// entities using an attribute that is not present in the unset
			// event still works.
			// We need to support this case because some collectors do not send
			// the whole entity in "unset" events and only send an ID instead.
			preEvents: []wmdef.CollectorEvent{},
			postEvents: [][]wmdef.CollectorEvent{
				{
					{
						Type:   wmdef.EventTypeSet,
						Source: fooSource,
						Entity: &testNodeMetadata,
					},
					{
						Type:   wmdef.EventTypeUnset,
						Source: fooSource,
						// Notice that this unset event does not contain the
						// full entity.
						Entity: &wmdef.KubernetesNode{
							EntityID: wmdef.EntityID{
								Kind: wmdef.KindKubernetesNode,
								ID:   testNodeMetadata.ID,
							},
						},
					},
				},
			},
			filter: wmdef.NewFilterBuilder().AddKind(wmdef.KindKubernetesNode).Build(),
			expected: []wmdef.EventBundle{
				{},
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     &testNodeMetadata,
							IsComplete: true,
						},
						{
							Type:       wmdef.EventTypeUnset,
							Entity:     &testNodeMetadata,
							IsComplete: true,
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newWorkloadmetaObject(t)

			s.handleEvents(tt.preEvents)

			ch := s.Subscribe(dummySubscriber, wmdef.NormalPriority, tt.filter)
			doneCh := make(chan struct{})

			actual := []wmdef.EventBundle{}
			go func() {
				for bundle := range ch {
					bundle.Acknowledge()

					// nil the bundle's Ch so we can
					// deep-equal just the events later
					bundle.Ch = nil

					// the Store must timestamp bundles when sending them
					assert.False(t, bundle.EnqueuedAt.IsZero())
					bundle.EnqueuedAt = time.Time{}

					actual = append(actual, bundle)
				}

				close(doneCh)
			}()

			for _, events := range tt.postEvents {
				s.handleEvents(events)
			}

			s.Unsubscribe(ch)

			<-doneCh
			assert.Equal(t, tt.expected, actual)
		})
	}
}

func TestGetKubernetesDeployment(t *testing.T) {
	s := newWorkloadmetaObject(t)

	deployment := &wmdef.KubernetesDeployment{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindKubernetesDeployment,
			ID:   "datadog-cluster-agent",
		},
	}

	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeSet,
			Source: fooSource,
			Entity: deployment,
		},
	})

	retrievedDeployment, err := s.GetKubernetesDeployment("datadog-cluster-agent")
	assert.NoError(t, err)

	if !reflect.DeepEqual(deployment, retrievedDeployment) {
		t.Errorf("expected deployment %q to match the one in the store", retrievedDeployment.ID)
	}

	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeUnset,
			Source: fooSource,
			Entity: deployment,
		},
	})

	_, err = s.GetKubernetesDeployment("datadog-cluster-agent")
	assert.True(t, errors.IsNotFound(err))
}

func TestGetProcess(t *testing.T) {
	s := newWorkloadmetaObject(t)

	process := &wmdef.Process{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindProcess,
			ID:   "123",
		},
	}

	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeSet,
			Source: fooSource,
			Entity: process,
		},
	})

	gotProcess, err := s.GetProcess(123)
	if err != nil {
		t.Errorf("expected to find process %q, not found", process.ID)
	}

	if !reflect.DeepEqual(process, gotProcess) {
		t.Errorf("expected process %q to match the one in the store", process.ID)
	}

	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeUnset,
			Source: fooSource,
			Entity: process,
		},
	})

	_, err = s.GetProcess(123)
	if err == nil || !errors.IsNotFound(err) {
		t.Errorf("expected process %q to be absent. found or had errors. err: %q", process.ID, err)
	}
}

func TestGetContainerForProcess(t *testing.T) {
	for _, tc := range []struct {
		description       string
		processData       []*wmdef.Process
		containerData     []*wmdef.Container
		pidToQuery        string
		expectedContainer *wmdef.Container
		expectedError     error
	}{
		{
			description: "process with container",
			processData: []*wmdef.Process{
				{
					EntityID: wmdef.EntityID{
						Kind: wmdef.KindProcess,
						ID:   "123",
					},
					Owner: &wmdef.EntityID{
						Kind: wmdef.KindContainer,
						ID:   "container_id1",
					},
				},
				{
					EntityID: wmdef.EntityID{
						Kind: wmdef.KindProcess,
						ID:   "234",
					},
					Owner: &wmdef.EntityID{
						Kind: wmdef.KindContainer,
						ID:   "container_id2",
					},
				},
			},
			containerData: []*wmdef.Container{
				{
					EntityID: wmdef.EntityID{
						Kind: wmdef.KindContainer,
						ID:   "container_id1",
					},
				},
				{
					EntityID: wmdef.EntityID{
						Kind: wmdef.KindContainer,
						ID:   "container_id2",
					},
				},
			},
			pidToQuery: "123",
			expectedContainer: &wmdef.Container{
				EntityID: wmdef.EntityID{
					Kind: wmdef.KindContainer,
					ID:   "container_id1",
				},
			},
		},
		{
			description: "process with no container id",
			processData: []*wmdef.Process{
				{
					EntityID: wmdef.EntityID{
						Kind: wmdef.KindProcess,
						ID:   "123",
					},
				},
			},
			containerData:     []*wmdef.Container{},
			pidToQuery:        "123",
			expectedContainer: nil,
			expectedError:     errors.NewNotFound("123"),
		},
		{
			description: "process and container does not exist",
			processData: []*wmdef.Process{
				{
					EntityID: wmdef.EntityID{
						Kind: wmdef.KindProcess,
						ID:   "123",
					},
					Owner: &wmdef.EntityID{
						Kind: wmdef.KindContainer,
						ID:   "container_id1",
					},
				},
			},
			containerData:     []*wmdef.Container{},
			pidToQuery:        "123",
			expectedContainer: nil,
			expectedError:     errors.NewNotFound("container_id1"),
		},
		{
			description:   "process does not exist",
			processData:   []*wmdef.Process{},
			containerData: []*wmdef.Container{},
			pidToQuery:    "123",
			expectedError: errors.NewNotFound("process"),
		},
	} {
		t.Run(tc.description, func(t *testing.T) {
			s := newWorkloadmetaObject(t)

			// store process data into wlm
			for _, proc := range tc.processData {
				s.handleEvents([]wmdef.CollectorEvent{
					{
						Type:   wmdef.EventTypeSet,
						Source: fooSource,
						Entity: proc,
					},
				})
			}

			// store container data into wlm
			for _, container := range tc.containerData {
				s.handleEvents([]wmdef.CollectorEvent{
					{
						Type:   wmdef.EventTypeSet,
						Source: fooSource,
						Entity: container,
					},
				})
			}

			// Testing
			container, err := s.GetContainerForProcess(tc.pidToQuery)
			if tc.expectedError != nil {
				assert.EqualError(t, err, tc.expectedError.Error())
			} else {
				assert.NoError(t, err)
				assert.Equal(t, *tc.expectedContainer, *container)
			}
		})
	}
}

func TestListContainers(t *testing.T) {
	container := &wmdef.Container{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindContainer,
			ID:   "abc",
		},
	}

	tests := []struct {
		name               string
		preEvents          []wmdef.CollectorEvent
		expectedContainers []*wmdef.Container
	}{
		{
			name: "some containers stored",
			preEvents: []wmdef.CollectorEvent{
				{
					Type:   wmdef.EventTypeSet,
					Source: fooSource,
					Entity: container,
				},
			},
			expectedContainers: []*wmdef.Container{container},
		},
		{
			name:               "no containers stored",
			preEvents:          nil,
			expectedContainers: []*wmdef.Container{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := newWorkloadmetaObject(t)

			s.handleEvents(test.preEvents)

			containers := s.ListContainers()

			assert.Equal(t, test.expectedContainers, containers)
		})
	}
}

func TestListContainersWithFilter(t *testing.T) {
	runningContainer := &wmdef.Container{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindContainer,
			ID:   "1",
		},
		State: wmdef.ContainerState{
			Running: true,
		},
	}

	nonRunningContainer := &wmdef.Container{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindContainer,
			ID:   "2",
		},
		State: wmdef.ContainerState{
			Running: false,
		},
	}

	s := newWorkloadmetaObject(t)

	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeSet,
			Source: fooSource,
			Entity: runningContainer,
		},
		{
			Type:   wmdef.EventTypeSet,
			Source: fooSource,
			Entity: nonRunningContainer,
		},
	})

	runningContainers := s.ListContainersWithFilter(wmdef.GetRunningContainers)

	assert.Equal(t, []*wmdef.Container{runningContainer}, runningContainers)
}

func TestListProcesses(t *testing.T) {
	process := &wmdef.Process{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindProcess,
			ID:   "123",
		},
	}

	tests := []struct {
		name              string
		preEvents         []wmdef.CollectorEvent
		expectedProcesses []*wmdef.Process
	}{
		{
			name: "some processes stored",
			preEvents: []wmdef.CollectorEvent{
				{
					Type:   wmdef.EventTypeSet,
					Source: fooSource,
					Entity: process,
				},
			},
			expectedProcesses: []*wmdef.Process{process},
		},
		{
			name:              "no processes stored",
			preEvents:         nil,
			expectedProcesses: []*wmdef.Process{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := newWorkloadmetaObject(t)

			s.handleEvents(test.preEvents)

			processes := s.ListProcesses()

			assert.Equal(t, test.expectedProcesses, processes)
		})
	}
}

func TestListProcessesWithFilter(t *testing.T) {
	javaProcess := &wmdef.Process{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindProcess,
			ID:   "123",
		},
		Language: &languagemodels.Language{
			Name: languagemodels.Java,
		},
	}

	nodeProcess := &wmdef.Process{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindProcess,
			ID:   "2",
		},
		Language: &languagemodels.Language{
			Name: languagemodels.Node,
		},
	}

	s := newWorkloadmetaObject(t)

	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeSet,
			Source: fooSource,
			Entity: javaProcess,
		},
		{
			Type:   wmdef.EventTypeSet,
			Source: fooSource,
			Entity: nodeProcess,
		},
	})

	retrievedProcesses := s.ListProcessesWithFilter(func(p *wmdef.Process) bool {
		return p.Language.Name == languagemodels.Java
	})

	assert.Equal(t, []*wmdef.Process{javaProcess}, retrievedProcesses)
}

func TestGetKubernetesPodByName(t *testing.T) {
	pod1 := &wmdef.KubernetesPod{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindKubernetesPod,
			ID:   "123",
		},
		EntityMeta: wmdef.EntityMeta{
			Name:      "test-pod",
			Namespace: "test-namespace",
		},
	}
	pod2 := &wmdef.KubernetesPod{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindKubernetesPod,
			ID:   "234",
		},
		EntityMeta: wmdef.EntityMeta{
			Name:      "test-pod-other",
			Namespace: "test-namespace",
		},
	}
	pod3 := &wmdef.KubernetesPod{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindKubernetesPod,
			ID:   "345",
		},
		EntityMeta: wmdef.EntityMeta{
			Name:      "test-pod",
			Namespace: "test-namespace-other",
		},
	}

	type want struct {
		pod *wmdef.KubernetesPod
		err error
	}
	type args struct {
		podName      string
		podNamespace string
	}
	tests := []struct {
		name string
		args args
		want want
	}{
		{
			name: "test-pod/test-namespace returns correct pod",
			args: args{
				podName:      "test-pod",
				podNamespace: "test-namespace",
			},
			want: want{
				pod: pod1,
			},
		},
		{
			name: "test-pod-other/test-namespace returns correct pod",
			args: args{
				podName:      "test-pod-other",
				podNamespace: "test-namespace",
			},
			want: want{
				pod: pod2,
			},
		},
		{
			name: "test-pod/test-namespace-other returns correct pod",
			args: args{
				podName:      "test-pod",
				podNamespace: "test-namespace-other",
			},
			want: want{
				pod: pod3,
			},
		},
		{
			name: "missing pod returns error",
			args: args{
				podName:      "test-pod-other",
				podNamespace: "test-namespace-other",
			},
			want: want{
				err: errors.NewNotFound("test-pod-other"),
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := newWorkloadmetaObject(t)

			for _, pod := range []*wmdef.KubernetesPod{pod1, pod2, pod3} {
				s.handleEvents([]wmdef.CollectorEvent{
					{
						Type:   wmdef.EventTypeSet,
						Source: fooSource,
						Entity: pod,
					},
				})
			}

			pod, err := s.GetKubernetesPodByName(test.args.podName, test.args.podNamespace)

			assert.Equal(t, test.want.pod, pod)
			if test.want.err != nil {
				assert.Error(t, err, test.want.err.Error())
			}
		})
	}
}

func TestListKubernetesPods(t *testing.T) {
	pod1 := &wmdef.KubernetesPod{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindKubernetesPod,
			ID:   "123",
		},
	}
	pod2 := &wmdef.KubernetesPod{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindKubernetesPod,
			ID:   "456",
		},
	}

	tests := []struct {
		name      string
		preEvents []wmdef.CollectorEvent
		expected  []*wmdef.KubernetesPod
	}{
		{
			name: "some pods stored",
			preEvents: []wmdef.CollectorEvent{
				{
					Type:   wmdef.EventTypeSet,
					Source: fooSource,
					Entity: pod1,
				},
				{
					Type:   wmdef.EventTypeSet,
					Source: fooSource,
					Entity: pod2,
				},
			},
			expected: []*wmdef.KubernetesPod{pod1, pod2},
		},
		{
			name:      "no pods stored",
			preEvents: nil,
			expected:  []*wmdef.KubernetesPod{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			wmeta := newWorkloadmetaObject(t)
			wmeta.handleEvents(test.preEvents)

			assert.ElementsMatch(t, test.expected, wmeta.ListKubernetesPods())
		})
	}
}

// TestKubernetesPodMergeOrder confirms that when the same pod is
// reported by both kubelet (node_orchestrator) and kubemetadata (cluster_orchestrator),
// the fresher data from the kubemetadata collector should win.
func TestKubernetesPodMergeOrder(t *testing.T) {
	podID := "pod-uid-123"
	podNamespace := "default"
	podName := "my-pod"

	freshNamespaceLabels := map[string]string{
		"key": "fresh",
	}
	staleNamespaceLabels := map[string]string{
		"key": "stale",
	}

	fromKubemetadata := &wmdef.KubernetesPod{
		EntityID:        wmdef.EntityID{Kind: wmdef.KindKubernetesPod, ID: podID},
		EntityMeta:      wmdef.EntityMeta{Name: podName, Namespace: podNamespace},
		NamespaceLabels: freshNamespaceLabels,
	}
	fromKubelet := &wmdef.KubernetesPod{
		EntityID:        wmdef.EntityID{Kind: wmdef.KindKubernetesPod, ID: podID},
		EntityMeta:      wmdef.EntityMeta{Name: podName, Namespace: podNamespace},
		NamespaceLabels: staleNamespaceLabels,
	}

	s := newWorkloadmetaObject(t)
	// Simulate the kubelet collector reporting the pod with stale namespace labels first
	s.handleEvents([]wmdef.CollectorEvent{
		{Type: wmdef.EventTypeSet, Source: wmdef.SourceNodeOrchestrator, Entity: fromKubelet},
	})
	// Followed by the kubemetadata collector with fresh labels afterwards
	s.handleEvents([]wmdef.CollectorEvent{
		{Type: wmdef.EventTypeSet, Source: wmdef.SourceClusterOrchestrator, Entity: fromKubemetadata},
	})

	got, err := s.GetKubernetesPodByName(podName, podNamespace)
	assert.NoError(t, err)
	assert.Equal(t, freshNamespaceLabels, got.NamespaceLabels,
		"with alphabetical merge order, cluster_orchestrator (kubemetadata) should win")
}

func TestGetKubeletMetrics(t *testing.T) {
	testKubeletMetrics := &wmdef.KubeletMetrics{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindKubeletMetrics,
			ID:   wmdef.KubeletMetricsID,
		},
		ExpiredPodCount: 10,
	}

	tests := []struct {
		name       string
		preEvents  []wmdef.CollectorEvent
		expected   *wmdef.KubeletMetrics
		expectsErr bool
	}{
		{
			name: "kubelet metrics stored",
			preEvents: []wmdef.CollectorEvent{
				{
					Type:   wmdef.EventTypeSet,
					Source: fooSource,
					Entity: testKubeletMetrics,
				},
			},
			expected:   testKubeletMetrics,
			expectsErr: false,
		},
		{
			name:       "no kubelet metrics stored",
			preEvents:  nil,
			expectsErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			wmeta := newWorkloadmetaObject(t)
			wmeta.handleEvents(test.preEvents)

			kubeletMetrics, err := wmeta.GetKubeletMetrics()
			if test.expectsErr {
				assert.Error(t, err, errors.NewNotFound(string(wmdef.KindKubeletMetrics)).Error())
			} else {
				assert.NoError(t, err)
				assert.Equal(t, test.expected, kubeletMetrics)
			}
		})
	}
}

func TestListImages(t *testing.T) {
	image := &wmdef.ContainerImageMetadata{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindContainerImageMetadata,
			ID:   "abc",
		},
	}

	tests := []struct {
		name           string
		preEvents      []wmdef.CollectorEvent
		expectedImages []*wmdef.ContainerImageMetadata
	}{
		{
			name: "some images stored",
			preEvents: []wmdef.CollectorEvent{
				{
					Type:   wmdef.EventTypeSet,
					Source: fooSource,
					Entity: image,
				},
			},
			expectedImages: []*wmdef.ContainerImageMetadata{image},
		},
		{
			name:           "no containers stored",
			preEvents:      nil,
			expectedImages: []*wmdef.ContainerImageMetadata{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := newWorkloadmetaObject(t)

			s.handleEvents(test.preEvents)

			assert.ElementsMatch(t, test.expectedImages, s.ListImages())
		})
	}
}

func TestGetImage(t *testing.T) {
	image := &wmdef.ContainerImageMetadata{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindContainerImageMetadata,
			ID:   "abc",
		},
	}

	tests := []struct {
		name          string
		imageID       string
		preEvents     []wmdef.CollectorEvent
		expectedImage *wmdef.ContainerImageMetadata
		expectsError  bool
	}{
		{
			name:    "image exists",
			imageID: image.ID,
			preEvents: []wmdef.CollectorEvent{
				{
					Type:   wmdef.EventTypeSet,
					Source: fooSource,
					Entity: image,
				},
			},
			expectedImage: image,
		},
		{
			name:         "image does not exist",
			imageID:      "non_existing_ID",
			preEvents:    nil,
			expectsError: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := newWorkloadmetaObject(t)
			s.handleEvents(test.preEvents)

			actualImage, err := s.GetImage(test.imageID)

			if test.expectsError {
				assert.Error(t, err, errors.NewNotFound(string(wmdef.KindContainerImageMetadata)).Error())
			} else {
				assert.NoError(t, err)
				assert.Equal(t, test.expectedImage, actualImage)
			}
		})
	}
}

func TestListECSTasks(t *testing.T) {
	task1 := &wmdef.ECSTask{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindECSTask,
			ID:   "task-id-1",
		},
		VPCID: "123",
	}
	task2 := &wmdef.ECSTask{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindECSTask,
			ID:   "task-id-1",
		},
	}
	task3 := &wmdef.ECSTask{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindECSTask,
			ID:   "task-id-2",
		},
	}

	tests := []struct {
		name          string
		preEvents     []wmdef.CollectorEvent
		expectedTasks []*wmdef.ECSTask
	}{
		{
			name: "some tasks stored",
			preEvents: []wmdef.CollectorEvent{
				{
					Type:   wmdef.EventTypeSet,
					Source: fooSource,
					Entity: task1,
				},
				{
					Type:   wmdef.EventTypeSet,
					Source: fooSource,
					Entity: task2,
				},
				{
					Type:   wmdef.EventTypeSet,
					Source: fooSource,
					Entity: task3,
				},
			},
			// task2 replaces task1
			expectedTasks: []*wmdef.ECSTask{task2, task3},
		},
		{
			name:          "no task stored",
			preEvents:     nil,
			expectedTasks: []*wmdef.ECSTask{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := newWorkloadmetaObject(t)

			s.handleEvents(test.preEvents)

			tasks := s.ListECSTasks()

			assert.ElementsMatch(t, test.expectedTasks, tasks)
		})
	}
}

func TestResetProcesses(t *testing.T) {
	process := func(id string, nsPid int32) *wmdef.Process {
		return &wmdef.Process{
			EntityID: wmdef.EntityID{
				Kind: wmdef.KindProcess,
				ID:   id,
			},
			NsPid: nsPid,
		}
	}

	tests := []struct {
		name         string
		preEvents    []wmdef.CollectorEvent
		newProcesses []*wmdef.Process
		// events received by a subscriber after its initial snapshot
		expectedEvents []wmdef.Event
	}{
		{
			name:      "initially empty",
			preEvents: []wmdef.CollectorEvent{},
			newProcesses: []*wmdef.Process{
				{
					EntityID: wmdef.EntityID{
						Kind: wmdef.KindProcess,
						ID:   "123",
					},
				},
			},
			expectedEvents: []wmdef.Event{
				{Type: wmdef.EventTypeSet, Entity: process("123", 0), IsComplete: true},
			},
		},
		{
			name: "old process to be removed",
			preEvents: []wmdef.CollectorEvent{
				{
					Type:   wmdef.EventTypeSet,
					Source: wmdef.SourceRemoteProcessCollector,
					Entity: &wmdef.Process{
						EntityID: wmdef.EntityID{
							Kind: wmdef.KindProcess,
							ID:   "123",
						},
					},
				},
			},
			newProcesses: []*wmdef.Process{
				{
					EntityID: wmdef.EntityID{
						Kind: wmdef.KindProcess,
						ID:   "345",
					},
				},
			},
			expectedEvents: []wmdef.Event{
				{Type: wmdef.EventTypeUnset, Entity: process("123", 0), IsComplete: true},
				{Type: wmdef.EventTypeSet, Entity: process("345", 0), IsComplete: true},
			},
		},
		{
			name: "old process to be updated",
			preEvents: []wmdef.CollectorEvent{
				{
					Type:   wmdef.EventTypeSet,
					Source: wmdef.SourceRemoteProcessCollector,
					Entity: &wmdef.Process{
						EntityID: wmdef.EntityID{
							Kind: wmdef.KindProcess,
							ID:   "123",
						},
					},
				},
			},
			newProcesses: []*wmdef.Process{
				{
					EntityID: wmdef.EntityID{
						Kind: wmdef.KindProcess,
						ID:   "123",
					},
					NsPid: 345,
				},
				{
					EntityID: wmdef.EntityID{
						Kind: wmdef.KindProcess,
						ID:   "12",
					},
				},
			},
			expectedEvents: []wmdef.Event{
				{Type: wmdef.EventTypeSet, Entity: process("123", 345), IsComplete: true},
				{Type: wmdef.EventTypeSet, Entity: process("12", 0), IsComplete: true},
			},
		},
		{
			// A resync decodes new entities, so unchanged processes are equal
			// but not the same pointers as the stored ones.
			name: "old process unchanged",
			preEvents: []wmdef.CollectorEvent{
				{
					Type:   wmdef.EventTypeSet,
					Source: wmdef.SourceRemoteProcessCollector,
					Entity: process("123", 345),
				},
			},
			newProcesses:   []*wmdef.Process{process("123", 345)},
			expectedEvents: nil,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := newWorkloadmetaObject(t)
			s.handleEvents(test.preEvents)

			ch := s.Subscribe(dummySubscriber, wmdef.NormalPriority, nil)
			(<-ch).Acknowledge() // Skip the initial snapshot
			doneCh := make(chan struct{})

			var actualEvents []wmdef.Event
			go func() {
				for bundle := range ch {
					bundle.Acknowledge()
					actualEvents = append(actualEvents, bundle.Events...)
				}

				close(doneCh)
			}()

			entities := make([]wmdef.Entity, len(test.newProcesses))
			for i := range test.newProcesses {
				entities[i] = test.newProcesses[i]
			}
			s.ResetProcesses(entities, wmdef.SourceRemoteProcessCollector)
			// Force handling of events generated by the reset
			if len(s.eventCh) > 0 {
				s.handleEvents(<-s.eventCh)
			}

			s.Unsubscribe(ch)

			<-doneCh

			assert.Equal(t, test.expectedEvents, actualEvents)
			processes := s.ListProcesses()
			assert.ElementsMatch(t, processes, test.newProcesses)
		})
	}
}

func TestResetWithFullEventQueue(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reset func(*workloadmeta, []wmdef.Entity, wmdef.Source)
	}{
		{name: "Reset", reset: (*workloadmeta).Reset},
		{name: "ResetProcesses", reset: (*workloadmeta).ResetProcesses},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newWorkloadmetaObject(t)
			synctest.Test(t, func(t *testing.T) {
				s.eventCh = make(chan []wmdef.CollectorEvent, 1)
				s.handleEvents([]wmdef.CollectorEvent{{Type: wmdef.EventTypeSet, Source: fooSource, Entity: &wmdef.Process{EntityID: wmdef.EntityID{Kind: wmdef.KindProcess, ID: "123"}}}})
				s.eventCh <- nil // Fill the queue so the reset blocks in Notify

				go tc.reset(s, nil, fooSource)
				synctest.Wait()

				// handleEvents needs the write lock to drain the queue.
				if !s.storeMut.TryLock() {
					<-s.eventCh // Free the blocked reset before failing the test
					t.Fatal("reset holds the store lock while waiting for the event queue to drain")
				}
				s.storeMut.Unlock()
				s.handleEvents(<-s.eventCh)
				s.handleEvents(<-s.eventCh)
				assert.Empty(t, s.ListProcesses())
			})
		})
	}
}

func TestGetKubernetesMetadata(t *testing.T) {
	s := newWorkloadmetaObject(t)

	kubemetadata := &wmdef.KubernetesMetadata{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindKubernetesMetadata,
			ID:   "deployments/default/app",
		},
	}

	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeSet,
			Source: fooSource,
			Entity: kubemetadata,
		},
	})

	retrievedMetadata, err := s.GetKubernetesMetadata("deployments/default/app")
	assert.NoError(t, err)

	if !reflect.DeepEqual(kubemetadata, retrievedMetadata) {
		t.Errorf("expected metadata %q to match the one in the store", retrievedMetadata.ID)
	}

	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeUnset,
			Source: fooSource,
			Entity: kubemetadata,
		},
	})

	_, err = s.GetKubernetesMetadata("deployments/default/app")
	assert.True(t, errors.IsNotFound(err))
}

func TestGetKubernetesNodeByName(t *testing.T) {
	node1Metadata := &wmdef.KubernetesMetadata{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindKubernetesMetadata,
			ID:   string(util.GenerateKubeMetadataEntityID("", "nodes", "", "node1")),
		},
		EntityMeta: wmdef.EntityMeta{
			Name:        "node1",
			Annotations: map[string]string{"a1": "v1"},
			Labels:      map[string]string{"l1": "v2"},
		},
		GVR: &schema.GroupVersionResource{
			Version:  "v1",
			Resource: "nodes",
		},
	}

	node2Metadata := &wmdef.KubernetesMetadata{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindKubernetesMetadata,
			ID:   string(util.GenerateKubeMetadataEntityID("", "nodes", "", "node2")),
		},
		EntityMeta: wmdef.EntityMeta{
			Name:        "node2",
			Annotations: map[string]string{"a1": "v1"},
			Labels:      map[string]string{"l1": "v2"},
		},
		GVR: &schema.GroupVersionResource{
			Version:  "v1",
			Resource: "nodes",
		},
	}

	nonNodeMetadata := &wmdef.KubernetesMetadata{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindKubernetesMetadata,
			ID:   "deployments/default/app",
		},
		EntityMeta: wmdef.EntityMeta{
			Name:        "node3",
			Namespace:   "default",
			Annotations: map[string]string{"a1": "v1"},
			Labels:      map[string]string{"l1": "v2"},
		},
		GVR: &schema.GroupVersionResource{
			Group:    "apps",
			Version:  "v1",
			Resource: "deployments",
		},
	}
	node3Metadata := &wmdef.KubernetesMetadata{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindKubernetesMetadata,
			ID:   string(util.GenerateKubeMetadataEntityID("", "nodes", "", "node3")),
		},
		EntityMeta: wmdef.EntityMeta{
			Name:        "node3",
			Annotations: map[string]string{"a1": "v1"},
			Labels:      map[string]string{"l1": "v2"},
		},
		GVR: &schema.GroupVersionResource{
			Version:  "v1",
			Resource: "nodes",
		},
	}

	type want struct {
		nodeMetadata *wmdef.KubernetesMetadata
		err          error
	}
	type args struct {
		nodeName string
	}
	tests := []struct {
		name string
		args args
		want want
	}{
		{
			name: "test-node returns correct node",
			args: args{
				nodeName: "node1",
			},
			want: want{
				nodeMetadata: node1Metadata,
			},
		},
		{
			name: "test-node/other-node returns correct node",
			args: args{
				nodeName: "node2",
			},
			want: want{
				nodeMetadata: node2Metadata,
			},
		},
		{
			name: "test-node/ignores non-node metadata with same name",
			args: args{
				nodeName: "node3",
			},
			want: want{
				nodeMetadata: node3Metadata,
			},
		},
		{
			name: "test-node/missing node returns error",
			args: args{
				nodeName: "node4",
			},
			want: want{
				err: errors.NewNotFound("test-node/node4"),
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := newWorkloadmetaObject(t)

			for _, nodeish := range []*wmdef.KubernetesMetadata{node1Metadata, node2Metadata, nonNodeMetadata, node3Metadata} {
				s.handleEvents([]wmdef.CollectorEvent{
					{
						Type:   wmdef.EventTypeSet,
						Source: fooSource,
						Entity: nodeish,
					},
				})
			}

			nodeEntityID := util.GenerateKubeMetadataEntityID("", "nodes", "", test.args.nodeName)
			nodeMetadata, err := s.GetKubernetesMetadata(nodeEntityID)

			assert.Equal(t, test.want.nodeMetadata, nodeMetadata)
			if test.want.err != nil {
				assert.Error(t, err, test.want.err.Error())
			}
		})
	}
}

func TestListKubernetesMetadata(t *testing.T) {
	wmeta := newWorkloadmetaObject(t)

	deploymentMetadata := wmdef.KubernetesMetadata{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindKubernetesMetadata,
			ID:   "deployments/default/app",
		},
		EntityMeta: wmdef.EntityMeta{
			Name:        "app",
			Namespace:   "default",
			Annotations: map[string]string{"a1": "v1"},
			Labels:      map[string]string{"l1": "v2"},
		},
		GVR: &schema.GroupVersionResource{
			Group:    "apps",
			Version:  "v1",
			Resource: "deployments",
		},
	}

	nodeEntity := wmdef.KubernetesNode{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindKubernetesNode,
			ID:   "node1",
		},
		EntityMeta: wmdef.EntityMeta{
			Name:        "node1",
			Annotations: map[string]string{"a1": "v1"},
			Labels:      map[string]string{"l1": "v2"},
		},
	}

	wmeta.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeSet,
			Source: fooSource,
			Entity: &nodeEntity,
		},
		{
			Type:   wmdef.EventTypeSet,
			Source: fooSource,
			Entity: &deploymentMetadata,
		},
	})

	assert.ElementsMatch(t, []*wmdef.KubernetesNode{&nodeEntity}, wmeta.ListKubernetesNodes())
	assert.ElementsMatch(t, []*wmdef.KubernetesMetadata{&deploymentMetadata}, wmeta.ListKubernetesMetadata(nil))
}

func TestListKAITopologies(t *testing.T) {
	wmeta := newWorkloadmetaObject(t)

	assert.Empty(t, wmeta.ListKubernetesKAITopologies())

	topology := wmdef.KubernetesKAITopology{
		EntityID:   wmdef.EntityID{Kind: wmdef.KindKubernetesKAITopology, ID: "default"},
		EntityMeta: wmdef.EntityMeta{Name: "default"},
		Levels:     []string{"cloud.provider.com/topology-rack", "kubernetes.io/hostname"},
	}
	wmeta.handleEvents([]wmdef.CollectorEvent{
		{Type: wmdef.EventTypeSet, Source: fooSource, Entity: &topology},
	})

	assert.ElementsMatch(t, []*wmdef.KubernetesKAITopology{&topology}, wmeta.ListKubernetesKAITopologies())
	assert.Empty(t, wmeta.ListKubernetesKueueTopologies())
}

func TestListKueueTopologiesAndResourceFlavors(t *testing.T) {
	wmeta := newWorkloadmetaObject(t)

	assert.Empty(t, wmeta.ListKubernetesKueueTopologies())
	assert.Empty(t, wmeta.ListKubernetesKueueResourceFlavors())

	topology := wmdef.KubernetesKueueTopology{
		EntityID:   wmdef.EntityID{Kind: wmdef.KindKubernetesKueueTopology, ID: "default"},
		EntityMeta: wmdef.EntityMeta{Name: "default"},
		Levels:     []string{"cloud.provider.com/topology-rack", "kubernetes.io/hostname"},
	}
	flavor := wmdef.KubernetesKueueResourceFlavor{
		EntityID:     wmdef.EntityID{Kind: wmdef.KindKubernetesKueueResourceFlavor, ID: "tas-flavor"},
		EntityMeta:   wmdef.EntityMeta{Name: "tas-flavor"},
		TopologyName: "default",
	}

	wmeta.handleEvents([]wmdef.CollectorEvent{
		{Type: wmdef.EventTypeSet, Source: fooSource, Entity: &topology},
		{Type: wmdef.EventTypeSet, Source: fooSource, Entity: &flavor},
	})

	assert.ElementsMatch(t, []*wmdef.KubernetesKueueTopology{&topology}, wmeta.ListKubernetesKueueTopologies())
	assert.ElementsMatch(t, []*wmdef.KubernetesKueueResourceFlavor{&flavor}, wmeta.ListKubernetesKueueResourceFlavors())
}

func TestReset(t *testing.T) {
	fooContainer := &wmdef.Container{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindContainer,
			ID:   "foo",
		},
		EntityMeta: wmdef.EntityMeta{
			Name: "foo",
		},
		Hostname: "foo",
	}

	fooSetEvent := wmdef.CollectorEvent{
		Type:   wmdef.EventTypeSet,
		Source: fooSource,
		Entity: fooContainer,
	}

	// Same ID as fooContainer but with different values
	updatedFooContainer := &wmdef.Container{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindContainer,
			ID:   "foo",
		},
		EntityMeta: wmdef.EntityMeta{
			Name: "foo",
			Labels: map[string]string{ // Added
				"test-label": "1",
			},
		},
		Hostname: "foo",
	}

	barContainer := &wmdef.Container{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindContainer,
			ID:   "bar",
		},
		EntityMeta: wmdef.EntityMeta{
			Name: "bar",
		},
		Hostname: "bar",
	}

	tests := []struct {
		name                   string
		preEvents              []wmdef.CollectorEvent
		newEntities            []wmdef.Entity
		expectedEventsReceived []wmdef.EventBundle
	}{
		{
			name: "new entity already exists without changes",
			preEvents: []wmdef.CollectorEvent{
				fooSetEvent,
			},
			newEntities: []wmdef.Entity{
				fooContainer,
			},
			expectedEventsReceived: []wmdef.EventBundle{
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     fooContainer,
							IsComplete: true,
						},
					},
				},
			},
		},
		{
			name: "new entity exists but it has been updated",
			preEvents: []wmdef.CollectorEvent{
				fooSetEvent,
			},
			newEntities: []wmdef.Entity{
				updatedFooContainer,
			},
			expectedEventsReceived: []wmdef.EventBundle{
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     fooContainer,
							IsComplete: true,
						},
					},
				},
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     updatedFooContainer,
							IsComplete: true,
						},
					},
				},
			},
		},
		{
			name: "new event does not exist",
			preEvents: []wmdef.CollectorEvent{
				fooSetEvent,
			},
			newEntities: []wmdef.Entity{
				fooContainer,
				barContainer,
			},
			expectedEventsReceived: []wmdef.EventBundle{
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     fooContainer,
							IsComplete: true,
						},
					},
				},
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     barContainer,
							IsComplete: true,
						},
					},
				},
			},
		},
		{
			name: "an event that exists is not included in the list of new ones",
			preEvents: []wmdef.CollectorEvent{
				fooSetEvent,
			},
			newEntities: []wmdef.Entity{},
			expectedEventsReceived: []wmdef.EventBundle{
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeSet,
							Entity:     fooContainer,
							IsComplete: true,
						},
					},
				},
				{
					Events: []wmdef.Event{
						{
							Type:       wmdef.EventTypeUnset,
							Entity:     fooContainer,
							IsComplete: true,
						},
					},
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s := newWorkloadmetaObject(t)

			s.handleEvents(test.preEvents)

			ch := s.Subscribe(dummySubscriber, wmdef.NormalPriority, nil)
			doneCh := make(chan struct{})

			var actualEventsReceived []wmdef.EventBundle
			go func() {
				for bundle := range ch {
					bundle.Acknowledge()

					// nil the bundle's Ch so we can deep-equal just the events
					// later
					bundle.Ch = nil
					bundle.EnqueuedAt = time.Time{}

					actualEventsReceived = append(actualEventsReceived, bundle)
				}

				close(doneCh)
			}()

			s.Reset(test.newEntities, fooSource)

			// Force handling of events generated by the reset
			if len(s.eventCh) > 0 {
				s.handleEvents(<-s.eventCh)
			}

			s.Unsubscribe(ch)

			<-doneCh

			assert.Equal(t, test.expectedEventsReceived, actualEventsReceived)
		})
	}
}

func TestNoDataRace(t *testing.T) {
	// This test ensures that no race conditions are encountered when the "--race" flag is passed
	// to the test process and an entity is accessed in a different thread than the one handling events
	s := newWorkloadmetaObject(t)

	container := &wmdef.Container{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindContainer,
			ID:   "123",
		},
	}

	go func() {
		_, _ = s.GetContainer("456")
	}()

	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeSet,
			Source: fooSource,
			Entity: container,
		},
	})
}

func TestPushEvents(t *testing.T) {
	wlm := newWorkloadmetaObject(t)

	mockSource := wmdef.Source("mockSource")

	tests := []struct {
		name        string
		events      []wmdef.Event
		source      wmdef.Source
		expectError bool
	}{
		{
			name:        "empty push events slice",
			events:      []wmdef.Event{},
			source:      mockSource,
			expectError: false,
		},
		{
			name: "push events with valid types",
			events: []wmdef.Event{
				{
					Type: wmdef.EventTypeSet,
				},
				{
					Type: wmdef.EventTypeUnset,
				},
				{
					Type: wmdef.EventTypeSet,
				},
			},
			source:      mockSource,
			expectError: false,
		},
		{
			name: "push events with invalid types",
			events: []wmdef.Event{
				{
					Type: wmdef.EventTypeSet,
				},
				{
					Type: wmdef.EventTypeAll,
				},
			},
			source:      mockSource,
			expectError: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := wlm.Push(mockSource, test.events...)

			if test.expectError {
				assert.Error(t, err, "Expected Push operation to fail and return error")
			} else {
				assert.NoError(t, err, "Expected Push operation to succeed and return nil")
			}
		})
	}
}

// TestHandleEvents_completeness verifies that IsComplete is set correctly on
// events dispatched to subscribers. This only tests the wiring. The
// per-environment expected-sources logic is covered by unit tests in
// completeness_test.go.
func TestHandleEvents_completeness(t *testing.T) {
	// Enable Kubernetes and Containerd features to simulate a Kubernetes environment
	env.SetFeatures(t, env.Kubernetes, env.Containerd)

	s := newWorkloadmetaWithCollectors(t, &failingCollector{id: "kube_metadata"})

	container := &wmdef.Container{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindContainer,
			ID:   "test-container",
		},
	}

	pod := &wmdef.KubernetesPod{
		EntityID: wmdef.EntityID{
			Kind: wmdef.KindKubernetesPod,
			ID:   "test-pod",
		},
	}

	ch := s.Subscribe(dummySubscriber, wmdef.NormalPriority, nil)
	var actual []wmdef.EventBundle

	doneCh := make(chan struct{})
	go func() {
		for bundle := range ch {
			close(bundle.Ch)
			actual = append(actual, wmdef.EventBundle{Events: bundle.Events})
		}
		close(doneCh)
	}()

	// Container reported by runtime only (incomplete in Kubernetes)
	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeSet,
			Source: wmdef.SourceRuntime,
			Entity: container,
		},
	})

	// Container also reported by kubelet (now complete)
	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeSet,
			Source: wmdef.SourceNodeOrchestrator,
			Entity: container,
		},
	})

	// Pod reported by kubelet only (incomplete)
	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeSet,
			Source: wmdef.SourceNodeOrchestrator,
			Entity: pod,
		},
	})

	// Pod also reported by kubemetadata (now complete)
	s.handleEvents([]wmdef.CollectorEvent{
		{
			Type:   wmdef.EventTypeSet,
			Source: wmdef.SourceClusterOrchestrator,
			Entity: pod,
		},
	})

	s.Unsubscribe(ch)
	<-doneCh

	expected := []wmdef.EventBundle{
		{}, // Initial empty bundle
		{
			Events: []wmdef.Event{
				{
					Type:       wmdef.EventTypeSet,
					Entity:     container,
					IsComplete: false, // Only runtime reported, kubelet not yet
				},
			},
		},
		{
			Events: []wmdef.Event{
				{
					Type:       wmdef.EventTypeSet,
					Entity:     container,
					IsComplete: true, // Both runtime and kubelet reported
				},
			},
		},
		{
			Events: []wmdef.Event{
				{
					Type:       wmdef.EventTypeSet,
					Entity:     pod,
					IsComplete: false, // Only kubelet reported, kubemetadata not yet
				},
			},
		},
		{
			Events: []wmdef.Event{
				{
					Type:       wmdef.EventTypeSet,
					Entity:     pod,
					IsComplete: true, // Both kubelet and kubemetadata reported
				},
			},
		},
	}

	assert.Equal(t, expected, actual)
}

func TestHandleEvents_completenessWithoutKubeMetadataCollector(t *testing.T) {
	env.SetFeatures(t, env.Kubernetes, env.Containerd)

	s := newWorkloadmetaObject(t)

	assert.True(t, s.completeness.isComplete(wmdef.KindKubernetesPod, []wmdef.Source{wmdef.SourceNodeOrchestrator}))
}

func TestStartCandidates_kubeMetadataRetriableFailureKeepsSource(t *testing.T) {
	env.SetFeatures(t, env.Kubernetes, env.Containerd)

	s := newWorkloadmetaWithCollectors(t, &retryingCollector{failingCollector{id: "kube_metadata"}})

	assert.False(t, s.startCandidates(t.Context()))
	assert.Empty(t, s.unexpectedSourceCh)
	assert.False(t, s.completeness.isComplete(wmdef.KindKubernetesPod, []wmdef.Source{wmdef.SourceNodeOrchestrator}))
}

func TestStartCandidates_kubeMetadataPermanentFailure(t *testing.T) {
	env.SetFeatures(t, env.Kubernetes, env.Containerd)

	s := newWorkloadmetaWithCollectors(t, &failingCollector{id: "kube_metadata"})

	kubeletOnlyPod := &wmdef.KubernetesPod{
		EntityID: wmdef.EntityID{Kind: wmdef.KindKubernetesPod, ID: "kubelet-only"},
	}
	fullPod := &wmdef.KubernetesPod{
		EntityID: wmdef.EntityID{Kind: wmdef.KindKubernetesPod, ID: "full"},
	}
	s.handleEvents([]wmdef.CollectorEvent{
		{Type: wmdef.EventTypeSet, Source: wmdef.SourceNodeOrchestrator, Entity: kubeletOnlyPod},
		{Type: wmdef.EventTypeSet, Source: wmdef.SourceNodeOrchestrator, Entity: fullPod},
		{Type: wmdef.EventTypeSet, Source: wmdef.SourceClusterOrchestrator, Entity: fullPod},
	})

	ch := s.Subscribe(dummySubscriber, wmdef.NormalPriority, nil)
	var actual []wmdef.EventBundle
	doneCh := make(chan struct{})
	go func() {
		for bundle := range ch {
			close(bundle.Ch)
			actual = append(actual, wmdef.EventBundle{Events: bundle.Events})
		}
		close(doneCh)
	}()

	kubeletFilter := wmdef.NewFilterBuilder().SetSource(wmdef.SourceNodeOrchestrator).Build()
	kubeletCh := s.Subscribe("kubelet-subscriber", wmdef.NormalPriority, kubeletFilter)
	close((<-kubeletCh).Ch)

	assert.True(t, s.startCandidates(t.Context()))
	require.Len(t, s.unexpectedSourceCh, 1)
	s.stopExpectingSource(<-s.unexpectedSourceCh)

	assert.Empty(t, kubeletCh)
	s.Unsubscribe(kubeletCh)
	s.Unsubscribe(ch)
	<-doneCh

	expected := []wmdef.EventBundle{
		{
			Events: []wmdef.Event{
				{Type: wmdef.EventTypeSet, Entity: fullPod, IsComplete: true},
				{Type: wmdef.EventTypeSet, Entity: kubeletOnlyPod, IsComplete: false},
			},
		},
		{
			Events: []wmdef.Event{
				{Type: wmdef.EventTypeSet, Entity: kubeletOnlyPod, IsComplete: true},
			},
		},
	}
	assert.Equal(t, expected, actual)
}

type retryingCollector struct {
	failingCollector
}

func (c *retryingCollector) Start(context.Context, wmdef.Component) error {
	return &retry.Error{RessourceName: c.id, RetryStatus: retry.FailWillRetry}
}

// failingCollector is a workloadmeta collector that always fails to start with a
// non-retriable error, simulating a collector that is not applicable to the
// current environment (e.g. docker/containerd when no socket is present).
type failingCollector struct {
	id string
}

func (c *failingCollector) Start(context.Context, wmdef.Component) error {
	return errors.NewDisabled(c.id, "not applicable to this environment")
}

func (c *failingCollector) Pull(context.Context) error { return nil }

func (c *failingCollector) GetID() string { return c.id }

func (c *failingCollector) GetTargetCatalog() wmdef.AgentType { return wmdef.NodeAgent }

func newWorkloadmetaWithCollectors(t *testing.T, collectors ...wmdef.Collector) *workloadmeta {
	deps := Dependencies{
		Lc:      compdef.NewTestLifecycle(t),
		Log:     logmock.New(t),
		Config:  config.NewMock(t),
		Params:  wmdef.NewParams(),
		Catalog: wmdef.CollectorList(collectors),
	}
	return NewComponent(deps).Comp.(*workloadmeta)
}

// TestStartCandidatesWithRetryClosesFirstCollectorReadyWhenNoneStart verifies
// that when all candidates fail to start with non-retriable errors (i.e. no
// collector is applicable to the environment), startCandidatesWithRetry unblocks
// the pull goroutine by closing firstCollectorReady instead of leaving it to
// wait for firstPullWaitTimeout.
func TestStartCandidatesWithRetryClosesFirstCollectorReadyWhenNoneStart(t *testing.T) {
	w := newWorkloadmetaWithCollectors(t,
		&failingCollector{id: "docker"},
		&failingCollector{id: "containerd"},
		&failingCollector{id: "kubelet"},
	)
	w.firstCollectorReady = make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	require.NoError(t, w.startCandidatesWithRetry(ctx))

	select {
	case <-w.firstCollectorReady:
		// expected: pull goroutine is unblocked even though no collector started
	case <-time.After(5 * time.Second):
		t.Fatal("firstCollectorReady was not closed when all candidates failed non-retriably")
	}
}

// TestStartSignalsInitializedWhenNoCollectorApplicable verifies the end-to-end
// behavior: when no collector is applicable, the store becomes initialized
// quickly (well before firstPullWaitTimeout), so autodiscovery does not log a
// spurious "Workloadmeta collectors are not ready" error on every startup.
func TestStartSignalsInitializedWhenNoCollectorApplicable(t *testing.T) {
	w := newWorkloadmetaWithCollectors(t,
		&failingCollector{id: "docker"},
		&failingCollector{id: "containerd"},
	)
	w.firstCollectorReady = make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	require.NoError(t, w.startCandidatesWithRetry(ctx))

	// Deterministic signal: firstCollectorReady is closed when no collector
	// is applicable, unblocking the pull goroutine so it proceeds with the
	// first (empty) pull instead of waiting for firstPullWaitTimeout.
	select {
	case <-w.firstCollectorReady:
	case <-time.After(5 * time.Second):
		t.Fatal("firstCollectorReady was not closed when no collector is applicable")
	}

	// The pull goroutine reacts to the closed signal by running the first
	// (empty) pull and marking the store initialized. Drive those steps
	// deterministically to verify the store becomes initialized.
	w.pull(ctx)
	w.updateCollectorStatus(wmdef.CollectorsInitialized)
	require.True(t, w.IsInitialized())
}

func TestGetKubernetesKueueWorkloadForPod(t *testing.T) {
	for _, tt := range []struct {
		name        string
		namespace   string
		podUID      string
		managed     string
		annotations map[string]string
		labels      map[string]string
		duplicate   bool
		want        string
	}{
		{name: "pod UID", managed: "true", namespace: "team-a", podUID: "pod-uid", want: "by-uid"},
		{name: "unmanaged pod", namespace: "team-a", podUID: "pod-uid"},
		{name: "managed label false", namespace: "team-a", podUID: "pod-uid", managed: "false"},
		{name: "admission annotation", namespace: "team-a", podUID: "pod-uid", annotations: map[string]string{kubernetes.KueueWorkloadAnnotationKey: "by-name"}, want: "by-name"},
		{name: "group label", namespace: "team-a", labels: map[string]string{kubernetes.KueuePodGroupNameLabelKey: "by-name"}, want: "by-name"},
		{name: "group annotation", namespace: "team-a", annotations: map[string]string{kubernetes.KueuePodGroupNameLabelKey: "by-name"}, want: "by-name"},
		{name: "prebuilt label", namespace: "team-a", labels: map[string]string{kubernetes.KueuePrebuiltWorkloadNameKey: "by-name"}, want: "by-name"},
		{name: "prebuilt annotation", namespace: "team-a", annotations: map[string]string{kubernetes.KueuePrebuiltWorkloadNameKey: "by-name"}, want: "by-name"},
		{name: "group annotation precedes label", namespace: "team-a", annotations: map[string]string{kubernetes.KueuePodGroupNameLabelKey: "by-name"}, labels: map[string]string{kubernetes.KueuePodGroupNameLabelKey: "missing"}, want: "by-name"},
		{name: "prebuilt annotation precedes label", namespace: "team-a", annotations: map[string]string{kubernetes.KueuePrebuiltWorkloadNameKey: "by-name"}, labels: map[string]string{kubernetes.KueuePrebuiltWorkloadNameKey: "missing"}, want: "by-name"},
		{name: "admission annotation precedes group", namespace: "team-a", annotations: map[string]string{kubernetes.KueueWorkloadAnnotationKey: "by-name"}, labels: map[string]string{kubernetes.KueuePodGroupNameLabelKey: "missing"}, want: "by-name"},
		{name: "explicit reference overrides ambiguous UID", managed: "true", namespace: "team-a", podUID: "pod-uid", duplicate: true, annotations: map[string]string{kubernetes.KueueWorkloadAnnotationKey: "by-name"}, want: "by-name"},
		{name: "explicit reference is namespaced", namespace: "team-b", annotations: map[string]string{kubernetes.KueueWorkloadAnnotationKey: "by-name"}},
		{name: "explicit reference missing", managed: "true", namespace: "team-a", podUID: "pod-uid", annotations: map[string]string{kubernetes.KueueWorkloadAnnotationKey: "missing"}},
		{name: "other namespace", managed: "true", namespace: "team-b", podUID: "pod-uid"},
		{name: "recreated pod", managed: "true", namespace: "team-a", podUID: "replacement-uid"},
		{name: "no UID", managed: "true", namespace: "team-a"},
		{name: "ambiguous UID", managed: "true", namespace: "team-a", podUID: "pod-uid", duplicate: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newWorkloadmetaObject(t)
			for _, name := range []string{"by-name", "by-uid", "duplicate"} {
				if name == "duplicate" && !tt.duplicate {
					continue
				}
				wl := &wmdef.KubernetesKueueWorkload{
					EntityID:   wmdef.EntityID{Kind: wmdef.KindKubernetesKueueWorkload, ID: wmdef.GenerateKueueWorkloadEntityID("team-a", name)},
					EntityMeta: wmdef.EntityMeta{Name: name, Namespace: "team-a", UID: "uid-" + name},
				}
				if name != "by-name" {
					wl.Labels = map[string]string{kubernetes.KueueJobUIDLabelKey: "pod-uid"}
				}
				s.handleEvents([]wmdef.CollectorEvent{{Type: wmdef.EventTypeSet, Source: fooSource, Entity: wl}})
			}
			if tt.managed != "" {
				if tt.labels == nil {
					tt.labels = make(map[string]string)
				}
				tt.labels[kubernetes.KueueManagedLabelKey] = tt.managed
			}
			pod := &wmdef.KubernetesPod{
				EntityID:   wmdef.EntityID{Kind: wmdef.KindKubernetesPod, ID: tt.podUID},
				EntityMeta: wmdef.EntityMeta{Namespace: tt.namespace, Labels: tt.labels, Annotations: tt.annotations},
			}
			wl, err := s.GetKubernetesKueueWorkloadForPod(pod)
			if tt.want == "" {
				require.Error(t, err)
				assert.Nil(t, wl)
				if tt.duplicate {
					assert.False(t, errors.IsNotFound(err), "ambiguous associations must be distinguishable from missing Workloads")
					assert.ErrorContains(t, err, "multiple Kueue Workloads")
				} else {
					assert.True(t, errors.IsNotFound(err))
				}
			} else {
				require.NoError(t, err)
				require.NotNil(t, wl)
				assert.Equal(t, tt.want, wl.Name)
			}
		})
	}
}

func TestKueuePodWorkloadSourceLifecycle(t *testing.T) {
	s := newWorkloadmetaObject(t)
	wl := &wmdef.KubernetesKueueWorkload{
		EntityID: wmdef.EntityID{Kind: wmdef.KindKubernetesKueueWorkload, ID: "team-a/workload"},
		EntityMeta: wmdef.EntityMeta{Name: "workload", Namespace: "team-a", Labels: map[string]string{
			kubernetes.KueueJobUIDLabelKey: "pod-uid",
		}},
	}
	pod := &wmdef.KubernetesPod{EntityID: wmdef.EntityID{ID: "pod-uid"}, EntityMeta: wmdef.EntityMeta{Namespace: "team-a", Labels: map[string]string{kubernetes.KueueManagedLabelKey: "true"}}}
	for _, source := range []wmdef.Source{fooSource, barSource} {
		s.handleEvents([]wmdef.CollectorEvent{{Type: wmdef.EventTypeSet, Source: source, Entity: wl}})
	}
	// ID-only unsets must use the stored metadata, and keep the association
	// while another source still reports the Workload.
	idOnly := &wmdef.KubernetesKueueWorkload{EntityID: wl.EntityID}
	s.handleEvents([]wmdef.CollectorEvent{{Type: wmdef.EventTypeUnset, Source: fooSource, Entity: idOnly}})
	got, err := s.GetKubernetesKueueWorkloadForPod(pod)
	require.NoError(t, err)
	assert.Equal(t, wl.Name, got.Name)
	s.handleEvents([]wmdef.CollectorEvent{{Type: wmdef.EventTypeUnset, Source: barSource, Entity: idOnly}})
	_, err = s.GetKubernetesKueueWorkloadForPod(pod)
	require.Error(t, err)
}

// The UID index must reflect the merged entity after source changes, rather
// than whichever collector event happened to arrive last.
func TestKueueWorkloadIndexMergedLifecycle(t *testing.T) {
	s := newWorkloadmetaObject(t)
	workload := func(name, uid string) *wmdef.KubernetesKueueWorkload {
		return &wmdef.KubernetesKueueWorkload{
			EntityID:   wmdef.EntityID{Kind: wmdef.KindKubernetesKueueWorkload, ID: "team-a/" + name},
			EntityMeta: wmdef.EntityMeta{Name: name, Namespace: "team-a", Labels: map[string]string{kubernetes.KueueJobUIDLabelKey: uid}},
		}
	}
	check := func(uid, want string) {
		t.Helper()
		pod := &wmdef.KubernetesPod{EntityID: wmdef.EntityID{ID: uid}, EntityMeta: wmdef.EntityMeta{Namespace: "team-a", Labels: map[string]string{kubernetes.KueueManagedLabelKey: "true"}}}
		got, err := s.GetKubernetesKueueWorkloadForPod(pod)
		if want == "" {
			require.Error(t, err)
			require.Nil(t, got)
			return
		}
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, want, got.Name)
	}
	set := func(source wmdef.Source, name, uid string) {
		s.handleEvents([]wmdef.CollectorEvent{{Type: wmdef.EventTypeSet, Source: source, Entity: workload(name, uid)}})
	}
	unset := func(source wmdef.Source, name string) {
		s.handleEvents([]wmdef.CollectorEvent{{Type: wmdef.EventTypeUnset, Source: source, Entity: &wmdef.KubernetesKueueWorkload{EntityID: workload(name, "").EntityID}}})
	}
	set(fooSource, "first", "foo-uid")
	check("foo-uid", "first")
	// bar has alphabetical priority over foo, even when foo reports again.
	set(barSource, "first", "bar-uid")
	set(fooSource, "first", "updated-foo-uid")
	check("foo-uid", "")
	check("updated-foo-uid", "")
	check("bar-uid", "first")
	unset(barSource, "first")
	check("bar-uid", "")
	check("updated-foo-uid", "first")
	// Ambiguity clears when a claim moves to another UID.
	set(fooSource, "second", "updated-foo-uid")
	check("updated-foo-uid", "")
	set(fooSource, "second", "second-uid")
	check("updated-foo-uid", "first")
	check("second-uid", "second")
	// Removing a label must remove the claim, even if the entity remains.
	set(fooSource, "second", "")
	check("second-uid", "")
	unset(fooSource, "first")
	require.Empty(t, s.kueueWorkloadsByJob)
}
