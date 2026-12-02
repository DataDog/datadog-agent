// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build docker

package docker

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/image"
	dockerclient "github.com/moby/moby/client"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/util/docker"
)

func Test_extractGPUDeviceIDs(t *testing.T) {
	tests := []struct {
		name     string
		envVars  []string
		expected []string
	}{
		{
			name:     "single GPU UUID",
			envVars:  []string{"PATH=/usr/bin", "NVIDIA_VISIBLE_DEVICES=GPU-aec058b1-c18e-236e-c14d-49d2990fda0f"},
			expected: []string{"GPU-aec058b1-c18e-236e-c14d-49d2990fda0f"},
		},
		{
			name:     "multiple GPU UUIDs",
			envVars:  []string{"NVIDIA_VISIBLE_DEVICES=GPU-aec058b1-c18e-236e-c14d-49d2990fda0f,GPU-bec058b1-d18e-336e-d14d-59d2990fda1f"},
			expected: []string{"GPU-aec058b1-c18e-236e-c14d-49d2990fda0f", "GPU-bec058b1-d18e-336e-d14d-59d2990fda1f"},
		},
		{
			name:     "all GPUs",
			envVars:  []string{"NVIDIA_VISIBLE_DEVICES=all"},
			expected: []string{"all"},
		},
		{
			name:     "none",
			envVars:  []string{"NVIDIA_VISIBLE_DEVICES=none"},
			expected: []string{"none"},
		},
		{
			name:     "void",
			envVars:  []string{"NVIDIA_VISIBLE_DEVICES=void"},
			expected: []string{"void"},
		},
		{
			name:     "empty value",
			envVars:  []string{"NVIDIA_VISIBLE_DEVICES="},
			expected: nil,
		},
		{
			name:     "no NVIDIA_VISIBLE_DEVICES",
			envVars:  []string{"PATH=/usr/bin", "HOME=/root"},
			expected: nil,
		},
		{
			name:     "empty env vars",
			envVars:  []string{},
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := extractGPUDeviceIDs(tt.envVars)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func Test_LayersFromDockerHistoryAndInspect(t *testing.T) {
	var emptySize int64
	var noDiffCmd = "ENV var=dummy"

	var nonEmptySize int64 = 1
	var cmd = "COPY dummy.sh ."

	var baseTimeUnix int64
	var baseTime = time.Unix(baseTimeUnix, 0)

	var layerID = "dummy id"

	tests := []struct {
		name     string
		history  []image.HistoryResponseItem
		inspect  image.InspectResponse
		expected []workloadmeta.ContainerImageLayer
	}{
		{
			name: "Layer with CreatedBy and positive Size is assigned a digest",
			history: []image.HistoryResponseItem{
				{
					Size:      nonEmptySize,
					CreatedBy: cmd,
					Created:   baseTimeUnix,
				},
			},
			inspect: image.InspectResponse{
				RootFS: image.RootFS{
					Layers: []string{layerID},
				},
			},
			expected: []workloadmeta.ContainerImageLayer{
				{
					DiffID:    layerID,
					SizeBytes: nonEmptySize,
					History: &v1.History{
						Created:    &baseTime,
						CreatedBy:  cmd,
						EmptyLayer: false,
					},
				},
			},
		},
		{
			name: "Inherited layer with no CreatedBy and no Size is detected and is assigned a digest",
			history: []image.HistoryResponseItem{
				{
					Size:    emptySize,
					Created: baseTimeUnix,
				},
			},
			inspect: image.InspectResponse{
				RootFS: image.RootFS{
					Layers: []string{layerID},
				},
			},
			expected: []workloadmeta.ContainerImageLayer{
				{
					DiffID:    layerID,
					SizeBytes: emptySize,
					History: &v1.History{
						Created:    &baseTime,
						EmptyLayer: true,
					},
				},
			},
		},
		{
			name: "Layer with CreatedBy and empty Size is NOT assigned a digest",
			history: []image.HistoryResponseItem{
				{
					Size:      emptySize,
					CreatedBy: noDiffCmd,
					Created:   baseTimeUnix,
				},
			},
			inspect: image.InspectResponse{
				RootFS: image.RootFS{
					Layers: []string{layerID},
				},
			},
			expected: []workloadmeta.ContainerImageLayer{
				{
					SizeBytes: emptySize,
					History: &v1.History{
						CreatedBy:  noDiffCmd,
						Created:    &baseTime,
						EmptyLayer: true,
					},
				},
			},
		},
		{
			name: "Mix of layers with and without digests are merged in the proper order",
			history: []image.HistoryResponseItem{
				{ // "2" in the expected field
					Size:      nonEmptySize,
					Created:   baseTimeUnix,
					CreatedBy: cmd,
				},
				{
					Size:      emptySize,
					Created:   baseTimeUnix,
					CreatedBy: noDiffCmd,
				},
				{ // "1" in the expected field
					Size:    emptySize,
					Created: baseTimeUnix,
				},
			},
			inspect: image.InspectResponse{
				RootFS: image.RootFS{
					Layers: []string{"1", "2"},
				},
			},
			expected: []workloadmeta.ContainerImageLayer{
				{
					DiffID:    "1",
					SizeBytes: emptySize,
					History: &v1.History{
						Created:    &baseTime,
						EmptyLayer: true,
					},
				},
				{
					SizeBytes: emptySize,
					History: &v1.History{
						Created:    &baseTime,
						CreatedBy:  noDiffCmd,
						EmptyLayer: true,
					},
				},
				{
					DiffID:    "2",
					SizeBytes: nonEmptySize,
					History: &v1.History{
						Created:    &baseTime,
						CreatedBy:  cmd,
						EmptyLayer: false,
					},
				},
			},
		},
		{
			name: "Number of assignable history layers exceeds inspect layers does not result in panic",
			history: []image.HistoryResponseItem{
				{
					Size:      nonEmptySize,
					CreatedBy: cmd,
					Created:   baseTimeUnix,
				},
				{
					Size:      nonEmptySize,
					CreatedBy: cmd,
					Created:   baseTimeUnix,
					ID:        "abc",
				},
			},
			inspect: image.InspectResponse{
				RootFS: image.RootFS{
					Layers: []string{"1"},
				},
			},
			expected: []workloadmeta.ContainerImageLayer{
				{
					DiffID:    "",
					SizeBytes: nonEmptySize,
					History: &v1.History{
						Created:    &baseTime,
						CreatedBy:  cmd,
						EmptyLayer: false,
					},
				},
				{
					DiffID:    "abc",
					SizeBytes: nonEmptySize,
					History: &v1.History{
						Created:    &baseTime,
						CreatedBy:  cmd,
						EmptyLayer: false,
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			layers := layersFromDockerHistoryAndInspect(tt.history, tt.inspect)
			assert.ElementsMatchf(t, tt.expected, layers, "Expected layers and actual layers returned do not match")
		})
	}
}

type containerTestClient struct {
	dockerClient
	list    func() ([]container.Summary, error)
	inspect func(string) (container.InspectResponse, error)
}

func (c *containerTestClient) RawContainerList(context.Context, dockerclient.ContainerListOptions) ([]container.Summary, error) {
	return c.list()
}

func (c *containerTestClient) RawContainerListWithFilter(ctx context.Context, opts dockerclient.ContainerListOptions, _ workloadfilter.FilterBundle, _ workloadmeta.Component) ([]container.Summary, error) {
	return c.RawContainerList(ctx, opts)
}

func (c *containerTestClient) InspectNoCache(_ context.Context, id string, _ bool) (container.InspectResponse, error) {
	if c.inspect != nil {
		return c.inspect(id)
	}
	return container.InspectResponse{
		ID:              id,
		State:           &container.State{Running: true},
		Config:          &container.Config{},
		NetworkSettings: &container.NetworkSettings{},
	}, nil
}

func (c *containerTestClient) ResolveImageNameFromContainer(_ context.Context, co container.InspectResponse) (string, error) {
	return co.Config.Image, nil
}

type containerTestStore struct {
	workloadmeta.Component
	running map[string]struct{}
	stopped map[string]workloadmeta.ContainerState
}

func (s *containerTestStore) Notify(batch []workloadmeta.CollectorEvent) {
	for _, event := range batch {
		id := event.Entity.GetID()
		if event.Source != workloadmeta.SourceRuntime || id.Kind != workloadmeta.KindContainer {
			continue
		}
		if event.Type == workloadmeta.EventTypeSet {
			s.running[id.ID] = struct{}{}
		} else if event.Type == workloadmeta.EventTypeUnset {
			delete(s.running, id.ID)
			if s.stopped == nil {
				s.stopped = make(map[string]workloadmeta.ContainerState)
			}
			s.stopped[id.ID] = event.Entity.(*workloadmeta.Container).State
		}
	}
}

func TestPullRemovesContainersMissingAfterEventGap(t *testing.T) {
	ctx := t.Context()
	list := []container.Summary{{ID: "still-running"}, {ID: "from-startup"}, {ID: "restarted"}}
	var listErr error
	client := &containerTestClient{list: func() ([]container.Summary, error) { return list, listErr }}
	store := &containerTestStore{running: make(map[string]struct{})}
	c := &collector{dockerUtil: client, store: store}

	require.NoError(t, c.generateEventsFromContainerList(ctx, nil))
	require.NoError(t, c.handleContainerEvent(ctx, &docker.ContainerEvent{ContainerID: "from-stream", Action: events.ActionStart}))
	require.Len(t, store.running, 4)

	// The event connection is lost. Two containers stop and no die events are
	// replayed when it resumes. A transient list error must not remove either.
	listErr = errors.New("daemon unavailable")
	require.ErrorContains(t, c.Pull(ctx), "daemon unavailable")
	assert.Len(t, store.running, 4)
	assert.Empty(t, store.stopped)

	list, listErr = []container.Summary{{ID: "still-running"}}, nil
	finishedAt := time.Date(2026, 1, 1, 1, 2, 3, 4, time.UTC)
	client.inspect = func(id string) (container.InspectResponse, error) {
		switch id {
		case "from-startup":
			return container.InspectResponse{State: &container.State{FinishedAt: finishedAt.Format(time.RFC3339Nano), ExitCode: 137}}, nil
		case "restarted":
			return container.InspectResponse{State: &container.State{Running: true}}, nil
		default:
			return container.InspectResponse{}, errors.New("container was removed")
		}
	}
	require.NoError(t, c.Pull(ctx))
	assert.Contains(t, store.running, "from-stream", "first inspect failure gives the die event time to arrive")
	assert.NotContains(t, store.stopped, "from-stream")
	require.NoError(t, c.Pull(ctx))
	assert.Equal(t, map[string]struct{}{"still-running": {}, "restarted": {}}, store.running, "lost die events must not leave zombies")
	exitCode := int64(137)
	assert.Equal(t, map[string]workloadmeta.ContainerState{
		"from-startup": {FinishedAt: finishedAt, ExitCode: &exitCode},
		"from-stream":  {},
	}, store.stopped)
}

func TestPullKeepsContainerUpdatedDuringList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		listStarted := make(chan struct{})
		releaseList := make(chan struct{})
		client := &containerTestClient{list: func() ([]container.Summary, error) {
			close(listStarted)
			<-releaseList
			return nil, nil // snapshot taken before the container restarted
		}}
		store := &containerTestStore{running: make(map[string]struct{})}
		c := &collector{dockerUtil: client, store: store}
		start := &docker.ContainerEvent{ContainerID: "restarting", Action: events.ActionStart}
		require.NoError(t, c.handleContainerEvent(ctx, start))

		pullDone := make(chan error, 1)
		go func() { pullDone <- c.Pull(ctx) }()
		<-listStarted
		startErr := c.handleContainerEvent(ctx, start)
		client.inspect = func(string) (container.InspectResponse, error) {
			return container.InspectResponse{State: &container.State{}}, nil // stale state from before the restart
		}
		close(releaseList)

		require.NoError(t, startErr)
		require.NoError(t, <-pullDone)
		assert.Contains(t, store.running, start.ContainerID)
	})
}

func TestPullDoesNotDuplicateDieDuringInspect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		client := &containerTestClient{list: func() ([]container.Summary, error) { return nil, nil }}
		store := &containerTestStore{running: make(map[string]struct{})}
		c := &collector{dockerUtil: client, store: store}
		const id = "stopping"
		require.NoError(t, c.handleContainerEvent(ctx, &docker.ContainerEvent{ContainerID: id, Action: events.ActionStart}))

		inspectStarted := make(chan struct{})
		releaseInspect := make(chan struct{})
		client.inspect = func(string) (container.InspectResponse, error) {
			close(inspectStarted)
			<-releaseInspect
			return container.InspectResponse{State: &container.State{}}, nil // older than the die event below
		}
		pullDone := make(chan error, 1)
		go func() { pullDone <- c.Pull(ctx) }()
		<-inspectStarted
		finishedAt := time.Now()
		dieErr := c.handleContainerEvent(ctx, &docker.ContainerEvent{
			ContainerID: id, Action: events.ActionDie, Timestamp: finishedAt, Attributes: map[string]string{"exitCode": "137"},
		})
		close(releaseInspect)

		require.NoError(t, dieErr)
		require.NoError(t, <-pullDone)
		assert.Empty(t, store.running)
		exitCode := int64(137)
		assert.Equal(t, workloadmeta.ContainerState{FinishedAt: finishedAt, ExitCode: &exitCode}, store.stopped[id])
	})
}

func TestPullDefersUninspectableContainerForDieEvent(t *testing.T) {
	ctx := t.Context()
	client := &containerTestClient{list: func() ([]container.Summary, error) { return nil, nil }}
	store := &containerTestStore{running: make(map[string]struct{})}
	c := &collector{dockerUtil: client, store: store}
	const id = "auto-removed"
	require.NoError(t, c.handleContainerEvent(ctx, &docker.ContainerEvent{ContainerID: id, Action: events.ActionStart}))
	client.inspect = func(string) (container.InspectResponse, error) {
		return container.InspectResponse{}, errors.New("404 container was removed")
	}

	require.NoError(t, c.Pull(ctx))
	assert.Contains(t, store.running, id)
	assert.Empty(t, store.stopped)

	finishedAt := time.Date(2026, 1, 1, 1, 2, 3, 4, time.UTC)
	require.NoError(t, c.handleContainerEvent(ctx, &docker.ContainerEvent{
		ContainerID: id, Action: events.ActionDie, Timestamp: finishedAt, Attributes: map[string]string{"exitCode": "137"},
	}))
	require.NoError(t, c.Pull(ctx))
	assert.Empty(t, store.running)
	exitCode := int64(137)
	assert.Equal(t, workloadmeta.ContainerState{FinishedAt: finishedAt, ExitCode: &exitCode}, store.stopped[id])
}

func TestPullPublishesCompletedInspectionsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := &containerTestClient{list: func() ([]container.Summary, error) { return nil, nil }}
	store := &containerTestStore{running: make(map[string]struct{})}
	c := &collector{dockerUtil: client, store: store}
	for _, id := range []string{"a", "b"} {
		require.NoError(t, c.handleContainerEvent(ctx, &docker.ContainerEvent{ContainerID: id, Action: events.ActionStart}))
	}
	var inspected string
	client.inspect = func(id string) (container.InspectResponse, error) {
		if inspected != "" {
			cancel()
			return container.InspectResponse{}, ctx.Err()
		}
		inspected = id
		return container.InspectResponse{State: &container.State{ExitCode: 137}}, nil
	}
	require.ErrorIs(t, c.Pull(ctx), context.Canceled)
	exitCode := int64(137)
	assert.Equal(t, map[string]workloadmeta.ContainerState{inspected: {ExitCode: &exitCode}}, store.stopped)
	assert.Len(t, store.running, 1)
}
