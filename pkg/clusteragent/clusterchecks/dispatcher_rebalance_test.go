// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import (
	"cmp"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	"github.com/DataDog/datadog-agent/pkg/version"
)

// rebalanceTestClcRunnerClient mocks the clcRunnersClient for rebalance tests
type rebalanceTestClcRunnerClient struct {
	testStats map[string]types.CLCRunnersStats
}

func (d *rebalanceTestClcRunnerClient) GetVersion(string) (version.Version, error) {
	return version.Version{}, nil
}

func (d *rebalanceTestClcRunnerClient) GetRunnerStats(ip string) (types.CLCRunnersStats, error) {
	// Return the stored test stats for this IP, or empty if not found
	if d.testStats != nil {
		if stats, found := d.testStats[ip]; found {
			return stats, nil
		}
	}
	return types.CLCRunnersStats{}, nil
}

func (d *rebalanceTestClcRunnerClient) GetRunnerWorkers(string) (types.Workers, error) {
	// Return default worker count
	return types.Workers{Count: constants.DefaultNumWorkers}, nil
}

func TestMoveCheck(t *testing.T) {
	type checkInfo struct {
		config integration.Config
		id     checkid.ID //nolint:unused
		node   string
	}

	for i, tc := range []struct {
		nodes []string
		check checkInfo
		src   string
		dest  string
	}{
		{
			nodes: []string{
				"srcNode",
				"destNode",
			},
			check: checkInfo{
				config: integration.Config{
					Name: "check1",
					Instances: []integration.Data{
						integration.Data(""),
					},
					InitConfig: integration.Data(""),
				},
				node: "srcNode",
			},
			dest: "destNode",
		},
	} {
		t.Run(fmt.Sprintf("case %d", i), func(t *testing.T) {
			fakeTagger := taggerfxmock.SetupFakeTagger(t)
			dispatcher := newDispatcher(fakeTagger, nil)

			// setup check id
			id := checkid.BuildID(tc.check.config.Name, tc.check.config.FastDigest(), tc.check.config.Instances[0], tc.check.config.InitConfig)

			// prepare store
			dispatcher.store.active = true
			for _, node := range tc.nodes {
				// init nodeStore
				dispatcher.store.nodes[node] = newNodeStore(node, "") // no need to setup the clientIP in this test
			}
			dispatcher.addConfig(tc.check.config, tc.check.node)
			dispatcher.store.nodes[tc.check.node].clcRunnerStats = types.CLCRunnersStats{string(id): types.CLCRunnerStats{}}

			// move config
			err := dispatcher.moveConfig(tc.check.node, tc.dest, tc.check.config.Digest())

			// assert no error
			assert.Nil(t, err)

			// assert checks repartition is updated correctly
			assert.EqualValues(t, tc.dest, dispatcher.store.digestToNode[tc.check.config.Digest()])
			assert.Len(t, dispatcher.store.digestToNode, 1)
			assert.EqualValues(t, tc.check.config, dispatcher.store.digestToConfig[tc.check.config.Digest()])
			assert.Len(t, dispatcher.store.digestToConfig, 1)

			// assert node store is updated correctly
			assert.EqualValues(t, tc.check.config, dispatcher.store.nodes[tc.dest].digestToConfig[tc.check.config.Digest()])
			assert.Len(t, dispatcher.store.nodes[tc.dest].digestToConfig, 1)

			requireNotLocked(t, dispatcher.store)
		})
	}
}

func TestMoveConfigNotOnSource(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	dispatcher := newDispatcher(fakeTagger, nil)
	config := integration.Config{
		Name:       "check1",
		Instances:  []integration.Data{integration.Data("")},
		InitConfig: integration.Data(""),
	}
	digest := config.Digest()
	id := checkid.BuildID(config.Name, config.FastDigest(), config.Instances[0], config.InitConfig)

	for _, node := range []string{"nodeA", "nodeB", "nodeC"} {
		dispatcher.store.nodes[node] = newNodeStore(node, "")
	}
	dispatcher.addConfig(config, "nodeA")
	dispatcher.store.nodes["nodeA"].clcRunnerStats = types.CLCRunnersStats{string(id): types.CLCRunnerStats{}}

	// Re-dispatched to nodeC after the rebalance snapshot saw it on nodeA.
	dispatcher.addConfig(config, "nodeC")

	err := dispatcher.moveConfig("nodeA", "nodeB", digest)
	assert.Error(t, err)

	assert.Equal(t, "nodeC", dispatcher.store.digestToNode[digest])
	assert.Empty(t, dispatcher.store.nodes["nodeA"].digestToConfig)
	assert.Empty(t, dispatcher.store.nodes["nodeB"].digestToConfig)
	assert.Contains(t, dispatcher.store.nodes["nodeC"].digestToConfig, digest)

	requireNotLocked(t, dispatcher.store)
}

func TestRebalanceAlreadyInProgress(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	dispatcher := newDispatcher(fakeTagger, nil)

	dispatcher.rebalanceMu.Lock()
	_, err := dispatcher.rebalance(true)
	assert.ErrorIs(t, err, types.ErrRebalanceInProgress)
	dispatcher.rebalanceMu.Unlock()

	_, err = dispatcher.rebalance(true)
	assert.NoError(t, err)

	requireNotLocked(t, dispatcher.store)
}

func TestRebalanceUsingUtilization(t *testing.T) {
	// To simplify the test:
	//   - Fill the store manually to avoid having to fetch the information from
	//   the API exposed by the check runners.
	//   - Use basic example with only 3 checks and 2 runners because there are
	//   other tests specific for the configsDistribution struct that test more
	//   complex scenarios.

	configmock.New(t).SetInTest("cluster_checks.stickiness_enabled", false)
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	testDispatcher := newDispatcher(fakeTagger, nil)

	// Create a mock CLC runner client to avoid nil pointer errors
	mockClient := &rebalanceTestClcRunnerClient{
		testStats: make(map[string]types.CLCRunnersStats),
	}
	testDispatcher.clcRunnersClient = mockClient
	testDispatcher.advancedDispatching.Store(true) // Enable advanced dispatching for utilization tests

	testDispatcher.store.active = true
	testDispatcher.store.nodes["node1"] = newNodeStore("node1", "10.0.0.1")
	testDispatcher.store.nodes["node1"].workers = constants.DefaultNumWorkers
	testDispatcher.store.nodes["node2"] = newNodeStore("node2", "10.0.0.2")
	testDispatcher.store.nodes["node2"].workers = constants.DefaultNumWorkers

	node1Stats := map[string]types.CLCRunnerStats{
		// This is the check with the highest utilization. The code will try to
		// place this one first, but it'll give precedence to the node where the
		// check is already running, so the check won't move.
		"check1": {
			AverageExecutionTime: 3000,
			IsClusterCheck:       true,
		},
		// This check should be moved.
		"check2": {
			AverageExecutionTime: 2000,
			IsClusterCheck:       true,
		},
		// This check is not a cluster check, so it won't be moved.
		"check3": {
			AverageExecutionTime: 1000,
			IsClusterCheck:       false,
		},
	}

	// Assign the stats to node1 and store in mock
	testDispatcher.store.nodes["node1"].clcRunnerStats = node1Stats
	mockClient.testStats["10.0.0.1"] = node1Stats
	mockClient.testStats["10.0.0.2"] = types.CLCRunnersStats{} // node2 has no initial stats

	// check3 not included because it's a cluster check.
	testDispatcher.store.idToDigest = map[checkid.ID]string{
		"check1": "digest1",
		"check2": "digest2",
	}
	testDispatcher.store.digestToConfig = map[string]integration.Config{
		"digest1": {},
		"digest2": {},
	}
	testDispatcher.store.digestToNode = map[string]string{
		"digest1": "node1",
		"digest2": "node1",
	}

	checksMoved := testDispatcher.rebalanceUsingUtilization(false)

	requireNotLocked(t, testDispatcher.store)

	// Check that the internal state has been updated
	expectedStatsNode1 := types.CLCRunnersStats{
		"check1": {
			AverageExecutionTime: 3000,
			IsClusterCheck:       true,
		},
		"check3": {
			AverageExecutionTime: 1000,
			IsClusterCheck:       false,
		},
	}
	expectedStatsNode2 := types.CLCRunnersStats{
		"check2": {
			AverageExecutionTime: 2000,
			IsClusterCheck:       true,
		},
	}
	assert.Equal(t, expectedStatsNode1, testDispatcher.store.nodes["node1"].clcRunnerStats)
	assert.Equal(t, expectedStatsNode2, testDispatcher.store.nodes["node2"].clcRunnerStats)

	// Moves are reported by the moved config's digest.
	require.Len(t, checksMoved, 1)
	assert.Equal(t, "digest2", checksMoved[0].Digest)
	assert.Equal(t, "node1", checksMoved[0].SourceNodeName)
	assert.Equal(t, "node2", checksMoved[0].DestNodeName)

	// The next rebalance should not move anything because there were not any
	// changes in the checks stats.
	checksMoved = testDispatcher.rebalanceUsingUtilization(false)
	assert.Empty(t, checksMoved)
}

// Verifies two things: currentDistribution groups each config's instances under
// one entry (summing their workersNeeded), and when two heavy multi-instance
// configs are stacked on node1 alongside a lightweight config on node2, the
// utilization rebalancer moves one heavy config to node2, spreading the load.
func TestRebalanceUsingUtilization_GroupsAndSpreadsMultiInstanceConfigs(t *testing.T) {
	configmock.New(t).SetInTest("cluster_checks.stickiness_enabled", false)
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	testDispatcher := newDispatcher(fakeTagger, nil)

	mockClient := &rebalanceTestClcRunnerClient{
		testStats: make(map[string]types.CLCRunnersStats),
	}
	testDispatcher.clcRunnersClient = mockClient
	testDispatcher.advancedDispatching.Store(true)

	testDispatcher.store.active = true
	testDispatcher.store.nodes["node1"] = newNodeStore("node1", "10.0.0.1")
	testDispatcher.store.nodes["node1"].workers = constants.DefaultNumWorkers
	testDispatcher.store.nodes["node2"] = newNodeStore("node2", "10.0.0.2")
	testDispatcher.store.nodes["node2"].workers = constants.DefaultNumWorkers

	// node1: two heavy multi-instance configs. node2: one lightweight config.
	node1Stats := map[string]types.CLCRunnerStats{
		"checkA0": {AverageExecutionTime: 3750, IsClusterCheck: true},
		"checkA1": {AverageExecutionTime: 250, IsClusterCheck: true},
		"checkB0": {AverageExecutionTime: 3750, IsClusterCheck: true},
		"checkB1": {AverageExecutionTime: 250, IsClusterCheck: true},
	}
	node2Stats := map[string]types.CLCRunnerStats{
		"checkL0": {AverageExecutionTime: 500, IsClusterCheck: true},
	}
	testDispatcher.store.nodes["node1"].clcRunnerStats = node1Stats
	testDispatcher.store.nodes["node2"].clcRunnerStats = node2Stats
	mockClient.testStats["10.0.0.1"] = node1Stats
	mockClient.testStats["10.0.0.2"] = node2Stats

	// checkA0/checkA1 → digestMultiA; checkB0/checkB1 → digestMultiB; checkL0 → digestLight.
	testDispatcher.store.idToDigest = map[checkid.ID]string{
		"checkA0": "digestMultiA",
		"checkA1": "digestMultiA",
		"checkB0": "digestMultiB",
		"checkB1": "digestMultiB",
		"checkL0": "digestLight",
	}
	testDispatcher.store.digestToConfig = map[string]integration.Config{
		"digestMultiA": {Name: "multiA"},
		"digestMultiB": {Name: "multiB"},
		"digestLight":  {Name: "light"},
	}
	testDispatcher.store.digestToNode = map[string]string{
		"digestMultiA": "node1",
		"digestMultiB": "node1",
		"digestLight":  "node2",
	}

	// Verify currentDistribution groups each config's instances into one entry.
	dist := testDispatcher.currentDistribution()
	require.Len(t, dist.configs, 3)
	require.Contains(t, dist.configs, "digestMultiA")
	require.Contains(t, dist.configs, "digestMultiB")
	require.Contains(t, dist.configs, "digestLight")
	assert.Equal(t, "node1", dist.configs["digestMultiA"].Runner)
	assert.Equal(t, "node1", dist.configs["digestMultiB"].Runner)
	assert.Equal(t, "node2", dist.configs["digestLight"].Runner)
	// This ensures that the tracking of workersNeeded is accurate relative to 1 instance configs.
	assert.InDelta(t, dist.configs["digestMultiA"].WorkersNeeded, dist.configs["digestLight"].WorkersNeeded*8, 0.001)
	assert.InDelta(t, dist.configs["digestMultiB"].WorkersNeeded, dist.configs["digestLight"].WorkersNeeded*8, 0.001)

	checksMoved := testDispatcher.rebalanceUsingUtilization(true)
	requireNotLocked(t, testDispatcher.store)
	require.NotEmpty(t, checksMoved)

	node1After := testDispatcher.store.nodes["node1"].clcRunnerStats
	node2After := testDispatcher.store.nodes["node2"].clcRunnerStats

	// Each multi config's instances must remain together — no splitting.
	_, a0OnNode1 := node1After["checkA0"]
	_, a1OnNode1 := node1After["checkA1"]
	assert.Equal(t, a0OnNode1, a1OnNode1, "digestMultiA instances must stay together")
	_, b0OnNode1 := node1After["checkB0"]
	_, b1OnNode1 := node1After["checkB1"]
	assert.Equal(t, b0OnNode1, b1OnNode1, "digestMultiB instances must stay together")

	// The two heavy configs must end up on different nodes.
	assert.NotEqual(t, a0OnNode1, b0OnNode1, "digestMultiA and digestMultiB should be on different nodes after rebalance")

	// Every heavy instance is on exactly one node.
	for _, checkID := range []string{"checkA0", "checkA1", "checkB0", "checkB1"} {
		_, onNode1 := node1After[checkID]
		_, onNode2 := node2After[checkID]
		assert.True(t, onNode1 || onNode2, "check %s should be on one of the nodes", checkID)
		assert.False(t, onNode1 && onNode2, "check %s should not be on both nodes", checkID)
	}

	// Phase 2: reduce the exec time of the heavy instance that is NOT co-located with
	// checkL0. This lightens one multi config, creating an imbalance that should
	// cause digestLight to move to the lighter side.
	_, checkL0OnNode1 := node1After["checkL0"]
	var heavyNodeName string
	if checkL0OnNode1 {
		heavyNodeName = "node2"
	} else {
		heavyNodeName = "node1"
	}

	heavyNodeStats := testDispatcher.store.nodes[heavyNodeName].clcRunnerStats
	var reducedCheckID string
	if _, ok := heavyNodeStats["checkA0"]; ok {
		reducedCheckID = "checkA0"
	} else {
		reducedCheckID = "checkB0"
	}
	s := heavyNodeStats[reducedCheckID]
	s.AverageExecutionTime = 250
	heavyNodeStats[reducedCheckID] = s

	checksMoved2 := testDispatcher.rebalanceUsingUtilization(true)
	requireNotLocked(t, testDispatcher.store)

	// The lighter multi config now has far less work than the other; digestLight should migrate to balance the load.
	require.Len(t, checksMoved2, 1)
	assert.Equal(t, "digestLight", checksMoved2[0].Digest)
}

// Verifies that checks whose AverageExecutionTime is 0 (e.g. long-running checks
// or checks that haven't completed a meaningful run yet) are pinned to their
// current runner and excluded from rebalancing, while a sibling check with real
// execution-time data remains eligible to move.
func TestRebalanceUsingUtilization_PinsChecksWithoutExecutionTime(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	testDispatcher := newDispatcher(fakeTagger, nil)

	mockClient := &rebalanceTestClcRunnerClient{
		testStats: make(map[string]types.CLCRunnersStats),
	}
	testDispatcher.clcRunnersClient = mockClient
	testDispatcher.advancedDispatching.Store(true)

	testDispatcher.store.active = true
	testDispatcher.store.nodes["node1"] = newNodeStore("node1", "10.0.0.1")
	testDispatcher.store.nodes["node1"].workers = constants.DefaultNumWorkers
	testDispatcher.store.nodes["node2"] = newNodeStore("node2", "10.0.0.2")
	testDispatcher.store.nodes["node2"].workers = constants.DefaultNumWorkers

	// All three checks start on node1: two with AverageExecutionTime == 0
	// (pinned) and one with real data (eligible to move).
	node1Stats := types.CLCRunnersStats{
		"pinned1": {AverageExecutionTime: 0, IsClusterCheck: true},
		"pinned2": {AverageExecutionTime: 0, IsClusterCheck: true},
		"movable": {AverageExecutionTime: 2000, IsClusterCheck: true},
	}
	testDispatcher.store.nodes["node1"].clcRunnerStats = node1Stats
	mockClient.testStats["10.0.0.1"] = node1Stats
	mockClient.testStats["10.0.0.2"] = types.CLCRunnersStats{}

	testDispatcher.store.idToDigest = map[checkid.ID]string{
		"pinned1": "digestPinned1",
		"pinned2": "digestPinned2",
		"movable": "digestMovable",
	}
	testDispatcher.store.digestToConfig = map[string]integration.Config{
		"digestPinned1": {Name: "pinned1"},
		"digestPinned2": {Name: "pinned2"},
		"digestMovable": {Name: "movable"},
	}
	testDispatcher.store.digestToNode = map[string]string{
		"digestPinned1": "node1",
		"digestPinned2": "node1",
		"digestMovable": "node1",
	}

	// currentDistribution should mark the two zero-execution-time checks as
	// pinned and leave the movable one unpinned.
	dist := testDispatcher.currentDistribution()
	require.Contains(t, dist.configs, "digestPinned1")
	require.Contains(t, dist.configs, "digestPinned2")
	require.Contains(t, dist.configs, "digestMovable")
	assert.True(t, dist.configs["digestPinned1"].Pinned, "pinned1 should be pinned (AverageExecutionTime == 0)")
	assert.True(t, dist.configs["digestPinned2"].Pinned, "pinned2 should be pinned (AverageExecutionTime == 0)")
	assert.False(t, dist.configs["digestMovable"].Pinned, "movable should not be pinned")

	// Force the rebalance and verify pinned checks are never relocated.
	checksMoved := testDispatcher.rebalanceUsingUtilization(true)

	requireNotLocked(t, testDispatcher.store)

	for _, move := range checksMoved {
		assert.NotEqual(t, "digestPinned1", move.Digest, "pinned1 must not move")
		assert.NotEqual(t, "digestPinned2", move.Digest, "pinned2 must not move")
	}

	// Final placement: both pinned checks remain on node1 regardless of what
	// the rebalancer decided to do with the movable check.
	assert.Contains(t, testDispatcher.store.nodes["node1"].clcRunnerStats, "pinned1")
	assert.Contains(t, testDispatcher.store.nodes["node1"].clcRunnerStats, "pinned2")
	assert.NotContains(t, testDispatcher.store.nodes["node2"].clcRunnerStats, "pinned1")
	assert.NotContains(t, testDispatcher.store.nodes["node2"].clcRunnerStats, "pinned2")
}

// Regression: when a pinned config and a movable config share a runner, the
// pinned config's load must be accounted for before greedy placement so the
// movable one is rebalanced off the (already overloaded) runner. Without the
// two-loop split, sorting by WorkersNeeded places the heavier movable config
// first while both runners still look empty, which anchors it to its current
// (overloaded) runner.
func TestRebalanceUsingUtilization_PinnedLoadAccountedBeforeGreedyPlacement(t *testing.T) {
	configmock.New(t).SetInTest("cluster_checks.stickiness_enabled", false)
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	testDispatcher := newDispatcher(fakeTagger, nil)

	mockClient := &rebalanceTestClcRunnerClient{
		testStats: make(map[string]types.CLCRunnersStats),
	}
	testDispatcher.clcRunnersClient = mockClient
	testDispatcher.advancedDispatching.Store(true)

	// Pin the "pinned" check via the exclusion list so it ends up with
	// WorkersNeeded > 0 (the AverageExecutionTime == 0 path would give 0).
	testDispatcher.excludedChecksFromDispatching = map[string]struct{}{
		"pinned": {},
	}

	testDispatcher.store.active = true
	testDispatcher.store.nodes["node1"] = newNodeStore("node1", "10.0.0.1")
	testDispatcher.store.nodes["node1"].workers = constants.DefaultNumWorkers
	testDispatcher.store.nodes["node2"] = newNodeStore("node2", "10.0.0.2")
	testDispatcher.store.nodes["node2"].workers = constants.DefaultNumWorkers

	// node1: pinned (0.6 workers) + movable (0.7 workers). node2: empty.
	// With a default 15s interval, AvgExecTime in ms equals workersNeeded * 15000.
	node1Stats := types.CLCRunnersStats{
		"pinned":  {AverageExecutionTime: 9000, IsClusterCheck: true},  // 0.6 workers
		"movable": {AverageExecutionTime: 10500, IsClusterCheck: true}, // 0.7 workers
	}
	testDispatcher.store.nodes["node1"].clcRunnerStats = node1Stats
	mockClient.testStats["10.0.0.1"] = node1Stats
	mockClient.testStats["10.0.0.2"] = types.CLCRunnersStats{}

	testDispatcher.store.idToDigest = map[checkid.ID]string{
		"pinned":  "digestPinned",
		"movable": "digestMovable",
	}
	testDispatcher.store.digestToConfig = map[string]integration.Config{
		"digestPinned":  {Name: "pinned"},
		"digestMovable": {Name: "movable"},
	}
	testDispatcher.store.digestToNode = map[string]string{
		"digestPinned":  "node1",
		"digestMovable": "node1",
	}

	checksMoved := testDispatcher.rebalanceUsingUtilization(true)

	requireNotLocked(t, testDispatcher.store)

	// The pinned check must stay on node1; the movable one must move to node2
	// because node1 already carries 0.6 workers of pinned load.
	require.Len(t, checksMoved, 1)
	assert.Equal(t, "digestMovable", checksMoved[0].Digest)
	assert.Equal(t, "node1", checksMoved[0].SourceNodeName)
	assert.Equal(t, "node2", checksMoved[0].DestNodeName)

	assert.Contains(t, testDispatcher.store.nodes["node1"].clcRunnerStats, "pinned")
	assert.NotContains(t, testDispatcher.store.nodes["node1"].clcRunnerStats, "movable")
	assert.Contains(t, testDispatcher.store.nodes["node2"].clcRunnerStats, "movable")
	assert.NotContains(t, testDispatcher.store.nodes["node2"].clcRunnerStats, "pinned")
}

// Verifies that two configs sharing a check name but with different digests
// (e.g., two postgres configs monitoring different databases) get separate
// distribution entries and are moved independently.
func TestCurrentDistribution_SeparatesConfigsByDigest(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	testDispatcher := newDispatcher(fakeTagger, nil)
	testDispatcher.store.active = true
	testDispatcher.store.nodes["node1"] = newNodeStore("node1", "10.0.0.1")
	testDispatcher.store.nodes["node1"].workers = constants.DefaultNumWorkers

	testDispatcher.store.nodes["node1"].clcRunnerStats = map[string]types.CLCRunnerStats{
		"checkPgA": {AverageExecutionTime: 1000, IsClusterCheck: true},
		"checkPgB": {AverageExecutionTime: 1000, IsClusterCheck: true},
	}
	// Same check name, two different digests — two distinct configs.
	testDispatcher.store.idToDigest = map[checkid.ID]string{
		"checkPgA": "digestPgA",
		"checkPgB": "digestPgB",
	}
	testDispatcher.store.digestToConfig = map[string]integration.Config{
		"digestPgA": {Name: "postgres"},
		"digestPgB": {Name: "postgres"},
	}
	testDispatcher.store.digestToNode = map[string]string{
		"digestPgA": "node1",
		"digestPgB": "node1",
	}

	dist := testDispatcher.currentDistribution()
	require.Len(t, dist.configs, 2)
	require.Contains(t, dist.configs, "digestPgA")
	require.Contains(t, dist.configs, "digestPgB")
	assert.Equal(t, "postgres", dist.configs["digestPgA"].CheckName)
	assert.Equal(t, "postgres", dist.configs["digestPgB"].CheckName)
}

func TestRebalanceIsWorthIt(t *testing.T) {
	workersPerRunner := map[string]int{
		"runner1": 3,
		"runner2": 3,
		"runner3": 3,
	}

	// The proposed solution is worth it if it leaves less unused runners

	currentDistribution := newConfigsDistribution(workersPerRunner, stickinessConfig{})
	currentDistribution.addConfig("check1", "check1", 1, "runner1", false)
	currentDistribution.addConfig("check2", "check2", 1, "runner1", false)

	proposedDistribution := newConfigsDistribution(workersPerRunner, stickinessConfig{})
	proposedDistribution.addConfig("check1", "check1", 1, "runner1", false)
	proposedDistribution.addConfig("check2", "check2", 1, "runner2", false)

	assert.True(t, rebalanceIsWorthIt(currentDistribution, proposedDistribution, 10))

	// The proposed	solution is worth it if it has fewer runners with a high utilization
	currentDistribution = newConfigsDistribution(workersPerRunner, stickinessConfig{})
	currentDistribution.addConfig("check1", "check1", 1, "runner1", false)
	currentDistribution.addConfig("check2", "check2", 1, "runner1", false)
	currentDistribution.addConfig("check3", "check3", 1, "runner1", false)

	proposedDistribution = newConfigsDistribution(workersPerRunner, stickinessConfig{})
	proposedDistribution.addConfig("check1", "check1", 1, "runner1", false)
	proposedDistribution.addConfig("check2", "check2", 1, "runner2", false)
	proposedDistribution.addConfig("check3", "check3", 1, "runner3", false)

	assert.True(t, rebalanceIsWorthIt(currentDistribution, proposedDistribution, 10))
}

func TestRebalanceUsingUtilization_FillsEmptyRunners(t *testing.T) {
	const groups = `[{"name":"core","checks":["core_check"]}]`
	// Average execution time in ms of each check, per runner.
	type checks map[string]int
	// Checks of the other group, left on a runner that changed groups.
	otherGroupChecks := map[string]string{"general": "general_check", "core": "core_check"}
	tests := []struct {
		name       string
		core       map[string]checks
		general    map[string]checks
		unreported string            // runner with one more assigned config, without stats yet
		stale      map[string]string // check -> runner it was moved to, still reported by its previous runner
		wantMoves  int
		wantCounts map[string]int
	}{
		{
			name:       "light checks spread onto two empty runners",
			core:       map[string]checks{"core-1": {"a": 33, "b": 130, "c": 816}, "core-2": {}, "core-3": {}},
			wantMoves:  2,
			wantCounts: map[string]int{"core-1": 1, "core-2": 1, "core-3": 1},
		},
		{
			name:       "stddev improvement below the minimum",
			core:       map[string]checks{"core-1": {"heavy": 15000, "light": 150}, "core-2": {}},
			wantMoves:  1,
			wantCounts: map[string]int{"core-1": 1, "core-2": 1},
		},
		{
			name:       "check sharing its runner with a pinned one",
			core:       map[string]checks{"core-1": {"pinned": 0, "light": 30}, "core-2": {}},
			wantMoves:  1,
			wantCounts: map[string]int{"core-1": 1, "core-2": 1},
		},
		{
			name:       "only one move for one empty runner",
			core:       map[string]checks{"core-1": {"a": 100, "b": 90}, "core-2": {"c": 80, "d": 70}, "core-3": {}},
			wantMoves:  1,
			wantCounts: map[string]int{"core-1": 1, "core-2": 2, "core-3": 1},
		},
		{
			name:       "a runner keeps its last check",
			core:       map[string]checks{"core-1": {"a": 100}, "core-2": {"b": 100}, "core-3": {}},
			wantCounts: map[string]int{"core-1": 1, "core-2": 1, "core-3": 0},
		},
		{
			name:       "stickiness holds without empty runner",
			core:       map[string]checks{"core-1": {"a": 33, "b": 130, "c": 816}, "core-2": {"d": 33}},
			wantCounts: map[string]int{"core-1": 3, "core-2": 1},
		},
		{
			name:       "runner whose check has no stats yet is not empty",
			core:       map[string]checks{"core-1": {"a": 33, "b": 130, "c": 816}, "core-2": {}},
			unreported: "core-2",
			wantCounts: map[string]int{"core-1": 3, "core-2": 1},
		},
		{
			name:       "check without stats stays when its runner donates",
			core:       map[string]checks{"core-1": {"a": 100}, "core-2": {}},
			unreported: "core-1",
			wantMoves:  1,
			wantCounts: map[string]int{"core-1": 1, "core-2": 1},
		},
		{
			name:       "check already moved but still in the old stats",
			core:       map[string]checks{"core-1": {"a": 33, "b": 130}, "core-2": {}, "core-3": {}},
			stale:      map[string]string{"a": "core-2"},
			wantCounts: map[string]int{"core-1": 1, "core-2": 1, "core-3": 0},
		},
		{
			name: "filling does not approve other moves",
			core: map[string]checks{
				"core-1": {"a": 15000, "b": 150},
				"core-2": {"c": 6000, "pinned": 0},
				"core-3": {},
			},
			wantMoves:  1,
			wantCounts: map[string]int{"core-1": 1, "core-2": 2, "core-3": 1},
		},
		{
			name:       "runner that joined the core group keeps its last check",
			core:       map[string]checks{"core-1": {"a": 100, "general": 100}, "core-2": {}},
			general:    map[string]checks{"general-1": {}},
			wantMoves:  1,
			wantCounts: map[string]int{"core-1": 1, "core-2": 0, "general-1": 1},
		},
		{
			name:       "runner that left the core group keeps its last check",
			core:       map[string]checks{"core-1": {}},
			general:    map[string]checks{"general-1": {"a": 100, "core": 100}, "general-2": {}},
			wantMoves:  1,
			wantCounts: map[string]int{"core-1": 1, "general-1": 1, "general-2": 0},
		},
		{
			name:       "check coming back to the core group fills the empty runner",
			core:       map[string]checks{"core-1": {"a": 100, "b": 90}, "core-2": {}},
			general:    map[string]checks{"general-1": {"core": 80}},
			wantMoves:  1,
			wantCounts: map[string]int{"core-1": 2, "core-2": 1, "general-1": 0},
		},
		{
			name:       "empty runner of another group",
			core:       map[string]checks{"core-1": {"a": 33, "b": 130, "c": 816}},
			general:    map[string]checks{"general-1": {}},
			wantCounts: map[string]int{"core-1": 3, "general-1": 0},
		},
	}
	for _, tt := range tests {
		for _, force := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, force=%t", tt.name, force), func(t *testing.T) {
				var workers []rebalanceWorker
				execTimes := checks{}
				addWorkers := func(group, checkName string, runners map[string]checks) {
					for runner, runnerChecks := range runners {
						w := rebalanceWorker{runner, group, map[string]string{}}
						for id, execTime := range runnerChecks {
							w.checks[id] = cmp.Or(otherGroupChecks[id], checkName)
							execTimes[id] = execTime
						}
						workers = append(workers, w)
					}
				}
				addWorkers("core", "core_check", tt.core)
				addWorkers("", "general_check", tt.general)

				d := newRebalanceDispatcher(t, groups, workers...)
				d.stickiness = stickinessConfig{enabled: true, factor: 4, upperLimit: 1, lowerLimit: 0.05}
				d.store.digestToConfig = map[string]integration.Config{}
				d.store.digestToNode = map[string]string{}
				assign := func(id, checkName, runner string) {
					config := integration.Config{Name: checkName, Instances: []integration.Data{integration.Data("name: " + id)}}
					d.store.idToDigest[checkid.ID(id)] = config.Digest()
					d.store.digestToConfig[config.Digest()] = config
					d.store.digestToNode[config.Digest()] = runner
					d.store.nodes[runner].addConfig(config, 0)
				}
				for _, w := range workers {
					for id, checkName := range w.checks {
						d.store.nodes[w.name].clcRunnerStats[id] = types.CLCRunnerStats{AverageExecutionTime: execTimes[id], IsClusterCheck: true}
						assign(id, checkName, cmp.Or(tt.stale[id], w.name))
					}
				}
				if tt.unreported != "" {
					assign("unreported", "core_check", tt.unreported)
				}

				assert.Len(t, d.rebalanceUsingUtilization(force), tt.wantMoves)
				counts := map[string]int{}
				for name, node := range d.store.nodes {
					counts[name] = len(node.digestToConfig)
				}
				assert.Equal(t, tt.wantCounts, counts)

				assert.Empty(t, d.rebalanceUsingUtilization(force), "a second rebalance must be a no-op")
				requireNotLocked(t, d.store)
			})
		}
	}
}

func TestFillEmptyRunnersFillsSmallestFirst(t *testing.T) {
	c := &cohort{
		runners: []string{"busy", "large", "small"},
		configs: map[string]*configStatus{
			"heavy":  {WorkersNeeded: 3, Runner: "busy"},
			"medium": {WorkersNeeded: 2, Runner: "busy"},
			"light":  {WorkersNeeded: 0.5, Runner: "busy"},
		},
		assigned: map[string]string{"heavy": "busy", "medium": "busy", "light": "busy"},
	}
	proposed := c.currentPlacement(map[string]int{"busy": 8, "large": 4, "small": 1}, stickinessConfig{})

	assert.Equal(t, 2, c.fillEmptyRunners(proposed))
	assert.Equal(t, "small", proposed.runnerForConfig("light"))
	assert.Equal(t, "large", proposed.runnerForConfig("medium"))
}

func TestFillEmptyRunnersPrefersConfigThatFits(t *testing.T) {
	tests := []struct {
		name    string
		configs map[string]*configStatus
		want    string
	}{
		{
			name: "lighter config of the busiest runner",
			configs: map[string]*configStatus{
				"heavy":  {WorkersNeeded: 3, Runner: "big-1"},
				"medium": {WorkersNeeded: 2, Runner: "big-1"},
				"light":  {WorkersNeeded: 0.2, Runner: "big-1"},
			},
			want: "light",
		},
		{
			name: "config of a less busy runner",
			configs: map[string]*configStatus{
				"heavy":   {WorkersNeeded: 3, Runner: "big-1"},
				"medium":  {WorkersNeeded: 2, Runner: "big-1"},
				"light-1": {WorkersNeeded: 0.6, Runner: "big-2"},
				"light-2": {WorkersNeeded: 0.5, Runner: "big-2"},
			},
			want: "light-2",
		},
		{
			name: "nothing fits",
			configs: map[string]*configStatus{
				"heavy":  {WorkersNeeded: 3, Runner: "big-1"},
				"medium": {WorkersNeeded: 2, Runner: "big-1"},
			},
			want: "medium",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &cohort{runners: []string{"big-1", "big-2", "small"}, configs: tt.configs, assigned: map[string]string{"unreported": "big-2"}}
			for digest, config := range tt.configs {
				c.assigned[digest] = config.Runner
			}
			proposed := c.currentPlacement(map[string]int{"big-1": 8, "big-2": 8, "small": 1}, stickinessConfig{})

			assert.Equal(t, 1, c.fillEmptyRunners(proposed))
			assert.Equal(t, "small", proposed.runnerForConfig(tt.want))
			assert.InDelta(t, tt.configs[tt.want].WorkersNeeded, proposed.runners["small"].WorkersUsed, 0.001)
		})
	}
}
