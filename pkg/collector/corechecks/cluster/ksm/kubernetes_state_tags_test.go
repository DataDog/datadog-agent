// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package ksm

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	ksmstore "github.com/DataDog/datadog-agent/pkg/kubestatemetrics/store"
)

func TestHostnameAndTagsRoomForCheckTags(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	namespaceID := types.NewEntityID(types.KubernetesMetadata, string(util.GenerateKubeMetadataEntityID("", "namespaces", "", "default")))
	fakeTagger.SetTags(namespaceID, "workloadmeta-kubernetes_metadata", []string{"team:a", "env:prod", "tier:web"}, nil, nil, nil)

	k := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{
		LabelsMapper: map[string]string{},
		Tags:         []string{"check:a", "check:b", "check:c"},
	}, fakeTagger, nil)
	labels, err := ksmstore.NewLabels(
		[]string{"namespace", "pod", "created_by_kind", "created_by_name"},
		[]string{"default", "app-6768ddc4d-x7k2p", "ReplicaSet", "app-6768ddc4d"},
	)
	require.NoError(t, err)

	_, tags := k.hostnameAndTags("kube_pod_info", labels, newLabelJoiner(nil), nil)
	assert.ElementsMatch(t, []string{
		"namespace:default",
		"pod:app-6768ddc4d-x7k2p",
		"kube_replica_set:app-6768ddc4d",
		"kube_deployment:app",
		"team:a",
		"env:prod",
		"tier:web",
	}, tags)
	// The sender appends the check tags in place
	assert.GreaterOrEqual(t, cap(tags)-len(tags), len(k.instance.Tags))

	// The tags of a series don't share the buffer they are built in
	first, want := tags, slices.Clone(tags)
	other, err := ksmstore.NewLabels([]string{"namespace", "pod"}, []string{"default", "other"})
	require.NoError(t, err)
	_, _ = k.hostnameAndTags("kube_pod_info", other, newLabelJoiner(nil), nil)
	assert.Equal(t, want, first)

	// The namespace tags are cached for the run
	fakeTagger.SetTags(namespaceID, "workloadmeta-kubernetes_metadata", []string{"team:b"}, nil, nil, nil)
	_, tags = k.hostnameAndTags("kube_pod_info", labels, newLabelJoiner(nil), nil)
	assert.Contains(t, tags, "team:a")
	k.resetRunCaches()
	_, tags = k.hostnameAndTags("kube_pod_info", labels, newLabelJoiner(nil), nil)
	assert.Contains(t, tags, "team:b")
	assert.NotContains(t, tags, "team:a")
}

func TestLabelJoinerReusesItsBuffer(t *testing.T) {
	lj := newLabelJoiner(map[string]*joinsConfig{
		"kube_pod_info": {
			labelsToMatch: []string{"namespace", "pod"},
			labelsToGet:   map[string]string{"node": "node"},
		},
	})
	info, err := ksmstore.NewLabels([]string{"namespace", "pod", "node"}, []string{"default", "pod-a", "node-1"})
	require.NoError(t, err)
	lj.insertFamily(ksmstore.DDMetricsFam{Name: "kube_pod_info", ListMetrics: []ksmstore.DDMetric{{Labels: info, Val: 1}}})

	series, err := ksmstore.NewLabels([]string{"namespace", "pod"}, []string{"default", "pod-a"})
	require.NoError(t, err)
	first := lj.matchingLeaves(series)
	require.Len(t, first, 1)
	assert.Equal(t, []label{{key: "node", value: "node-1"}}, first[0].labelsToAdd)
	second := lj.matchingLeaves(series)
	require.Len(t, second, 1)
	assert.Same(t, &first[0], &second[0])

	other, err := ksmstore.NewLabels([]string{"namespace", "pod"}, []string{"default", "pod-b"})
	require.NoError(t, err)
	assert.Empty(t, lj.matchingLeaves(other))
}

func TestHostnameAndTagsCachesJoinedTags(t *testing.T) {
	k := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{
		LabelsMapper: map[string]string{},
	}, taggerfxmock.SetupFakeTagger(t), nil)
	k.clusterNameRFC1123 = "cluster"

	lj := newLabelJoiner(map[string]*joinsConfig{
		"kube_pod_info": {
			labelsToMatch: []string{"pod"},
			labelsToGet: map[string]string{
				"node":            "node",
				"namespace":       "namespace",
				"created_by_kind": "created_by_kind",
				"created_by_name": "created_by_name",
			},
		},
		"kube_pod_status_phase": {
			labelsToMatch: []string{"pod"},
			labelsToGet:   map[string]string{"phase": "phase", "qos_class": "qos_class"},
		},
		"kube_pod_status_reason": {
			labelsToMatch: []string{"pod"},
			labelsToGet:   map[string]string{"reason": "reason"},
		},
	})
	info, err := ksmstore.NewLabels(
		[]string{"pod", "node", "namespace", "created_by_kind", "created_by_name"},
		[]string{"app-6768ddc4d-x7k2p", "node-1", "default", "ReplicaSet", "app-6768ddc4d"},
	)
	require.NoError(t, err)
	phase, err := ksmstore.NewLabels([]string{"pod", "phase", "qos_class"}, []string{"app-6768ddc4d-x7k2p", "Running", "Burstable"})
	require.NoError(t, err)
	reason, err := ksmstore.NewLabels([]string{"pod", "reason"}, []string{"app-6768ddc4d-x7k2p", "Evicted"})
	require.NoError(t, err)
	lj.insertFamily(ksmstore.DDMetricsFam{Name: "kube_pod_info", ListMetrics: []ksmstore.DDMetric{{Labels: info, Val: 1}}})
	lj.insertFamily(ksmstore.DDMetricsFam{Name: "kube_pod_status_phase", ListMetrics: []ksmstore.DDMetric{{Labels: phase, Val: 1}}})
	lj.insertFamily(ksmstore.DDMetricsFam{Name: "kube_pod_status_reason", ListMetrics: []ksmstore.DDMetric{{Labels: reason, Val: 1}}})

	containerTags := func(container string, lMapperOverride map[string]string) (string, []string) {
		labels, err := ksmstore.NewLabels([]string{"pod", "container"}, []string{"app-6768ddc4d-x7k2p", container})
		require.NoError(t, err)
		return k.hostnameAndTags("kube_pod_container_info", labels, lj, lMapperOverride)
	}
	wantTags := func(container, phaseTag string) []string {
		return []string{
			"pod:app-6768ddc4d-x7k2p",
			"container:" + container,
			"node:node-1",
			"namespace:default",
			"kube_replica_set:app-6768ddc4d",
			"kube_deployment:app",
			phaseTag,
			"qos_class:Burstable",
			"reason:Evicted",
		}
	}

	// The series that match the same objects share the tags of their labels,
	// along with the hostname and the owner tags they lead to, from the second
	// of them on
	phaseLeaf := lj.metricsToJoin["kube_pod_status_phase"].tree.labelValues["app-6768ddc4d-x7k2p"].leaf
	for i, container := range []string{"app", "sidecar", "init"} {
		hostname, tags := containerTags(container, podLabelsMapperOverride)
		assert.Equal(t, "node-1-cluster", hostname)
		assert.ElementsMatch(t, wantTags(container, "pod_phase:Running"), tags)
		if i == 0 {
			assert.Same(t, &matchedOnce, phaseLeaf.joined)
		} else {
			assert.NotSame(t, &matchedOnce, phaseLeaf.joined)
		}
	}

	// The tags of the labels depend on the labels mapper override. Those of
	// another override take the place of the previous ones.
	require.Len(t, phaseLeaf.joined.tags, 2)
	phaseTags := &phaseLeaf.joined.tags[0]
	hostname, tags := containerTags("app", nil)
	assert.Equal(t, "node-1-cluster", hostname)
	assert.ElementsMatch(t, wantTags("app", "phase:Running"), tags)
	require.Len(t, phaseLeaf.joined.tags, 2)
	assert.Same(t, phaseTags, &phaseLeaf.joined.tags[0])

	// The tag of a single label isn't cached
	assert.Nil(t, lj.metricsToJoin["kube_pod_status_reason"].tree.labelValues["app-6768ddc4d-x7k2p"].leaf.joined)

	// The joined tags of the leaves that a single series matched are shared,
	// and never written to
	assert.Equal(t, joinedTags{}, matchedOnce)

	hostname, tags = containerTags("app", podLabelsMapperOverride)
	assert.Equal(t, "node-1-cluster", hostname)
	assert.ElementsMatch(t, wantTags("app", "pod_phase:Running"), tags)
}

func TestSameMap(t *testing.T) {
	a := map[string]string{"phase": "pod_phase"}
	b := map[string]string{"phase": "pod_phase"}
	assert.True(t, sameMap(a, a))
	assert.True(t, sameMap(nil, nil))
	assert.False(t, sameMap(a, b))
	assert.False(t, sameMap(a, nil))
}
