// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	le "github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/leaderelection/metrics"
)

// kubeGroups declares the "kube" runner group claiming the kube-family checks.
const kubeGroups = `[{"name":"kube","checks":["kubernetes_state_core","orchestrator"]}]`

// newGroupDispatcher returns a dispatcher with the given runner groups
// declared (cluster_checks.runner_groups, JSON-encoded as in its env var).
func newGroupDispatcher(t *testing.T, groups string) *dispatcher {
	t.Helper()
	declared := []interface{}{}
	if groups != "" {
		require.NoError(t, json.Unmarshal([]byte(groups), &declared))
	}
	configmock.New(t).SetInTest("cluster_checks.runner_groups", declared)
	return newDispatcher(taggerfxmock.SetupFakeTagger(t), nil)
}

// registerWorker registers a worker in the given runner group ("" for a
// general worker) via the status POST path, the way real workers do.
func registerWorker(t *testing.T, d *dispatcher, name, ip string, nodeType types.NodeType, group string) {
	t.Helper()
	d.processNodeStatus(name, ip, types.NodeStatus{NodeType: nodeType, Group: group})
}

func TestParseRunnerGroups(t *testing.T) {
	tests := []struct {
		name       string
		groups     []runnerGroup
		wantChecks map[string]string
		wantGroups []string
	}{
		{"not set", nil, nil, nil},
		{"groups", []runnerGroup{{"kube", []string{"kubernetes_state_core", "orchestrator"}}, {"kafka", []string{"kafka_consumer"}}},
			map[string]string{"kubernetes_state_core": "kube", "orchestrator": "kube", "kafka_consumer": "kafka"}, []string{"kafka", "kube"}},
		{"a check claimed twice stays with the first group listed", []runnerGroup{{"b", []string{"x"}}, {"a", []string{"x", "y"}}},
			map[string]string{"x": "b", "y": "a"}, []string{"a", "b"}},
		{"unnamed group is ignored", []runnerGroup{{"", []string{"x"}}, {"kube", []string{"y"}}}, map[string]string{"y": "kube"}, []string{"kube"}},
		{"duplicate group is ignored", []runnerGroup{{"kube", []string{"x"}}, {"kube", []string{"y"}}}, map[string]string{"x": "kube"}, []string{"kube"}},
		{"group without checks", []runnerGroup{{"kube", nil}}, map[string]string{}, []string{"kube"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checkGroup, runnerGroups := parseRunnerGroups(tt.groups)
			assert.Equal(t, tt.wantChecks, checkGroup)
			assert.ElementsMatch(t, tt.wantGroups, slices.Collect(maps.Keys(runnerGroups)))
		})
	}
}

func TestLoadRunnerGroups(t *testing.T) {
	want := map[string]string{"kubernetes_state_core": "kube", "orchestrator": "kube"}

	t.Run("yaml", func(t *testing.T) {
		cfg := configmock.NewFromYAML(t, `
cluster_checks:
  runner_groups:
    - name: kube
      checks: [kubernetes_state_core, orchestrator]
`)
		checkGroup, _ := loadRunnerGroups(cfg)
		assert.Equal(t, want, checkGroup)
	})

	t.Run("env var", func(t *testing.T) {
		t.Setenv("DD_CLUSTER_CHECKS_RUNNER_GROUPS", kubeGroups)
		checkGroup, _ := loadRunnerGroups(configmock.New(t))
		assert.Equal(t, want, checkGroup)
	})

	t.Run("unknown field disables runner groups", func(t *testing.T) {
		t.Setenv("DD_CLUSTER_CHECKS_RUNNER_GROUPS", `[{"name":"kube","checksInclude":["orchestrator"]}]`)
		checkGroup, runnerGroups := loadRunnerGroups(configmock.New(t))
		assert.Nil(t, checkGroup)
		assert.Nil(t, runnerGroups)
	})

	t.Run("not set", func(t *testing.T) {
		checkGroup, runnerGroups := loadRunnerGroups(configmock.New(t))
		assert.Nil(t, checkGroup)
		assert.Nil(t, runnerGroups)
	})
}

func TestDispatchRespectsRunnerGroups(t *testing.T) {
	tests := []struct {
		name    string
		workers map[string]string // worker name -> group
		check   string
		want    []string
	}{
		{"claimed check only goes to its group", map[string]string{"kube-1": "kube", "agent-1": ""}, "kubernetes_state_core", []string{"kube-1"}},
		{"unclaimed check only goes to general workers", map[string]string{"kube-1": "kube", "agent-1": ""}, "http_check", []string{"agent-1"}},
		{"group down: claimed check has no worker (strict)", map[string]string{"agent-1": ""}, "kubernetes_state_core", nil},
		{"worker in an unknown group runs nothing", map[string]string{"rogue": "foo"}, "http_check", nil},
		{"several group workers", map[string]string{"kube-2": "kube", "kube-1": "kube", "agent-1": ""}, "orchestrator", []string{"kube-1", "kube-2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newGroupDispatcher(t, kubeGroups)
			i := 0
			for name, group := range tt.workers {
				i++
				registerWorker(t, d, name, fmt.Sprintf("10.0.0.%d", i), types.NodeTypeCLCRunner, group)
			}

			d.store.RLock()
			assert.Equal(t, tt.want, d.groupNodes(d.checkGroup[tt.check]))
			node, anyNode := d.getNodeToScheduleCheck(tt.check)
			d.store.RUnlock()

			assert.True(t, anyNode)
			if len(tt.want) == 0 {
				assert.Empty(t, node)
			} else {
				assert.Contains(t, tt.want, node)
			}
			requireNotLocked(t, d.store)
		})
	}
}

func newAdvancedDispatcher(t *testing.T, groups string) *dispatcher {
	t.Helper()
	d := newGroupDispatcher(t, groups)
	d.advancedDispatching.Store(true)
	return d
}

func addConfigs(d *dispatcher, checkName string, n int) {
	for i := range n {
		config := generateIntegration(checkName)
		config.Instances = []integration.Data{integration.Data(fmt.Sprintf("id: %d", i))}
		d.add(config)
	}
}

func checkCounts(d *dispatcher) map[string]int {
	d.store.RLock()
	defer d.store.RUnlock()
	counts := make(map[string]int, len(d.store.nodes))
	for name, node := range d.store.nodes {
		counts[name] = len(node.digestToConfig)
	}
	return counts
}

func assertEvenCounts(t *testing.T, total int, counts ...int) {
	t.Helper()
	sum := 0
	for _, count := range counts {
		sum += count
	}
	assert.Equal(t, total, sum)
	assert.LessOrEqual(t, slices.Max(counts)-slices.Min(counts), 1, "uneven counts: %v", counts)
}

func TestAdvancedDispatchingSpreadsChecksEvenly(t *testing.T) {
	for _, n := range []int{1, 3, 10, 50} {
		t.Run(fmt.Sprintf("%d configs added one by one", n), func(t *testing.T) {
			d := newAdvancedDispatcher(t, "")
			for i := 1; i <= 3; i++ {
				registerWorker(t, d, fmt.Sprintf("runner-%d", i), fmt.Sprintf("10.0.0.%d", i), types.NodeTypeCLCRunner, "")
			}
			addConfigs(d, "http_check", n)

			counts := checkCounts(d)
			assertEvenCounts(t, n, counts["runner-1"], counts["runner-2"], counts["runner-3"])
			requireNotLocked(t, d.store)
		})

		t.Run(fmt.Sprintf("%d dangling configs dispatched at once", n), func(t *testing.T) {
			d := newAdvancedDispatcher(t, "")
			addConfigs(d, "http_check", n)
			for i := 1; i <= 3; i++ {
				registerWorker(t, d, fmt.Sprintf("runner-%d", i), fmt.Sprintf("10.0.0.%d", i), types.NodeTypeCLCRunner, "")
			}
			d.dispatchDangling()

			counts := checkCounts(d)
			assertEvenCounts(t, n, counts["runner-1"], counts["runner-2"], counts["runner-3"])
			requireNotLocked(t, d.store)
		})
	}
}

func TestAdvancedDispatchingSpreadsWithinRunnerGroups(t *testing.T) {
	d := newAdvancedDispatcher(t, kubeGroups)
	registerWorker(t, d, "kube-1", "10.0.0.1", types.NodeTypeCLCRunner, "kube")
	registerWorker(t, d, "kube-2", "10.0.0.2", types.NodeTypeCLCRunner, "kube")
	registerWorker(t, d, "runner-1", "10.0.0.3", types.NodeTypeCLCRunner, "")
	registerWorker(t, d, "runner-2", "10.0.0.4", types.NodeTypeCLCRunner, "")

	// The kube runners hold more checks, but are the only ones eligible for more.
	addConfigs(d, "orchestrator", 7)
	addConfigs(d, "http_check", 2)
	addConfigs(d, "kubernetes_state_core", 2)

	counts := checkCounts(d)
	assertEvenCounts(t, 9, counts["kube-1"], counts["kube-2"])
	assertEvenCounts(t, 2, counts["runner-1"], counts["runner-2"])
	requireNotLocked(t, d.store)
}

func TestAdvancedDispatchingFillsLateRunnerFirst(t *testing.T) {
	d := newAdvancedDispatcher(t, "")
	registerWorker(t, d, "runner-1", "10.0.0.1", types.NodeTypeCLCRunner, "")
	registerWorker(t, d, "runner-2", "10.0.0.2", types.NodeTypeCLCRunner, "")
	addConfigs(d, "http_check", 8)

	registerWorker(t, d, "late", "10.0.0.3", types.NodeTypeCLCRunner, "")
	addConfigs(d, "tcp_check", 4)
	assert.Equal(t, map[string]int{"runner-1": 4, "runner-2": 4, "late": 4}, checkCounts(d))
	requireNotLocked(t, d.store)
}

// newMeasuredDispatcher returns a dispatcher whose last rebalance measured the
// given costs (average execution times in ms) on each runner, without moving
// anything.
func newMeasuredDispatcher(t *testing.T, groups string, runners map[string]string, costs map[string][]int, checkNames map[string]string) *dispatcher {
	t.Helper()
	d := newAdvancedDispatcher(t, groups)
	d.rebalanceMinPercImprovement = 100
	client := &rebalanceTestClcRunnerClient{testStats: map[string]types.CLCRunnersStats{}}
	d.clcRunnersClient = client
	for name, group := range runners {
		registerWorker(t, d, name, "ip-"+name, types.NodeTypeCLCRunner, group)
		stats := types.CLCRunnersStats{}
		for i, ms := range costs[name] {
			config := generateIntegration(checkNames[group])
			config.Instances = []integration.Data{integration.Data(fmt.Sprintf("id: %s-%d", name, i))}
			d.addConfig(config, name)
			id := checkid.BuildID(config.Name, config.FastDigest(), config.Instances[0], config.InitConfig)
			stats[string(id)] = types.CLCRunnerStats{AverageExecutionTime: ms}
		}
		client.testStats["ip-"+name] = stats
	}
	require.Empty(t, d.rebalanceUsingUtilization(false))
	return d
}

func TestAdvancedDispatchingUsesMeasuredUtilization(t *testing.T) {
	light := func(n int) []int { return slices.Repeat([]int{150}, n) }

	tests := []struct {
		name  string
		costs map[string][]int
		add   int
		want  map[string]int
	}{
		{
			"runner with a lone heavy check gets nothing",
			map[string][]int{"runner-1": light(8), "runner-2": light(7), "runner-3": {12000}}, 7,
			map[string]int{"runner-1": 11, "runner-2": 11, "runner-3": 1},
		},
		{
			"batch spreads by estimated cost",
			map[string][]int{"runner-1": light(2), "runner-2": light(2), "runner-3": light(2)}, 9,
			map[string]int{"runner-1": 5, "runner-2": 5, "runner-3": 5},
		},
		{
			"empty runner fills first",
			map[string][]int{"runner-1": light(4), "runner-2": light(4), "runner-3": nil}, 4,
			map[string]int{"runner-1": 4, "runner-2": 4, "runner-3": 4},
		},
		{
			"checks that haven't run count as the median",
			map[string][]int{"runner-1": light(2), "runner-2": light(2), "runner-3": {0, 0, 0}}, 2,
			map[string]int{"runner-1": 3, "runner-2": 3, "runner-3": 3},
		},
		{
			"equal utilization goes to fewer checks",
			map[string][]int{"runner-1": {300}, "runner-2": light(2), "runner-3": light(3)}, 1,
			map[string]int{"runner-1": 2, "runner-2": 2, "runner-3": 3},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newMeasuredDispatcher(t, "", map[string]string{"runner-1": "", "runner-2": "", "runner-3": ""}, tt.costs, map[string]string{"": "http_check"})
			addConfigs(d, "tcp_check", tt.add)
			assert.Equal(t, tt.want, checkCounts(d))
			requireNotLocked(t, d.store)
		})
	}

	t.Run("runner that joined since the rebalance", func(t *testing.T) {
		d := newMeasuredDispatcher(t, "", map[string]string{"runner-1": "", "runner-2": ""},
			map[string][]int{"runner-1": light(4), "runner-2": light(4)}, map[string]string{"": "http_check"})
		// More workers than the default: the late runner is assumed to have as many.
		d.store.Lock()
		d.store.nodes["runner-1"].workers = 12
		d.store.nodes["runner-2"].workers = 12
		d.store.Unlock()
		registerWorker(t, d, "late", "10.0.0.9", types.NodeTypeCLCRunner, "")
		addConfigs(d, "tcp_check", 7)

		counts := checkCounts(d)
		assertEvenCounts(t, 15, counts["runner-1"], counts["runner-2"], counts["late"])
	})

	t.Run("unmeasured configs count for each of their instances", func(t *testing.T) {
		d := newMeasuredDispatcher(t, "", map[string]string{"runner-1": "", "runner-2": ""},
			map[string][]int{"runner-1": light(2), "runner-2": light(2)}, map[string]string{"": "http_check"})
		d.add(createTestMultiInstanceConfig("postgres", 4))
		addConfigs(d, "tcp_check", 4)
		assert.ElementsMatch(t, []int{3, 6}, slices.Collect(maps.Values(checkCounts(d))))
	})

	t.Run("utilization follows added, moved and removed configs", func(t *testing.T) {
		d := newMeasuredDispatcher(t, "", map[string]string{"runner-1": "", "runner-2": ""},
			map[string][]int{"runner-1": {1500, 3000}, "runner-2": {1500}}, map[string]string{"": "http_check"})
		used := func(name string) float64 {
			d.store.RLock()
			defer d.store.RUnlock()
			return d.store.nodes[name].workersUsed
		}
		require.InDelta(t, 0.3, used("runner-1"), 1e-9)
		require.InDelta(t, 0.1, used("runner-2"), 1e-9)

		unmeasured := generateIntegration("tcp_check")
		d.addConfig(unmeasured, "runner-2")
		d.addConfig(unmeasured, "runner-2")
		assert.InDelta(t, 0.2, used("runner-2"), 1e-9)

		heavy := generateIntegration("http_check")
		heavy.Instances = []integration.Data{integration.Data("id: runner-1-1")}
		require.NoError(t, d.moveConfig("runner-1", "runner-2", heavy.Digest()))
		assert.InDelta(t, 0.1, used("runner-1"), 1e-9)
		assert.InDelta(t, 0.4, used("runner-2"), 1e-9)

		d.addConfig(heavy, "runner-1")
		d.removeConfig(unmeasured.Digest())
		assert.InDelta(t, 0.3, used("runner-1"), 1e-9)
		assert.InDelta(t, 0.1, used("runner-2"), 1e-9)
	})

	t.Run("partial and stale stats", func(t *testing.T) {
		d := newMeasuredDispatcher(t, "", map[string]string{"runner-1": "", "runner-2": ""}, nil, nil)
		config := createTestMultiInstanceConfig("postgres", 4)
		d.addConfig(config, "runner-1")
		id := string(checkid.BuildID(config.Name, config.FastDigest(), config.Instances[0], config.InitConfig))
		// runner-2 still reports an instance that now runs on runner-1.
		stats := types.CLCRunnersStats{id: {AverageExecutionTime: 1500}}
		d.clcRunnersClient = &rebalanceTestClcRunnerClient{testStats: map[string]types.CLCRunnersStats{
			"ip-runner-1": stats, "ip-runner-2": maps.Clone(stats),
		}}
		d.updateRunnersStats()
		d.updateConfigCosts()

		d.store.RLock()
		defer d.store.RUnlock()
		assert.InDelta(t, 0.1, d.store.medianCost[""], 1e-9)
		assert.InDelta(t, 0.4, d.store.nodes["runner-1"].workersUsed, 1e-9)
		assert.Zero(t, d.store.nodes["runner-2"].workersUsed)
	})

	t.Run("checks too fast to measure and negative intervals", func(t *testing.T) {
		d := newMeasuredDispatcher(t, "", map[string]string{"runner-1": "", "runner-2": ""}, nil, nil)
		stats := types.CLCRunnersStats{}
		for i, instance := range []string{"id: fast", "min_collection_interval: -5"} {
			config := generateIntegration("http_check")
			config.Instances = []integration.Data{integration.Data(instance)}
			d.addConfig(config, "runner-1")
			id := checkid.BuildID(config.Name, config.FastDigest(), config.Instances[0], config.InitConfig)
			stats[string(id)] = types.CLCRunnerStats{AverageExecutionTime: i * 1000, TotalRuns: 10}
		}
		d.clcRunnersClient = &rebalanceTestClcRunnerClient{testStats: map[string]types.CLCRunnersStats{"ip-runner-1": stats}}
		d.updateRunnersStats()
		d.updateConfigCosts()

		addConfigs(d, "tcp_check", 6)
		assert.Equal(t, map[string]int{"runner-1": 4, "runner-2": 4}, checkCounts(d))
	})

	t.Run("runner groups are measured separately", func(t *testing.T) {
		d := newMeasuredDispatcher(t, kubeGroups,
			map[string]string{"kube-1": "kube", "kube-2": "kube", "runner-1": "", "runner-2": ""},
			map[string][]int{"kube-1": light(3), "kube-2": {6000}},
			map[string]string{"kube": "orchestrator", "": "http_check"})
		addConfigs(d, "kubernetes_state_core", 2)
		addConfigs(d, "http_check", 4)
		assert.Equal(t, map[string]int{"kube-1": 5, "kube-2": 1, "runner-1": 2, "runner-2": 2}, checkCounts(d))
	})

	t.Run("without advanced dispatching, by number of checks", func(t *testing.T) {
		d := newMeasuredDispatcher(t, "", map[string]string{"runner-1": "", "runner-2": ""},
			map[string][]int{"runner-1": light(3), "runner-2": {6000}}, map[string]string{"": "http_check"})
		d.advancedDispatching.Store(false)
		addConfigs(d, "tcp_check", 2)
		assert.Equal(t, map[string]int{"runner-1": 3, "runner-2": 3}, checkCounts(d))
	})
}

func TestAddWithNoGroupWorkerDangles(t *testing.T) {
	d := newGroupDispatcher(t, kubeGroups)
	registerWorker(t, d, "agent-1", "10.0.0.1", types.NodeTypeNodeAgent, "")
	gauge := danglingConfigs.WithValues(le.JoinLeaderValue, "kube")
	initial := gauge.Get()

	// The kube group has no live worker: the claimed config dangles instead
	// of falling back to the general worker.
	config := generateIntegration("kubernetes_state_core")
	assert.False(t, d.add(config))
	d.store.RLock()
	assert.Len(t, d.store.danglingConfigs, 1)
	d.store.RUnlock()
	assert.Equal(t, initial+1, gauge.Get())

	// Once a kube worker registers, the dangling config is dispatched to it.
	registerWorker(t, d, "kube-1", "10.0.0.2", types.NodeTypeCLCRunner, "kube")
	d.dispatchDangling()
	d.store.RLock()
	assert.Empty(t, d.store.danglingConfigs)
	assert.Equal(t, "kube-1", d.store.digestToNode[config.Digest()])
	d.store.RUnlock()
	assert.Equal(t, initial, gauge.Get())

	requireNotLocked(t, d.store)
}

// rebalanceWorker is a CLC runner registered by newRebalanceDispatcher, with
// the cluster checks it currently runs (check ID -> check name).
type rebalanceWorker struct {
	name   string
	group  string
	checks map[string]string
}

// newRebalanceDispatcher returns a dispatcher ready for the utilization
// rebalance, with the given runner groups declared and each worker registered
// with its checks placed on it. Every check costs 3s per 15s interval, so a
// runner holding two is the busiest.
func newRebalanceDispatcher(t *testing.T, groups string, workers ...rebalanceWorker) *dispatcher {
	t.Helper()
	configmock.New(t).SetInTest("cluster_checks.stickiness_enabled", false)

	d := newGroupDispatcher(t, groups)
	mockClient := &rebalanceTestClcRunnerClient{testStats: make(map[string]types.CLCRunnersStats)}
	d.clcRunnersClient = mockClient
	d.advancedDispatching.Store(true)
	d.store.active = true

	for i, w := range workers {
		ip := fmt.Sprintf("10.0.0.%d", i+1)
		registerWorker(t, d, w.name, ip, types.NodeTypeCLCRunner, w.group)

		stats := types.CLCRunnersStats{}
		d.store.Lock()
		for id, checkName := range w.checks {
			stats[id] = types.CLCRunnerStats{AverageExecutionTime: 3000, IsClusterCheck: true}
			digest := "digest-" + id
			d.store.idToDigest[checkid.ID(id)] = digest
			d.store.digestToConfig[digest] = integration.Config{Name: checkName}
			d.store.digestToNode[digest] = w.name
		}
		d.store.nodes[w.name].workers = constants.DefaultNumWorkers
		d.store.nodes[w.name].clcRunnerStats = stats
		d.store.Unlock()
		mockClient.testStats[ip] = stats
	}
	return d
}

// placement returns the current node of each digest.
func placement(d *dispatcher) map[string]string {
	d.store.RLock()
	defer d.store.RUnlock()
	return maps.Clone(d.store.digestToNode)
}

// TestRebalanceUsingUtilizationRespectsGroups verifies that the utilization
// rebalance spreads each group's checks only among that group's runners.
func TestRebalanceUsingUtilizationRespectsGroups(t *testing.T) {
	// kube checks all on kube1 and http checks all on general1 (both
	// overloaded), kube2 and general2 idle.
	d := newRebalanceDispatcher(t, `[{"name":"kube","checks":["kube_check"]}]`,
		rebalanceWorker{"kube1", "kube", map[string]string{"kube_a": "kube_check", "kube_b": "kube_check"}},
		rebalanceWorker{"kube2", "kube", nil},
		rebalanceWorker{"general1", "", map[string]string{"http_a": "http_check", "http_b": "http_check"}},
		rebalanceWorker{"general2", "", nil},
	)

	checksMoved := d.rebalanceUsingUtilization(false)
	requireNotLocked(t, d.store)

	nodes := placement(d)
	for _, digest := range []string{"digest-kube_a", "digest-kube_b"} {
		assert.Contains(t, []string{"kube1", "kube2"}, nodes[digest])
	}
	for _, digest := range []string{"digest-http_a", "digest-http_b"} {
		assert.Contains(t, []string{"general1", "general2"}, nodes[digest])
	}

	moved := map[string]bool{}
	for _, m := range checksMoved {
		moved[m.Digest] = true
	}
	// The overloaded runners were relieved: at least one move per group.
	assert.True(t, moved["digest-kube_a"] || moved["digest-kube_b"])
	assert.True(t, moved["digest-http_a"] || moved["digest-http_b"])
}

func TestGetStateReportsWorkersAndRunnerGroups(t *testing.T) {
	d := newGroupDispatcher(t, kubeGroups)
	registerWorker(t, d, "kube-1", "10.0.0.1", types.NodeTypeCLCRunner, "kube")
	registerWorker(t, d, "runner-1", "10.0.0.2", types.NodeTypeCLCRunner, "")
	d.add(generateIntegration("http_check"))

	state, err := d.getState(false)
	require.NoError(t, err)
	requireNotLocked(t, d.store)

	require.NotNil(t, state.Dispatching)
	assert.Equal(t, []types.RunnerGroupState{{Name: "kube", Checks: []string{"kubernetes_state_core", "orchestrator"}}}, state.Dispatching.RunnerGroups)

	nodes := map[string]types.StateNodeResponse{}
	for _, n := range state.Nodes {
		nodes[n.Name] = n
	}
	assert.Equal(t, "kube", nodes["kube-1"].Group)
	assert.Equal(t, types.NodeTypeCLCRunner, nodes["kube-1"].NodeType)
	assert.NotZero(t, nodes["kube-1"].LastHeartbeat)
	assert.Equal(t, "", nodes["runner-1"].Group)
	assert.Len(t, nodes["runner-1"].Configs, 1)
}

func TestGetStateExplainsUnassignedConfigs(t *testing.T) {
	d := newGroupDispatcher(t, kubeGroups)
	d.add(generateIntegration("http_check"))
	state, err := d.getState(false)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"http_check": "no agent is reporting"}, state.UnassignedReasons)

	registerWorker(t, d, "runner-1", "10.0.0.1", types.NodeTypeCLCRunner, "")
	d.add(generateIntegration("kubernetes_state_core"))
	state, err = d.getState(false)
	require.NoError(t, err)
	assert.Equal(t, `runner group "kube" has no live runner`, state.UnassignedReasons["kubernetes_state_core"])
	assert.Equal(t, "waiting for the next dispatch attempt", state.UnassignedReasons["http_check"])
	requireNotLocked(t, d.store)
}

func TestGetStateKeepsAdvancedDispatchingOffReason(t *testing.T) {
	d := newGroupDispatcher(t, "")
	d.advancedDispatching.Store(true)
	registerWorker(t, d, "agent-1", "10.0.0.1", types.NodeTypeNodeAgent, "")
	require.False(t, d.advancedDispatching.Load())

	// Advanced dispatching stays off once the node agent is gone, and so does its reason.
	d.store.Lock()
	delete(d.store.nodes, "agent-1")
	d.store.Unlock()

	state, err := d.getState(false)
	require.NoError(t, err)
	assert.False(t, state.Dispatching.AdvancedDispatching)
	assert.Equal(t, "node agents joined the cluster checks pool", state.Dispatching.AdvancedDispatchingReason)
	requireNotLocked(t, d.store)
}
