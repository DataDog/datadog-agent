// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build podman

package podman

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	cnitypes "github.com/containernetworking/cni/pkg/types/100"
	"github.com/cri-o/ocicni/pkg/ocicni"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	pkglog "github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/podman"
)

type fakeWorkloadmetaStore struct {
	workloadmeta.Component
	notifiedEvents []workloadmeta.CollectorEvent
}

func (store *fakeWorkloadmetaStore) Notify(events []workloadmeta.CollectorEvent) {
	store.notifiedEvents = append(store.notifiedEvents, events...)
}

type fakePodmanClient struct {
	mockGetAllContainers func() ([]podman.Container, error)
}

func (client *fakePodmanClient) GetAllContainers() ([]podman.Container, error) {
	return client.mockGetAllContainers()
}

func TestPull(t *testing.T) {
	startTime := time.Now()

	containers := []podman.Container{
		{
			Config: &podman.ContainerConfig{
				Spec: &specs.Spec{
					Process: &specs.Process{
						Env: []string{"TEST_ENV=TEST_VAL"},
					},
					Hostname: "agent",
					Annotations: map[string]string{
						"some-annotation":  "some-value",
						"other-annotation": "other-value",
					},
				},
				ID:           "123",
				Name:         "dd-agent",
				Namespace:    "default",
				RawImageName: "docker.io/datadog/agent:latest",
				ContainerNetworkConfig: podman.ContainerNetworkConfig{
					PortMappings: []ocicni.PortMapping{
						{
							HostPort:      1000,
							ContainerPort: 2000,
							Protocol:      "tcp",
						},
					},
				},
				ContainerMiscConfig: podman.ContainerMiscConfig{
					Labels: map[string]string{
						"label-a": "value-a",
						"label-b": "value-b",
					},
				},
				ContainerRootFSConfig: podman.ContainerRootFSConfig{
					RootfsImageID: "my_image_id_1",
				},
			},
			State: &podman.ContainerState{
				State:       podman.ContainerStateRunning,
				StartedTime: startTime,
				PID:         10,
				NetworkStatus: []*cnitypes.Result{
					{
						IPs: []*cnitypes.IPConfig{
							{
								Address: net.IPNet{
									IP: net.ParseIP("10.88.0.13"),
								},
							},
						},
					},
				},
				RestartCount: 1,
			},
		},
		{
			Config: &podman.ContainerConfig{
				Spec: &specs.Spec{
					Process: &specs.Process{
						Env: []string{"SOME_ENV=SOME_VAL"},
					},
					Hostname: "agent-dev",
					Annotations: map[string]string{
						"annotation-a": "value-a",
						"annotation-b": "value-b",
					},
				},
				ID:           "124",
				Name:         "dd-agent-dev",
				Namespace:    "dev",
				RawImageName: "docker.io/datadog/agent-dev:latest",
				ContainerNetworkConfig: podman.ContainerNetworkConfig{
					PortMappings: []ocicni.PortMapping{
						{
							HostPort:      2000,
							ContainerPort: 3000,
							Protocol:      "tcp",
						},
					},
				},
				ContainerMiscConfig: podman.ContainerMiscConfig{
					Labels: map[string]string{
						"label-a-dev": "value-a-dev",
						"label-b-dev": "value-b-dev",
					},
				},
				ContainerRootFSConfig: podman.ContainerRootFSConfig{
					RootfsImageID: "my_image_id_2",
				},
			},
			State: &podman.ContainerState{
				State:       podman.ContainerStateRunning,
				StartedTime: startTime,
				PID:         11,
				NetworkStatus: []*cnitypes.Result{
					{
						IPs: []*cnitypes.IPConfig{
							{
								Address: net.IPNet{
									IP: net.ParseIP("10.88.0.14"),
								},
							},
						},
					},
				},
				RestartCount: 1,
			},
		},
	}

	// Defined based on the containers above
	expectedEvents := []workloadmeta.CollectorEvent{
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceRuntime,
			Entity: &workloadmeta.Container{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindContainer,
					ID:   "123",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name:      "dd-agent",
					Namespace: "default",
					Annotations: map[string]string{
						"some-annotation":  "some-value",
						"other-annotation": "other-value",
					},
					Labels: map[string]string{
						"label-a": "value-a",
						"label-b": "value-b",
					},
				},
				EnvVars: map[string]string{
					"TEST_ENV": "TEST_VAL",
				},
				Hostname: "agent",
				Image: workloadmeta.ContainerImage{
					RawName:   "docker.io/datadog/agent:latest",
					Name:      "docker.io/datadog/agent",
					Registry:  "docker.io",
					ShortName: "agent",
					Tag:       "latest",
					ID:        "my_image_id_1",
				},
				NetworkIPs: map[string]string{
					"podman": "10.88.0.13",
				},
				PID: 10,
				Ports: []workloadmeta.ContainerPort{
					{
						Port:     2000,
						Protocol: "tcp",
					},
				},
				Runtime: workloadmeta.ContainerRuntimePodman,
				State: workloadmeta.ContainerState{
					Running:   true,
					Status:    workloadmeta.ContainerStatusRunning,
					CreatedAt: startTime,
					StartedAt: startTime,
				},
				RestartCount: 1,
			},
		},
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceRuntime,
			Entity: &workloadmeta.Container{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindContainer,
					ID:   "124",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name:      "dd-agent-dev",
					Namespace: "dev",
					Annotations: map[string]string{
						"annotation-a": "value-a",
						"annotation-b": "value-b",
					},
					Labels: map[string]string{
						"label-a-dev": "value-a-dev",
						"label-b-dev": "value-b-dev",
					},
				},
				EnvVars:  map[string]string{},
				Hostname: "agent-dev",
				Image: workloadmeta.ContainerImage{
					RawName:   "docker.io/datadog/agent-dev:latest",
					Name:      "docker.io/datadog/agent-dev",
					Registry:  "docker.io",
					ShortName: "agent-dev",
					Tag:       "latest",
					ID:        "my_image_id_2",
				},
				NetworkIPs: map[string]string{
					"podman": "10.88.0.14",
				},
				PID: 11,
				Ports: []workloadmeta.ContainerPort{
					{
						Port:     3000,
						Protocol: "tcp",
					},
				},
				Runtime: workloadmeta.ContainerRuntimePodman,
				State: workloadmeta.ContainerState{
					Running:   true,
					Status:    workloadmeta.ContainerStatusRunning,
					CreatedAt: startTime,
					StartedAt: startTime,
				},
				RestartCount: 1,
			},
		},
	}

	client := fakePodmanClient{
		mockGetAllContainers: func() ([]podman.Container, error) {
			return containers, nil
		},
	}

	tests := []struct {
		name           string
		clients        []podmanDBClient
		expectedEvents []workloadmeta.CollectorEvent
	}{
		{
			name:           "expected events from single client",
			clients:        []podmanDBClient{{client: &client}},
			expectedEvents: expectedEvents,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			workloadmetaStore := fakeWorkloadmetaStore{}
			podmanCollector := collector{
				clients: test.clients,
				store:   &workloadmetaStore,
				seen:    make(map[workloadmeta.EntityID]struct{}),
			}

			err := podmanCollector.Pull(context.TODO())

			assert.NoError(t, err)
			assert.Equal(t, test.expectedEvents, workloadmetaStore.notifiedEvents)
		})
	}
}

// TestPullMultipleClients verifies that Pull merges containers from multiple DB clients.
func TestPullMultipleClients(t *testing.T) {
	startTime := time.Now()

	containerFromClient1 := podman.Container{
		Config: &podman.ContainerConfig{
			Spec: &specs.Spec{
				Process:  &specs.Process{Env: []string{}},
				Hostname: "host-root",
			},
			ID:   "aaa",
			Name: "root-container",
		},
		State: &podman.ContainerState{
			State:       podman.ContainerStateRunning,
			StartedTime: startTime,
		},
	}

	containerFromClient2 := podman.Container{
		Config: &podman.ContainerConfig{
			Spec: &specs.Spec{
				Process:  &specs.Process{Env: []string{}},
				Hostname: "host-user",
			},
			ID:   "bbb",
			Name: "user-container",
		},
		State: &podman.ContainerState{
			State:       podman.ContainerStateRunning,
			StartedTime: startTime,
		},
	}

	client1 := &fakePodmanClient{
		mockGetAllContainers: func() ([]podman.Container, error) {
			return []podman.Container{containerFromClient1}, nil
		},
	}
	client2 := &fakePodmanClient{
		mockGetAllContainers: func() ([]podman.Container, error) {
			return []podman.Container{containerFromClient2}, nil
		},
	}

	workloadmetaStore := fakeWorkloadmetaStore{}
	podmanCollector := collector{
		clients: []podmanDBClient{{client: client1}, {client: client2}},
		store:   &workloadmetaStore,
		seen:    make(map[workloadmeta.EntityID]struct{}),
	}

	err := podmanCollector.Pull(context.TODO())
	assert.NoError(t, err)

	// Should get events for both containers
	assert.Len(t, workloadmetaStore.notifiedEvents, 2)

	ids := make(map[string]bool)
	for _, event := range workloadmetaStore.notifiedEvents {
		ids[event.Entity.GetID().ID] = true
	}
	assert.True(t, ids["aaa"], "expected container aaa from client1")
	assert.True(t, ids["bbb"], "expected container bbb from client2")
}

func TestPullAddsPodmanRootDirAnnotation(t *testing.T) {
	startTime := time.Now()
	containers := []podman.Container{
		{
			Config: &podman.ContainerConfig{
				Spec: &specs.Spec{
					Process: &specs.Process{
						Env: []string{},
					},
				},
				ID:   "abc",
				Name: "test-container",
			},
			State: &podman.ContainerState{
				State:       podman.ContainerStateRunning,
				StartedTime: startTime,
			},
		},
	}

	client := fakePodmanClient{
		mockGetAllContainers: func() ([]podman.Container, error) {
			return containers, nil
		},
	}

	workloadmetaStore := fakeWorkloadmetaStore{}
	podmanCollector := collector{
		clients: []podmanDBClient{{
			client:  &client,
			rootDir: "/home/testuser/.local/share/containers",
		}},
		store: &workloadmetaStore,
		seen:  make(map[workloadmeta.EntityID]struct{}),
	}

	err := podmanCollector.Pull(context.TODO())
	require.NoError(t, err)
	require.Len(t, workloadmetaStore.notifiedEvents, 1)

	ctr, ok := workloadmetaStore.notifiedEvents[0].Entity.(*workloadmeta.Container)
	require.True(t, ok)
	assert.Equal(t, "/home/testuser/.local/share/containers", ctr.Annotations[pkglog.ContainerRootDirAnnotationKey])
}

func TestConvertToEventDoesNotWarnOnImageParseFailure(t *testing.T) {
	tests := []struct {
		name            string
		rawImageName    string
		rootfsImageID   string
		rootfsImageName string
		isInfra         bool
		expectedImage   workloadmeta.ContainerImage
	}{
		{
			// Without an infra_image in containers.conf, Podman runs the pod
			// infra container from a rootfs it prepares itself: no image ID or
			// name is recorded.
			name:          "pod infra container without image",
			isInfra:       true,
			expectedImage: workloadmeta.ContainerImage{},
		},
		{
			name:          "container created from a rootfs",
			expectedImage: workloadmeta.ContainerImage{},
		},
		{
			name:          "image name is a bare digest",
			rawImageName:  "sha256:0123456789abcdef",
			rootfsImageID: "0123456789abcdef",
			expectedImage: workloadmeta.ContainerImage{
				ID:      "0123456789abcdef",
				RawName: "sha256:0123456789abcdef",
				Name:    "sha256:0123456789abcdef",
			},
		},
		{
			name:            "image name taken from rootfs image name",
			rootfsImageID:   "image_id",
			rootfsImageName: "docker.io/library/nginx:1.27",
			expectedImage: workloadmeta.ContainerImage{
				ID:        "image_id",
				RawName:   "docker.io/library/nginx:1.27",
				Name:      "docker.io/library/nginx",
				Registry:  "docker.io",
				ShortName: "nginx",
				Tag:       "1.27",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			level, err := pkglog.GetLogLevelSpec()
			require.NoError(t, err)
			var output bytes.Buffer
			logger, err := pkglog.LoggerFromWriterWithMinLevelAndMsgFormat(&output, pkglog.WarnLvl)
			require.NoError(t, err)
			pkglog.SetupLogger(logger, "warn")
			t.Cleanup(func() { pkglog.SetupLogger(pkglog.Default(), level) })

			container := podman.Container{
				Config: &podman.ContainerConfig{
					Spec:         &specs.Spec{Process: &specs.Process{}},
					ID:           "abc123",
					RawImageName: test.rawImageName,
					ContainerRootFSConfig: podman.ContainerRootFSConfig{
						RootfsImageID:   test.rootfsImageID,
						RootfsImageName: test.rootfsImageName,
					},
					ContainerMiscConfig: podman.ContainerMiscConfig{
						IsInfra: test.isInfra,
					},
				},
				State: &podman.ContainerState{
					State: podman.ContainerStateRunning,
				},
			}

			event := convertToEvent(&container, "")
			pkglog.Flush()

			// convertToEvent runs on every poll, so nothing may be logged at warn level.
			assert.Empty(t, output.String())
			ctr, ok := event.Entity.(*workloadmeta.Container)
			require.True(t, ok)
			assert.Equal(t, test.expectedImage, ctr.Image)
		})
	}
}

func TestParsePaths(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected []string
	}{
		{
			name:     "single path",
			input:    "/var/lib/containers/storage/db.sql",
			expected: []string{"/var/lib/containers/storage/db.sql"},
		},
		{
			name:     "two paths",
			input:    "/var/lib/containers/storage/db.sql,/home/user/.local/share/containers/storage/db.sql",
			expected: []string{"/var/lib/containers/storage/db.sql", "/home/user/.local/share/containers/storage/db.sql"},
		},
		{
			name:     "paths with whitespace",
			input:    " /path/a , /path/b ",
			expected: []string{"/path/a", "/path/b"},
		},
		{
			name:     "empty string",
			input:    "",
			expected: []string{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := parsePaths(test.input)
			assert.Equal(t, test.expected, result)
		})
	}
}

func TestNetworkIPS(t *testing.T) {
	tests := []struct {
		name               string
		container          podman.Container
		expectedNetworkIPs map[string]string
	}{
		{
			// This is the case where no --net is specified when running the
			// container. The default network "podman" is used in this case.
			name: "no network names, but one network status reported",
			container: podman.Container{
				Config: &podman.ContainerConfig{
					ContainerNetworkConfig: podman.ContainerNetworkConfig{
						Networks: []string{},
					},
				},
				State: &podman.ContainerState{
					NetworkStatus: []*cnitypes.Result{
						{
							IPs: []*cnitypes.IPConfig{
								{
									Address: net.IPNet{
										IP: net.ParseIP("10.88.0.14"),
									},
								},
							},
						},
					},
				},
			},
			expectedNetworkIPs: map[string]string{
				"podman": "10.88.0.14",
			},
		},
		{
			name: "same number of network names and statuses reported",
			container: podman.Container{
				Config: &podman.ContainerConfig{
					ContainerNetworkConfig: podman.ContainerNetworkConfig{
						// Sorted by the order they appear in the run command.
						Networks: []string{"network-b", "network-a", "network-c"},
					},
				},
				State: &podman.ContainerState{ // Sorted alphabetically by network name
					NetworkStatus: []*cnitypes.Result{
						{
							IPs: []*cnitypes.IPConfig{
								{
									Address: net.IPNet{
										IP: net.ParseIP("10.88.0.11"),
									},
								},
							},
						},
						{
							IPs: []*cnitypes.IPConfig{
								{
									Address: net.IPNet{
										IP: net.ParseIP("10.88.0.12"),
									},
								},
							},
						},
						{
							IPs: []*cnitypes.IPConfig{
								{
									Address: net.IPNet{
										IP: net.ParseIP("10.88.0.13"),
									},
								},
							},
						},
					},
				},
			},
			expectedNetworkIPs: map[string]string{
				"network-a": "10.88.0.11",
				"network-b": "10.88.0.12",
				"network-c": "10.88.0.13",
			},
		},
		{
			// If there's more than one network name and the number doesn't
			// match the number of statutes reported, it means that some
			// networks were attached or removed after the container was
			// started. This is a use case that we don't support, and we just
			// return and empty map.
			name: "different number of network names and statutes reported",
			container: podman.Container{
				Config: &podman.ContainerConfig{
					ContainerNetworkConfig: podman.ContainerNetworkConfig{
						Networks: []string{"network-a"},
					},
				},
				State: &podman.ContainerState{
					NetworkStatus: []*cnitypes.Result{
						{
							IPs: []*cnitypes.IPConfig{
								{
									Address: net.IPNet{
										IP: net.ParseIP("10.88.0.10"),
									},
								},
							},
						},
						{
							IPs: []*cnitypes.IPConfig{
								{
									Address: net.IPNet{
										IP: net.ParseIP("10.88.0.11"),
									},
								},
							},
						},
					},
				},
			},
			expectedNetworkIPs: map[string]string{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expectedNetworkIPs, networkIPs(&test.container))
		})
	}
}
