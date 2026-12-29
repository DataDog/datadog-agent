// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
)

// fakeEstimator estimates the configs by the ID in their instance.
type fakeEstimator struct {
	objects    map[string]int
	incomplete bool
	resets     int
	weights    *resourceWeights
}

func (e *fakeEstimator) estimate(_ context.Context, instance integration.Data) (map[string]int, bool) {
	for id, count := range e.objects {
		if strings.Contains(string(instance), "id: "+id) {
			return map[string]int{"small": count}, !e.incomplete
		}
	}
	return nil, false
}

func (e *fakeEstimator) weight(resource string) float64 {
	if e.weights != nil {
		return e.weights.weight(resource)
	}
	if resource == "large" {
		return 20
	}
	return 10
}

func (e *fakeEstimator) reset() {
	e.resets++
}

func findConfig(t *testing.T, d *dispatcher, instance string) integration.Config {
	t.Helper()
	d.store.RLock()
	defer d.store.RUnlock()
	for _, config := range d.store.digestToConfig {
		if strings.Contains(string(config.Instances[0]), instance) {
			return config
		}
	}
	require.Fail(t, "config not found", instance)
	return integration.Config{}
}

// idsPerRunner returns the IDs in the instances of each runner's configs.
func idsPerRunner(d *dispatcher) map[string][]string {
	d.store.RLock()
	defer d.store.RUnlock()
	ids := map[string][]string{}
	for name, node := range d.store.nodes {
		for _, config := range node.digestToConfig {
			_, id, _ := strings.Cut(string(config.Instances[0]), "id: ")
			ids[name] = append(ids[name], strings.TrimSpace(id))
		}
		slices.Sort(ids[name])
	}
	return ids
}

// newFreshDispatcher returns a dispatcher that just became leader: its runners
// report nothing yet.
func newFreshDispatcher(t *testing.T, estimator costEstimator) *dispatcher {
	t.Helper()
	d := newResourcesDispatcher(t, map[string][]resourceCheck{"r1": {}, "r2": {}, "r3": {}})
	d.costEstimators = nil
	if estimator != nil {
		d.costEstimators = map[string]costEstimator{ksmCheck: estimator, orchCheck: estimator}
	}
	return d
}

var freshObjects = map[string]int{"pods": 40000, "replicasets": 25000, "nodes": 20000, "jobs": 15000, "configmaps": 10000, "tiny": 10}

func freshConfigs() []integration.Config {
	configs := make([]integration.Config, 0, len(freshObjects))
	for _, id := range slices.Sorted(maps.Keys(freshObjects)) {
		configs = append(configs, resourceCheck{name: ksmCheck, id: id}.config())
	}
	return configs
}

func TestScheduleFreshStart(t *testing.T) {
	d := newFreshDispatcher(t, &fakeEstimator{objects: freshObjects})
	d.Schedule(freshConfigs())

	var groups [][]string
	for _, ids := range idsPerRunner(d) {
		groups = append(groups, ids)
	}
	// By number of checks, each runner would get 2 of them.
	assert.ElementsMatch(t, [][]string{{"pods", "tiny"}, {"configmaps", "replicasets"}, {"jobs", "nodes"}}, groups)
	requireNotLocked(t, d.store)
}

func TestScheduleWithoutEstimates(t *testing.T) {
	for name, estimator := range map[string]costEstimator{
		"disabled":        nil,
		"no estimate":     &fakeEstimator{},
		"other estimator": &fakeEstimator{objects: map[string]int{"other": 1}},
	} {
		t.Run(name, func(t *testing.T) {
			d := newFreshDispatcher(t, estimator)
			d.Schedule(freshConfigs())
			for runner, ids := range idsPerRunner(d) {
				assert.Len(t, ids, 2, runner)
			}
		})
	}

	t.Run("node agents in the pool", func(t *testing.T) {
		d := newFreshDispatcher(t, &fakeEstimator{objects: freshObjects})
		d.advancedDispatching.Store(false)
		d.Schedule(freshConfigs())
		assert.Empty(t, d.store.estimates)
		for runner, ids := range idsPerRunner(d) {
			assert.Len(t, ids, 2, runner)
		}
	})
}

func TestDispatchDanglingLargestFirst(t *testing.T) {
	d := newFreshDispatcher(t, &fakeEstimator{objects: freshObjects})
	nodes := maps.Clone(d.store.nodes)
	clear(d.store.nodes)
	estimator := d.costEstimators[ksmCheck].(*fakeEstimator)
	estimator.objects, estimator.incomplete = nil, true
	d.Schedule(freshConfigs())
	estimator.objects, estimator.incomplete = freshObjects, false
	require.Len(t, d.store.danglingConfigs, len(freshObjects))

	d.store.nodes = nodes
	d.dispatchDangling()
	var groups [][]string
	for _, ids := range idsPerRunner(d) {
		groups = append(groups, ids)
	}
	assert.ElementsMatch(t, [][]string{{"pods", "tiny"}, {"configmaps", "replicasets"}, {"jobs", "nodes"}}, groups)
}

func TestEstimatesLifecycle(t *testing.T) {
	estimator := &fakeEstimator{objects: maps.Clone(freshObjects)}
	d := newFreshDispatcher(t, estimator)
	configs := freshConfigs()
	d.Schedule(configs)
	assert.Len(t, d.store.estimates, len(configs))

	d.Unschedule(configs[:1])
	assert.Len(t, d.store.estimates, len(configs)-1)

	estimator.objects["pods"] = 50000
	d.rebalanceUsingUtilization(false)
	pods := findConfig(t, d, "id: pods")
	assert.Equal(t, 500000, d.store.estimates[pods.Digest()].cost)

	d.reset()
	assert.Empty(t, d.store.estimates)
	assert.Equal(t, 2, estimator.resets) // one per check
}

func TestReportedResourcesWinOverEstimates(t *testing.T) {
	pods := resourceCheck{ksmCheck, "pods", 900, 5000}
	unreported := resourceCheck{ksmCheck, "unreported", 900, 0}
	d := newResourcesDispatcher(t, map[string][]resourceCheck{"r1": {pods, unreported}, "r2": {}})
	d.costEstimators[ksmCheck] = &fakeEstimator{objects: map[string]int{"pods": 40000, "unreported": 3000}}

	d.updateEstimates([]integration.Config{pods.config(), unreported.config()})
	assert.Equal(t, 400000, d.configResources(pods.digest(), pods.config()))

	d.rebalanceUsingUtilization(false)
	assert.Equal(t, 50000, d.configResources(pods.digest(), pods.config()))
	assert.Equal(t, 30000, d.configResources(unreported.digest(), unreported.config()))
	assert.Equal(t, map[string][]string{"r1": {"pods"}, "r2": {"unreported"}}, idsPerRunner(d))
}

func TestPartlyReportedConfigKeepsEstimate(t *testing.T) {
	d := newResourcesDispatcher(t, map[string][]resourceCheck{"r1": {}})
	config := integration.Config{Name: ksmCheck, ClusterCheck: true, Instances: []integration.Data{integration.Data("id: light"), integration.Data("id: heavy")}}
	d.addConfig(config, "r1")
	stats := types.CLCRunnersStats{}
	d.clcRunnersClient.(*rebalanceTestClcRunnerClient).testStats["ip-r1"] = stats
	report := func(instance, count int) {
		id := checkid.BuildID(config.Name, config.FastDigest(), config.Instances[instance], config.InitConfig)
		stats[string(id)] = types.CLCRunnerStats{AverageExecutionTime: 900, TotalRuns: 10, ResourceCounts: map[string]int{"small": count}}
	}
	d.costEstimators[ksmCheck] = &fakeEstimator{objects: map[string]int{"light": 200, "heavy": 40000}}
	d.updateEstimates([]integration.Config{config})
	assert.Equal(t, 402000, d.configResources(config.Digest(), config))

	report(0, 100)
	d.rebalanceUsingUtilization(false)
	assert.Equal(t, 401000, d.configResources(config.Digest(), config))

	report(1, 30000)
	d.rebalanceUsingUtilization(false)
	assert.Equal(t, 301000, d.configResources(config.Digest(), config))
}

func TestUnsyncedResourcesKeepEstimate(t *testing.T) {
	check := resourceCheck{ksmCheck, "pods", 900, 0}
	d := newResourcesDispatcher(t, map[string][]resourceCheck{"r1": {check}})
	config := check.config()
	d.costEstimators[ksmCheck] = &fakeEstimator{objects: map[string]int{"pods": 40000}}
	d.updateEstimates([]integration.Config{config})
	report := func(counts map[string]int) {
		for id, stats := range d.clcRunnersClient.(*rebalanceTestClcRunnerClient).testStats["ip-r1"] {
			stats.ResourceCounts = counts
			d.clcRunnersClient.(*rebalanceTestClcRunnerClient).testStats["ip-r1"][id] = stats
		}
		d.rebalanceUsingUtilization(false)
	}

	report(map[string]int{"large": 1000})
	assert.Equal(t, 20000+400000, d.configResources(config.Digest(), config))
	report(map[string]int{"large": 1000, "small": 30000})
	assert.Equal(t, 20000+300000, d.configResources(config.Digest(), config))
}

func TestUnscheduledConfigKeepsNoEstimate(t *testing.T) {
	d := newFreshDispatcher(t, &fakeEstimator{objects: freshObjects})
	unscheduled := resourceCheck{name: ksmCheck, id: "pods"}
	d.updateScheduledEstimates([]integration.Config{unscheduled.config()})
	assert.Empty(t, d.store.estimates)
}

func TestIncompleteEstimateIsRefreshed(t *testing.T) {
	check := resourceCheck{ksmCheck, "pods", 900, 10}
	d := newResourcesDispatcher(t, map[string][]resourceCheck{"r1": {check}})
	estimator := &fakeEstimator{incomplete: true}
	d.costEstimators[ksmCheck] = estimator
	d.updateEstimates([]integration.Config{check.config()})

	estimator.objects, estimator.incomplete = map[string]int{"pods": 40000}, false
	d.rebalanceUsingUtilization(false)
	assert.Equal(t, resourceEstimate{counts: d.store.estimates[check.digest()].counts, cost: 400000, complete: true}, d.store.estimates[check.digest()])
}

func TestRebalanceCountsUnreportedConfigs(t *testing.T) {
	fresh := resourceCheck{name: ksmCheck, id: "fresh"}
	pods, replicaSets := resourceCheck{ksmCheck, "pods", 900, 40000}, resourceCheck{ksmCheck, "replicasets", 900, 20000}
	d := newResourcesDispatcher(t, map[string][]resourceCheck{"r1": {pods, replicaSets}, "r2": {}, "r3": {}})
	d.costEstimators[ksmCheck] = &fakeEstimator{objects: map[string]int{"fresh": 50000}}
	d.addConfig(fresh.config(), "r2")

	d.rebalanceUsingUtilization(false)
	assert.Equal(t, map[string][]string{"r1": {"pods"}, "r2": {"fresh"}, "r3": {"replicasets"}}, idsPerRunner(d))
}

func TestReportedZeroIsNotEstimated(t *testing.T) {
	empty := resourceCheck{ksmCheck, "empty", 900, 1}
	d := newResourcesDispatcher(t, map[string][]resourceCheck{"r1": {empty}})
	for _, stats := range d.clcRunnersClient.(*rebalanceTestClcRunnerClient).testStats["ip-r1"] {
		stats.ResourceCounts["small"], stats.ResourceCounts["large"] = 0, 0
	}
	d.costEstimators[ksmCheck] = &fakeEstimator{objects: map[string]int{"empty": 40000}}
	d.updateEstimates([]integration.Config{empty.config()})

	d.rebalanceUsingUtilization(false)
	assert.Zero(t, d.configResources(empty.digest(), empty.config()))
}

func TestDisabledBalancingIgnoresReports(t *testing.T) {
	pods := resourceCheck{ksmCheck, "pods", 900, 40000}
	replicaSets := resourceCheck{ksmCheck, "replicasets", 900, 25000}
	light := resourceCheck{ksmCheck, "light", 900, 10}
	d := newResourcesDispatcher(t, map[string][]resourceCheck{"r1": {pods, replicaSets}, "r2": {light}})
	d.costEstimators = nil

	assert.Empty(t, d.rebalanceUsingUtilization(false))
	assert.Zero(t, d.configResources(pods.digest(), pods.config()))
}

func TestResourceCost(t *testing.T) {
	d := &dispatcher{costEstimators: map[string]costEstimator{ksmCheck: &fakeEstimator{weights: &ksmWeights}}}
	assert.Equal(t, 16000+400+2000, d.resourceCost(ksmCheck, map[string]int{"pods": 1000, "configmaps": 1000, "widgets": 1000}))
	assert.Zero(t, d.resourceCost("http_check", map[string]int{"pods": 1000}))
}
