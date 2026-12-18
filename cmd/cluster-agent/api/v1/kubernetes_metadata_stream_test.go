// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package v1

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/DataDog/datadog-agent/comp/core"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/controllers"
)

func TestStart(t *testing.T) {
	wmetaMock := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	srv := NewKubeMetadataStreamServer(nil, wmetaMock)

	ctx, cancel := context.WithCancel(context.TODO())
	defer cancel()

	ch := srv.subscribeToNamespaceEvents("node1")
	srv.Start(ctx)

	namespace := "ns1"
	namespaceKubeMetadataID := string(util.GenerateKubeMetadataEntityID("", "namespaces", "", namespace))

	wmetaMock.Set(&workloadmeta.KubernetesMetadata{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesMetadata,
			ID:   namespaceKubeMetadataID,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:        namespace,
			Labels:      map[string]string{"l1": "v1"},
			Annotations: map[string]string{"a1": "v2"},
		},
		GVR: &schema.GroupVersionResource{Resource: "namespaces"},
	})

	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for set notification")
	}

	snapshot := srv.buildNamespacesSnapshot()
	assert.Equal(t, map[string]namespaceEntry{
		namespace: {
			labels:      map[string]string{"l1": "v1"},
			annotations: map[string]string{"a1": "v2"},
		},
	}, snapshot)

	wmetaMock.Unset(&workloadmeta.KubernetesMetadata{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesMetadata,
			ID:   namespaceKubeMetadataID,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: namespace,
		},
		GVR: &schema.GroupVersionResource{Resource: "namespaces"},
	})

	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for unset notification")
	}

	assert.Empty(t, srv.buildNamespacesSnapshot())
}

func TestSubscribeToNamespaceEvents(t *testing.T) {
	srv := NewKubeMetadataStreamServer(nil, nil)

	// Two subscriptions for the same node. Both must receive notifications.
	ch1 := srv.subscribeToNamespaceEvents("node1")
	defer srv.unsubscribeFromNamespaceEvents("node1", ch1)
	ch2 := srv.subscribeToNamespaceEvents("node1")
	defer srv.unsubscribeFromNamespaceEvents("node1", ch2)

	srv.processWmetaEvents(testNamespaceSetEvents())

	assertNotified(t, "first", ch1)
	assertNotified(t, "second", ch2)
}

func TestUnsubscribeFromNamespaceEvents(t *testing.T) {
	t.Run("unsubscribing the older subscriber leaves the newer one working", func(t *testing.T) {
		srv := NewKubeMetadataStreamServer(nil, nil)
		olderCh := srv.subscribeToNamespaceEvents("node1")
		newerCh := srv.subscribeToNamespaceEvents("node1")

		srv.unsubscribeFromNamespaceEvents("node1", olderCh)
		srv.processWmetaEvents(testNamespaceSetEvents())

		assertNotified(t, "newer", newerCh)
		assertNotNotified(t, "older", olderCh)
	})

	t.Run("unsubscribing the newer subscriber leaves the older one working", func(t *testing.T) {
		srv := NewKubeMetadataStreamServer(nil, nil)
		olderCh := srv.subscribeToNamespaceEvents("node1")
		newerCh := srv.subscribeToNamespaceEvents("node1")

		srv.unsubscribeFromNamespaceEvents("node1", newerCh)
		srv.processWmetaEvents(testNamespaceSetEvents())

		assertNotified(t, "older", olderCh)
		assertNotNotified(t, "newer", newerCh)
	})

	t.Run("unsubscribing an unknown channel is a no-op", func(t *testing.T) {
		srv := NewKubeMetadataStreamServer(nil, nil)
		olderCh := srv.subscribeToNamespaceEvents("node1")
		newerCh := srv.subscribeToNamespaceEvents("node1")

		unknown := make(chan struct{}, 1)
		srv.unsubscribeFromNamespaceEvents("node1", unknown)
		srv.processWmetaEvents(testNamespaceSetEvents())

		assertNotified(t, "older", olderCh)
		assertNotified(t, "newer", newerCh)
	})
}

func TestBundleToPodServiceMappingsSnapshot(t *testing.T) {
	bundle := apiserver.NewMetadataMapperBundle()
	bundle.Services.Set("ns1", "pod1", "svc1", "svc2")
	bundle.Services.Set("ns2", "pod2", "svc3", "svc4")

	snapshot := bundleToPodServiceMappingsSnapshot(bundle)

	assert.Len(t, snapshot, 2)

	actual := snapshot["ns1/pod1"]
	expected := podServiceEntry{
		namespace: "ns1",
		podName:   "pod1",
		services:  sets.New("svc1", "svc2"),
	}
	assert.Equal(t, expected, actual)

	actual = snapshot["ns2/pod2"]
	expected = podServiceEntry{
		namespace: "ns2",
		podName:   "pod2",
		services:  sets.New("svc3", "svc4"),
	}
	assert.Equal(t, expected, actual)
}

func TestComputePodServiceMappingsDiff(t *testing.T) {
	tests := []struct {
		name     string
		old      map[string]podServiceEntry
		current  map[string]podServiceEntry
		expected []*pb.PodServiceMapping
	}{
		{
			name: "no changes",
			old: map[string]podServiceEntry{
				"default/pod1": {
					namespace: "default",
					podName:   "pod1",
					services:  sets.New("svc1"),
				},
			},
			current: map[string]podServiceEntry{
				"default/pod1": {
					namespace: "default",
					podName:   "pod1",
					services:  sets.New("svc1"),
				},
			},
			expected: nil,
		},
		{
			name: "new pod",
			old:  map[string]podServiceEntry{},
			current: map[string]podServiceEntry{
				"default/pod1": {
					namespace: "default",
					podName:   "pod1",
					services:  sets.New("svc1"),
				},
			},
			expected: []*pb.PodServiceMapping{
				{
					Namespace:    "default",
					PodName:      "pod1",
					ServiceNames: []string{"svc1"},
					Type:         pb.KubeMetadataEventType_SET,
				},
			},
		},
		{
			name: "removed pod",
			old: map[string]podServiceEntry{
				"default/pod1": {
					namespace: "default",
					podName:   "pod1",
					services:  sets.New("svc1"),
				},
			},
			current: map[string]podServiceEntry{},
			expected: []*pb.PodServiceMapping{
				{
					Namespace: "default",
					PodName:   "pod1",
					Type:      pb.KubeMetadataEventType_UNSET,
				},
			},
		},
		{
			name: "services changed",
			old: map[string]podServiceEntry{
				"default/pod1": {
					namespace: "default",
					podName:   "pod1",
					services:  sets.New("svc1"),
				},
			},
			current: map[string]podServiceEntry{
				"default/pod1": {
					namespace: "default",
					podName:   "pod1",
					services:  sets.New("svc1", "svc2"),
				},
			},
			expected: []*pb.PodServiceMapping{
				{
					Namespace:    "default",
					PodName:      "pod1",
					ServiceNames: []string{"svc1", "svc2"},
					Type:         pb.KubeMetadataEventType_SET,
				},
			},
		},
		{
			name: "current is nil unsets all",
			old: map[string]podServiceEntry{
				"default/pod1": {
					namespace: "default",
					podName:   "pod1",
					services:  sets.New("svc1"),
				},
				"default/pod2": {
					namespace: "default",
					podName:   "pod2",
					services:  sets.New("svc2"),
				},
			},
			current: nil,
			expected: []*pb.PodServiceMapping{
				{
					Namespace: "default",
					PodName:   "pod1",
					Type:      pb.KubeMetadataEventType_UNSET,
				},
				{
					Namespace: "default",
					PodName:   "pod2",
					Type:      pb.KubeMetadataEventType_UNSET,
				},
			},
		},
		{
			name: "1 pod added and 1 pod removed",
			old: map[string]podServiceEntry{
				"default/pod1": {
					namespace: "default",
					podName:   "pod1",
					services:  sets.New("svc1"),
				},
				"default/pod2": {
					namespace: "default",
					podName:   "pod2",
					services:  sets.New("svc2"),
				},
			},
			current: map[string]podServiceEntry{
				"default/pod1": { // Unchanged
					namespace: "default",
					podName:   "pod1",
					services:  sets.New("svc1"),
				},
				"default/pod3": { // Added
					namespace: "default",
					podName:   "pod3",
					services:  sets.New("svc2"),
				},
			},
			expected: []*pb.PodServiceMapping{
				{
					Namespace: "default",
					PodName:   "pod2",
					Type:      pb.KubeMetadataEventType_UNSET,
				},
				{
					Namespace:    "default",
					PodName:      "pod3",
					ServiceNames: []string{"svc2"},
					Type:         pb.KubeMetadataEventType_SET,
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			diff := computePodServiceMappingsDiff(test.old, test.current)
			assert.ElementsMatch(t, test.expected, diff)
		})
	}
}

func TestComputeNamespacesDiff(t *testing.T) {
	tests := []struct {
		name     string
		old      map[string]namespaceEntry
		current  map[string]namespaceEntry
		expected []*pb.NamespaceMetadata
	}{
		{
			name: "no changes",
			old: map[string]namespaceEntry{
				"ns1": {labels: map[string]string{"l1": "v1"}},
			},
			current: map[string]namespaceEntry{
				"ns1": {labels: map[string]string{"l1": "v1"}},
			},
			expected: nil,
		},
		{
			name: "new namespace",
			old:  map[string]namespaceEntry{},
			current: map[string]namespaceEntry{
				"ns1": {
					labels:      map[string]string{"l1": "v1"},
					annotations: map[string]string{"a1": "v2"},
				},
			},
			expected: []*pb.NamespaceMetadata{
				{
					Namespace:   "ns1",
					Labels:      map[string]string{"l1": "v1"},
					Annotations: map[string]string{"a1": "v2"},
					Type:        pb.KubeMetadataEventType_SET,
				},
			},
		},
		{
			name: "removed namespace",
			old: map[string]namespaceEntry{
				"ns1": {labels: map[string]string{"l1": "v1"}},
			},
			current: map[string]namespaceEntry{},
			expected: []*pb.NamespaceMetadata{
				{
					Namespace: "ns1",
					Type:      pb.KubeMetadataEventType_UNSET,
				},
			},
		},
		{
			name: "labels changed",
			old: map[string]namespaceEntry{
				"ns1": {labels: map[string]string{"l1": "v1"}},
			},
			current: map[string]namespaceEntry{
				"ns1": {labels: map[string]string{"l1": "v2"}},
			},
			expected: []*pb.NamespaceMetadata{
				{
					Namespace: "ns1",
					Labels:    map[string]string{"l1": "v2"},
					Type:      pb.KubeMetadataEventType_SET,
				},
			},
		},
		{
			name: "current is nil unsets all",
			old: map[string]namespaceEntry{
				"ns1": {labels: map[string]string{"l1": "v1"}},
				"ns2": {labels: map[string]string{"l1": "v2"}},
			},
			current: nil,
			expected: []*pb.NamespaceMetadata{
				{
					Namespace: "ns1",
					Type:      pb.KubeMetadataEventType_UNSET,
				},
				{
					Namespace: "ns2",
					Type:      pb.KubeMetadataEventType_UNSET,
				},
			},
		},
		{
			name: "annotations changed",
			old: map[string]namespaceEntry{
				"ns1": {
					labels:      map[string]string{"l1": "v1"},
					annotations: map[string]string{"a1": "v2"},
				},
			},
			current: map[string]namespaceEntry{
				"ns1": {
					labels:      map[string]string{"l1": "v1"},
					annotations: map[string]string{"a1": "v3"},
				},
			},
			expected: []*pb.NamespaceMetadata{
				{
					Namespace:   "ns1",
					Labels:      map[string]string{"l1": "v1"},
					Annotations: map[string]string{"a1": "v3"},
					Type:        pb.KubeMetadataEventType_SET,
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			diff := computeNamespacesDiff(test.old, test.current)
			assert.ElementsMatch(t, test.expected, diff)
		})
	}
}

func TestProcessKueueQueueEvents(t *testing.T) {
	srv := NewKubeMetadataStreamServer(nil, nil)

	srv.processWmetaEvents([]workloadmeta.Event{
		{
			Type: workloadmeta.EventTypeSet,
			Entity: &workloadmeta.KubernetesKueueQueue{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindKubernetesKueueQueue,
					ID:   "localqueue/ns1/local-a",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name:        "local-a",
					Namespace:   "ns1",
					Labels:      map[string]string{"team": "batch"},
					Annotations: map[string]string{"owner": "team-a"},
				},
				QueueType:        workloadmeta.KueueLocalQueue,
				ClusterQueueName: "cluster-a",
			},
		},
	})

	snapshot := srv.buildKueueQueuesSnapshot()
	entry := snapshot["localqueue/ns1/local-a"]
	assert.Equal(t, "ns1", entry.namespace)
	assert.Equal(t, "local-a", entry.name)
	assert.Equal(t, workloadmeta.KueueLocalQueue, entry.queueType)
	assert.Equal(t, "cluster-a", entry.clusterQueueName)
	assert.Equal(t, map[string]string{"team": "batch"}, entry.labels)
	assert.Equal(t, map[string]string{"owner": "team-a"}, entry.annotations)

	srv.processWmetaEvents([]workloadmeta.Event{
		{
			Type: workloadmeta.EventTypeSet,
			Entity: &workloadmeta.KubernetesKueueQueue{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindKubernetesKueueQueue,
					ID:   "clusterqueue//cluster-a",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name:   "cluster-a",
					Labels: map[string]string{"tier": "gold"},
				},
				QueueType:        workloadmeta.KueueClusterQueue,
				ClusterQueueName: "cluster-a",
			},
		},
	})
	entry = srv.buildKueueQueuesSnapshot()["clusterqueue//cluster-a"]
	assert.Equal(t, "cluster-a", entry.name)
	assert.Equal(t, workloadmeta.KueueClusterQueue, entry.queueType)
	assert.Equal(t, map[string]string{"tier": "gold"}, entry.labels)

	srv.processWmetaEvents([]workloadmeta.Event{
		{
			Type: workloadmeta.EventTypeUnset,
			Entity: &workloadmeta.KubernetesKueueQueue{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindKubernetesKueueQueue,
					ID:   "localqueue/ns1/local-a",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name:      "local-a",
					Namespace: "ns1",
				},
				QueueType: workloadmeta.KueueLocalQueue,
			},
		},
		{
			Type: workloadmeta.EventTypeUnset,
			Entity: &workloadmeta.KubernetesKueueQueue{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindKubernetesKueueQueue,
					ID:   "clusterqueue//cluster-a",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name: "cluster-a",
				},
				QueueType: workloadmeta.KueueClusterQueue,
			},
		},
	})

	assert.Empty(t, srv.buildKueueQueuesSnapshot())
}

func TestComputeKueueQueueDiff(t *testing.T) {
	old := map[string]kueueQueueEntry{
		"localqueue/ns1/local-a": {
			namespace:   "ns1",
			name:        "local-a",
			queueType:   workloadmeta.KueueLocalQueue,
			labels:      map[string]string{"queue": "old"},
			annotations: map[string]string{"owner": "team-a"},
		},
		"localqueue/ns1/local-b": {
			namespace: "ns1",
			name:      "local-b",
			queueType: workloadmeta.KueueLocalQueue,
		},
	}
	current := map[string]kueueQueueEntry{
		"localqueue/ns1/local-a": {
			namespace:   "ns1",
			name:        "local-a",
			queueType:   workloadmeta.KueueLocalQueue,
			labels:      map[string]string{"queue": "new"},
			annotations: map[string]string{"owner": "team-a"},
		},
	}

	diff := computeKueueQueueDiff(old, current)

	assert.ElementsMatch(t, []*pb.KueueQueue{
		{
			Namespace:   "ns1",
			Name:        "local-a",
			QueueType:   pb.KueueQueueType_LOCAL_QUEUE,
			Labels:      map[string]string{"queue": "new"},
			Annotations: map[string]string{"owner": "team-a"},
			Type:        pb.KubeMetadataEventType_SET,
		},
		{
			Namespace: "ns1",
			Name:      "local-b",
			QueueType: pb.KueueQueueType_LOCAL_QUEUE,
			Type:      pb.KubeMetadataEventType_UNSET,
		},
	}, diff)
}

func TestProcessKueueResourceFlavorEvents(t *testing.T) {
	srv := NewKubeMetadataStreamServer(nil, nil)

	srv.processWmetaEvents([]workloadmeta.Event{
		{
			Type: workloadmeta.EventTypeSet,
			Entity: &workloadmeta.KubernetesKueueResourceFlavor{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindKubernetesKueueResourceFlavor,
					ID:   "a100",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name:        "a100",
					Labels:      map[string]string{"flavor_class": "gpu"},
					Annotations: map[string]string{"owner": "team-a"},
				},
				NodeAffinityLabels: map[string]string{"nvidia.com/gpu.product": "NVIDIA-A100-SXM4-40GB"},
			},
		},
	})

	snapshot := srv.buildKueueResourceFlavorsSnapshot()
	entry := snapshot["a100"]
	assert.Equal(t, "a100", entry.name)
	assert.Equal(t, map[string]string{"flavor_class": "gpu"}, entry.labels)
	assert.Equal(t, map[string]string{"owner": "team-a"}, entry.annotations)
	assert.Equal(t, map[string]string{"nvidia.com/gpu.product": "NVIDIA-A100-SXM4-40GB"}, entry.nodeAffinityLabels)

	srv.processWmetaEvents([]workloadmeta.Event{
		{
			Type: workloadmeta.EventTypeUnset,
			Entity: &workloadmeta.KubernetesKueueResourceFlavor{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindKubernetesKueueResourceFlavor,
					ID:   "a100",
				},
			},
		},
	})

	assert.Empty(t, srv.buildKueueResourceFlavorsSnapshot())
}

func TestComputeKueueResourceFlavorDiff(t *testing.T) {
	old := map[string]kueueResourceFlavorEntry{
		"a100": {
			name:               "a100",
			labels:             map[string]string{"tier": "old"},
			annotations:        map[string]string{"owner": "team-a"},
			nodeAffinityLabels: map[string]string{"nvidia.com/gpu.product": "old"},
		},
		"h100": {
			name: "h100",
		},
	}
	current := map[string]kueueResourceFlavorEntry{
		"a100": {
			name:               "a100",
			labels:             map[string]string{"tier": "new"},
			annotations:        map[string]string{"owner": "team-a"},
			nodeAffinityLabels: map[string]string{"nvidia.com/gpu.product": "NVIDIA-A100-SXM4-40GB"},
		},
	}

	diff := computeKueueResourceFlavorDiff(old, current)

	assert.ElementsMatch(t, []*pb.KueueResourceFlavor{
		{
			Name:               "a100",
			Labels:             map[string]string{"tier": "new"},
			Annotations:        map[string]string{"owner": "team-a"},
			NodeAffinityLabels: map[string]string{"nvidia.com/gpu.product": "NVIDIA-A100-SXM4-40GB"},
			Type:               pb.KubeMetadataEventType_SET,
		},
		{
			Name: "h100",
			Type: pb.KubeMetadataEventType_UNSET,
		},
	}, diff)
}

func TestProcessKueueWorkloadEvents(t *testing.T) {
	srv := NewKubeMetadataStreamServer(nil, nil)

	srv.processWmetaEvents([]workloadmeta.Event{
		{
			Type: workloadmeta.EventTypeSet,
			Entity: &workloadmeta.KubernetesKueueWorkload{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindKubernetesKueueWorkload,
					ID:   "team-a/job-sample",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name:      "job-sample",
					Namespace: "team-a",
					Labels: map[string]string{
						"team":  "eng",
						"owner": "alice",
					},
					Annotations: map[string]string{
						"cost-center": "1234",
					},
				},
				QueueName:        "gpu",
				ClusterQueueName: "team-a-gpu",
				PodTemplateLabels: map[string]string{
					"team": "ccm-allocation",
				},
				PodTemplateAnnotations: map[string]string{
					"workload-owner": "gpu-monitoring",
				},
				PodSetAssignments: []workloadmeta.KueuePodSetAssignment{
					{Name: "main", Flavors: map[string]string{"nvidia.com/gpu": "a100"}},
				},
			},
		},
	})

	snapshot := srv.kueueWorkloads
	entry := snapshot["team-a/job-sample"]
	assert.Equal(t, "team-a", entry.namespace)
	assert.Equal(t, "job-sample", entry.name)
	assert.Equal(t, "gpu", entry.queueName)
	assert.Equal(t, "team-a-gpu", entry.clusterQueueName)
	assert.Equal(t, map[string]string{
		"team":  "eng",
		"owner": "alice",
	}, entry.labels)
	assert.Equal(t, map[string]string{
		"cost-center": "1234",
	}, entry.annotations)
	assert.Equal(t, map[string]string{
		"team": "ccm-allocation",
	}, entry.podTemplateLabels)
	assert.Equal(t, map[string]string{
		"workload-owner": "gpu-monitoring",
	}, entry.podTemplateAnnotations)
	assert.Equal(t, []kueuePodSetAssignmentEntry{
		{name: "main", flavors: map[string]string{"nvidia.com/gpu": "a100"}},
	}, entry.podSetAssignments)

	srv.processWmetaEvents([]workloadmeta.Event{
		{
			Type: workloadmeta.EventTypeUnset,
			Entity: &workloadmeta.KubernetesKueueWorkload{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindKubernetesKueueWorkload,
					ID:   "team-a/job-sample",
				},
			},
		},
	})

	assert.Empty(t, srv.kueueWorkloads)
}

func TestComputeKueueWorkloadDiff(t *testing.T) {
	old := map[string]kueueWorkloadEntry{
		"team-a/job-a": {
			namespace:        "team-a",
			name:             "job-a",
			queueName:        "gpu",
			clusterQueueName: "old-cq",
			labels:           map[string]string{"team": "old"},
			podSetAssignments: []kueuePodSetAssignmentEntry{
				{name: "main", flavors: map[string]string{"nvidia.com/gpu": "old"}},
			},
		},
		"team-a/job-b": {
			namespace: "team-a",
			name:      "job-b",
		},
	}
	current := map[string]kueueWorkloadEntry{
		"team-a/job-a": {
			namespace:         "team-a",
			name:              "job-a",
			queueName:         "gpu",
			clusterQueueName:  "team-a-gpu",
			labels:            map[string]string{"team": "new"},
			podTemplateLabels: map[string]string{"team": "ccm-allocation"},
			podSetAssignments: []kueuePodSetAssignmentEntry{
				{name: "main", flavors: map[string]string{"nvidia.com/gpu": "a100"}},
			},
		},
	}

	diff := computeKueueWorkloadDiff(old, current)

	assert.ElementsMatch(t, []*pb.KueueWorkload{
		{
			Namespace:         "team-a",
			Name:              "job-a",
			Queue:             "gpu",
			ClusterQueue:      "team-a-gpu",
			Labels:            map[string]string{"team": "new"},
			PodTemplateLabels: map[string]string{"team": "ccm-allocation"},
			PodSetAssignments: []*pb.KueuePodSetAssignment{
				{Name: "main", Flavors: map[string]string{"nvidia.com/gpu": "a100"}},
			},
			Type: pb.KubeMetadataEventType_SET,
		},
		{
			Namespace: "team-a",
			Name:      "job-b",
			Type:      pb.KubeMetadataEventType_UNSET,
		},
	}, diff)
}

func testKAIPodGroupEvent(eventType workloadmeta.EventType, namespace, name, queue string) workloadmeta.Event {
	return workloadmeta.Event{
		Type: eventType,
		Entity: &workloadmeta.KubernetesKAIPodGroup{
			EntityID: workloadmeta.EntityID{
				Kind: workloadmeta.KindKubernetesKAIPodGroup,
				ID:   workloadmeta.GenerateKAIPodGroupEntityID(namespace, name),
			},
			EntityMeta: workloadmeta.EntityMeta{
				Name:      name,
				Namespace: namespace,
				UID:       "uid-" + name,
			},
			QueueName: queue,
		},
	}
}

func testKAIPodEvent(eventType workloadmeta.EventType, uid, namespace, nodeName, podGroupName string) workloadmeta.Event {
	annotations := map[string]string{}
	if podGroupName != "" {
		annotations[kubernetes.KAIPodGroupAnnotationKey] = podGroupName
	}
	return workloadmeta.Event{
		Type: eventType,
		Entity: &workloadmeta.KubernetesPod{
			EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: uid},
			EntityMeta: workloadmeta.EntityMeta{
				Name:        "pod-" + uid,
				Namespace:   namespace,
				Annotations: annotations,
			},
			NodeName: nodeName,
		},
	}
}

func kaiPodGroupKeys(snapshot map[string]kaiPodGroupEntry) []string {
	keys := make([]string, 0, len(snapshot))
	for key := range snapshot {
		keys = append(keys, key)
	}
	return keys
}

func TestProcessKAIPodGroupEvents(t *testing.T) {
	srv := NewKubeMetadataStreamServer(nil, nil)
	node1 := srv.subscribeToNamespaceEvents("node1")
	node2 := srv.subscribeToNamespaceEvents("node2")

	srv.processWmetaEvents([]workloadmeta.Event{testKAIPodEvent(workloadmeta.EventTypeSet, "p1", "team-a", "node1", "pg")})
	assertNotified(t, "node1", node1)
	assertNotNotified(t, "node2", node2)
	assert.Empty(t, srv.buildNodeMetadataState("node1").kaiPodGroups, "the PodGroup is not known yet")

	srv.processWmetaEvents([]workloadmeta.Event{testKAIPodGroupEvent(workloadmeta.EventTypeSet, "team-a", "pg", "queue-a")})
	assertNotified(t, "node1", node1)
	assertNotNotified(t, "node2", node2)
	assert.Equal(t, map[string]kaiPodGroupEntry{
		"team-a/pg": {namespace: "team-a", name: "pg", queueName: "queue-a", uid: "uid-pg"},
	}, srv.buildNodeMetadataState("node1").kaiPodGroups)

	// An unchanged PodGroup does not wake its node.
	srv.processWmetaEvents([]workloadmeta.Event{testKAIPodGroupEvent(workloadmeta.EventTypeSet, "team-a", "pg", "queue-a")})
	assertNotNotified(t, "node1", node1)

	srv.processWmetaEvents([]workloadmeta.Event{testKAIPodGroupEvent(workloadmeta.EventTypeSet, "team-a", "pg", "queue-b")})
	assertNotified(t, "node1", node1)
	assert.Equal(t, "queue-b", srv.buildNodeMetadataState("node1").kaiPodGroups["team-a/pg"].queueName)

	srv.processWmetaEvents([]workloadmeta.Event{testKAIPodGroupEvent(workloadmeta.EventTypeUnset, "team-a", "pg", "queue-b")})
	assertNotified(t, "node1", node1)
	assert.Empty(t, srv.buildNodeMetadataState("node1").kaiPodGroups)

	// PodGroups never go through the shared history.
	_, version := srv.buildMetadataSnapshotWithVersion()
	assert.Zero(t, version)
}

func TestKAIPodGroupsPerNode(t *testing.T) {
	srv := NewKubeMetadataStreamServer(nil, nil)
	node1 := srv.subscribeToNamespaceEvents("node1")
	node2 := srv.subscribeToNamespaceEvents("node2")
	node3 := srv.subscribeToNamespaceEvents("node3")

	srv.processWmetaEvents([]workloadmeta.Event{
		testKAIPodGroupEvent(workloadmeta.EventTypeSet, "team-a", "gang", "queue-a"),
		testKAIPodGroupEvent(workloadmeta.EventTypeSet, "team-a", "single", "queue-a"),
		testKAIPodGroupEvent(workloadmeta.EventTypeSet, "team-b", "gang", "queue-b"),
	})
	assertNotNotified(t, "node1", node1)

	// A gang spread over two nodes, a single-pod PodGroup, and a PodGroup with
	// the same name in another namespace.
	srv.processWmetaEvents([]workloadmeta.Event{
		testKAIPodEvent(workloadmeta.EventTypeSet, "gang-0", "team-a", "node1", "gang"),
		testKAIPodEvent(workloadmeta.EventTypeSet, "gang-1", "team-a", "node1", "gang"),
		testKAIPodEvent(workloadmeta.EventTypeSet, "gang-2", "team-a", "node2", "gang"),
		testKAIPodEvent(workloadmeta.EventTypeSet, "single", "team-a", "node2", "single"),
		testKAIPodEvent(workloadmeta.EventTypeSet, "other", "team-b", "node3", "gang"),
		// Not scheduled yet, and not assigned to a PodGroup.
		testKAIPodEvent(workloadmeta.EventTypeSet, "pending", "team-a", "", "single"),
		testKAIPodEvent(workloadmeta.EventTypeSet, "plain", "team-a", "node1", ""),
	})
	assertNotified(t, "node1", node1)
	assertNotified(t, "node2", node2)
	assertNotified(t, "node3", node3)
	assert.ElementsMatch(t, []string{"team-a/gang"}, kaiPodGroupKeys(srv.buildNodeMetadataState("node1").kaiPodGroups))
	assert.ElementsMatch(t, []string{"team-a/gang", "team-a/single"}, kaiPodGroupKeys(srv.buildNodeMetadataState("node2").kaiPodGroups))
	assert.ElementsMatch(t, []string{"team-b/gang"}, kaiPodGroupKeys(srv.buildNodeMetadataState("node3").kaiPodGroups))

	// A changed PodGroup only wakes the nodes running its pods.
	srv.processWmetaEvents([]workloadmeta.Event{testKAIPodGroupEvent(workloadmeta.EventTypeSet, "team-a", "single", "queue-c")})
	assertNotified(t, "node2", node2)
	assertNotNotified(t, "node1", node1)
	assertNotNotified(t, "node3", node3)

	// The PodGroup stays on node1 while one of its pods runs there.
	srv.processWmetaEvents([]workloadmeta.Event{testKAIPodEvent(workloadmeta.EventTypeUnset, "gang-0", "team-a", "node1", "gang")})
	assertNotified(t, "node1", node1)
	assert.ElementsMatch(t, []string{"team-a/gang"}, kaiPodGroupKeys(srv.buildNodeMetadataState("node1").kaiPodGroups))
	srv.processWmetaEvents([]workloadmeta.Event{testKAIPodEvent(workloadmeta.EventTypeUnset, "gang-1", "team-a", "node1", "gang")})
	assertNotified(t, "node1", node1)
	assert.Empty(t, srv.buildNodeMetadataState("node1").kaiPodGroups)

	// A pod scheduled later adds its PodGroup to its node.
	srv.processWmetaEvents([]workloadmeta.Event{testKAIPodEvent(workloadmeta.EventTypeSet, "pending", "team-a", "node3", "single")})
	assertNotified(t, "node3", node3)
	assert.ElementsMatch(t, []string{"team-a/single", "team-b/gang"}, kaiPodGroupKeys(srv.buildNodeMetadataState("node3").kaiPodGroups))

	// A pod that loses its annotation no longer pins its PodGroup to its node.
	srv.processWmetaEvents([]workloadmeta.Event{testKAIPodEvent(workloadmeta.EventTypeSet, "single", "team-a", "node2", "")})
	assertNotified(t, "node2", node2)
	assert.ElementsMatch(t, []string{"team-a/gang"}, kaiPodGroupKeys(srv.buildNodeMetadataState("node2").kaiPodGroups))

	// A pod update that changes neither its node nor its PodGroup wakes no one.
	srv.processWmetaEvents([]workloadmeta.Event{testKAIPodEvent(workloadmeta.EventTypeSet, "gang-2", "team-a", "node2", "gang")})
	assertNotNotified(t, "node2", node2)

	// Removing every pod leaves no index entries behind.
	srv.processWmetaEvents([]workloadmeta.Event{
		testKAIPodEvent(workloadmeta.EventTypeUnset, "gang-2", "team-a", "", ""),
		testKAIPodEvent(workloadmeta.EventTypeUnset, "single", "team-a", "", ""),
		testKAIPodEvent(workloadmeta.EventTypeUnset, "other", "team-b", "", ""),
		testKAIPodEvent(workloadmeta.EventTypeUnset, "pending", "team-a", "", ""),
		testKAIPodEvent(workloadmeta.EventTypeUnset, "plain", "team-a", "", ""),
	})
	assert.Empty(t, srv.pods)
	assert.Empty(t, srv.kaiPodGroupIndex.nodeKeys)
	assert.Empty(t, srv.kaiPodGroupIndex.keyNodes)
}

func TestKAIMixedBundle(t *testing.T) {
	srv := NewKubeMetadataStreamServer(nil, nil)
	node1 := srv.subscribeToNamespaceEvents("node1")
	node2 := srv.subscribeToNamespaceEvents("node2")

	srv.processWmetaEvents(append(testNamespaceSetEvents(),
		testKAIPodGroupEvent(workloadmeta.EventTypeSet, "ns1", "pg", "queue-a"),
		testKAIPodEvent(workloadmeta.EventTypeSet, "p1", "ns1", "node1", "pg"),
	))
	// The shared change wakes every node, which also covers the PodGroup change.
	assertNotified(t, "node1", node1)
	assertNotified(t, "node2", node2)
	updates, _, ok := srv.metadataUpdatesSince(0)
	require.True(t, ok)
	require.Len(t, updates, 1)
	assert.Len(t, updates[0].NamespaceMetadata, 1)
	assert.Empty(t, updates[0].KaiPodGroups)
	assert.ElementsMatch(t, []string{"ns1/pg"}, kaiPodGroupKeys(srv.buildNodeMetadataState("node1").kaiPodGroups))

	// A pod moving to another node in one update wakes both nodes.
	srv.processWmetaEvents([]workloadmeta.Event{testKAIPodEvent(workloadmeta.EventTypeSet, "p1", "ns1", "node2", "pg")})
	assertNotified(t, "node1", node1)
	assertNotified(t, "node2", node2)
	assert.Empty(t, srv.buildNodeMetadataState("node1").kaiPodGroups)
	assert.ElementsMatch(t, []string{"ns1/pg"}, kaiPodGroupKeys(srv.buildNodeMetadataState("node2").kaiPodGroups))
}

func TestKubeMetadataStreamFilter(t *testing.T) {
	pod := &workloadmeta.KubernetesPod{EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "p1"}}
	podGroup := &workloadmeta.KubernetesKAIPodGroup{EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesKAIPodGroup, ID: "ns/pg"}}

	disabled := kubeMetadataStreamFilter(false, false, false)
	assert.False(t, disabled.MatchEntity(pod))
	assert.False(t, disabled.MatchEntity(podGroup))

	enabled := kubeMetadataStreamFilter(true, false, false)
	assert.True(t, enabled.MatchEntity(pod))
	assert.True(t, enabled.MatchEntity(podGroup))

	kueueOnly := kubeMetadataStreamFilter(false, true, false)
	assert.True(t, kueueOnly.MatchEntity(pod))
	assert.False(t, kueueOnly.MatchEntity(podGroup))

	autoscalersOnly := kubeMetadataStreamFilter(false, false, true)
	assert.True(t, autoscalersOnly.MatchEntity(pod))
	assert.False(t, autoscalersOnly.MatchEntity(podGroup))
}

func testNamedKueueWorkloadEvent(eventType workloadmeta.EventType, namespace, name, queue string) workloadmeta.Event {
	return workloadmeta.Event{
		Type: eventType,
		Entity: &workloadmeta.KubernetesKueueWorkload{
			EntityID: workloadmeta.EntityID{
				Kind: workloadmeta.KindKubernetesKueueWorkload,
				ID:   workloadmeta.GenerateKueueWorkloadEntityID(namespace, name),
			},
			EntityMeta: workloadmeta.EntityMeta{Namespace: namespace, Name: name},
			QueueName:  queue,
		},
	}
}

// testKueuePodEvent returns a pod event whose Workload comes from the Kueue
// annotation, or from the plain-Pod group label if podGroupLabel is set.
func testKueuePodEvent(eventType workloadmeta.EventType, uid, namespace, nodeName, workloadName string, podGroupLabel bool) workloadmeta.Event {
	pod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: uid},
		EntityMeta: workloadmeta.EntityMeta{
			Name:        "pod-" + uid,
			Namespace:   namespace,
			Annotations: map[string]string{},
			Labels:      map[string]string{},
		},
		NodeName: nodeName,
	}
	if podGroupLabel {
		pod.Labels[kubernetes.KueuePodGroupNameLabelKey] = workloadName
	} else {
		pod.Annotations[kubernetes.KueueWorkloadAnnotationKey] = workloadName
	}
	return workloadmeta.Event{Type: eventType, Entity: pod}
}

func kueueWorkloadKeys(snapshot map[string]kueueWorkloadEntry) []string {
	keys := make([]string, 0, len(snapshot))
	for key := range snapshot {
		keys = append(keys, key)
	}
	return keys
}

func TestKueueWorkloadsScopedToNodeOfPods(t *testing.T) {
	srv := NewKubeMetadataStreamServer(nil, nil)
	srv.kueueEnabled = true
	srv.processWmetaEvents([]workloadmeta.Event{
		testNamedKueueWorkloadEvent(workloadmeta.EventTypeSet, "team-a", "job-a", "queue"),
		testNamedKueueWorkloadEvent(workloadmeta.EventTypeSet, "team-a", "pods-b", "queue"),
		testKueuePodEvent(workloadmeta.EventTypeSet, "a-0", "team-a", "node1", "job-a", false),
		testKueuePodEvent(workloadmeta.EventTypeSet, "a-1", "team-a", "node2", "job-a", false),
		testKueuePodEvent(workloadmeta.EventTypeSet, "b-0", "team-a", "node2", "pods-b", true),
	})

	assert.ElementsMatch(t, []string{"team-a/job-a"}, kueueWorkloadKeys(srv.buildNodeMetadataState("node1").kueueWorkloads))
	assert.ElementsMatch(t, []string{"team-a/job-a", "team-a/pods-b"}, kueueWorkloadKeys(srv.buildNodeMetadataState("node2").kueueWorkloads))
	assert.Empty(t, srv.buildNodeMetadataState("node3").kueueWorkloads, "a node without pods of a Workload does not get it")

	// Workloads never go through the shared history.
	updates, version, ok := srv.metadataUpdatesSince(0)
	require.True(t, ok)
	assert.Empty(t, updates)
	assert.Zero(t, version)

	// A pod moving to another node in one update wakes both nodes.
	node1 := srv.subscribeToNamespaceEvents("node1")
	node4 := srv.subscribeToNamespaceEvents("node4")
	srv.processWmetaEvents([]workloadmeta.Event{testKueuePodEvent(workloadmeta.EventTypeSet, "a-0", "team-a", "node4", "job-a", false)})
	assertNotified(t, "node1", node1)
	assertNotified(t, "node4", node4)
	assert.Empty(t, srv.buildNodeMetadataState("node1").kueueWorkloads)
	assert.ElementsMatch(t, []string{"team-a/job-a"}, kueueWorkloadKeys(srv.buildNodeMetadataState("node4").kueueWorkloads))

	// A pod in both a KAI PodGroup and a Kueue Workload keeps the one it still has.
	both := testKueuePodEvent(workloadmeta.EventTypeSet, "both", "team-a", "node4", "pods-b", false)
	both.Entity.(*workloadmeta.KubernetesPod).Annotations[kubernetes.KAIPodGroupAnnotationKey] = "pg"
	srv.processWmetaEvents([]workloadmeta.Event{both, testKAIPodGroupEvent(workloadmeta.EventTypeSet, "team-a", "pg", "queue")})
	assert.ElementsMatch(t, []string{"team-a/pg"}, kaiPodGroupKeys(srv.buildNodeMetadataState("node4").kaiPodGroups))
	srv.processWmetaEvents([]workloadmeta.Event{testKueuePodEvent(workloadmeta.EventTypeSet, "both", "team-a", "node4", "pods-b", false)})
	assert.Empty(t, srv.buildNodeMetadataState("node4").kaiPodGroups)
	assert.ElementsMatch(t, []string{"team-a/job-a", "team-a/pods-b"}, kueueWorkloadKeys(srv.buildNodeMetadataState("node4").kueueWorkloads))

	// Removing every pod leaves no index entries behind.
	srv.processWmetaEvents([]workloadmeta.Event{
		testKueuePodEvent(workloadmeta.EventTypeUnset, "a-0", "team-a", "", "", false),
		testKueuePodEvent(workloadmeta.EventTypeUnset, "a-1", "team-a", "", "", false),
		testKueuePodEvent(workloadmeta.EventTypeUnset, "b-0", "team-a", "", "", false),
		testKueuePodEvent(workloadmeta.EventTypeUnset, "both", "team-a", "", "", false),
	})
	assert.Empty(t, srv.pods)
	assert.Empty(t, srv.kueueWorkloadIndex.nodeKeys)
	assert.Empty(t, srv.kueueWorkloadIndex.keyNodes)
}

func TestComputeKAIPodGroupsDiff(t *testing.T) {
	old := map[string]kaiPodGroupEntry{
		"ns/same":     {namespace: "ns", name: "same", queueName: "q"},
		"ns/changed":  {namespace: "ns", name: "changed", queueName: "q"},
		"ns/removed":  {namespace: "ns", name: "removed", queueName: "q"},
		"ns/topology": {namespace: "ns", name: "topology", queueName: "q"},
	}
	current := map[string]kaiPodGroupEntry{
		"ns/same":     {namespace: "ns", name: "same", queueName: "q"},
		"ns/changed":  {namespace: "ns", name: "changed", queueName: "other"},
		"ns/added":    {namespace: "ns", name: "added", queueName: "q"},
		"ns/topology": {namespace: "ns", name: "topology", queueName: "q", requiredTopologyLevel: "block", preferredTopologyLevel: "rack"},
	}

	assert.ElementsMatch(t, []*pb.KAIPodGroup{
		{Namespace: "ns", Name: "changed", Queue: "other", Type: pb.KubeMetadataEventType_SET},
		{Namespace: "ns", Name: "topology", Queue: "q", RequiredTopologyLevel: "block", PreferredTopologyLevel: "rack", Type: pb.KubeMetadataEventType_SET},
		{Namespace: "ns", Name: "added", Queue: "q", Type: pb.KubeMetadataEventType_SET},
		{Namespace: "ns", Name: "removed", Queue: "q", Type: pb.KubeMetadataEventType_UNSET},
	}, computeKAIPodGroupsDiff(old, current))
	assert.Empty(t, computeKAIPodGroupsDiff(current, current))
}

func TestStreamKubeMetadata_KAIPodGroupsPerNode(t *testing.T) {
	srv := newKAIStreamTestServer()
	next := startTestStream(t, srv, "node1", nil)

	initial := next()
	assert.True(t, initial.IsFullState)
	require.Len(t, initial.KaiPodGroups, 1, "the full state only has the node's PodGroups")
	assert.Equal(t, "local", initial.KaiPodGroups[0].Name)

	srv.processWmetaEvents([]workloadmeta.Event{testKAIPodGroupEvent(workloadmeta.EventTypeSet, "team-a", "local", "queue-b")})
	update := next()
	assert.False(t, update.IsFullState)
	require.Len(t, update.KaiPodGroups, 1)
	assert.Equal(t, "queue-b", update.KaiPodGroups[0].Queue)
	assert.Equal(t, pb.KubeMetadataEventType_SET, update.KaiPodGroups[0].Type)

	// Another node's PodGroup is not sent: the next response is the UNSET of
	// the pod moving to another node.
	srv.processWmetaEvents([]workloadmeta.Event{testKAIPodGroupEvent(workloadmeta.EventTypeSet, "team-a", "remote", "queue-b")})
	srv.processWmetaEvents([]workloadmeta.Event{testKAIPodEvent(workloadmeta.EventTypeSet, "p1", "team-a", "node2", "local")})
	update = next()
	require.Len(t, update.KaiPodGroups, 1)
	assert.Equal(t, "local", update.KaiPodGroups[0].Name)
	assert.Equal(t, pb.KubeMetadataEventType_UNSET, update.KaiPodGroups[0].Type)
}

func TestStreamKubeMetadata_KAIPodGroupsOnHistoryResync(t *testing.T) {
	srv := newKAIStreamTestServer()
	// The node also receives only the Kueue Workloads of its pods.
	srv.kueueEnabled = true
	srv.processWmetaEvents([]workloadmeta.Event{
		testNamedKueueWorkloadEvent(workloadmeta.EventTypeSet, "team-a", "local-job", "queue-a"),
		testKueuePodEvent(workloadmeta.EventTypeSet, "j1", "team-a", "node1", "local-job", false),
	})
	blocked := make(chan struct{})
	unblock := make(chan struct{})
	next := startTestStream(t, srv, "node1", func(send int) {
		if send == 2 {
			// Hold the first incremental update so the stream falls behind
			// the retained history.
			close(blocked)
			<-unblock
		}
	})

	require.True(t, next().IsFullState)

	srv.processWmetaEvents([]workloadmeta.Event{testSharedMetadataEvent("0", workloadmeta.EventTypeSet)})
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the stream to send version 1")
	}
	// Overflow the history while the stream is blocked sending version 1.
	for i := 1; i <= metadataHistorySize+1; i++ {
		srv.processWmetaEvents([]workloadmeta.Event{testSharedMetadataEvent(strconv.Itoa(i), workloadmeta.EventTypeSet)})
	}
	// The PodGroup changes while the stream is behind.
	srv.processWmetaEvents([]workloadmeta.Event{testKAIPodGroupEvent(workloadmeta.EventTypeSet, "team-a", "local", "queue-b")})
	close(unblock)

	assert.False(t, next().IsFullState)
	resync := next()
	require.True(t, resync.IsFullState)
	require.Len(t, resync.KaiPodGroups, 1, "the resync only has the node's PodGroups")
	assert.Equal(t, "local", resync.KaiPodGroups[0].Name)
	assert.Equal(t, "queue-b", resync.KaiPodGroups[0].Queue)
	require.Len(t, resync.KueueWorkloads, 1, "the resync only has the node's Workloads")
	assert.Equal(t, "local-job", resync.KueueWorkloads[0].Name)

	// The resync is the new baseline: the next change is incremental.
	srv.processWmetaEvents([]workloadmeta.Event{testKAIPodGroupEvent(workloadmeta.EventTypeSet, "team-a", "local", "queue-c")})
	update := next()
	assert.False(t, update.IsFullState)
	require.Len(t, update.KaiPodGroups, 1)
	assert.Equal(t, "queue-c", update.KaiPodGroups[0].Queue)
}

func TestStreamKubeMetadata_KueueWorkloadsScopedToNode(t *testing.T) {
	srv := NewKubeMetadataStreamServer(controllers.GetGlobalMetaBundleStore(), nil)
	srv.kueueEnabled = true
	srv.processWmetaEvents([]workloadmeta.Event{
		testNamedKueueWorkloadEvent(workloadmeta.EventTypeSet, "team-a", "local", "queue-a"),
		testNamedKueueWorkloadEvent(workloadmeta.EventTypeSet, "team-a", "remote", "queue-a"),
		testKueuePodEvent(workloadmeta.EventTypeSet, "p1", "team-a", "node1", "local", false),
		testKueuePodEvent(workloadmeta.EventTypeSet, "p2", "team-a", "node2", "remote", false),
	})
	next := startTestStream(t, srv, "node1", nil)

	initial := next()
	assert.True(t, initial.IsFullState)
	require.Len(t, initial.KueueWorkloads, 1, "the full state only has the node's Workloads")
	assert.Equal(t, "local", initial.KueueWorkloads[0].Name)

	// Another node's Workload is not sent: the next response only has the
	// node's own.
	srv.processWmetaEvents([]workloadmeta.Event{testNamedKueueWorkloadEvent(workloadmeta.EventTypeSet, "team-a", "remote", "queue-b")})
	srv.processWmetaEvents([]workloadmeta.Event{testNamedKueueWorkloadEvent(workloadmeta.EventTypeSet, "team-a", "local", "queue-b")})
	update := next()
	assert.False(t, update.IsFullState)
	require.Len(t, update.KueueWorkloads, 1)
	assert.Equal(t, "local", update.KueueWorkloads[0].Name)
	assert.Equal(t, "queue-b", update.KueueWorkloads[0].Queue)

	// A Workload is sent once a pod of the node references it.
	srv.processWmetaEvents([]workloadmeta.Event{testKueuePodEvent(workloadmeta.EventTypeSet, "p3", "team-a", "node1", "remote", false)})
	update = next()
	assert.False(t, update.IsFullState)
	require.Len(t, update.KueueWorkloads, 1)
	assert.Equal(t, "remote", update.KueueWorkloads[0].Name)

	// Deleting a Workload reaches the node as an UNSET.
	srv.processWmetaEvents([]workloadmeta.Event{testNamedKueueWorkloadEvent(workloadmeta.EventTypeUnset, "team-a", "local", "")})
	update = next()
	assert.False(t, update.IsFullState)
	require.Len(t, update.KueueWorkloads, 1)
	assert.Equal(t, "local", update.KueueWorkloads[0].Name)
	assert.Equal(t, pb.KubeMetadataEventType_UNSET, update.KueueWorkloads[0].Type)
}

func TestStreamKubeMetadata_KueueDisabledSendsNoWorkloads(t *testing.T) {
	srv := NewKubeMetadataStreamServer(controllers.GetGlobalMetaBundleStore(), nil)
	require.False(t, srv.kueueEnabled)
	srv.processWmetaEvents([]workloadmeta.Event{
		testNamedKueueWorkloadEvent(workloadmeta.EventTypeSet, "team-a", "local", "queue-a"),
		testKueuePodEvent(workloadmeta.EventTypeSet, "p1", "team-a", "node1", "local", false),
	})
	assert.Empty(t, srv.buildNodeMetadataState("node1").kueueWorkloads)
	assert.Empty(t, srv.pods, "pods are not indexed when Kueue is disabled")

	next := startTestStream(t, srv, "node1", nil)
	initial := next()
	assert.True(t, initial.IsFullState)
	assert.Empty(t, initial.KueueWorkloads)
}

func TestStreamKubeMetadata_KueueNodeConnectsBeforeItsPodsAreIndexed(t *testing.T) {
	srv := NewKubeMetadataStreamServer(controllers.GetGlobalMetaBundleStore(), nil)
	srv.kueueEnabled = true
	srv.processWmetaEvents([]workloadmeta.Event{testNamedKueueWorkloadEvent(workloadmeta.EventTypeSet, "team-a", "job", "queue-a")})

	next := startTestStream(t, srv, "node1", nil)
	initial := next()
	assert.True(t, initial.IsFullState)
	assert.Empty(t, initial.KueueWorkloads, "the node has no indexed pods yet")

	// Once its pods are indexed, the node converges to the full set.
	srv.processWmetaEvents([]workloadmeta.Event{testKueuePodEvent(workloadmeta.EventTypeSet, "p1", "team-a", "node1", "job", false)})
	update := next()
	assert.False(t, update.IsFullState)
	require.Len(t, update.KueueWorkloads, 1)
	assert.Equal(t, "job", update.KueueWorkloads[0].Name)
	assert.Equal(t, pb.KubeMetadataEventType_SET, update.KueueWorkloads[0].Type)
}

func TestStreamKubeMetadata_KueuePodMoveUpdatesBothNodes(t *testing.T) {
	srv := NewKubeMetadataStreamServer(controllers.GetGlobalMetaBundleStore(), nil)
	srv.kueueEnabled = true
	srv.processWmetaEvents([]workloadmeta.Event{
		testNamedKueueWorkloadEvent(workloadmeta.EventTypeSet, "team-a", "job", "queue-a"),
		testKueuePodEvent(workloadmeta.EventTypeSet, "p1", "team-a", "node1", "job", false),
	})
	nextNode1 := startTestStream(t, srv, "node1", nil)
	nextNode2 := startTestStream(t, srv, "node2", nil)
	initial := nextNode1()
	require.Len(t, initial.KueueWorkloads, 1)
	assert.Empty(t, nextNode2().KueueWorkloads)

	srv.processWmetaEvents([]workloadmeta.Event{testKueuePodEvent(workloadmeta.EventTypeSet, "p1", "team-a", "node2", "job", false)})

	removed := nextNode1()
	assert.False(t, removed.IsFullState)
	require.Len(t, removed.KueueWorkloads, 1)
	assert.Equal(t, "job", removed.KueueWorkloads[0].Name)
	assert.Equal(t, pb.KubeMetadataEventType_UNSET, removed.KueueWorkloads[0].Type)

	added := nextNode2()
	assert.False(t, added.IsFullState)
	require.Len(t, added.KueueWorkloads, 1)
	assert.Equal(t, "job", added.KueueWorkloads[0].Name)
	assert.Equal(t, pb.KubeMetadataEventType_SET, added.KueueWorkloads[0].Type)
}

func TestKueueIdenticalWorkloadUpdateDoesNotBumpNodeState(t *testing.T) {
	srv := NewKubeMetadataStreamServer(nil, nil)
	srv.kueueEnabled = true
	srv.processWmetaEvents([]workloadmeta.Event{
		testNamedKueueWorkloadEvent(workloadmeta.EventTypeSet, "team-a", "job", "queue-a"),
		testKueuePodEvent(workloadmeta.EventTypeSet, "p1", "team-a", "node1", "job", false),
	})
	srv.subscribeToNamespaceEvents("node1")
	version := srv.nodeStateVersions["node1"]

	srv.processWmetaEvents([]workloadmeta.Event{testNamedKueueWorkloadEvent(workloadmeta.EventTypeSet, "team-a", "job", "queue-a")})
	assert.Equal(t, version, srv.nodeStateVersions["node1"], "an identical Workload does not change the node state")

	srv.processWmetaEvents([]workloadmeta.Event{testNamedKueueWorkloadEvent(workloadmeta.EventTypeSet, "team-a", "job", "queue-b")})
	assert.Greater(t, srv.nodeStateVersions["node1"], version, "a changed Workload does")
}

// TestStartAutoscalers checks that the workloadmeta subscription includes
// autoscalers. Event processing is covered by TestProcessAutoscalerEvents.
func TestStartAutoscalers(t *testing.T) {
	wmetaMock := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	srv := NewKubeMetadataStreamServer(nil, wmetaMock)

	ctx, cancel := context.WithCancel(context.TODO())
	defer cancel()

	ch := srv.subscribeToNamespaceEvents("node1")
	srv.Start(ctx)

	wmetaMock.Set(newTestAutoscaler("app-a"))
	assertNotified(t, "node1", ch)
	assert.Contains(t, srv.buildAutoscalersSnapshot(), "horizontalpodautoscaler/ns1/my-hpa")
}

func TestProcessAutoscalerEvents(t *testing.T) {
	srv := NewKubeMetadataStreamServer(nil, nil)
	ch := srv.subscribeToNamespaceEvents("node1")

	srv.processWmetaEvents([]workloadmeta.Event{{Type: workloadmeta.EventTypeSet, Entity: newTestAutoscaler("app-a")}})
	assertNotified(t, "node1", ch)
	assert.Equal(t, autoscalerEntry{
		namespace:      "ns1",
		name:           "my-hpa",
		autoscalerKind: workloadmeta.AutoscalerKindHPA,
		targetKind:     workloadmeta.AutoscalerTargetDeployment,
		targetName:     "app-a",
	}, srv.buildAutoscalersSnapshot()["horizontalpodautoscaler/ns1/my-hpa"])

	// Setting the same autoscaler again doesn't produce a diff
	srv.processWmetaEvents([]workloadmeta.Event{{Type: workloadmeta.EventTypeSet, Entity: newTestAutoscaler("app-a")}})
	assertNotNotified(t, "node1", ch)

	// Target change
	srv.processWmetaEvents([]workloadmeta.Event{{Type: workloadmeta.EventTypeSet, Entity: newTestAutoscaler("app-b")}})
	assertNotified(t, "node1", ch)
	assert.Equal(t, "app-b", srv.buildAutoscalersSnapshot()["horizontalpodautoscaler/ns1/my-hpa"].targetName)

	srv.processWmetaEvents([]workloadmeta.Event{{Type: workloadmeta.EventTypeUnset, Entity: newTestAutoscaler("app-b")}})
	assertNotified(t, "node1", ch)
	assert.Empty(t, srv.buildAutoscalersSnapshot())
}

func TestComputeAutoscalerDiff(t *testing.T) {
	old := map[string]autoscalerEntry{
		"horizontalpodautoscaler/ns1/hpa-a": {
			namespace:      "ns1",
			name:           "hpa-a",
			autoscalerKind: workloadmeta.AutoscalerKindHPA,
			targetKind:     workloadmeta.AutoscalerTargetDeployment,
			targetName:     "app-a",
		},
		"verticalpodautoscaler/ns1/vpa-a": {
			namespace:      "ns1",
			name:           "vpa-a",
			autoscalerKind: workloadmeta.AutoscalerKindVPA,
			targetKind:     workloadmeta.AutoscalerTargetStatefulSet,
			targetName:     "sts-a",
		},
		"watermarkpodautoscaler/ns1/wpa-a": {
			namespace:      "ns1",
			name:           "wpa-a",
			autoscalerKind: workloadmeta.AutoscalerKindWPA,
			targetKind:     workloadmeta.AutoscalerTargetDeployment,
			targetName:     "app-a",
		},
	}
	current := map[string]autoscalerEntry{
		"horizontalpodautoscaler/ns1/hpa-a": { // Changed
			namespace:      "ns1",
			name:           "hpa-a",
			autoscalerKind: workloadmeta.AutoscalerKindHPA,
			targetKind:     workloadmeta.AutoscalerTargetArgoRollout,
			targetName:     "rollout-a",
		},
		"watermarkpodautoscaler/ns1/wpa-a": old["watermarkpodautoscaler/ns1/wpa-a"], // Same as before
		"datadogpodautoscaler/ns1/dpa-a": { // New
			namespace:      "ns1",
			name:           "dpa-a",
			autoscalerKind: workloadmeta.AutoscalerKindDPA,
			targetKind:     workloadmeta.AutoscalerTargetDeployment,
			targetName:     "app-b",
		},
		// verticalpodautoscaler/ns1/vpa-a no longer exists
	}

	diff := computeAutoscalerDiff(old, current)

	assert.ElementsMatch(t, []*pb.KubernetesAutoscaler{
		{
			Namespace:      "ns1",
			Name:           "hpa-a",
			AutoscalerKind: "horizontalpodautoscaler",
			TargetKind:     "argo_rollout",
			TargetName:     "rollout-a",
			Type:           pb.KubeMetadataEventType_SET,
		},
		{
			Namespace:      "ns1",
			Name:           "dpa-a",
			AutoscalerKind: "datadogpodautoscaler",
			TargetKind:     "deployment",
			TargetName:     "app-b",
			Type:           pb.KubeMetadataEventType_SET,
		},
		{
			Namespace:      "ns1",
			Name:           "vpa-a",
			AutoscalerKind: "verticalpodautoscaler",
			TargetKind:     "statefulset",
			TargetName:     "sts-a",
			Type:           pb.KubeMetadataEventType_UNSET,
		},
	}, diff)
}

func TestFullStateResponse(t *testing.T) {
	pods := map[string]podServiceEntry{
		"ns1/pod1": {
			namespace: "ns1",
			podName:   "pod1",
			services:  sets.New("svc1"),
		},
	}
	metadata := newMetadataSnapshot()
	metadata.namespaces["ns1"] = namespaceEntry{
		labels:      map[string]string{"l1": "v1"},
		annotations: map[string]string{"a1": "v2"},
	}
	metadata.kueueResourceFlavors["a100"] = kueueResourceFlavorEntry{
		name:               "a100",
		nodeAffinityLabels: map[string]string{"nvidia.com/gpu.product": "NVIDIA-A100-SXM4-40GB"},
	}
	kueueWorkloads := map[string]kueueWorkloadEntry{}
	kueueWorkloads["team-a/job-sample"] = kueueWorkloadEntry{
		namespace:        "team-a",
		name:             "job-sample",
		queueName:        "gpu",
		clusterQueueName: "team-a-gpu",
		labels:           map[string]string{"team": "eng"},
		podSetAssignments: []kueuePodSetAssignmentEntry{
			{name: "main", flavors: map[string]string{"nvidia.com/gpu": "a100"}},
		},
	}
	kaiPodGroups := map[string]kaiPodGroupEntry{
		"team-a/pg": {
			namespace: "team-a",
			name:      "pg",
			queueName: "queue-a",
		},
	}
	metadata.autoscalers["horizontalpodautoscaler/ns1/my-hpa"] = autoscalerEntry{
		namespace:      "ns1",
		name:           "my-hpa",
		autoscalerKind: workloadmeta.AutoscalerKindHPA,
		targetKind:     workloadmeta.AutoscalerTargetDeployment,
		targetName:     "app-a",
	}

	resp := fullStateResponse(pods, metadata, nodeMetadataState{kaiPodGroups: kaiPodGroups, kueueWorkloads: kueueWorkloads})

	expected := &pb.KubeMetadataStreamResponse{
		IsFullState: true,
		Mappings: []*pb.PodServiceMapping{
			{
				Namespace:    "ns1",
				PodName:      "pod1",
				ServiceNames: []string{"svc1"},
				Type:         pb.KubeMetadataEventType_SET,
			},
		},
		NamespaceMetadata: []*pb.NamespaceMetadata{
			{
				Namespace:   "ns1",
				Labels:      map[string]string{"l1": "v1"},
				Annotations: map[string]string{"a1": "v2"},
				Type:        pb.KubeMetadataEventType_SET,
			},
		},
		KueueResourceFlavors: []*pb.KueueResourceFlavor{
			{
				Name:               "a100",
				NodeAffinityLabels: map[string]string{"nvidia.com/gpu.product": "NVIDIA-A100-SXM4-40GB"},
				Type:               pb.KubeMetadataEventType_SET,
			},
		},
		KueueWorkloads: []*pb.KueueWorkload{
			{
				Namespace:    "team-a",
				Name:         "job-sample",
				Queue:        "gpu",
				ClusterQueue: "team-a-gpu",
				Labels:       map[string]string{"team": "eng"},
				PodSetAssignments: []*pb.KueuePodSetAssignment{
					{Name: "main", Flavors: map[string]string{"nvidia.com/gpu": "a100"}},
				},
				Type: pb.KubeMetadataEventType_SET,
			},
		},
		KaiPodGroups: []*pb.KAIPodGroup{
			{
				Namespace: "team-a",
				Name:      "pg",
				Queue:     "queue-a",
				Type:      pb.KubeMetadataEventType_SET,
			},
		},
		KubernetesAutoscalers: []*pb.KubernetesAutoscaler{
			{
				Namespace:      "ns1",
				Name:           "my-hpa",
				AutoscalerKind: "horizontalpodautoscaler",
				TargetKind:     "deployment",
				TargetName:     "app-a",
				Type:           pb.KubeMetadataEventType_SET,
			},
		},
	}

	assert.True(t, proto.Equal(expected, resp))
}

func TestMetadataUpdatesSince(t *testing.T) {
	srv := NewKubeMetadataStreamServer(nil, nil)
	ch := srv.subscribeToNamespaceEvents("node1")
	events := []workloadmeta.Event{testSharedMetadataEvent("first", workloadmeta.EventTypeSet)}
	srv.processWmetaEvents(events)
	assertNotified(t, "node1", ch)

	initial, version := srv.buildMetadataSnapshotWithVersion()
	assert.Equal(t, uint64(1), version)
	assert.Equal(t, "first", initial.namespaces["ns-shared"].labels["version"])
	updates, version, ok := srv.metadataUpdatesSince(0)
	require.True(t, ok)
	require.Len(t, updates, 1)
	assert.Equal(t, uint64(1), version)
	assert.False(t, updates[0].IsFullState)
	assert.Len(t, updates[0].NamespaceMetadata, 1)
	first := updates[0]

	// Identical state neither advances the journal nor wakes subscribers.
	srv.processWmetaEvents(events)
	updates, version, ok = srv.metadataUpdatesSince(version)
	require.True(t, ok)
	assert.Empty(t, updates)
	assert.Equal(t, uint64(1), version)
	assertNotNotified(t, "node1", ch)

	srv.processWmetaEvents([]workloadmeta.Event{testSharedMetadataEvent("second", workloadmeta.EventTypeSet)})
	fastUpdates, fastVersion, ok := srv.metadataUpdatesSince(version)
	require.True(t, ok)
	require.Len(t, fastUpdates, 1)
	assert.Equal(t, uint64(2), fastVersion)

	// A slow client coalesces notifications, but must still see the deletion
	// followed by recreation. A fast client's cursor is independent.
	srv.processWmetaEvents([]workloadmeta.Event{testSharedMetadataEvent("second", workloadmeta.EventTypeUnset)})
	srv.processWmetaEvents([]workloadmeta.Event{testSharedMetadataEvent("third", workloadmeta.EventTypeSet)})
	slowUpdates, slowVersion, ok := srv.metadataUpdatesSince(version)
	require.True(t, ok)
	require.Len(t, slowUpdates, 3)
	assert.Equal(t, uint64(4), slowVersion)
	assert.Same(t, fastUpdates[0], slowUpdates[0], "clients share the same precomputed response")
	assert.Equal(t, "second", slowUpdates[0].NamespaceMetadata[0].Labels["version"])
	assert.Equal(t, pb.KubeMetadataEventType_UNSET, slowUpdates[1].NamespaceMetadata[0].Type)
	assert.Equal(t, "third", slowUpdates[2].NamespaceMetadata[0].Labels["version"])
	assert.Equal(t, "first", first.NamespaceMetadata[0].Labels["version"], "published responses remain immutable")

	fastUpdates, fastVersion, ok = srv.metadataUpdatesSince(fastVersion)
	require.True(t, ok)
	require.Len(t, fastUpdates, 2)
	assert.Equal(t, slowVersion, fastVersion)
	assert.Same(t, slowUpdates[1], fastUpdates[0])
	assert.Same(t, slowUpdates[2], fastUpdates[1])
}

func TestMetadataUpdatesSinceHistoryOverflow(t *testing.T) {
	srv := NewKubeMetadataStreamServer(nil, nil)
	for i := 1; i <= metadataHistorySize; i++ {
		srv.processWmetaEvents([]workloadmeta.Event{testSharedMetadataEvent(strconv.Itoa(i), workloadmeta.EventTypeSet)})
	}
	updates, version, ok := srv.metadataUpdatesSince(0)
	require.True(t, ok, "the oldest retained cursor is still valid")
	require.Len(t, updates, metadataHistorySize)
	assert.Equal(t, uint64(metadataHistorySize), version)
	first := updates[0]

	srv.processWmetaEvents([]workloadmeta.Event{testSharedMetadataEvent("latest", workloadmeta.EventTypeSet)})
	_, _, ok = srv.metadataUpdatesSince(0)
	assert.False(t, ok, "an overwritten cursor must request a full state")
	updates, version, ok = srv.metadataUpdatesSince(1)
	require.True(t, ok)
	require.Len(t, updates, metadataHistorySize)
	assert.Equal(t, uint64(metadataHistorySize+1), version)
	assert.Equal(t, "2", updates[0].NamespaceMetadata[0].Labels["version"])
	assert.Equal(t, "latest", updates[len(updates)-1].NamespaceMetadata[0].Labels["version"])
	assert.Equal(t, "1", first.NamespaceMetadata[0].Labels["version"], "overwriting history cannot mutate in-flight responses")
}

func TestNodeAutoscalers(t *testing.T) {
	srv := NewKubeMetadataStreamServer(nil, nil)
	srv.autoscalersPerNodeEnabled = true

	// web runs on node1 and db on node2.
	srv.processWmetaEvents([]workloadmeta.Event{
		testDeploymentPodEvent(workloadmeta.EventTypeSet, "web-0", "node1", "web"),
		testDeploymentPodEvent(workloadmeta.EventTypeSet, "db-0", "node2", "db"),
	})

	node1Ch := srv.subscribeToNamespaceEvents("node1")
	node2Ch := srv.subscribeToNamespaceEvents("node2")
	node1 := srv.buildNodeMetadataState("node1")
	node2 := srv.buildNodeMetadataState("node2")
	_, version := srv.buildMetadataSnapshotWithVersion()
	// updates returns the autoscaler changes sent to the node since last, and
	// moves last forward.
	updates := func(nodeName string, last *nodeMetadataState) map[string]pb.KubeMetadataEventType {
		t.Helper()
		current := srv.nodeMetadataStateSince(nodeName, *last)
		diff := current.diffResponse(*last)
		*last = current
		if diff == nil {
			return nil
		}
		return autoscalerEvents(diff.KubernetesAutoscalers)
	}

	// my-hpa is created for web: only node1 gets it, and the shared diffs
	// don't have it.
	srv.processWmetaEvents([]workloadmeta.Event{{Type: workloadmeta.EventTypeSet, Entity: newTestAutoscaler("web")}})
	assertNotified(t, "node1", node1Ch)
	assertNotNotified(t, "node2", node2Ch)
	assert.Equal(
		t,
		map[string]pb.KubeMetadataEventType{"my-hpa": pb.KubeMetadataEventType_SET},
		updates("node1", &node1),
	)
	shared, _, ok := srv.metadataUpdatesSince(version)
	require.True(t, ok)
	assert.Empty(t, shared)

	// my-hpa is set again, unchanged: node1 doesn't wake up.
	srv.processWmetaEvents([]workloadmeta.Event{{Type: workloadmeta.EventTypeSet, Entity: newTestAutoscaler("web")}})
	assertNotNotified(t, "node1", node1Ch)
	assert.Nil(t, updates("node1", &node1))

	// web-vpa also targets web, and is then deleted: node1 gets it and loses
	// it, and keeps my-hpa.
	webVPA := &workloadmeta.KubernetesAutoscaler{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesAutoscaler,
			ID:   "verticalpodautoscaler/ns1/web-vpa",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      "web-vpa",
			Namespace: "ns1",
		},
		AutoscalerKind: workloadmeta.AutoscalerKindVPA,
		TargetKind:     workloadmeta.AutoscalerTargetDeployment,
		TargetName:     "web",
	}
	srv.processWmetaEvents([]workloadmeta.Event{{Type: workloadmeta.EventTypeSet, Entity: webVPA}})
	assertNotified(t, "node1", node1Ch)
	assert.Equal(
		t,
		map[string]pb.KubeMetadataEventType{"web-vpa": pb.KubeMetadataEventType_SET},
		updates("node1", &node1),
	)
	srv.processWmetaEvents([]workloadmeta.Event{{Type: workloadmeta.EventTypeUnset, Entity: webVPA}})
	assertNotified(t, "node1", node1Ch)
	assert.Equal(
		t,
		map[string]pb.KubeMetadataEventType{"web-vpa": pb.KubeMetadataEventType_UNSET},
		updates("node1", &node1),
	)
	assert.Equal(t, []string{"horizontalpodautoscaler/ns1/my-hpa"}, slices.Collect(maps.Keys(node1.autoscalers)))

	// my-hpa is retargeted to db: node1 loses it and node2 gets it.
	srv.processWmetaEvents([]workloadmeta.Event{{Type: workloadmeta.EventTypeSet, Entity: newTestAutoscaler("db")}})
	assertNotified(t, "node1", node1Ch)
	assertNotified(t, "node2", node2Ch)
	assert.Equal(
		t,
		map[string]pb.KubeMetadataEventType{"my-hpa": pb.KubeMetadataEventType_UNSET},
		updates("node1", &node1),
	)
	assert.Equal(
		t,
		map[string]pb.KubeMetadataEventType{"my-hpa": pb.KubeMetadataEventType_SET},
		updates("node2", &node2),
	)

	// A db pod lands on node1: node1 gets my-hpa.
	srv.processWmetaEvents([]workloadmeta.Event{testDeploymentPodEvent(workloadmeta.EventTypeSet, "db-1", "node1", "db")})
	assertNotified(t, "node1", node1Ch)
	assert.Equal(
		t,
		map[string]pb.KubeMetadataEventType{"my-hpa": pb.KubeMetadataEventType_SET},
		updates("node1", &node1),
	)

	// The db pod leaves node1: node1 loses my-hpa.
	srv.processWmetaEvents([]workloadmeta.Event{testDeploymentPodEvent(workloadmeta.EventTypeUnset, "db-1", "node1", "db")})
	assertNotified(t, "node1", node1Ch)
	assert.Equal(
		t,
		map[string]pb.KubeMetadataEventType{"my-hpa": pb.KubeMetadataEventType_UNSET},
		updates("node1", &node1),
	)

	// A pod of cache, which has no autoscaler, lands on node1: node1 wakes up
	// but has nothing to update.
	srv.processWmetaEvents([]workloadmeta.Event{testDeploymentPodEvent(workloadmeta.EventTypeSet, "cache-0", "node1", "cache")})
	assertNotified(t, "node1", node1Ch)
	assert.Nil(t, updates("node1", &node1))

	// my-hpa is deleted: only node2 had it, and nothing is left in the index.
	srv.processWmetaEvents([]workloadmeta.Event{{Type: workloadmeta.EventTypeUnset, Entity: newTestAutoscaler("db")}})
	assertNotNotified(t, "node1", node1Ch)
	assertNotified(t, "node2", node2Ch)
	assert.Equal(
		t,
		map[string]pb.KubeMetadataEventType{"my-hpa": pb.KubeMetadataEventType_UNSET},
		updates("node2", &node2),
	)
	assert.Empty(t, srv.autoscalersByWorkload)
}

func TestStreamKubeMetadata_AutoscalersPerNode(t *testing.T) {
	wmetaMock, store := newTestWmetaAndStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := NewKubeMetadataStreamServer(store, wmetaMock)
	srv.autoscalersPerNodeEnabled = true
	srv.Start(ctx)

	// web-hpa targets the web deployment, and db-hpa the db deployment.
	wmetaMock.Set(&workloadmeta.KubernetesAutoscaler{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesAutoscaler,
			ID:   "horizontalpodautoscaler/ns1/web-hpa",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      "web-hpa",
			Namespace: "ns1",
		},
		AutoscalerKind: workloadmeta.AutoscalerKindHPA,
		TargetKind:     workloadmeta.AutoscalerTargetDeployment,
		TargetName:     "web",
	})
	wmetaMock.Set(&workloadmeta.KubernetesAutoscaler{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesAutoscaler,
			ID:   "horizontalpodautoscaler/ns1/db-hpa",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      "db-hpa",
			Namespace: "ns1",
		},
		AutoscalerKind: workloadmeta.AutoscalerKindHPA,
		TargetKind:     workloadmeta.AutoscalerTargetDeployment,
		TargetName:     "db",
	})

	// node1 connects before any pod is known: its full state has no autoscalers.
	next := startTestStream(t, srv, "node1", nil)
	resp := next()
	assert.True(t, resp.IsFullState)
	assert.Empty(t, resp.KubernetesAutoscalers)

	// web runs on node1 and db on node2: node1 only gets web-hpa, in a diff.
	wmetaMock.Notify([]workloadmeta.CollectorEvent{
		testDeploymentPodCollectorEvent("web-0", "node1", "web"),
		testDeploymentPodCollectorEvent("db-0", "node2", "db"),
	})
	resp = next()
	assert.False(t, resp.IsFullState)
	assert.Equal(
		t,
		map[string]pb.KubeMetadataEventType{"web-hpa": pb.KubeMetadataEventType_SET},
		autoscalerEvents(resp.KubernetesAutoscalers),
	)

	// node2 connects once the pods are known: its full state only has db-hpa.
	resp = startTestStream(t, srv, "node2", nil)()
	assert.True(t, resp.IsFullState)
	assert.Equal(
		t,
		map[string]pb.KubeMetadataEventType{"db-hpa": pb.KubeMetadataEventType_SET},
		autoscalerEvents(resp.KubernetesAutoscalers),
	)

	// A db pod lands on node1: node1 gets db-hpa, in a diff.
	wmetaMock.Notify([]workloadmeta.CollectorEvent{testDeploymentPodCollectorEvent("db-1", "node1", "db")})
	resp = next()
	assert.False(t, resp.IsFullState)
	assert.Equal(
		t,
		map[string]pb.KubeMetadataEventType{"db-hpa": pb.KubeMetadataEventType_SET},
		autoscalerEvents(resp.KubernetesAutoscalers),
	)
}

// testSharedMetadataEvent returns an event for a namespace whose labels carry
// version, to drive the shared history.
func testSharedMetadataEvent(version string, eventType workloadmeta.EventType) workloadmeta.Event {
	return workloadmeta.Event{
		Type: eventType,
		Entity: &workloadmeta.KubernetesMetadata{
			EntityMeta: workloadmeta.EntityMeta{
				Name:   "ns-shared",
				Labels: map[string]string{"version": version},
			},
		},
	}
}

func testNamespaceSetEvents() []workloadmeta.Event {
	return []workloadmeta.Event{
		{
			Type: workloadmeta.EventTypeSet,
			Entity: &workloadmeta.KubernetesMetadata{
				EntityMeta: workloadmeta.EntityMeta{
					Name:   "ns1",
					Labels: map[string]string{"l1": "v1"},
				},
			},
		},
	}
}

func newTestAutoscaler(targetName string) *workloadmeta.KubernetesAutoscaler {
	return &workloadmeta.KubernetesAutoscaler{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesAutoscaler,
			ID:   "horizontalpodautoscaler/ns1/my-hpa",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      "my-hpa",
			Namespace: "ns1",
		},
		AutoscalerKind: workloadmeta.AutoscalerKindHPA,
		TargetKind:     workloadmeta.AutoscalerTargetDeployment,
		TargetName:     targetName,
	}
}

func testDeploymentPodEvent(eventType workloadmeta.EventType, uid, nodeName, deployment string) workloadmeta.Event {
	return workloadmeta.Event{
		Type: eventType,
		Entity: &workloadmeta.KubernetesPod{
			EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: uid},
			EntityMeta: workloadmeta.EntityMeta{Name: uid, Namespace: "ns1"},
			Owners: []workloadmeta.KubernetesPodOwner{
				{
					Kind: kubernetes.ReplicaSetKind,
					Name: deployment + "-6d4b5c7f9",
				},
			},
			NodeName: nodeName,
		},
	}
}

func testDeploymentPodCollectorEvent(uid, nodeName, deployment string) workloadmeta.CollectorEvent {
	return workloadmeta.CollectorEvent{
		Type:   workloadmeta.EventTypeSet,
		Source: workloadmeta.SourceKubeAPIServer,
		Entity: &workloadmeta.KubernetesPod{
			EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: uid},
			EntityMeta: workloadmeta.EntityMeta{Name: uid, Namespace: "ns1"},
			Owners: []workloadmeta.KubernetesPodOwner{
				{
					Kind: kubernetes.ReplicaSetKind,
					Name: deployment + "-6d4b5c7f9",
				},
			},
			NodeName: nodeName,
		},
	}
}

func autoscalerEvents(autoscalers []*pb.KubernetesAutoscaler) map[string]pb.KubeMetadataEventType {
	events := make(map[string]pb.KubeMetadataEventType, len(autoscalers))
	for _, autoscaler := range autoscalers {
		events[autoscaler.Name] = autoscaler.Type
	}
	return events
}

func assertNotified(t *testing.T, name string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(1 * time.Second):
		t.Fatalf("%s subscriber was not notified", name)
	}
}

func assertNotNotified(t *testing.T, name string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("%s subscriber was notified but should not have been", name)
	case <-time.After(50 * time.Millisecond):
	}
}

// mockStream implements pb.AgentSecure_StreamKubeMetadataServer for testing.
type mockStream struct {
	ctx      context.Context
	sent     []*pb.KubeMetadataStreamResponse
	sendErr  error
	sendFunc func(*pb.KubeMetadataStreamResponse) error // optional per-call control
}

func (m *mockStream) Send(resp *pb.KubeMetadataStreamResponse) error {
	if m.sendFunc != nil {
		return m.sendFunc(resp)
	}
	if m.sendErr != nil {
		return m.sendErr
	}
	m.sent = append(m.sent, resp)
	return nil
}

func (m *mockStream) Context() context.Context     { return m.ctx }
func (m *mockStream) SetHeader(metadata.MD) error  { return nil }
func (m *mockStream) SendHeader(metadata.MD) error { return nil }
func (m *mockStream) SetTrailer(metadata.MD)       {}
func (m *mockStream) SendMsg(interface{}) error    { return nil }
func (m *mockStream) RecvMsg(interface{}) error    { return nil }

// newKAIStreamTestServer returns a server with the "local" PodGroup on node1
// and the "remote" PodGroup on node2.
func newKAIStreamTestServer() *KubeMetadataStreamServer {
	srv := NewKubeMetadataStreamServer(controllers.GetGlobalMetaBundleStore(), nil)
	srv.processWmetaEvents([]workloadmeta.Event{
		testKAIPodGroupEvent(workloadmeta.EventTypeSet, "team-a", "local", "queue-a"),
		testKAIPodGroupEvent(workloadmeta.EventTypeSet, "team-a", "remote", "queue-a"),
		testKAIPodEvent(workloadmeta.EventTypeSet, "p1", "team-a", "node1", "local"),
		testKAIPodEvent(workloadmeta.EventTypeSet, "p2", "team-a", "node2", "remote"),
	})
	return srv
}

// startTestStream streams to nodeName until the test ends and returns a
// function that waits for the next response. beforeSend, if set, is called
// with the number of the send before each one.
func startTestStream(t *testing.T, srv *KubeMetadataStreamServer, nodeName string, beforeSend func(send int)) func() *pb.KubeMetadataStreamResponse {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	sent := make(chan *pb.KubeMetadataStreamResponse, 16)
	sends := 0
	stream := &mockStream{
		ctx: ctx,
		sendFunc: func(resp *pb.KubeMetadataStreamResponse) error {
			sends++
			if beforeSend != nil {
				beforeSend(sends)
			}
			sent <- resp
			return nil
		},
	}
	done := make(chan error)
	go func() {
		done <- srv.StreamKubeMetadata(&pb.KubeMetadataStreamRequest{NodeName: nodeName}, stream)
	}()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})

	return func() *pb.KubeMetadataStreamResponse {
		t.Helper()
		select {
		case resp := <-sent:
			return resp
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for a stream response")
			return nil
		}
	}
}

func TestStreamKueueWorkloadsScopedToNodeByPodUID(t *testing.T) {
	for _, workloadFirst := range []bool{false, true} {
		t.Run("workloadFirst="+strconv.FormatBool(workloadFirst), func(t *testing.T) {
			wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				core.MockBundle(),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))
			srv := NewKubeMetadataStreamServer(controllers.GetGlobalMetaBundleStore(), wmeta)
			srv.kueueEnabled = true
			process := func(kind workloadmeta.EventType, entity workloadmeta.Entity) {
				t.Helper()
				// Subscribers see the store updated before their event arrives.
				if kind == workloadmeta.EventTypeSet {
					wmeta.Set(entity)
				} else {
					wmeta.Unset(entity)
				}
				srv.processWmetaEvents([]workloadmeta.Event{{Type: kind, Entity: entity}})
			}
			pod := testKueuePodEvent(workloadmeta.EventTypeSet, "pod-uid", "team-a", "node1", "", false).Entity.(*workloadmeta.KubernetesPod)
			pod.Labels[kubernetes.KueueManagedLabelKey] = "true"
			workload := testNamedKueueWorkloadEvent(workloadmeta.EventTypeSet, "team-a", "plain-pod", "queue").Entity.(*workloadmeta.KubernetesKueueWorkload)
			workload.Labels = map[string]string{kubernetes.KueueJobUIDLabelKey: pod.ID}
			// An identical UID claim in another namespace must not be sent.
			foreign := workload.DeepCopy().(*workloadmeta.KubernetesKueueWorkload)
			foreign.ID, foreign.Name, foreign.Namespace = "team-b/foreign", "foreign", "team-b"
			process(workloadmeta.EventTypeSet, foreign)

			if workloadFirst {
				process(workloadmeta.EventTypeSet, workload)
			}
			process(workloadmeta.EventTypeSet, pod)
			next := startTestStream(t, srv, "node1", nil)
			initial := next()
			require.True(t, initial.IsFullState)
			checkWorkload := func(response *pb.KubeMetadataStreamResponse, kind pb.KubeMetadataEventType) {
				t.Helper()
				require.Len(t, response.KueueWorkloads, 1)
				assert.Equal(t, workload.Name, response.KueueWorkloads[0].Name)
				assert.Equal(t, kind, response.KueueWorkloads[0].Type)
				if kind == pb.KubeMetadataEventType_SET {
					assert.Equal(t, pod.ID, response.KueueWorkloads[0].Labels[kubernetes.KueueJobUIDLabelKey])
				}
			}
			if workloadFirst {
				checkWorkload(initial, pb.KubeMetadataEventType_SET)
			} else {
				require.Empty(t, initial.KueueWorkloads)
				process(workloadmeta.EventTypeSet, workload)
				checkWorkload(next(), pb.KubeMetadataEventType_SET)
			}
			assert.Empty(t, srv.buildNodeMetadataState("unrelated-node").kueueWorkloads)

			// An ambiguous UID removes the streamed Workload; deleting the
			// duplicate restores it without another pod event.
			duplicate := workload.DeepCopy().(*workloadmeta.KubernetesKueueWorkload)
			duplicate.ID, duplicate.Name = "team-a/duplicate", "duplicate"
			process(workloadmeta.EventTypeSet, duplicate)
			checkWorkload(next(), pb.KubeMetadataEventType_UNSET)
			process(workloadmeta.EventTypeUnset, &workloadmeta.KubernetesKueueWorkload{EntityID: duplicate.EntityID})
			checkWorkload(next(), pb.KubeMetadataEventType_SET)

			// Workload removal also accepts an ID-only event, and recreation
			// restores routing through the UID already stored on the pod.
			process(workloadmeta.EventTypeUnset, &workloadmeta.KubernetesKueueWorkload{EntityID: workload.EntityID})
			checkWorkload(next(), pb.KubeMetadataEventType_UNSET)
			assert.Empty(t, srv.kueueWorkloadIndex.nodeKeys)
			assert.Empty(t, srv.kueueWorkloadIndex.keyNodes)
			process(workloadmeta.EventTypeSet, workload)
			checkWorkload(next(), pb.KubeMetadataEventType_SET)

			// Moving the pod removes the old node's Workload and exposes it
			// only to the new node. Unmanaged and recreated pods cannot claim it.
			moved := pod.DeepCopy().(*workloadmeta.KubernetesPod)
			moved.NodeName = "node2"
			process(workloadmeta.EventTypeSet, moved)
			checkWorkload(next(), pb.KubeMetadataEventType_UNSET)
			assert.ElementsMatch(t, []string{workload.ID}, kueueWorkloadKeys(srv.buildNodeMetadataState("node2").kueueWorkloads))
			unmanaged := moved.DeepCopy().(*workloadmeta.KubernetesPod)
			delete(unmanaged.Labels, kubernetes.KueueManagedLabelKey)
			process(workloadmeta.EventTypeSet, unmanaged)
			assert.Empty(t, srv.buildNodeMetadataState("node2").kueueWorkloads)
			process(workloadmeta.EventTypeUnset, &workloadmeta.KubernetesPod{EntityID: moved.EntityID})
			recreated := pod.DeepCopy().(*workloadmeta.KubernetesPod)
			recreated.ID = "new-pod-uid"
			process(workloadmeta.EventTypeSet, recreated)
			assert.Empty(t, srv.buildNodeMetadataState("node1").kueueWorkloads)
			assert.Empty(t, srv.pods)
			assert.Empty(t, srv.kueueWorkloadIndex.nodeKeys)
			assert.Empty(t, srv.kueueWorkloadIndex.keyNodes)
		})
	}
}

func TestKueueWorkloadsScopedToNodeByExplicitReferences(t *testing.T) {
	for _, tt := range []struct {
		name        string
		labels      map[string]string
		annotations map[string]string
	}{
		{name: "admission annotation", annotations: map[string]string{kubernetes.KueueWorkloadAnnotationKey: "workload"}},
		{name: "prebuilt label", labels: map[string]string{kubernetes.KueuePrebuiltWorkloadNameKey: "workload"}},
		{name: "prebuilt annotation", annotations: map[string]string{kubernetes.KueuePrebuiltWorkloadNameKey: "workload"}},
		{name: "pod-group label", labels: map[string]string{kubernetes.KueuePodGroupNameLabelKey: "workload"}},
		{name: "pod-group annotation", annotations: map[string]string{kubernetes.KueuePodGroupNameLabelKey: "workload"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := NewKubeMetadataStreamServer(nil, nil)
			srv.kueueEnabled = true
			// Index an explicit name even before the Workload is collected.
			pod := &workloadmeta.KubernetesPod{
				EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "pod"},
				EntityMeta: workloadmeta.EntityMeta{Namespace: "team-a", Labels: tt.labels, Annotations: tt.annotations},
				NodeName:   "node1",
			}
			srv.processWmetaEvents([]workloadmeta.Event{{Type: workloadmeta.EventTypeSet, Entity: pod}})
			srv.processWmetaEvents([]workloadmeta.Event{testNamedKueueWorkloadEvent(workloadmeta.EventTypeSet, "team-a", "workload", "queue")})
			assert.ElementsMatch(t, []string{"team-a/workload"}, kueueWorkloadKeys(srv.buildNodeMetadataState("node1").kueueWorkloads))
			assert.Empty(t, srv.buildNodeMetadataState("node2").kueueWorkloads)
		})
	}
}
