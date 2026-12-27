// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
)

const (
	ksmCheck  = "kubernetes_state_core"
	orchCheck = "orchestrator"
)

type resourceCheck struct {
	name      string
	id        string
	execTime  int // ms, every 15s
	resources int // objects of 10 KB
}

func (c resourceCheck) config() integration.Config {
	return integration.Config{Name: c.name, ClusterCheck: true, Instances: []integration.Data{integration.Data("id: " + c.id)}}
}

func (c resourceCheck) digest() string {
	config := c.config()
	return config.Digest()
}

// newResourcesDispatcher returns a dispatcher whose "kube" runners, with 4
// workers each, report the given checks. Nothing is measured yet.
func newResourcesDispatcher(t *testing.T, runners map[string][]resourceCheck) *dispatcher {
	t.Helper()
	d := newAdvancedDispatcher(t, kubeGroups)
	d.rebalanceMinPercImprovement = 10
	d.stickiness = stickinessConfig{}
	client := &rebalanceTestClcRunnerClient{testStats: map[string]types.CLCRunnersStats{}}
	d.clcRunnersClient = client
	d.costEstimators = map[string]costEstimator{ksmCheck: &fakeEstimator{}, orchCheck: &fakeEstimator{}}
	for name, checks := range runners {
		registerWorker(t, d, name, "ip-"+name, types.NodeTypeCLCRunner, "kube")
		stats := types.CLCRunnersStats{}
		for _, c := range checks {
			config := c.config()
			d.addConfig(config, name)
			id := checkid.BuildID(config.Name, config.FastDigest(), config.Instances[0], config.InitConfig)
			checkStats := types.CLCRunnerStats{AverageExecutionTime: c.execTime, TotalRuns: 10}
			if c.resources > 0 {
				checkStats.ResourceCounts = map[string]int{"small": 4 * c.resources / 5, "large": c.resources / 10}
			}
			stats[string(id)] = checkStats
		}
		client.testStats["ip-"+name] = stats
	}
	return d
}

// checksPerRunner returns the IDs of the checks of each runner.
func checksPerRunner(d *dispatcher, checks []resourceCheck) map[string][]string {
	d.store.RLock()
	defer d.store.RUnlock()
	res := map[string][]string{}
	for name := range d.store.nodes {
		res[name] = []string{}
	}
	for _, c := range checks {
		if runner := d.store.digestToNode[c.digest()]; runner != "" {
			res[runner] = append(res[runner], c.id)
		}
	}
	return res
}

func TestRebalanceResources(t *testing.T) {
	pods := resourceCheck{ksmCheck, "pods", 900, 40000}
	replicaSets := resourceCheck{ksmCheck, "replicasets", 300, 25000}
	orchestrator := resourceCheck{orchCheck, "orchestrator", 300, 20000}
	configMaps := resourceCheck{ksmCheck, "configmaps", 150, 15000}
	light := resourceCheck{orchCheck, "light", 150, 0}
	idle := resourceCheck{orchCheck, "idle", 0, 0}
	fast := resourceCheck{ksmCheck, "fast", 0, 25000}
	cpuHeavy1 := resourceCheck{orchCheck, "cpu-heavy-1", 15000, 0}
	cpuHeavy2 := resourceCheck{orchCheck, "cpu-heavy-2", 9000, 0}
	small1, small2 := resourceCheck{ksmCheck, "small-1", 150, 300}, resourceCheck{ksmCheck, "small-2", 150, 200}
	saturating1 := resourceCheck{ksmCheck, "saturating-1", 15000, 5000}
	saturating2 := resourceCheck{ksmCheck, "saturating-2", 15000, 4000}
	saturating3 := resourceCheck{ksmCheck, "saturating-3", 15000, 3000}
	saturating4 := resourceCheck{ksmCheck, "saturating-4", 15000, 2000}
	even := resourceCheck{ksmCheck, "even", 150, 14000}
	moving := resourceCheck{ksmCheck, "moving", 1800, 5000}
	cpu1, cpu2, cpu3 := resourceCheck{orchCheck, "cpu-1", 15000, 0}, resourceCheck{orchCheck, "cpu-2", 15000, 0}, resourceCheck{orchCheck, "cpu-3", 7500, 0}
	cpu4, cpu5, cpu6 := resourceCheck{orchCheck, "cpu-4", 15000, 0}, resourceCheck{orchCheck, "cpu-5", 15000, 0}, resourceCheck{orchCheck, "cpu-6", 15000, 0}
	cpuExtra := resourceCheck{orchCheck, "cpu-extra", 2400, 0}
	busySmall1, busySmall2 := resourceCheck{ksmCheck, "busy-small-1", 15000, 100}, resourceCheck{ksmCheck, "busy-small-2", 15000, 90}

	tests := []struct {
		name    string
		runners map[string][]resourceCheck
		want    map[string][]string
	}{
		{
			name:    "resources spread although utilization is even and low",
			runners: map[string][]resourceCheck{"r1": {pods, replicaSets}, "r2": {orchestrator}, "r3": {configMaps}},
			want:    map[string][]string{"r1": {"pods"}, "r2": {"orchestrator", "configmaps"}, "r3": {"replicasets"}},
		},
		{
			name:    "even resources stay",
			runners: map[string][]resourceCheck{"r1": {replicaSets, configMaps}, "r2": {pods}},
			want:    map[string][]string{"r1": {"replicasets", "configmaps"}, "r2": {"pods"}},
		},
		{
			name:    "difference too small to be worth a move",
			runners: map[string][]resourceCheck{"r1": {small1, small2}, "r2": {light}},
			want:    map[string][]string{"r1": {"small-1", "small-2"}, "r2": {"light"}},
		},
		{
			name:    "checks too fast to be measured still move",
			runners: map[string][]resourceCheck{"r1": {pods, fast}, "r2": {light}},
			want:    map[string][]string{"r1": {"pods"}, "r2": {"fast", "light"}},
		},
		{
			name:    "checks without resources nor execution time stay",
			runners: map[string][]resourceCheck{"r1": {pods, replicaSets, idle}, "r2": {light}},
			want:    map[string][]string{"r1": {"pods", "idle"}, "r2": {"replicasets", "light"}},
		},
		{
			name:    "other checks are still balanced by utilization",
			runners: map[string][]resourceCheck{"r1": {pods, cpuHeavy1, cpuHeavy2}, "r2": {replicaSets}},
			want:    map[string][]string{"r1": {"pods", "cpu-heavy-2"}, "r2": {"replicasets", "cpu-heavy-1"}},
		},
		{
			// By resources alone, r2 would get the 3 others and 3 of its 4 workers.
			name:    "a runner is not overloaded to even out resources",
			runners: map[string][]resourceCheck{"r1": {pods, saturating1, saturating2, saturating3, saturating4}, "r2": {}},
			want:    map[string][]string{"r1": {"pods", "saturating-4"}, "r2": {"saturating-1", "saturating-2", "saturating-3"}},
		},
		{
			name:    "checks with few resources are balanced by utilization",
			runners: map[string][]resourceCheck{"r1": {busySmall1, busySmall2}, "r2": {light}},
			want:    map[string][]string{"r1": {"busy-small-1"}, "r2": {"busy-small-2", "light"}},
		},
		{
			// r2 would go from 79% to 82%.
			name:    "a move that would overload a runner because of other checks",
			runners: map[string][]resourceCheck{"r1": {even, moving, cpu1, cpu2, cpu3}, "r2": {cpu4, cpu5, cpu6, cpuExtra}},
			want:    map[string][]string{"r1": {"even", "moving", "cpu-1", "cpu-2", "cpu-3"}, "r2": {"cpu-4", "cpu-5", "cpu-6", "cpu-extra"}},
		},
		{
			name:    "an overloaded runner is relieved although resources are even",
			runners: map[string][]resourceCheck{"r1": {saturating1, saturating2, saturating3, saturating4}, "r2": {even}},
			want:    map[string][]string{"r1": {"saturating-1", "saturating-2", "saturating-3"}, "r2": {"even", "saturating-4"}},
		},
	}
	all := []resourceCheck{moving, cpu1, cpu2, cpu3, cpu4, cpu5, cpu6, cpuExtra, even, busySmall1, busySmall2, pods, replicaSets, orchestrator, configMaps, light, idle, fast, cpuHeavy1, cpuHeavy2, small1, small2, saturating1, saturating2, saturating3, saturating4}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newResourcesDispatcher(t, tt.runners)
			d.rebalanceUsingUtilization(false)
			got := checksPerRunner(d, all)
			require.Len(t, got, len(tt.want))
			for runner, ids := range tt.want {
				assert.ElementsMatch(t, ids, got[runner], runner)
			}
			requireNotLocked(t, d.store)
		})
	}
}

func TestRebalanceResourcesIgnoresRunnersOfOtherGroups(t *testing.T) {
	pods := resourceCheck{ksmCheck, "pods", 900, 40000}
	replicaSets := resourceCheck{ksmCheck, "replicasets", 300, 25000}
	idle := resourceCheck{orchCheck, "idle", 0, 0}
	d := newResourcesDispatcher(t, map[string][]resourceCheck{"r1": {pods, replicaSets}, "r2": {}, "left": {idle}})
	d.store.Lock()
	d.store.nodes["left"].group = ""
	d.store.Unlock()

	d.rebalanceUsingUtilization(false)
	assert.Equal(t, map[string][]string{"r1": {"pods"}, "r2": {"replicasets"}, "left": {"idle"}},
		checksPerRunner(d, []resourceCheck{pods, replicaSets, idle}))
}

func TestRebalanceResourcesLeavesRunnersOfOtherGroups(t *testing.T) {
	small := resourceCheck{ksmCheck, "small", 150, 1500}
	large := resourceCheck{ksmCheck, "large", 150, 1600}
	d := newResourcesDispatcher(t, map[string][]resourceCheck{"r1": {large}, "left": {small}})
	d.rebalanceMinPercImprovement = 100
	d.store.Lock()
	d.store.nodes["left"].group = ""
	d.store.Unlock()

	d.rebalanceUsingUtilization(false)
	assert.Equal(t, map[string][]string{"r1": {"small", "large"}, "left": {}},
		checksPerRunner(d, []resourceCheck{small, large}))
}

func TestRebalanceResourcesRelievesTheMostOverloadedRunner(t *testing.T) {
	var six, four []resourceCheck
	for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
		six = append(six, resourceCheck{ksmCheck, id, 15000, 2000})
	}
	for _, id := range []string{"g", "h", "i", "j"} {
		four = append(four, resourceCheck{ksmCheck, id, 15000, 3000})
	}
	d := newResourcesDispatcher(t, map[string][]resourceCheck{"r1": six, "r2": four})

	d.rebalanceUsingUtilization(false)
	got := checksPerRunner(d, append(six, four...))
	assert.Len(t, got["r1"], 5)
	assert.Len(t, got["r2"], 5)
}

func TestForcedRebalanceIgnoresFormerRunnerOfOtherGroup(t *testing.T) {
	pods := resourceCheck{ksmCheck, "pods", 900, 40000}
	light1, light2 := resourceCheck{orchCheck, "light-1", 1500, 0}, resourceCheck{orchCheck, "light-2", 1500, 0}
	d := newResourcesDispatcher(t, map[string][]resourceCheck{"r1": {light1, light2}, "left": {pods}})
	d.store.Lock()
	d.store.nodes["left"].group = ""
	d.store.digestToNode[pods.digest()] = "r1"
	d.store.Unlock()

	d.rebalanceUsingUtilization(true)
	assert.ElementsMatch(t, []string{"pods", "light-1", "light-2"}, checksPerRunner(d, []resourceCheck{pods, light1, light2})["r1"])

	d.store.RLock()
	defer d.store.RUnlock()
	assert.Equal(t, 10*pods.resources, d.configResources(pods.digest(), pods.config()))
}

func TestResourcesIgnoreStaleReports(t *testing.T) {
	pods := resourceCheck{ksmCheck, "pods", 900, 40000}
	d := newResourcesDispatcher(t, map[string][]resourceCheck{"r1": {pods}, "r2": {}})
	client := d.clcRunnersClient.(*rebalanceTestClcRunnerClient)
	client.testStats["ip-r2"] = client.testStats["ip-r1"]
	d.updateRunnersStats()

	distribution := d.currentDistribution()
	config := distribution.configs[pods.digest()]
	assert.Equal(t, "r1", config.Runner)
	assert.Equal(t, 10*pods.resources, config.Resources)
	assert.Equal(t, 10*pods.resources, distribution.runners["r1"].Resources)
	assert.Zero(t, distribution.runners["r2"].Resources)

	// Only the former runner reports it: it counts for the new one.
	client.testStats["ip-r1"] = types.CLCRunnersStats{}
	d.store.nodes["r1"].clcRunnerStats = types.CLCRunnersStats{}
	d.updateRunnersStats()
	distribution = d.currentDistribution()
	assert.Equal(t, 10*pods.resources, distribution.runners["r1"].Resources)
	assert.Zero(t, distribution.runners["r2"].Resources)
	assert.True(t, distribution.configs[pods.digest()].Pinned)
}

func TestFewestResourcesAllOverloaded(t *testing.T) {
	assert.Equal(t, "b", fewestResources([]runnerLoad{
		{name: "a", utilization: 1.2, held: 10},
		{name: "b", utilization: 0.85, resources: 500, held: 500},
	}, ""))
}

func TestPlacementUsesResources(t *testing.T) {
	pods := resourceCheck{ksmCheck, "pods", 150, 40000}
	replicaSets := resourceCheck{ksmCheck, "replicasets", 1500, 10000}
	services := resourceCheck{ksmCheck, "services", 3000, 5000}
	newDispatcher := func(t *testing.T) *dispatcher {
		// r1 is the least utilized runner, and r3 the most.
		d := newResourcesDispatcher(t, map[string][]resourceCheck{"r1": {pods}, "r2": {replicaSets}, "r3": {services}})
		require.Empty(t, d.rebalanceUsingUtilization(false))
		return d
	}
	runnerOf := func(d *dispatcher, c resourceCheck) string {
		d.store.RLock()
		defer d.store.RUnlock()
		return d.store.digestToNode[c.digest()]
	}

	t.Run("new configs of a check that reports resources", func(t *testing.T) {
		d := newDispatcher(t)
		first, second := resourceCheck{name: ksmCheck, id: "new-1"}, resourceCheck{name: ksmCheck, id: "new-2"}
		d.add(first.config())
		assert.Equal(t, "r3", runnerOf(d, first))
		// Counted as the median, so r3 now holds 15000 objects.
		d.add(second.config())
		assert.Equal(t, "r2", runnerOf(d, second))
	})

	t.Run("rescheduled config keeps its count", func(t *testing.T) {
		d := newDispatcher(t)
		d.store.Lock()
		d.store.nodes["r1"].heartbeat = 0
		d.store.Unlock()
		d.expireNodes()
		d.dispatchDangling()
		assert.Equal(t, "r3", runnerOf(d, pods))

		fresh := resourceCheck{name: ksmCheck, id: "new"}
		d.add(fresh.config())
		assert.Equal(t, "r2", runnerOf(d, fresh))
	})

	t.Run("config that ran but reports nothing yet", func(t *testing.T) {
		syncing := resourceCheck{ksmCheck, "syncing", 150, 0}
		d := newResourcesDispatcher(t, map[string][]resourceCheck{"r1": {pods}, "r2": {replicaSets, syncing}, "r3": {services}})
		d.rebalanceUsingUtilization(false)
		d.store.RLock()
		defer d.store.RUnlock()
		assert.Equal(t, 100000, d.configResources(syncing.digest(), syncing.config()))
	})

	t.Run("other checks use utilization", func(t *testing.T) {
		d := newDispatcher(t)
		other := resourceCheck{name: orchCheck, id: "other"}
		d.add(other.config())
		assert.Equal(t, "r1", runnerOf(d, other))
	})

	t.Run("a complete estimate wins over the median", func(t *testing.T) {
		d := newDispatcher(t)
		estimated := resourceCheck{name: ksmCheck, id: "estimated"}
		d.costEstimators[ksmCheck] = &fakeEstimator{objects: map[string]int{"estimated": 8000}}
		d.Schedule([]integration.Config{estimated.config()})
		patched := findConfig(t, d, "id: estimated")
		d.store.RLock()
		defer d.store.RUnlock()
		assert.Equal(t, "r3", d.store.digestToNode[patched.Digest()])
		assert.Equal(t, 80000, d.configResources(patched.Digest(), patched))
	})

	t.Run("an incomplete estimate is at least the median", func(t *testing.T) {
		for objects, want := range map[int]int{8000: 100000, 20000: 200000} {
			d := newDispatcher(t)
			d.costEstimators[ksmCheck] = &fakeEstimator{objects: map[string]int{"estimated": objects}, incomplete: true}
			d.Schedule([]integration.Config{resourceCheck{name: ksmCheck, id: "estimated"}.config()})
			patched := findConfig(t, d, "id: estimated")
			d.store.RLock()
			assert.Equal(t, want, d.configResources(patched.Digest(), patched))
			d.store.RUnlock()
		}
	})

	t.Run("nothing reported yet", func(t *testing.T) {
		d := newResourcesDispatcher(t, map[string][]resourceCheck{"r1": {pods}, "r2": {}})
		d.add(services.config())
		assert.Equal(t, "r2", runnerOf(d, services))
	})
}
