// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package gputopology

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core"
	"github.com/DataDog/datadog-agent/comp/core/config"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggermock "github.com/DataDog/datadog-agent/comp/core/tagger/mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/gputopology/engine"
	gpuspec "github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/spec"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

const (
	rackLabel    = "cloud.provider.com/topology-rack"
	hostLabel    = "kubernetes.io/hostname"
	poolLabel    = "pool"
	productLabel = "nvidia.com/gpu.product"
	nvidiaGPU    = "nvidia.com/gpu"
)

type gate struct{ synced bool }

func (g *gate) Synced() bool { return g.synced }

// env is a check wired to a fake workloadmeta, tagger and sender.
type env struct {
	check  *Check
	sender *mocksender.MockSender
	wmeta  workloadmetamock.Mock
	tagger taggermock.Mock
	gate   *gate
	leader bool
}

func newEnv(t *testing.T, overrides map[string]interface{}) *env {
	t.Helper()

	previous := flavor.GetFlavor()
	flavor.SetFlavor(flavor.ClusterAgent)
	t.Cleanup(func() { flavor.SetFlavor(previous) })

	cfgValues := map[string]interface{}{
		"gpu_topology.enabled":               true,
		"cluster_agent.kueue.enabled":        true,
		"leader_election":                    true,
		"gpu_topology.max_domains_per_level": 500,
	}
	maps.Copy(cfgValues, overrides)
	cfg := config.NewMockWithOverrides(t, cfgValues)

	wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	tagger := taggerfxmock.SetupFakeTagger(t)

	e := &env{wmeta: wmeta, tagger: tagger, gate: &gate{synced: true}, leader: true}
	e.check = newCheck(wmeta, tagger, cfg, e.gate)
	e.check.leader = func() (bool, error) { return e.leader, nil }
	e.check.cluster = func() (string, string) { return "prod-eu", "cluster-uid" }

	demux := mocksender.CreateDefaultDemultiplexer(t)
	require.NoError(t, e.check.Configure(demux, 0, []byte("{}"), nil, "test", "provider"))
	// Configure built the check ID: the mock sender is registered for it
	e.sender = mocksender.NewMockSenderWithSenderManager(e.check.ID(), demux)
	e.sender.SetupAcceptAll()
	return e
}

// run runs the check and returns the gauges it sent, keyed by series.
func (e *env) run(t *testing.T) series {
	t.Helper()
	e.sender.ResetCalls()
	require.NoError(t, e.check.Run())
	return gauges(e.sender)
}

// series maps "name|sorted tags" to values.
type series map[string]float64

func gauges(s *mocksender.MockSender) series {
	out := series{}
	for _, call := range s.Calls {
		if call.Method != "Gauge" {
			continue
		}
		tags := slices.Clone(call.Arguments.Get(3).([]string))
		slices.Sort(tags)
		out[call.Arguments.String(0)+"|"+strings.Join(tags, ",")] = call.Arguments.Get(1).(float64)
	}
	return out
}

// get returns the value of the single series of name with all the tags.
func (s series) get(t *testing.T, name string, tags ...string) float64 {
	t.Helper()
	var found []string
	for key := range s {
		metricName, tagList, _ := strings.Cut(key, "|")
		if metricName != name {
			continue
		}
		all := strings.Split(tagList, ",")
		if !containsAll(all, tags) {
			continue
		}
		found = append(found, key)
	}
	require.Lenf(t, found, 1, "series %s %v: %v", name, tags, found)
	return s[found[0]]
}

func (s series) count(name string, tags ...string) int {
	n := 0
	for key := range s {
		metricName, tagList, _ := strings.Cut(key, "|")
		if metricName == name && containsAll(strings.Split(tagList, ","), tags) {
			n++
		}
	}
	return n
}

func containsAll(list, want []string) bool {
	for _, w := range want {
		if !slices.Contains(list, w) {
			return false
		}
	}
	return true
}

func (e *env) setTopology(name string, levels ...string) {
	e.wmeta.Set(&workloadmeta.KubernetesKueueTopology{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesKueueTopology, ID: name},
		EntityMeta: workloadmeta.EntityMeta{Name: name},
		Levels:     levels,
	})
}

func (e *env) setFlavor(name, topology string, nodeLabels map[string]string, tolerations ...workloadmeta.KubernetesPodToleration) {
	e.wmeta.Set(&workloadmeta.KubernetesKueueResourceFlavor{
		EntityID:           workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesKueueResourceFlavor, ID: name},
		EntityMeta:         workloadmeta.EntityMeta{Name: name},
		NodeAffinityLabels: nodeLabels,
		TopologyName:       topology,
		Tolerations:        tolerations,
	})
}

type nodeOption func(*workloadmeta.KubernetesNode)

func (e *env) setNode(name string, labels map[string]string, gpus int64, options ...nodeOption) {
	n := &workloadmeta.KubernetesNode{
		EntityID:       workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesNode, ID: name},
		EntityMeta:     workloadmeta.EntityMeta{Name: name, Labels: labels},
		Conditions:     []workloadmeta.KubernetesNodeCondition{{Type: "Ready", Status: "True"}},
		GPUCapacity:    map[string]int64{nvidiaGPU: gpus},
		GPUAllocatable: map[string]int64{nvidiaGPU: gpus},
	}
	for _, o := range options {
		o(n)
	}
	e.wmeta.Set(n)
}

// gpuPod returns a pod bound to node, requesting gpus nvidia.com/gpu in one
// container.
func gpuPod(name, node, phase string, gpus int64) *workloadmeta.KubernetesPod {
	return &workloadmeta.KubernetesPod{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: name},
		EntityMeta: workloadmeta.EntityMeta{Name: name, Namespace: "default"},
		NodeName:   node,
		Phase:      phase,
		Containers: []workloadmeta.OrchestratorContainer{{
			Name:      "main",
			Resources: workloadmeta.ContainerResources{GPURequests: map[string]int64{nvidiaGPU: gpus}},
		}},
	}
}

func rackNode(rack, host string) map[string]string {
	return map[string]string{rackLabel: rack, hostLabel: host, poolLabel: "gpu", productLabel: "NVIDIA-H100-80GB-HBM3"}
}

// exampleA sets the design's example A: 3 racks x 3 hosts x 4 GPUs, in a
// Kueue Topology rack -> host, with one ResourceFlavor.
func (e *env) exampleA() []string {
	e.setTopology("default", rackLabel, hostLabel)
	e.setFlavor("h100", "default", map[string]string{poolLabel: "gpu"})
	var hosts []string
	for r := 1; r <= 3; r++ {
		for h := 1; h <= 3; h++ {
			host := fmt.Sprintf("rack-%d-host-%d", r, h)
			e.setNode(host, rackNode(fmt.Sprintf("rack-%d", r), host), 4)
			hosts = append(hosts, host)
		}
	}
	// A CPU node of the same pool, ignored
	e.setNode("cpu-node", map[string]string{poolLabel: "gpu", rackLabel: "rack-1", hostLabel: "cpu-node"}, 0, func(n *workloadmeta.KubernetesNode) {
		n.GPUCapacity, n.GPUAllocatable = nil, nil
	})
	return hosts
}

var (
	rack = "topology_level:" + rackLabel
	host = "topology_level:" + hostLabel
)

// checkExampleA runs both phases of the design's example A on hosts and
// checks the values of the series that have the scope tags. It returns the
// series of the second phase.
func (e *env) checkExampleA(t *testing.T, hosts []string, scope ...string) series {
	t.Helper()
	with := func(tags ...string) []string { return append(slices.Clone(scope), tags...) }

	// Before: small jobs use 1 GPU on every host
	for i, h := range hosts {
		e.wmeta.Set(gpuPod(fmt.Sprintf("small-%d", i), h, "Running", 1))
	}
	before := e.run(t)

	assert.Equal(t, 27.0, before.get(t, metricGPUs, with(rack, "gpu_state:free", "domain_state:partially_occupied")...), "100% stranded")
	assert.Equal(t, 0.0, before.get(t, metricGPUs, with(rack, "gpu_state:free", "domain_state:free")...))
	for level, want := range map[string][3]float64{host: {0, 9, 0}, rack: {0, 3, 0}} {
		assert.Equal(t, want[0], before.get(t, metricFree, with(level)...), level)
		assert.Equal(t, want[1], before.get(t, metricPartiallyOccupied, with(level)...), level)
		assert.Equal(t, want[2], before.get(t, metricFullyOccupied, with(level)...), level)
	}
	assert.Equal(t, 9.0, before.get(t, metricLargestFreeGPUs, with(rack)...))
	assert.Equal(t, 0.0, before.get(t, metricLargestFreeSlots, with(rack, "pod_gpus:4")...), "a 3 x 4-GPU job can't run")
	assert.Equal(t, 3.0, before.get(t, metricTotal, with(rack)...))
	assert.Equal(t, 9.0, before.get(t, metricTotal, with(host)...))

	// After re-packing: rack-1 = [4, 4, 1], racks 2 and 3 empty
	for i, h := range hosts {
		e.wmeta.Unset(gpuPod(fmt.Sprintf("small-%d", i), h, "Running", 1))
	}
	e.wmeta.Set(gpuPod("big-1", hosts[0], "Running", 4))
	e.wmeta.Set(gpuPod("big-2", hosts[1], "Running", 4))
	e.wmeta.Set(gpuPod("small", hosts[2], "Running", 1))
	after := e.run(t)

	freeGPUs := after.get(t, metricGPUs, with(rack, "gpu_state:free", "domain_state:free")...) +
		after.get(t, metricGPUs, with(rack, "gpu_state:free", "domain_state:partially_occupied")...)
	assert.Equal(t, 27.0, freeGPUs, "the free GPUs don't change")
	for level, want := range map[string][3]float64{host: {6, 1, 2}, rack: {2, 1, 0}} {
		assert.Equal(t, want[0], after.get(t, metricFree, with(level)...), level)
		assert.Equal(t, want[1], after.get(t, metricPartiallyOccupied, with(level)...), level)
		assert.Equal(t, want[2], after.get(t, metricFullyOccupied, with(level)...), level)
	}
	assert.Equal(t, 3.0, after.get(t, metricGPUs, with(rack, "gpu_state:free", "domain_state:partially_occupied")...))
	assert.Equal(t, 12.0, after.get(t, metricLargestFreeGPUs, with(rack)...))
	assert.Equal(t, 3.0, after.get(t, metricLargestFreeSlots, with(rack, "pod_gpus:4")...), "a 3 x 4-GPU job runs")
	assert.Equal(t, 0, after.count(metricLargestFreeSlots, with(rack, "pod_gpus:8")...), "no 8-GPU host")

	// Per-rack drill-down, for levels above the host only
	assert.Equal(t, 3.0, after.get(t, metricDomainGPUs, with(rack, "topology_domain:rack-1", "gpu_state:free")...))
	assert.Equal(t, 9.0, after.get(t, metricDomainGPUs, with(rack, "topology_domain:rack-1", "gpu_state:allocated")...))
	assert.Equal(t, 12.0, after.get(t, metricDomainGPUs, with(rack, "topology_domain:rack-2", "gpu_state:free")...))
	assert.Equal(t, 0, after.count(metricDomainGPUs, with(host)...))

	assert.Equal(t, 9.0, after.get(t, metricNodes, with("node_state:in_topology")...))
	assert.Equal(t, 0.0, after.get(t, metricNodes, with("node_state:tainted")...), "sent at 0")
	assert.Equal(t, 0.0, after.get(t, metricUnusable, with(rack)...))
	return after
}

func TestExampleA(t *testing.T) {
	e := newEnv(t, nil)
	hosts := e.exampleA()
	after := e.checkExampleA(t, hosts)

	// Every series has the common, flavor and unit tags
	for key := range after {
		tags := strings.Split(strings.SplitN(key, "|", 2)[1], ",")
		assert.Subset(t, tags, []string{
			"kube_cluster_name:prod-eu", "orch_cluster_id:cluster-uid", "cluster_name:prod-eu", "job_scheduler:kueue",
			"topology_name:default", "kueue_resource_flavor:h100",
			"gpu_resource:nvidia.com/gpu", "gpu_vendor:nvidia", "gpu_type:h100",
		}, key)
	}
	assert.Contains(t, after, metricFree+"|"+strings.Join(sorted(
		"kube_cluster_name:prod-eu", "orch_cluster_id:cluster-uid", "cluster_name:prod-eu", "job_scheduler:kueue",
		"topology_name:default", "kueue_resource_flavor:h100",
		"gpu_resource:nvidia.com/gpu", "gpu_vendor:nvidia", "gpu_type:h100",
		rack, "topology_level_depth:0", "topology_level_implicit:false",
	), ","))
	e.sender.AssertCalled(t, "DisableDefaultHostname", true)
}

const kaiPoolLabel = "kai.scheduler/node-pool"

func (e *env) setKAITopology(name string, levels ...string) {
	e.wmeta.Set(&workloadmeta.KubernetesKAITopology{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesKAITopology, ID: name},
		EntityMeta: workloadmeta.EntityMeta{Name: name},
		Levels:     levels,
	})
}

// nodesOf returns the engine nodes of the given names.
func (c *Check) nodesOf(t *testing.T, names ...string) []engine.Node {
	t.Helper()
	var out []engine.Node
	for _, n := range engineNodes(c.wmeta.ListKubernetesNodes()) {
		if slices.Contains(names, n.Name) {
			out = append(out, n)
		}
	}
	require.Len(t, out, len(names))
	return out
}

func withLabels(labels map[string]string) nodeOption {
	return func(n *workloadmeta.KubernetesNode) { maps.Copy(n.Labels, labels) }
}

// TestKAIExampleA runs example A on a KAI node pool: KAI Topology rack ->
// host, nodes of the pool selected by the node pool label.
func TestKAIExampleA(t *testing.T) {
	e := newEnv(t, map[string]interface{}{"cluster_agent.kueue.enabled": false, "cluster_agent.kai_scheduler.enabled": true})
	e.setKAITopology("racks", rackLabel, hostLabel)
	var hosts []string
	for r := 1; r <= 3; r++ {
		for h := 1; h <= 3; h++ {
			name := fmt.Sprintf("rack-%d-host-%d", r, h)
			e.setNode(name, rackNode(fmt.Sprintf("rack-%d", r), name), 4, withLabels(map[string]string{kaiPoolLabel: "h100-pool"}))
			hosts = append(hosts, name)
		}
	}
	// A pool of CPU nodes only, and a pool whose GPU node has no rack label:
	// neither can place a job of this Topology, so they aren't reported
	e.setNode("cpu", map[string]string{rackLabel: "rack-1", hostLabel: "cpu", kaiPoolLabel: "cpu-pool"}, 0, func(n *workloadmeta.KubernetesNode) {
		n.GPUCapacity, n.GPUAllocatable = nil, nil
	})
	e.setNode("unlabelled", map[string]string{hostLabel: "unlabelled", kaiPoolLabel: "other-pool"}, 8)
	// A KAI Topology whose levels no node has
	e.setKAITopology("blocks", "block", hostLabel)

	after := e.checkExampleA(t, hosts, "kai_node_pool:h100-pool")

	for key := range after {
		tags := strings.Split(strings.SplitN(key, "|", 2)[1], ",")
		assert.Subset(t, tags, []string{
			"kube_cluster_name:prod-eu", "orch_cluster_id:cluster-uid", "job_scheduler:kai",
			"topology_name:racks", "kai_node_pool:h100-pool", "gpu_resource:nvidia.com/gpu", "gpu_type:h100",
		}, key)
		assert.NotContains(t, key, tagResourceFlavor)
	}
}

func TestKAINodePools(t *testing.T) {
	e := newEnv(t, map[string]interface{}{
		"cluster_agent.kai_scheduler.enabled": true,
		"gpu_topology.kai.node_pool_label":    "example.com/pool",
	})
	e.setKAITopology("racks", rackLabel, hostLabel)
	e.setKAITopology("hosts", hostLabel)
	e.setNode("a1", rackNode("rack-1", "a1"), 4, withLabels(map[string]string{"example.com/pool": "a"}))
	e.setNode("a2", rackNode("rack-2", "a2"), 4, withLabels(map[string]string{"example.com/pool": "a"}))
	// The default node pool: nodes without the label
	e.setNode("d1", rackNode("rack-1", "d1"), 8)
	// KAI has no flavor tolerations: a pool taint is only tolerated through
	// gpu_topology.assumed_tolerations, a GPU resource taint always is
	e.setNode("d2", rackNode("rack-1", "d2"), 8, func(n *workloadmeta.KubernetesNode) {
		n.Taints = []workloadmeta.KubernetesNodeTaint{{Key: "dedicated", Value: "gpu", Effect: "NoSchedule"}}
	})
	e.setNode("d3", rackNode("rack-1", "d3"), 8, func(n *workloadmeta.KubernetesNode) {
		n.Taints = []workloadmeta.KubernetesNodeTaint{{Key: nvidiaGPU, Value: "present", Effect: "NoSchedule"}}
	})
	// A pool whose only GPU node is tainted is logged once
	e.setNode("t1", rackNode("rack-3", "t1"), 4, withLabels(map[string]string{"example.com/pool": "t"}), func(n *workloadmeta.KubernetesNode) {
		n.Taints = []workloadmeta.KubernetesNodeTaint{{Key: "dedicated", Value: "gpu", Effect: "NoSchedule"}}
	})
	// The label with an empty value is in no KAI scheduling shard
	e.setNode("e1", rackNode("rack-1", "e1"), 4, withLabels(map[string]string{"example.com/pool": ""}))
	// A Kueue flavor on the same nodes is reported on its own
	e.setTopology("kueue-racks", rackLabel, hostLabel)
	e.setFlavor("all", "kueue-racks", nil)

	got := e.run(t)

	assert.Equal(t, 2.0, got.get(t, metricTotal, rack, "job_scheduler:kai", "topology_name:racks", "kai_node_pool:a"))
	assert.Equal(t, 2.0, got.get(t, metricTotal, host, "job_scheduler:kai", "topology_name:hosts", "kai_node_pool:a"))
	assert.Equal(t, 2.0, got.get(t, metricNodes, "node_state:in_topology", "topology_name:racks", "kai_node_pool:default"))
	assert.Equal(t, 1.0, got.get(t, metricNodes, "node_state:tainted", "topology_name:racks", "kai_node_pool:default"))
	assert.Equal(t, 16.0, got.get(t, metricLargestFreeGPUs, rack, "topology_name:racks", "kai_node_pool:default"))
	assert.Equal(t, 7.0, got.get(t, metricTotal, host, "job_scheduler:kueue", "kueue_resource_flavor:all"))
	assert.Equal(t, 1.0, got.get(t, metricUnusable, rack, "topology_name:racks", "kai_node_pool:t"))
	assert.Equal(t, 0, got.count(metricTotal, "kai_node_pool:"))
	assert.Equal(t, map[string]bool{"hosts/t": true, "racks/t": true}, e.check.taintedKAIPairs, "only the all-tainted pool")
	assert.Equal(t, []string{"dedicated"}, untoleratedTaintKeys(e.check.nodesOf(t, "t1"), rackLabel, nil))
	assert.Empty(t, untoleratedTaintKeys(e.check.nodesOf(t, "t1"), rackLabel, []engine.Toleration{{Key: "dedicated", Operator: "Exists"}}))
	assert.Equal(t, []string{"dedicated"}, untoleratedTaintKeys(e.check.nodesOf(t, "t1"), rackLabel, []engine.Toleration{{Key: "dedicated", Operator: "Equal", Value: "cpu"}}), "wrong value")
	assert.Equal(t, []string{"dedicated"}, untoleratedTaintKeys(e.check.nodesOf(t, "t1"), rackLabel, []engine.Toleration{{Key: "dedicated", Operator: "Exists", Effect: "NoExecute"}}), "wrong effect")
	assert.Empty(t, untoleratedTaintKeys(e.check.nodesOf(t, "t1"), rackLabel, []engine.Toleration{{Key: "dedicated", Value: "gpu"}}), "Equal is the default")
	// NoSchedule GPU resource taints are tolerated even when the device plugin
	// is down, and CPU nodes and nodes without the coarsest label are skipped
	e.setNode("plugin-down", rackNode("rack-3", "plugin-down"), 0, func(n *workloadmeta.KubernetesNode) {
		n.Labels["nvidia.com/gpu.present"] = "true"
		n.GPUCapacity, n.GPUAllocatable = nil, nil
		n.Taints = []workloadmeta.KubernetesNodeTaint{{Key: nvidiaGPU, Value: "present", Effect: "NoSchedule"}}
	})
	e.setNode("cpu-tainted", rackNode("rack-3", "cpu-tainted"), 0, func(n *workloadmeta.KubernetesNode) {
		n.GPUCapacity, n.GPUAllocatable = nil, nil
		n.Taints = []workloadmeta.KubernetesNodeTaint{{Key: "cpu-only", Effect: "NoSchedule"}}
	})
	e.setNode("no-rack", map[string]string{hostLabel: "no-rack"}, 4, func(n *workloadmeta.KubernetesNode) {
		n.Taints = []workloadmeta.KubernetesNodeTaint{{Key: "no-rack", Effect: "NoSchedule"}}
	})
	assert.Equal(t, []string{"dedicated"}, untoleratedTaintKeys(e.check.nodesOf(t, "t1", "plugin-down", "cpu-tainted", "no-rack"), rackLabel, nil))
	// A GPU resource taint is only tolerated with NoSchedule
	e.setNode("gpu-noexecute", rackNode("rack-3", "gpu-noexecute"), 4, func(n *workloadmeta.KubernetesNode) {
		n.Taints = []workloadmeta.KubernetesNodeTaint{{Key: nvidiaGPU, Value: "present", Effect: "NoExecute"}}
	})
	assert.Equal(t, []string{nvidiaGPU}, untoleratedTaintKeys(e.check.nodesOf(t, "gpu-noexecute"), rackLabel, nil))
	assert.Equal(t, 0, got.count(metricTotal, "kai_node_pool:all"))
	assert.Equal(t, 0, got.count(metricTotal, "kueue_resource_flavor:a"))
}

func sorted(tags ...string) []string {
	slices.Sort(tags)
	return tags
}

func TestNothingIsSentByAFollower(t *testing.T) {
	e := newEnv(t, nil)
	e.exampleA()
	e.leader = false

	assert.Empty(t, e.run(t))
}

func TestALeaderErrorIsAFollowerRun(t *testing.T) {
	e := newEnv(t, nil)
	e.exampleA()
	failure := errors.New("no leader election")
	e.check.leader = func() (bool, error) { return false, failure }

	require.ErrorIs(t, e.check.Run(), failure)
	assert.Empty(t, gauges(e.sender))
}

func TestNothingIsSentWithoutLeaderElection(t *testing.T) {
	e := newEnv(t, map[string]interface{}{"leader_election": false})
	e.exampleA()
	e.check.leader = func() (bool, error) { return cluster.IsLeader(e.check.cfg) }

	assert.Empty(t, e.run(t))
}

func TestNothingIsSentBeforeTheStoresAreSynced(t *testing.T) {
	e := newEnv(t, nil)
	e.exampleA()
	e.gate.synced = false
	assert.Empty(t, e.run(t), "a new leader whose pods are still listed would report everything free")

	e.gate.synced = true
	assert.NotEmpty(t, e.run(t))
}

func TestNothingIsSentOutsideTheClusterAgent(t *testing.T) {
	e := newEnv(t, nil)
	e.exampleA()
	flavor.SetFlavor(flavor.DefaultAgent)

	assert.Empty(t, e.run(t))
}

func TestNothingIsSentWithoutATopologyAwareFlavor(t *testing.T) {
	e := newEnv(t, nil)
	e.setTopology("default", rackLabel, hostLabel)
	e.setFlavor("no-tas", "", nil)
	e.setFlavor("unknown-topology", "missing", nil)
	e.setNode("n1", rackNode("rack-1", "n1"), 4)

	assert.Empty(t, e.run(t))
}

func TestNodesAreSentAtZeroWhenNoFlavorNodeHasAGPU(t *testing.T) {
	e := newEnv(t, nil)
	e.setTopology("default", rackLabel, hostLabel)
	e.setFlavor("h100", "default", map[string]string{poolLabel: "gpu"})

	got := e.run(t)

	require.Equal(t, 6, got.count(metricNodes, "gpu_resource:none", "gpu_vendor:none", "gpu_type:unknown"))
	for _, state := range []string{"in_topology", "unavailable", "tainted", "no_gpu_allocatable", "missing_labels", "unsupported"} {
		assert.Equal(t, 0.0, got.get(t, metricNodes, "node_state:"+state))
	}
	assert.Len(t, got, 6, "only node counts")
}

func TestPodsAreFilteredByTheCheck(t *testing.T) {
	e := newEnv(t, nil)
	e.setTopology("default", rackLabel, hostLabel)
	e.setFlavor("h100", "default", nil)
	e.setNode("n1", rackNode("rack-1", "n1"), 8)

	e.wmeta.Set(gpuPod("pending-bound", "n1", "Pending", 1))
	e.wmeta.Set(gpuPod("running", "n1", "Running", 1))
	e.wmeta.Set(gpuPod("unbound", "", "Pending", 4))
	e.wmeta.Set(gpuPod("succeeded", "n1", "Succeeded", 4))
	e.wmeta.Set(gpuPod("failed", "n1", "Failed", 4))
	e.wmeta.Set(gpuPod("other-node", "n2", "Running", 4))
	e.wmeta.Set(&workloadmeta.KubernetesPod{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "cpu"},
		EntityMeta: workloadmeta.EntityMeta{Name: "cpu"},
		NodeName:   "n1",
		Phase:      "Running",
		Containers: []workloadmeta.OrchestratorContainer{{Name: "main"}},
	})
	// max(2 + 1 sidecar, init 3 + 1 sidecar started before it) = 4
	e.wmeta.Set(&workloadmeta.KubernetesPod{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "sidecar"},
		EntityMeta: workloadmeta.EntityMeta{Name: "sidecar"},
		NodeName:   "n1",
		Phase:      "Running",
		InitContainers: []workloadmeta.OrchestratorContainer{
			{Name: "sidecar", RestartPolicy: "Always", Resources: workloadmeta.ContainerResources{GPURequests: map[string]int64{nvidiaGPU: 1}}},
			{Name: "init", Resources: workloadmeta.ContainerResources{GPURequests: map[string]int64{nvidiaGPU: 3}}},
		},
		Containers: []workloadmeta.OrchestratorContainer{
			{Name: "main", Resources: workloadmeta.ContainerResources{GPURequests: map[string]int64{nvidiaGPU: 2}}},
		},
	})

	got := e.run(t)

	assert.Equal(t, 6.0, got.get(t, metricGPUs, host, "gpu_state:allocated", "domain_state:partially_occupied"))
	assert.Equal(t, 2.0, got.get(t, metricGPUs, host, "gpu_state:free", "domain_state:partially_occupied"))
}

func TestEachFlavorSelectsItsNodes(t *testing.T) {
	e := newEnv(t, nil)
	e.setTopology("default", rackLabel, hostLabel)
	e.setFlavor("h100", "default", map[string]string{poolLabel: "h100"})
	e.setFlavor("a100", "default", map[string]string{poolLabel: "a100"})
	for i := 1; i <= 3; i++ {
		e.setNode(fmt.Sprintf("h100-%d", i), map[string]string{rackLabel: "rack-1", hostLabel: fmt.Sprintf("h100-%d", i), poolLabel: "h100", productLabel: "NVIDIA-H100-80GB-HBM3"}, 8)
	}
	e.setNode("a100-1", map[string]string{rackLabel: "rack-2", hostLabel: "a100-1", poolLabel: "a100", productLabel: "NVIDIA-A100-SXM4-80GB"}, 4)

	got := e.run(t)

	assert.Equal(t, 3.0, got.get(t, metricTotal, host, "kueue_resource_flavor:h100"))
	assert.Equal(t, 24.0, got.get(t, metricLargestFreeGPUs, rack, "kueue_resource_flavor:h100"))
	assert.Equal(t, 1.0, got.get(t, metricTotal, host, "kueue_resource_flavor:a100", "gpu_type:a100"))
	assert.Equal(t, 0, got.count(metricTotal, "kueue_resource_flavor:a100", "gpu_type:h100"))
}

func TestUnsupportedAndUnusableNodes(t *testing.T) {
	e := newEnv(t, map[string]interface{}{
		"gpu_topology.assumed_tolerations": []interface{}{map[string]interface{}{"key": "maintenance", "operator": "Exists", "effect": "NoSchedule"}},
	})
	e.setTopology("default", rackLabel, hostLabel)
	e.setFlavor("h100", "default", nil, workloadmeta.KubernetesPodToleration{Key: "dedicated", Operator: "Equal", Value: "ml", Effect: "NoSchedule"})
	e.setNode("ok", rackNode("rack-1", "ok"), 4)
	e.setNode("mig", rackNode("rack-1", "mig"), 0, func(n *workloadmeta.KubernetesNode) {
		n.MIGCapacity = map[string]int64{"nvidia.com/mig-1g.10gb": 7}
	})
	e.setNode("shared", map[string]string{rackLabel: "rack-1", hostLabel: "shared", "nvidia.com/gpu.sharing-strategy": "mps"}, 0, func(n *workloadmeta.KubernetesNode) {
		n.GPUCapacity = map[string]int64{"nvidia.com/gpu.shared": 16}
		n.GPUAllocatable = map[string]int64{"nvidia.com/gpu.shared": 16}
	})
	e.setNode("cordoned", rackNode("rack-1", "cordoned"), 4, func(n *workloadmeta.KubernetesNode) { n.Unschedulable = true })
	e.setNode("tainted", rackNode("rack-1", "tainted"), 4, func(n *workloadmeta.KubernetesNode) {
		n.Taints = []workloadmeta.KubernetesNodeTaint{{Key: "other", Value: "x", Effect: "NoSchedule"}}
	})
	e.setNode("tolerated", rackNode("rack-1", "tolerated"), 4, func(n *workloadmeta.KubernetesNode) {
		n.Taints = []workloadmeta.KubernetesNodeTaint{
			{Key: "dedicated", Value: "ml", Effect: "NoSchedule"},
			{Key: "maintenance", Effect: "NoSchedule"},
			{Key: nvidiaGPU, Value: "present", Effect: "NoSchedule"},
		}
	})
	e.setNode("not-ready", rackNode("rack-1", "not-ready"), 4, func(n *workloadmeta.KubernetesNode) {
		n.Conditions = []workloadmeta.KubernetesNodeCondition{{Type: "Ready", Status: "False"}}
	})
	e.setNode("unhealthy", rackNode("rack-1", "unhealthy"), 4, func(n *workloadmeta.KubernetesNode) {
		n.GPUAllocatable[nvidiaGPU] = 3
	})
	e.setNode("rack-2-cordoned", rackNode("rack-2", "rack-2-cordoned"), 4, func(n *workloadmeta.KubernetesNode) { n.Unschedulable = true })

	got := e.run(t)

	assert.Equal(t, 3.0, got.get(t, metricNodes, "node_state:in_topology", "gpu_resource:nvidia.com/gpu", "gpu_type:h100"))
	assert.Equal(t, 3.0, got.get(t, metricNodes, "node_state:unavailable", "gpu_type:h100"))
	assert.Equal(t, 1.0, got.get(t, metricNodes, "node_state:tainted", "gpu_type:h100"))
	assert.Equal(t, 1.0, got.get(t, metricNodes, "node_state:unsupported", "gpu_slicing_mode:mig"))
	assert.Equal(t, 1.0, got.get(t, metricNodes, "node_state:unsupported", "gpu_resource:nvidia.com/gpu.shared", "gpu_sharing_mode:mps"))
	assert.Equal(t, 1.0, got.get(t, metricDegraded, rack, "domain_state:free", "gpu_type:h100"))
	assert.Equal(t, 11.0, got.get(t, metricGPUs, rack, "gpu_state:free", "domain_state:free", "gpu_type:h100"), "shared replicas are never GPUs")
	assert.Equal(t, 11.0, got.get(t, metricDomainGPUs, rack, "topology_domain:rack-1", "gpu_state:free", "gpu_type:h100"))

	// A rack whose only node is cordoned is unusable
	assert.Equal(t, 1.0, got.get(t, metricUnusable, rack, "gpu_type:h100"))
	assert.Equal(t, 1.0, got.get(t, metricFree, rack, "gpu_type:h100"))
	assert.Equal(t, 2.0, got.get(t, metricTotal, rack, "gpu_type:h100"))
	assert.Equal(t, 0.0, got.get(t, metricDomainGPUs, rack, "topology_domain:rack-2", "gpu_state:free", "gpu_type:h100"))

	// Unschedulable GPUs aren't sent in v1 (decision O1)
	for key := range got {
		assert.NotContains(t, key, "unschedulable")
		assert.NotContains(t, key, metricPrefix+"unavailable|")
	}
}

func TestDomainGPUsAreCappedPerLevel(t *testing.T) {
	e := newEnv(t, map[string]interface{}{"gpu_topology.max_domains_per_level": 2})
	e.exampleA()

	got := e.run(t)
	assert.Equal(t, 0, got.count(metricDomainGPUs), "3 racks > 2")
	assert.Equal(t, 3.0, got.get(t, metricTotal, rack), "the other metrics are sent")
	assert.True(t, e.check.cappedLevels["kueue/default/h100/nvidia.com/gpu/h100/"+rackLabel])

	e.check.maxDomainsPerLevel = 3
	got = e.run(t)
	assert.Equal(t, 6, got.count(metricDomainGPUs), "3 racks x free/allocated")
	assert.Empty(t, e.check.cappedLevels)

	e.check.maxDomainsPerLevel = 0
	got = e.run(t)
	assert.Equal(t, 0, got.count(metricDomainGPUs), "0 disables the per-domain series")
	assert.Empty(t, e.check.cappedLevels, "without a warning")
}

func TestImplicitHostLevel(t *testing.T) {
	e := newEnv(t, nil)
	e.setTopology("racks", rackLabel)
	e.setFlavor("h100", "racks", nil)
	e.setNode("n1", map[string]string{rackLabel: "rack-1", productLabel: "NVIDIA-H100-80GB-HBM3"}, 4)

	got := e.run(t)

	assert.Equal(t, 1.0, got.get(t, metricFree, host, "topology_level_depth:1", "topology_level_implicit:true"))
	assert.Equal(t, 1.0, got.get(t, metricFree, rack, "topology_level_depth:0", "topology_level_implicit:false"))
	assert.Equal(t, 2, got.count(metricDomainGPUs), "per-domain series for the rack level only")
}

func TestCommonTags(t *testing.T) {
	e := newEnv(t, map[string]interface{}{"disable_cluster_name_tag_key": true})
	e.tagger.SetGlobalTags([]string{"kube_cluster_name:prod-eu", "env:prod"}, nil, nil, nil)

	assert.ElementsMatch(t, []string{"kube_cluster_name:prod-eu", "env:prod", "orch_cluster_id:cluster-uid"}, e.check.commonTags(),
		"no duplicate kube_cluster_name, no cluster_name")

	e.check.cluster = func() (string, string) { return "", "" }
	e.tagger.SetGlobalTags(nil, nil, nil, nil)
	assert.Empty(t, e.check.commonTags())
	assert.True(t, e.check.warnedNoClusterName)
}

func TestConfigure(t *testing.T) {
	for name, tt := range map[string]struct {
		values map[string]interface{}
		skip   bool
	}{
		"gpu topology off": {map[string]interface{}{"gpu_topology.enabled": false, "cluster_agent.kueue.enabled": true}, true},
		"no scheduler":     {map[string]interface{}{"gpu_topology.enabled": true}, true},
		"kueue":            {map[string]interface{}{"gpu_topology.enabled": true, "cluster_agent.kueue.enabled": true}, false},
		"kai":              {map[string]interface{}{"gpu_topology.enabled": true, "cluster_agent.kai_scheduler.enabled": true}, false},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCheck(nil, nil, config.NewMockWithOverrides(t, tt.values), &gate{})
			err := c.Configure(mocksender.CreateDefaultDemultiplexer(t), 0, []byte("{}"), nil, "test", "provider")
			if tt.skip {
				assert.ErrorIs(t, err, check.ErrSkipCheckInstance)
			} else {
				assert.NoError(t, err)
			}
		})
	}

	e := newEnv(t, map[string]interface{}{
		"gpu_topology.assumed_tolerations": []interface{}{map[string]interface{}{"key": "k", "operator": "Exists", "effect": "NoSchedule"}},
	})
	assert.Equal(t, "k", e.check.assumedTolerations[0].Key)
	assert.Equal(t, "Exists", e.check.assumedTolerations[0].Operator)
	assert.Equal(t, "NoSchedule", e.check.assumedTolerations[0].Effect)
	assert.Equal(t, "kai.scheduler/node-pool", e.check.nodePoolLabel, "default")
}

// TestEmittedMetricsFollowTheSpec checks that the check sends exactly the
// cluster metrics of the GPU spec, which feed metadata.csv and the billing
// allowlist, with the tags and tag values it declares.
func TestEmittedMetricsFollowTheSpec(t *testing.T) {
	specs, err := gpuspec.LoadSpecs()
	require.NoError(t, err)

	e := newEnv(t, nil)
	hosts := e.exampleA()
	e.wmeta.Set(gpuPod("p", hosts[0], "Running", 1))
	e.setNode("mig", rackNode("rack-1", "mig"), 0, func(n *workloadmeta.KubernetesNode) {
		n.MIGCapacity = map[string]int64{"nvidia.com/mig-1g.10gb": 7}
	})
	e.setFlavor("empty", "default", map[string]string{poolLabel: "none"})
	e.setKAITopology("kai-racks", rackLabel, hostLabel)
	got := e.run(t)
	require.NotZero(t, got.count(metricFree, "job_scheduler:kai"))

	emitted := map[string]bool{}
	for key := range got {
		name, tagList, _ := strings.Cut(key, "|")
		emitted[name] = true
		short := strings.TrimPrefix(name, specs.Metrics.MetricPrefix+".")
		metricSpec, found := specs.ClusterMetrics.Metrics[short]
		require.Truef(t, found, "%s isn't in cluster_metrics.yaml", name)
		expected, _, err := gpuspec.ExpectedTagsForMetric(specs.Tags, metricSpec)
		require.NoError(t, err)
		for _, tag := range strings.Split(tagList, ",") {
			tagName, value, _ := strings.Cut(tag, ":")
			tagSpec, found := expected[tagName]
			if !assert.Truef(t, found, "%s: tag %s isn't declared", name, tagName) {
				continue
			}
			if tagSpec.Regex != nil {
				assert.Regexpf(t, tagSpec.Regex, value, "%s: tag %s", name, tag)
			}
		}
		hasFlavor, hasPool := strings.Contains(tagList, tagResourceFlavor+":"), strings.Contains(tagList, tagNodePool+":")
		assert.Truef(t, hasFlavor != hasPool, "%s: exactly one of %s and %s: %s", name, tagResourceFlavor, tagNodePool, tagList)
		for tagName, tagSpec := range expected {
			if tagSpec.Optional || tagName == "gpu_slicing_mode" || tagName == "gpu_sharing_mode" {
				continue
			}
			assert.Containsf(t, tagList, tagName+":", "%s: tag %s is missing", name, tagName)
		}
	}

	var declared []string
	for name := range specs.ClusterMetrics.Metrics {
		declared = append(declared, gpuspec.PrefixedMetricName(specs, name))
	}
	assert.ElementsMatch(t, declared, slices.Collect(maps.Keys(emitted)))
}
