// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package ksm

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	ksmstore "github.com/DataDog/datadog-agent/pkg/kubestatemetrics/store"
	"github.com/DataDog/datadog-agent/pkg/util/clusteragent"
)

const testNodeName = "node-a"

type fakeNodeSource struct {
	metadata       *nodeMetadata
	err            error
	calls          int
	annotationKeys []string
}

func (s *fakeNodeSource) nodeMetadata(_ string, annotationKeys []string) (*nodeMetadata, error) {
	s.calls++
	s.annotationKeys = annotationKeys
	return s.metadata, s.err
}

func testNodeMetadata() *nodeMetadata {
	return &nodeMetadata{
		info: clusteragent.NodeSystemInfo{
			KernelVersion:           "6.8.0",
			OSImage:                 "Ubuntu 24.04",
			ContainerRuntimeVersion: "containerd://2.3.7",
			KubeletVersion:          "v1.37.1",
		},
		labels: map[string]string{
			"topology.kubernetes.io/region": "us-east-1",
			"topology.kubernetes.io/zone":   "us-east-1a",
			"example.com/nodePool":          "general",
			"example.com/ignored":           "ignored",
		},
		annotations: map[string]string{"example.com/owner": "containers"},
	}
}

var testNodeTags = []string{
	"kube_region:us-east-1",
	"kube_zone:us-east-1a",
	"kernel_version:6.8.0",
	"os_image:Ubuntu 24.04",
	"container_runtime_version:containerd://2.3.7",
	"kubelet_version:v1.37.1",
	"node_pool:general",
	"node_owner:containers",
}

func newNodeTagsTestCheck(t *testing.T, source nodeMetadataSource, config *KSMConfig) *KSMCheck {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("cluster_agent.enabled", true)
	mockConfig.SetInTest("kubernetes_node_labels_as_tags", map[string]string{"example.com/nodepool": "unused"})

	config.NodeTagsFromClusterAgent = true
	config.PodCollectionMode = nodeKubeletPodCollection
	config.Collectors = []string{"pods"}
	config.LabelsMapper = defaultLabelsMapper()
	config.LabelJoins = defaultLabelJoins()
	config.LabelsAsTags = map[string]map[string]string{"node": {"example.com/nodePool": "node_pool"}}
	config.AnnotationsAsTags = map[string]map[string]string{"node": {"example.com/owner": "node_owner"}}

	check := newKSMCheck(core.NewCheckBase(CheckName), config, taggerfxmock.SetupFakeTagger(t), nil)
	check.isRunningOnNodeAgent = true
	check.setupNodeTags()
	require.NotNil(t, check.nodeTags)
	check.nodeTags.source = source
	check.setupLabelsAndAnnotationsAsTagsFunc()
	return check
}

// podMetrics has series with a node (one sent as is, one aggregated), series of
// a pod that isn't scheduled, and a series without a node label.
func podMetrics() map[string][]ksmstore.DDMetricsFam {
	pod := func(name string, extra map[string]string) ksmstore.DDMetric {
		labels := map[string]string{"namespace": "default", "pod": name, "uid": name + "-uid"}
		for k, v := range extra {
			labels[k] = v
		}
		return ksmstore.DDMetric{Labels: labels, Val: 1}
	}
	return map[string][]ksmstore.DDMetricsFam{
		"kube_pod_info": {{Name: "kube_pod_info", ListMetrics: []ksmstore.DDMetric{
			pod("web", map[string]string{"node": testNodeName}),
			pod("unscheduled", map[string]string{"node": ""}),
		}}},
		"kube_pod_container_effective_resource_requests": {{Name: "kube_pod_container_effective_resource_requests", ListMetrics: []ksmstore.DDMetric{
			pod("web", map[string]string{"node": testNodeName, "container": "app", "resource": "cpu", "unit": "core"}),
		}}},
		"kube_pod_container_status_restarts_total": {{Name: "kube_pod_container_status_restarts_total", ListMetrics: []ksmstore.DDMetric{
			pod("web", map[string]string{"container": "app"}),
		}}},
	}
}

type sentSeries struct {
	name string
	tags []string
}

// runNodeTags does what Run does with the content of the stores.
func runNodeTags(t *testing.T, check *KSMCheck, now time.Time) []sentSeries {
	s := mocksender.NewMockSender(t, check.ID())
	s.SetupAcceptAll()

	metrics := podMetrics()
	lj := newLabelJoiner(check.instance.labelJoins)
	for _, families := range metrics {
		for _, family := range families {
			if check.familyFilter(family) {
				lj.insertFamily(family)
			}
		}
	}
	nodes := map[string]struct{}{}
	addPodNodes(nodes, metrics)
	assert.Equal(t, map[string]struct{}{testNodeName: {}}, nodes)
	check.joinNodeTags(lj, nodes, now)
	check.processMetrics(s, metrics, lj, now)
	check.reportWithheld()

	var sent []sentSeries
	for _, call := range s.Mock.Calls {
		if call.Method == "Gauge" {
			sent = append(sent, sentSeries{call.Arguments.String(0), call.Arguments.Get(3).([]string)})
		}
	}
	return sent
}

// seriesOnNode returns the sent series that depend on the node of a pod.
func seriesOnNode(sent []sentSeries) []sentSeries {
	return slices.DeleteFunc(slices.Clone(sent), func(s sentSeries) bool {
		return s.name != "kubernetes_state.container.cpu_requested" &&
			(s.name != "kubernetes_state.pod.count" || !slices.Contains(s.tags, "node:"+testNodeName))
	})
}

func assertNodeTags(t *testing.T, sent []sentSeries, expected []string) {
	t.Helper()
	series := seriesOnNode(sent)
	require.Len(t, series, 2, "cpu_requested and pod.count must be sent")
	for _, s := range series {
		for _, tag := range testNodeTags {
			assert.Equal(t, slices.Contains(expected, tag), slices.Contains(s.tags, tag), "%s: tag %s in %v", s.name, tag, s.tags)
		}
		assert.NotContains(t, s.tags, "ignored")
	}
}

func TestNodeTags_AddedToSeriesWithANode(t *testing.T) {
	source := &fakeNodeSource{metadata: testNodeMetadata()}
	check := newNodeTagsTestCheck(t, source, &KSMConfig{})

	sent := runNodeTags(t, check, time.Now())

	assertNodeTags(t, sent, testNodeTags)
	// From the default Agent configuration, and from the check instance
	assert.Equal(t, []string{"cluster.k8s.io/machine", "example.com/owner"}, source.annotationKeys)
	assert.Empty(t, check.GetWarnings())
}

func TestNodeTags_WithheldUntilNodeIsKnown(t *testing.T) {
	source := &fakeNodeSource{err: errors.New("403 Forbidden")}
	check := newNodeTagsTestCheck(t, source, &KSMConfig{})
	now := time.Now()

	sent := runNodeTags(t, check, now)
	assert.Empty(t, seriesOnNode(sent))
	// Series that wouldn't get node tags anyway are still sent
	names := []string{}
	for _, s := range sent {
		names = append(names, s.name)
	}
	assert.ElementsMatch(t, []string{"kubernetes_state.pod.count", "kubernetes_state.container.restarts"}, names)
	warnings := check.GetWarnings()
	require.Len(t, warnings, 1)
	assert.ErrorContains(t, warnings[0], "403 Forbidden")

	// Without the fallback they are withheld for as long as it takes
	assert.Empty(t, seriesOnNode(runNodeTags(t, check, now.Add(24*time.Hour))))

	source.metadata, source.err = testNodeMetadata(), nil
	assertNodeTags(t, runNodeTags(t, check, now.Add(25*time.Hour)), testNodeTags)
}

func TestNodeTags_Fallback(t *testing.T) {
	source := &fakeNodeSource{err: errors.New("unavailable")}
	check := newNodeTagsTestCheck(t, source, &KSMConfig{NodeTagsFallback: true, NodeTagsFallbackTimeout: 120})
	now := time.Now()

	assert.Empty(t, seriesOnNode(runNodeTags(t, check, now)))
	assert.Empty(t, seriesOnNode(runNodeTags(t, check, now.Add(119*time.Second))))
	assertNodeTags(t, runNodeTags(t, check, now.Add(120*time.Second)), nil)

	// The tags are added as soon as the node is known
	source.metadata, source.err = testNodeMetadata(), nil
	assertNodeTags(t, runNodeTags(t, check, now.Add(10*time.Minute)), testNodeTags)
}

func TestNodeTags_RefreshAndRetry(t *testing.T) {
	source := &fakeNodeSource{metadata: testNodeMetadata()}
	check := newNodeTagsTestCheck(t, source, &KSMConfig{})
	now := time.Now()

	assertNodeTags(t, runNodeTags(t, check, now), testNodeTags)
	assertNodeTags(t, runNodeTags(t, check, now.Add(nodeTagsRefreshInterval-time.Second)), testNodeTags)
	assert.Equal(t, 1, source.calls, "the cached metadata is used until the refresh interval")

	// Failed refreshes keep the known tags and are retried with a backoff
	source.err = errors.New("unavailable")
	now = now.Add(nodeTagsRefreshInterval)
	for i, delay := range []time.Duration{15 * time.Second, 30 * time.Second, time.Minute, time.Minute} {
		assertNodeTags(t, runNodeTags(t, check, now), testNodeTags)
		assertNodeTags(t, runNodeTags(t, check, now.Add(delay-time.Second)), testNodeTags)
		assert.Equal(t, i+2, source.calls)
		now = now.Add(delay)
	}

	source.err = nil
	source.metadata = testNodeMetadata()
	source.metadata.info.KubeletVersion = "v1.38.0"
	for _, s := range seriesOnNode(runNodeTags(t, check, now)) {
		assert.Contains(t, s.tags, "kubelet_version:v1.38.0")
		assert.NotContains(t, s.tags, "kubelet_version:v1.37.1")
	}
	assert.Empty(t, check.GetWarnings())
}

func TestNodeTags_Disabled(t *testing.T) {
	check := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{
		LabelsMapper:      defaultLabelsMapper(),
		LabelJoins:        defaultLabelJoins(),
		PodCollectionMode: nodeKubeletPodCollection,
	}, taggerfxmock.SetupFakeTagger(t), nil)
	check.isRunningOnNodeAgent = true
	check.setupNodeTags()
	check.setupLabelsAndAnnotationsAsTagsFunc()

	require.Nil(t, check.nodeTags)
	assertNodeTags(t, runNodeTags(t, check, time.Now()), nil)
}

func TestSetupNodeTags(t *testing.T) {
	tests := []struct {
		name                string
		config              KSMConfig
		onNodeAgent         bool
		clusterAgentEnabled bool
		expectEnabled       bool
		expectedFallback    time.Duration
	}{
		{"flag off", KSMConfig{PodCollectionMode: nodeKubeletPodCollection}, true, true, false, 0},
		{"withhold by default", KSMConfig{PodCollectionMode: nodeKubeletPodCollection, Collectors: []string{"pods"}, NodeTagsFromClusterAgent: true}, true, true, true, 0},
		{"timeout without fallback", KSMConfig{PodCollectionMode: nodeKubeletPodCollection, Collectors: []string{"pods"}, NodeTagsFromClusterAgent: true, NodeTagsFallbackTimeout: 60}, true, true, true, 0},
		{"fallback with default timeout", KSMConfig{PodCollectionMode: nodeKubeletPodCollection, Collectors: []string{"pods"}, NodeTagsFromClusterAgent: true, NodeTagsFallback: true}, true, true, true, 5 * time.Minute},
		{"fallback with timeout", KSMConfig{PodCollectionMode: nodeKubeletPodCollection, Collectors: []string{"pods"}, NodeTagsFromClusterAgent: true, NodeTagsFallback: true, NodeTagsFallbackTimeout: 60}, true, true, true, time.Minute},
		{"on the cluster agent", KSMConfig{PodCollectionMode: nodeKubeletPodCollection, Collectors: []string{"pods"}, NodeTagsFromClusterAgent: true}, false, true, false, 0},
		{"no cluster agent", KSMConfig{PodCollectionMode: nodeKubeletPodCollection, Collectors: []string{"pods"}, NodeTagsFromClusterAgent: true}, true, false, false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configmock.New(t).SetInTest("cluster_agent.enabled", tt.clusterAgentEnabled)
			check := newKSMCheck(core.NewCheckBase(CheckName), &tt.config, taggerfxmock.SetupFakeTagger(t), nil)
			check.isRunningOnNodeAgent = tt.onNodeAgent
			check.setupNodeTags()
			require.Equal(t, tt.expectEnabled, check.nodeTags != nil)
			if tt.expectEnabled {
				assert.Equal(t, tt.expectedFallback, check.nodeTags.fallbackTimeout)
			}
		})
	}
}

func TestSetupNodeTags_ClusterCheckRunner(t *testing.T) {
	tests := []struct {
		name          string
		mode          podCollectionMode
		collectors    []string
		expectEnabled bool
	}{
		{"pods shard", defaultPodCollection, []string{"pods"}, true},
		{"nodes shard", defaultPodCollection, []string{"nodes"}, false},
		{"others shard", defaultPodCollection, []string{"deployments", "services"}, false},
		{"not sharded", defaultPodCollection, []string{"nodes", "pods"}, false},
		{"default collectors", defaultPodCollection, nil, false},
		{"unassigned pods shard", clusterUnassignedPodCollection, []string{"pods"}, false},
		{"aggregates", clusterAggregatesOnlyPodCollection, []string{"pods"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configmock.New(t).SetInTest("cluster_agent.enabled", true)
			check := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{
				PodCollectionMode:        tt.mode,
				Collectors:               tt.collectors,
				NodeTagsFromClusterAgent: true,
			}, taggerfxmock.SetupFakeTagger(t), nil)
			check.isRunningOnNodeAgent = false
			check.isCLCRunner = true
			check.setupNodeTags()
			assert.Equal(t, tt.expectEnabled, check.nodeTags != nil)
		})
	}
}

// manyNodesSource serves any node, and records which ones were read.
type manyNodesSource struct {
	mutex   sync.Mutex
	delay   time.Duration
	read    []string
	failing string
}

func (s *manyNodesSource) nodeMetadata(name string, _ []string) (*nodeMetadata, error) {
	time.Sleep(s.delay)
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.read = append(s.read, name)
	if name == s.failing {
		return nil, errors.New("unknown node")
	}
	return &nodeMetadata{labels: map[string]string{"name": name}}, nil
}

func nodeSet(count int) map[string]struct{} {
	names := make(map[string]struct{}, count)
	for i := range count {
		names[fmt.Sprintf("node-%d", i)] = struct{}{}
	}
	return names
}

var nameLabelJoin = map[string]*joinsConfig{
	nodeLabelsFamily: {labelsToMatch: []string{"node"}, labelsToGet: map[string]string{"label_name": "node_name"}},
}

func TestNodeTagsCache_ManyNodes(t *testing.T) {
	source := &manyNodesSource{failing: "node-7"}
	cache := newNodeTagsCache(source, 0)
	cache.readBudget = time.Hour
	names := nodeSet(500)

	cache.update(names, nameLabelJoin, time.Now())

	assert.Len(t, source.read, 500, "each node is read once")
	lj := newLabelJoiner(nameLabelJoin)
	cache.insertInto(lj)
	for name := range names {
		labels := map[string]string{"node": name}
		// A node that can't be read only affects its own series
		assert.Equal(t, name == "node-7", cache.shouldWithhold(labels), name)
		if name != "node-7" {
			assert.Equal(t, []label{{"node_name", name}}, lj.getLabelsToAdd(labels))
		}
	}
}

func TestNodeTagsCache_ReadBudget(t *testing.T) {
	source := &manyNodesSource{delay: time.Millisecond}
	cache := newNodeTagsCache(source, 0)
	cache.readBudget = 0
	names := nodeSet(5)
	now := time.Now()

	// Without budget a run reads a single node, and the runs reach every node
	for i := range 5 {
		cache.update(names, nameLabelJoin, now)
		assert.Len(t, source.read, i+1)
	}
	slices.Sort(source.read)
	assert.Equal(t, slices.Sorted(maps.Keys(names)), source.read)
}

func TestReportWithheld_OnlyWarnsAboutErrors(t *testing.T) {
	source := &manyNodesSource{}
	cache := newNodeTagsCache(source, 0)
	cache.readBudget = 0
	check := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{}, taggerfxmock.SetupFakeTagger(t), nil)
	check.nodeTags = cache

	// One of the two nodes is still waiting to be read
	cache.update(nodeSet(2), nameLabelJoin, time.Now())
	withheld := 0
	for name := range nodeSet(2) {
		if check.shouldWithhold(map[string]string{"node": name}) {
			withheld++
		}
	}
	assert.Equal(t, 1, withheld)
	check.reportWithheld()
	assert.Empty(t, check.GetWarnings())
}

func TestNodeTagsCache_ForgetsNodesWithoutPods(t *testing.T) {
	cache := newNodeTagsCache(&manyNodesSource{}, 0)
	now := time.Now()
	cache.update(nodeSet(3), nameLabelJoin, now)
	require.Len(t, cache.nodes, 3)

	cache.update(nodeSet(1), nameLabelJoin, now.Add(nodeTagsRetention-time.Second))
	assert.Len(t, cache.nodes, 3)
	cache.update(nodeSet(1), nameLabelJoin, now.Add(nodeTagsRetention))
	assert.Equal(t, []string{"node-0"}, slices.Collect(maps.Keys(cache.nodes)))
}

func TestNodeFamilies_KeepsOnlyJoinedLabels(t *testing.T) {
	metadata := &nodeMetadata{labels: map[string]string{"a": "1", "b": "2"}}

	families := nodeFamilies("n", metadata, map[string]*joinsConfig{nodeLabelsFamily: {labelsToGet: map[string]string{"label_a": "a"}}})
	require.Len(t, families, 1)
	assert.Equal(t, map[string]string{"node": "n", "label_a": "1"}, families[0].ListMetrics[0].Labels)

	families = nodeFamilies("n", metadata, map[string]*joinsConfig{nodeLabelsFamily: {getAllLabels: true}})
	require.Len(t, families, 1)
	assert.Equal(t, map[string]string{"node": "n", "label_a": "1", "label_b": "2"}, families[0].ListMetrics[0].Labels)

	assert.NotNil(t, nodeFamilies("n", metadata, nil), "nil means that the node was never read")
}

func TestSetupNodeMetadataAsTags(t *testing.T) {
	shared := map[string]string{"team": "from_agent", "zone-id": "zone_id"}
	check := &KSMCheck{
		nodeTags: newNodeTagsCache(nil, 0),
		instance: &KSMConfig{
			LabelsAsTags: map[string]map[string]string{
				"nodes": shared,
				"node":  {"team": "from_instance"},
			},
			AnnotationsAsTags: map[string]map[string]string{"nodes": {"b": "tag_b", "a": "tag_a", "*": "%%annotation%%"}},
		},
	}
	check.setupNodeMetadataAsTags()

	assert.Equal(t, map[string]string{"team": "from_instance", "zone-id": "zone_id"}, check.instance.LabelsAsTags["node"])
	assert.Equal(t, map[string]string{"team": "from_agent", "zone-id": "zone_id"}, shared, "the Agent configuration must not be modified")
	assert.Equal(t, []string{"a", "b"}, check.nodeTags.annotationKeys)
}

func TestToKSMLabels(t *testing.T) {
	assert.Equal(t, map[string]string{
		"label_topology_kubernetes_io_zone": "a",
		"label_node_pool":                   "b",
		"label_same_name_conflict1":         "dash",
		"label_same_name_conflict2":         "dot",
	}, toKSMLabels("label", map[string]string{
		"topology.kubernetes.io/zone": "a",
		"nodePool":                    "b",
		"same-name":                   "dash",
		"same.name":                   "dot",
	}))
}
